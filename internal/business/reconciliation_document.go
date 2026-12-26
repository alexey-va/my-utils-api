package business

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/go-pdf/fpdf"
	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/gofont/goregular"
)

type reconciliationRow struct {
	date, id, description string
	basis                 string
	debit, credit         int64
}

type reconciliationExclusions struct {
	unallocated, advance, historical, elsewhere int64
}

type reconciliationBalances struct{ opening, debit, credit, closing int64 }

type reconciliationStatement struct {
	reconciliationBalances
	seller      Seller
	buyer       Counterparty
	from, to    string
	basis       string
	generatedAt time.Time
	rows        []reconciliationRow
	excluded    reconciliationExclusions
	notes       []string
}

type reconciliationReport struct {
	groupName string
	members   []reconciliationStatement
	total     reconciliationBalances
	notes     []string
}

func (s *Service) reconciliationReport(ctx context.Context, owner, party, from, to string) (reconciliationReport, error) {
	if !validID(party) || !validDate(from) || !validDate(to) || from > to {
		return reconciliationReport{}, invalid("Выберите контрагента и корректные даты сверки")
	}
	current, err := s.load(ctx, owner)
	if err != nil {
		return reconciliationReport{}, err
	}
	return buildReconciliationReport(current, party, from, to, s.now())
}

// Fingerprint the displayed statement, excluding the PDF creation timestamp.
// Always use the same report that went into the owner's preview.
func (report reconciliationReport) revision() string {
	h := sha256.New()
	fmt.Fprintf(h, "%q\n", report.groupName)
	for _, m := range report.members {
		fmt.Fprintf(h, "%q %v\n", []string{m.buyer.ID, m.buyer.Name, m.buyer.INN, m.seller.Name, m.seller.INN, m.from, m.to, m.basis}, m.reconciliationBalances)
		for _, row := range m.rows {
			fmt.Fprintf(h, "%q %d %d\n", []string{row.date, row.id, row.description, row.basis}, row.debit, row.credit)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (s *Service) ReconciliationRevision(ctx context.Context, owner, party, from, to string) (string, error) {
	report, err := s.reconciliationReport(ctx, owner, party, from, to)
	if err != nil {
		return "", err
	}
	return report.revision(), nil
}

// ReconciliationPDF is a read-only projection of this owner's current ledger.
// Payment dates determine the statement period; allocations supply the evidence
// of settlement. An invoice and its attached service act are one receivable.
func (s *Service) ReconciliationPDF(ctx context.Context, owner, party, from, to string) (File, error) {
	report, err := s.reconciliationReport(ctx, owner, party, from, to)
	if err != nil {
		return File{}, err
	}
	data, err := renderReconciliation(report)
	if err != nil {
		return File{}, err
	}
	hash := sha256.Sum256(data)
	sha := hex.EncodeToString(hash[:])
	title := "Акт сверки"
	if report.groupName != "" {
		title = "Сводный акт сверки"
	}
	return File{Document: Document{
		ID: "reconciliation-" + sha, Kind: "other", Filename: title + " " + from + "_" + to + ".pdf",
		MIMEType: "application/pdf", Size: len(data), SHA256: sha,
	}, Data: data, ReviewNotes: report.notes, StatementRevision: report.revision()}, nil
}

func buildReconciliationReport(s state, party, from, to string, generatedAt time.Time) (reconciliationReport, error) {
	var report reconciliationReport
	if !validID(party) || !validDate(from) || !validDate(to) || from > to {
		return report, invalid("Выберите контрагента и корректные даты сверки")
	}
	ids := []string{party}
	if group, ok := findTenantGroup(s, party); ok {
		report.groupName, ids = group.Name, group.CounterpartyIDs
	}
	if len(ids) == 0 {
		return report, invalid("В группе нет плательщиков для сверки")
	}
	buyers := make([]Counterparty, 0, len(ids))
	for _, id := range ids {
		buyer, ok := findParty(s, id)
		if !ok {
			return report, missing("Контрагент не найден")
		}
		buyers = append(buyers, buyer)
	}
	if strings.TrimSpace(s.Seller.Name) == "" {
		return report, invalid("Сначала заполните реквизиты поставщика")
	}
	payments := paymentViews(s)
	var excluded reconciliationExclusions
	for _, buyer := range buyers {
		member := buildPartyReconciliation(s, buyer, from, to, generatedAt, payments)
		report.members = append(report.members, member)
		report.total.opening += member.opening
		report.total.debit += member.debit
		report.total.credit += member.credit
		report.total.closing += member.closing
		excluded.unallocated += member.excluded.unallocated
		excluded.advance += member.excluded.advance
		excluded.historical += member.excluded.historical
		excluded.elsewhere += member.excluded.elsewhere
		for _, note := range member.notes {
			if !slices.Contains(report.notes, note) {
				report.notes = append(report.notes, note)
			}
		}
	}
	// Keep review information in the owner's caption, bounded even for a large group.
	for _, item := range []struct {
		label  string
		amount int64
	}{
		{"Проверьте нераспределённые платежи", excluded.unallocated},
		{"Аванс вне сальдо", excluded.advance},
		{"Поступления вне текущего учёта", excluded.historical},
		{"Зачтено другому плательщику", excluded.elsewhere},
	} {
		if item.amount > 0 {
			report.notes = append(report.notes, item.label+" · "+reconciliationMoney(item.amount)+" ₽")
		}
	}
	return report, nil
}

func buildPartyReconciliation(s state, buyer Counterparty, from, to string, generatedAt time.Time, payments []PaymentView) reconciliationStatement {
	r := reconciliationStatement{seller: s.Seller, buyer: buyer, from: from, to: to, generatedAt: generatedAt}
	party := buyer.ID
	add := func(row reconciliationRow) {
		if row.date < from {
			r.opening += row.debit - row.credit
		} else if row.date <= to {
			r.rows = append(r.rows, row)
			r.debit += row.debit
			r.credit += row.credit
		}
	}
	invoices := map[string]Invoice{}
	coverageFrom, uncertain := from, false
	bases := map[string]bool{}
	for _, invoice := range s.Invoices {
		if !invoice.IsCurrent || invoice.CounterpartyID != party {
			continue
		}
		invoices[invoice.ID] = invoice
		if invoice.IssueDate > to {
			continue
		}
		if !confirmedInvoice(invoice) {
			uncertain = true
			continue
		}
		coverageFrom = min(coverageFrom, invoice.IssueDate)
		bases[strings.TrimSpace(invoice.Basis)] = true
		description := "Начисление за " + invoice.ServicePeriodLabel() + " по счёту № " + invoice.Number
		add(reconciliationRow{date: invoice.IssueDate, id: "0-" + invoice.ID, description: description, debit: invoice.AmountMinor, basis: invoice.Basis})
	}
	unidentified := false
	for _, payment := range payments {
		if payment.Date > to {
			continue
		}
		belongs := payment.CounterpartyID == party || payment.CounterpartyID == "" && uniquePayerID(s, payment.PayerINN) == party
		if payment.Classification == "historical" || payment.Classification == "outside_period" {
			linkedInvoice, linked := findInvoice(s, payment.HistoricalInvoiceID)
			belongs = belongs || linked && linkedInvoice.CounterpartyID == party
			if belongs && payment.Date >= from {
				r.excluded.historical += payment.AmountMinor
			}
			continue
		}
		var credited int64
		var basis string
		for _, allocation := range payment.Allocations {
			if invoice, ok := invoices[allocation.InvoiceID]; ok {
				bases[strings.TrimSpace(invoice.Basis)] = true
				if credited == 0 {
					basis = invoice.Basis
				} else if basis != invoice.Basis {
					basis = ""
				}
				credited += allocation.AmountMinor
			}
		}
		if credited > 0 {
			description := reconciliationPaymentLabel(payment.Description)
			if description != "Оплата по договору" {
				basis = ""
			}
			add(reconciliationRow{date: payment.Date, id: "1-" + payment.ID, description: description, credit: credited, basis: basis})
			coverageFrom = min(coverageFrom, payment.Date)
		}
		if elsewhere := payment.AllocatedMinor - credited; belongs && payment.Date >= from && elsewhere > 0 {
			r.excluded.elsewhere += elsewhere
		}
		if belongs {
			r.excluded.advance += payment.AdvanceMinor
			r.excluded.unallocated += payment.UnallocatedMinor - payment.AdvanceMinor
		}
		if payment.CounterpartyID == "" && uniquePayerID(s, payment.PayerINN) == "" && payment.UnallocatedMinor > payment.AdvanceMinor {
			unidentified = true
		}
	}
	// A receipt may settle a future invoice on a different contract. Only
	// print one shared heading when it applies to every charge and payment.
	if len(bases) == 1 {
		for basis := range bases {
			r.basis = reconciliationShort(basis, 240)
		}
	} else if len(bases) > 1 {
		for i, row := range r.rows {
			if basis := reconciliationShort(row.basis, 100); basis != "" {
				r.rows[i].description += "\n" + basis
			}
		}
	}
	sort.Slice(r.rows, func(i, j int) bool {
		if r.rows[i].date == r.rows[j].date {
			return r.rows[i].id < r.rows[j].id
		}
		return r.rows[i].date < r.rows[j].date
	})
	r.closing = r.opening + r.debit - r.credit
	covered := false
	for _, span := range s.Coverage {
		if span.From <= coverageFrom && span.To >= to {
			covered = true
		}
	}
	if !covered {
		note := "Выписка неполная. Проверьте поступления."
		if end := s.Bank.CoverageEnd; end != "" && end < to {
			note = "Выписка только по " + reconciliationDate(end) + ". Проверьте поступления."
		}
		r.notes = append(r.notes, note)
	}
	if unidentified {
		r.notes = append(r.notes, "Уточните плательщика по неопознанным поступлениям.")
	}
	if uncertain {
		r.notes = append(r.notes, "Неподтверждённые счета исключены. Проверьте выставление.")
	}
	return r
}

// ServicePeriodLabel uses the actual service dates, including partial months.
func (invoice Invoice) ServicePeriodLabel() string {
	scope := invoiceScope(invoice)
	if !scope.wholeMonths() {
		return reconciliationDate(scope.start) + "–" + reconciliationDate(scope.end)
	}
	months := [...]string{"", "январь", "февраль", "март", "апрель", "май", "июнь", "июль", "август", "сентябрь", "октябрь", "ноябрь", "декабрь"}
	start, _ := time.Parse(time.DateOnly, scope.start)
	end, _ := time.Parse(time.DateOnly, scope.end)
	last := months[end.Month()] + " " + scope.end[:4]
	if scope.start[:7] == scope.end[:7] {
		return last
	}
	if start.Year() != end.Year() {
		return months[start.Month()] + " " + scope.start[:4] + " – " + last
	}
	return months[start.Month()] + "–" + last
}

func reconciliationPaymentLabel(purpose string) string {
	// The bank reference describes the payment, even when it settled several invoices.
	if ref := referenceIn(purpose); ref.number != "" {
		return "Оплата по счёту № " + ref.number + " от " + reconciliationDate(ref.date)
	}
	if refs := invoiceNumberReference.FindAllStringSubmatch(purpose, 2); len(refs) == 1 {
		return "Оплата по счёту № " + strings.TrimRight(refs[0][1], ".")
	}
	return "Оплата по договору"
}

func reconciliationDate(value string) string {
	date, err := time.Parse(time.DateOnly, value)
	if err != nil {
		return value
	}
	return date.Format("02.01.2006")
}

func reconciliationShort(value string, limit int) string {
	runes := []rune(strings.Join(strings.Fields(value), " "))
	if len(runes) > limit {
		return string(runes[:limit-3]) + "..."
	}
	return string(runes)
}

func reconciliationMoney(minor int64) string {
	sign := ""
	if minor < 0 {
		sign, minor = "-", -minor
	}
	parts := strings.Split(moneyText(minor), ",")
	for i := len(parts[0]) - 3; i > 0; i -= 3 {
		parts[0] = parts[0][:i] + " " + parts[0][i:]
	}
	return sign + strings.Join(parts, ",")
}

const reconciliationMargin, reconciliationWidth, reconciliationBottom = 14.0, 182.0, 283.0
const reconciliationLine, reconciliationRowHeight = 3.9, 6.7

func renderReconciliation(report reconciliationReport) ([]byte, error) {
	const margin, width = reconciliationMargin, reconciliationWidth
	r := report.members[0]
	title := "Акт сверки"
	if report.groupName != "" {
		title = "Сводный акт сверки"
	}
	pdf := fpdf.New("P", "mm", "A4", "")
	pdf.SetMargins(margin, margin, margin)
	pdf.SetCellMargin(0)
	pdf.SetAutoPageBreak(true, margin)
	pdf.AddUTF8FontFromBytes("Go", "", goregular.TTF)
	pdf.AddUTF8FontFromBytes("Go", "B", gobold.TTF)
	pdf.SetTitle(title+" взаимных расчётов", true)
	pdf.SetAuthor(r.seller.Name, true)
	pdf.SetCreationDate(r.generatedAt)
	pdf.SetCatalogSort(true)
	pdf.SetLineWidth(0.16)
	pdf.SetFillColor(241, 243, 245)
	pdf.SetDrawColor(150, 150, 150)
	pdf.SetTextColor(25, 25, 25)
	sectionTitle, sectionName, sectionStart := title, report.groupName, 1
	pdf.SetHeaderFunc(func() {
		if pdf.PageNo() > sectionStart {
			pdf.SetFont("Go", "B", 9)
			pdf.CellFormat(width, 5, sectionTitle+"  |  "+reconciliationDate(r.from)+" - "+reconciliationDate(r.to), "", 1, "L", false, 0, "")
			pdf.SetFont("Go", "", 8)
			pdf.MultiCell(width, 5, reconciliationShort(sectionName, 90), "", "L", false)
			pdf.Ln(4)
		}
	})
	pdf.SetFooterFunc(func() {
		pdf.SetY(-11)
		pdf.SetFont("Go", "", 7.5)
		pdf.CellFormat(width, 4, fmt.Sprintf("Страница %d/{nb}", pdf.PageNo()), "", 0, "R", false, 0, "")
	})
	pdf.AliasNbPages("")
	if report.groupName != "" {
		drawReconciliationSummary(pdf, report)
	}
	for _, member := range report.members {
		sectionTitle, sectionName, sectionStart = "Акт сверки", member.buyer.Name, pdf.PageNo()+1
		drawReconciliationStatement(pdf, member)
	}
	var output bytes.Buffer
	if err := pdf.Output(&output); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

func drawReconciliationTitle(pdf *fpdf.Fpdf, title string, r reconciliationStatement) {
	pdf.AddPage()
	pdf.SetFont("Go", "B", 17)
	pdf.CellFormat(reconciliationWidth, 7.3, title, "", 1, "C", false, 0, "")
	pdf.Ln(1)
	pdf.SetFont("Go", "", 12)
	pdf.CellFormat(reconciliationWidth, 5.2, "взаимных расчётов", "", 1, "C", false, 0, "")
	pdf.Ln(1.4)
	pdf.SetFont("Go", "", 10)
	pdf.CellFormat(reconciliationWidth, 4.3, "за период с "+reconciliationDate(r.from)+" по "+reconciliationDate(r.to), "", 1, "C", false, 0, "")
	pdf.Ln(5)
}

func drawReconciliationStatement(pdf *fpdf.Fpdf, r reconciliationStatement) {
	drawReconciliationTitle(pdf, "АКТ СВЕРКИ", r)
	parties := []struct{ label, name, inn string }{{"Поставщик", r.seller.Name, r.seller.INN}, {"Контрагент", r.buyer.Name, r.buyer.INN}}
	for _, party := range parties {
		pdf.SetFont("Go", "B", 9.5)
		pdf.MultiCell(reconciliationWidth, 4.1, party.label+": "+party.name, "", "L", false)
		if party.inn != "" {
			pdf.SetFont("Go", "", 9)
			pdf.MultiCell(reconciliationWidth, reconciliationLine, "ИНН "+party.inn, "", "L", false)
		}
		pdf.Ln(1.75)
	}
	if r.basis != "" {
		pdf.SetFont("Go", "", 9)
		pdf.MultiCell(reconciliationWidth, reconciliationLine, r.basis, "", "L", false)
	}
	pdf.Ln(3.2)

	// Keep the last operation, closing balance and both signature fields together.
	const half, nameLine = 86.0, 3.7
	pdf.SetFont("Go", "", 8.5)
	nameHeight := nameLine * float64(max(len(pdf.SplitText(r.seller.Name, half)), len(pdf.SplitText(r.buyer.Name, half))))
	signatureHeight := 30 + nameHeight
	widths := []float64{23, 85, 37, 37}
	header := func() {
		drawReconciliationRow(pdf, []string{"Дата", "Документ / операция", "Дебет, руб.", "Кредит, руб."}, widths, 2, "B", 2*reconciliationRowHeight, nil)
	}
	balance := func(label string, amount int64, reserve float64) {
		debit, credit := "", ""
		if amount >= 0 {
			debit = reconciliationMoney(amount)
		} else {
			credit = reconciliationMoney(-amount)
		}
		drawReconciliationRow(pdf, []string{"", label, debit, credit}, widths, 2, "B", reserve, header)
	}
	header()
	balance("Сальдо на начало периода", r.opening, 0)
	for i, entry := range r.rows {
		debit, credit := "", ""
		if entry.debit != 0 {
			debit = reconciliationMoney(entry.debit)
		}
		if entry.credit != 0 {
			credit = reconciliationMoney(entry.credit)
		}
		reserve := 0.0
		if i == len(r.rows)-1 {
			reserve = reconciliationRowHeight + signatureHeight
		}
		drawReconciliationRow(pdf, []string{reconciliationDate(entry.date), entry.description, debit, credit}, widths, 2, "", reserve, header)
	}
	balance("Сальдо на конец периода", r.closing, signatureHeight)

	top := pdf.GetY() + 6.3
	line := top + 12.7 + nameHeight
	pdf.SetDrawColor(80, 80, 80)
	for i, party := range []struct{ label, name string }{{"От поставщика", r.seller.Name}, {"От контрагента", r.buyer.Name}} {
		x := reconciliationMargin + float64(i)*(half+10)
		pdf.SetXY(x, top)
		pdf.SetFont("Go", "B", 9)
		pdf.CellFormat(half, 4, party.label, "", 0, "L", false, 0, "")
		pdf.SetXY(x, top+4.6)
		pdf.SetFont("Go", "", 8.5)
		pdf.MultiCell(half, nameLine, party.name, "", "L", false)
		pdf.Line(x, line, x+33.5, line)
		pdf.Line(x+40.5, line, x+half, line)
		pdf.SetXY(x+33.5, line-2.5)
		pdf.SetFont("Go", "", 8)
		pdf.CellFormat(7, 3, "/", "", 0, "C", false, 0, "")
		pdf.SetTextColor(80, 80, 80)
		pdf.SetFont("Go", "", 7.5)
		pdf.SetXY(x, line+0.4)
		pdf.CellFormat(33.5, 3.5, "подпись", "", 0, "C", false, 0, "")
		pdf.SetX(x + 40.5)
		pdf.CellFormat(half-40.5, 3.5, "расшифровка", "", 0, "C", false, 0, "")
		pdf.SetTextColor(25, 25, 25)
		pdf.SetFont("Go", "", 8)
		pdf.SetXY(x, line+7.5)
		pdf.CellFormat(8, 3.5, "Дата", "", 0, "L", false, 0, "")
		pdf.Line(x+8.5, line+10.5, x+56, line+10.5)
	}
	pdf.SetDrawColor(150, 150, 150)
}

func drawReconciliationRow(pdf *fpdf.Fpdf, values []string, columns []float64, textColumns int, style string, reserve float64, header func()) {
	const padding = 1.75
	pdf.SetFont("Go", style, 9)
	height := reconciliationRowHeight
	lines := make([][]string, len(values))
	for i, value := range values {
		if i < textColumns {
			lines[i] = pdf.SplitText(value, columns[i]-2*padding)
		} else {
			lines[i] = strings.Split(value, "\n")
		}
		height = max(height, reconciliationRowHeight+float64(len(lines[i])-1)*reconciliationLine)
	}
	if pdf.GetY()+height+reserve > reconciliationBottom {
		pdf.AddPage()
		if header != nil {
			header()
		}
	}
	x, y := reconciliationMargin, pdf.GetY()
	for i, cell := range lines {
		border, align := "D", "L"
		if style == "B" {
			border = "DF"
		}
		if i >= textColumns {
			align = "R"
		}
		pdf.Rect(x, y, columns[i], height, border)
		available := columns[i] - 2*padding
		lineY := y + (height-float64(len(cell))*reconciliationLine)/2
		for _, line := range cell {
			pdf.SetFont("Go", style, 9)
			if textWidth := pdf.GetStringWidth(line); textWidth > available {
				pdf.SetFont("Go", style, 9*available/textWidth)
			}
			pdf.SetXY(x+padding, lineY)
			pdf.CellFormat(available, reconciliationLine, line, "", 0, align, false, 0, "")
			lineY += reconciliationLine
		}
		x += columns[i]
	}
	pdf.SetXY(reconciliationMargin, y+height)
}

func drawReconciliationSummary(pdf *fpdf.Fpdf, report reconciliationReport) {
	r := report.members[0]
	drawReconciliationTitle(pdf, "СВОДНЫЙ АКТ СВЕРКИ", r)
	pdf.SetFont("Go", "B", 11)
	pdf.MultiCell(reconciliationWidth, 5.5, report.groupName, "", "L", false)
	pdf.SetFont("Go", "", 9)
	pdf.Ln(1)
	pdf.MultiCell(reconciliationWidth, 4, "Поставщик: "+r.seller.Name, "", "L", false)
	pdf.Ln(4)
	columns := []float64{60, 31, 30, 30, 31}
	header := func() {
		drawReconciliationRow(pdf, []string{"Плательщик", "Сальдо\nна начало", "Начислено", "Оплачено", "Сальдо\nна конец"}, columns, 1, "B", 2*reconciliationRowHeight, nil)
	}
	header()
	balanceRow := func(name string, b reconciliationBalances, style string, reserve float64) {
		drawReconciliationRow(pdf, []string{name, reconciliationMoney(b.opening), reconciliationMoney(b.debit), reconciliationMoney(b.credit), reconciliationMoney(b.closing)}, columns, 1, style, reserve, header)
	}
	for i, member := range report.members {
		reserve := 0.0
		if i == len(report.members)-1 {
			reserve = reconciliationRowHeight + 13
		}
		balanceRow(member.buyer.Name, member.reconciliationBalances, "", reserve)
	}
	balanceRow("Итого", report.total, "B", 13)
	pdf.Ln(3)
	pdf.SetFont("Go", "", 9)
	pdf.MultiCell(reconciliationWidth, 4.5, "Суммы в рублях. Положительное сальдо в пользу поставщика, отрицательное в пользу плательщика.", "", "L", false)
}
