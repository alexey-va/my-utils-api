package business

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func reconciliationFixture() state {
	s := rentalState()
	s.Invoices = []Invoice{rentalInvoice("september", "2026-09", "1", 100000), rentalInvoice("october", "2026-10", "2", 200000)}
	s.Invoices[0].Documents = []Document{{ID: "invoice-file", Kind: "invoice"}, {ID: "act-file", Kind: "act"}}
	old := s.Invoices[0]
	old.ID, old.IsCurrent, old.AmountMinor = "archived-overlap", false, 900000
	s.Invoices = append(s.Invoices, old)
	s.Payments = []Payment{rentalPayment("first", "2026-09-10", 50000, "по сч №1 от 01.09.2026"), rentalPayment("second", "2026-10-20", 150000, "по сч №1 от 01.09.2026")}
	s.Allocations = []Allocation{{ID: "a", InvoiceID: "september", PaymentID: "first", AmountMinor: 50000}, {ID: "b", InvoiceID: "september", PaymentID: "second", AmountMinor: 50000}, {ID: "c", InvoiceID: "october", PaymentID: "second", AmountMinor: 100000}}
	addCoverage(&s, "2026-09-01", "2026-10-31")
	return s
}

func buildReconciliation(s state, party, from, to string, generatedAt time.Time) (reconciliationStatement, error) {
	report, err := buildReconciliationReport(s, party, from, to, generatedAt)
	if err != nil {
		return reconciliationStatement{}, err
	}
	return report.members[0], nil
}

func TestBusinessReconciliationUsesPostedDatesAndOneCharge(t *testing.T) {
	s := reconciliationFixture()
	for _, test := range []struct {
		from, to                        string
		opening, debit, credit, closing int64
		rows                            int
	}{
		{"2026-09-01", "2026-10-31", 0, 300000, 200000, 100000, 4},
		{"2026-10-01", "2026-10-31", 50000, 200000, 150000, 100000, 2},
		{"2026-09-01", "2026-09-30", 0, 100000, 50000, 50000, 2},
		{"2026-09-10", "2026-09-10", 100000, 0, 50000, 50000, 1},
	} {
		r, err := buildReconciliation(s, "payer-one", test.from, test.to, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if r.opening != test.opening || r.debit != test.debit || r.credit != test.credit || r.closing != test.closing || len(r.rows) != test.rows {
			t.Fatalf("%s..%s = %#v", test.from, test.to, r)
		}
		if len(r.notes) != 0 {
			t.Fatalf("covered, allocated fixture unexpectedly needs review: %v", r.notes)
		}
		for i := 1; i < len(r.rows); i++ {
			if r.rows[i-1].date > r.rows[i].date {
				t.Fatal("operations are not chronological")
			}
		}
	}
}

func TestStatementRevisionTracksTheRenderedLedgerNotItsCreationTime(t *testing.T) {
	s := reconciliationFixture()
	revision := func(when time.Time) string {
		r, err := buildReconciliationReport(s, s.Invoices[0].CounterpartyID, "2026-09-01", "2026-10-31", when)
		if err != nil {
			t.Fatal(err)
		}
		return r.revision()
	}
	now := time.Now()
	before := revision(now)
	if revision(now.Add(time.Hour)) != before {
		t.Fatal("render timestamp changed the statement identity")
	}
	s.Seller.Name += " (новое название)"
	changed := revision(now)
	if changed == before {
		t.Fatal("changed supplier ignored")
	}
	s.Allocations[0].AmountMinor--
	if revision(now) == changed {
		t.Fatal("changed receipt ignored")
	}
}

func TestReconciliationUsesServiceDatesAndBankReferences(t *testing.T) {
	s := reconciliationFixture()
	s.Invoices[1].PeriodEnd = "2026-12-31"
	s.Payments[0].Description = "Аренда по договору"
	s.Payments = append(s.Payments, rentalPayment("third", "2026-10-25", 100, "Аренда по счёту № 2, без НДС"))
	s.Allocations = append(s.Allocations, Allocation{ID: "d", InvoiceID: "october", PaymentID: "third", AmountMinor: 100})
	r, err := buildReconciliation(s, "payer-one", "2026-09-01", "2026-10-31", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"Начисление за сентябрь 2026 по счёту № 1",
		"Оплата по договору",
		"Начисление за октябрь–декабрь 2026 по счёту № 2",
		"Оплата по счёту № 1 от 01.09.2026",
		"Оплата по счёту № 2",
	}
	if len(r.rows) != len(want) || r.rows[3].credit != 150000 || r.closing != 99900 {
		t.Fatalf("one row per charge or payment, including split payments: %+v", r)
	}
	for i, label := range want {
		if r.rows[i].description != label {
			t.Errorf("row %d: %q, want %q", i, r.rows[i].description, label)
		}
	}
}

func TestReconciliationExcludesUnconfirmedChargesAndWarnsOwner(t *testing.T) {
	s := reconciliationFixture()
	s.Invoices[0].ProviderState = "unknown"
	r, err := buildReconciliation(s, "payer-one", "2026-10-01", "2026-10-31", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if r.opening != -50000 || r.debit != 200000 || r.credit != 150000 || r.closing != 0 || len(r.notes) == 0 {
		t.Fatalf("skip the unconfirmed charge, retain actual payments and warn: %+v", r)
	}
}

func TestReconciliationIncludesContractOfPrepaidInvoice(t *testing.T) {
	s := rentalState()
	s.Invoices[1].Basis = "Договор аренды № 8"
	s.Invoices[1].TemplateID = "second"
	s.Payments = []Payment{rentalPayment("early", "2026-09-10", 1000, "Аренда")}
	s.Allocations = []Allocation{{ID: "a", PaymentID: "early", InvoiceID: "october", AmountMinor: 1000}}
	r, err := buildReconciliation(s, "payer-one", "2026-09-01", "2026-09-30", time.Now())
	if err != nil || r.basis != "" || r.closing != 9000 || len(r.rows) != 2 ||
		!strings.Contains(r.rows[0].description, "Договор аренды № 7") ||
		!strings.Contains(r.rows[1].description, "Договор аренды № 8") {
		t.Fatalf("prepayment was attributed to the wrong contract: %+v, %v", r.rows, err)
	}
}

func TestBusinessReconciliationSeparatesHistoricalUnknownAndAdvance(t *testing.T) {
	s := reconciliationFixture()
	legacy := rentalPayment("legacy", "2026-10-03", 900000, "по сч №1 от 01.09.2026")
	unknown := rentalPayment("unknown", "2026-10-04", 10000, "без ссылки на счёт")
	advance := rentalPayment("advance", "2026-10-05", 120000, "по сч №2 от 01.10.2026")
	own := rentalPayment("own", "2026-10-06", 1000000, "по сч №1 от 01.09.2026")
	own.PayerINN = s.Seller.INN
	s.Payments = append(s.Payments, legacy, unknown, advance, own)
	s.HistoricalPaymentIDs = []string{legacy.ID}
	s.Coverage = []Coverage{{From: "2026-09-01", To: "2026-09-30"}, {From: "2026-10-15", To: "2026-10-31"}}
	report, err := buildReconciliationReport(s, "payer-one", "2026-09-01", "2026-10-31", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	r := report.members[0]
	if r.debit != 300000 || r.credit != 200000 || r.closing != 100000 || len(report.notes) != 4 {
		t.Fatalf("excluded receipts changed settlement or lost warnings: %#v", r)
	}
	if r.excluded != (reconciliationExclusions{unallocated: 110000, advance: 20000, historical: legacy.AmountMinor}) ||
		r.excluded.unallocated+r.excluded.advance != unknown.AmountMinor+advance.AmountMinor {
		t.Fatal("excluded parts must exactly partition receipts; own transfers must be absent")
	}
	caption := strings.Join(report.notes, "\n")
	for _, detail := range []string{"Выписка неполная", "1 100,00 ₽", "200,00 ₽", "9 000,00 ₽"} {
		if !strings.Contains(caption, detail) {
			t.Fatalf("missing private warning %q in %q", detail, caption)
		}
	}
	other := fixtureParty()
	other.ID, other.INN, other.Name = "other", "7701234500", "Другой контрагент"
	s.Counterparties = append(s.Counterparties, other)
	separate, err := buildReconciliation(s, "other", "2026-09-01", "2026-10-31", time.Now())
	if err != nil || separate.debit != 0 || separate.credit != 0 || len(separate.rows) != 0 || separate.excluded != (reconciliationExclusions{}) {
		t.Fatal("another counterparty leaked into the statement", err)
	}
}

func TestBusinessReconciliationNegativeOpeningAndValidation(t *testing.T) {
	s := reconciliationFixture()
	s.Invoices = s.Invoices[1:2]
	s.Payments = []Payment{rentalPayment("early", "2026-09-25", 10001, "по сч №2 от 01.10.2026")}
	s.Allocations = []Allocation{{ID: "early-allocation", PaymentID: "early", InvoiceID: "october", AmountMinor: 10001}}
	r, err := buildReconciliation(s, "payer-one", "2026-10-01", "2026-10-31", time.Now())
	if err != nil || r.opening != -10001 || r.closing != 189999 || reconciliationMoney(r.opening) != "-100,01" {
		t.Fatalf("prepayment should remain an exact credit opening: %#v %v", r, err)
	}
	for _, input := range [][3]string{{"", "2026-10-01", "2026-10-31"}, {"payer-one", "2026-02-30", "2026-10-31"}, {"payer-one", "2026-10-31", "2026-10-01"}} {
		_, err := buildReconciliation(s, input[0], input[1], input[2], time.Now())
		requireStatus(t, err, 400)
	}
	_, err = buildReconciliation(s, "missing", "2026-10-01", "2026-10-31", time.Now())
	requireStatus(t, err, 404)
}

func TestBusinessReconciliationCounterpartyAllocationsAndPriorUnresolvedCash(t *testing.T) {
	s := reconciliationFixture()
	other := fixtureParty()
	other.ID, other.INN = "other", "7701234500"
	s.Counterparties = append(s.Counterparties, other)
	invoice := rentalInvoice("other-invoice", "2026-10", "3", 10000)
	invoice.CounterpartyID = other.ID
	s.Invoices = append(s.Invoices, invoice)
	s.Payments = append(s.Payments, rentalPayment("shared", "2026-10-21", 10000, "без ссылки на счёт"), rentalPayment("prior", "2026-09-20", 1000, "без ссылки на счёт"))
	s.Allocations = append(s.Allocations, Allocation{ID: "shared-a", InvoiceID: "october", PaymentID: "shared", AmountMinor: 5000}, Allocation{ID: "shared-b", InvoiceID: "other-invoice", PaymentID: "shared", AmountMinor: 5000})
	r, err := buildReconciliation(s, "payer-one", "2026-10-01", "2026-10-31", time.Now())
	if err != nil || r.opening != 50000 || r.debit != 200000 || r.credit != 155000 || r.closing != 95000 {
		t.Fatalf("wrong counterparty / prior receipt scope: %#v, %v", r, err)
	}
	if r.excluded != (reconciliationExclusions{unallocated: 1000, elsewhere: 5000}) {
		t.Fatalf("lost an unallocated prior receipt or attributed another party's allocation: %v", r.excluded)
	}
}

func TestBusinessReconciliationPDF(t *testing.T) {
	s := reconciliationFixture()
	r, err := buildReconciliation(s, "payer-one", "2026-09-01", "2026-10-31", time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	for _, variant := range []string{"sample", "multipage"} {
		if variant == "multipage" {
			s.Invoices, s.Payments, s.Allocations = nil, nil, nil
			for month := 0; month < 14; month++ {
				date := time.Date(2025, 9, 1, 0, 0, 0, 0, time.UTC).AddDate(0, month, 0)
				id, amount := date.Format("2006-01"), int64(100000+month*10000)
				invoice := rentalInvoice(id, id, id, amount)
				s.Invoices = append(s.Invoices, invoice)
				s.Payments = append(s.Payments, rentalPayment(id, date.AddDate(0, 0, 9).Format(time.DateOnly), amount/2, "по сч №"+id+" от "+date.Format("02.01.2006")))
				s.Allocations = append(s.Allocations, Allocation{ID: id, InvoiceID: id, PaymentID: id, AmountMinor: amount / 2})
			}
			s.Payments = append(s.Payments, rentalPayment("unknown", "2026-10-31", 10000, "без ссылки на счёт"))
			r, err = buildReconciliation(s, "payer-one", "2025-09-01", "2026-10-31", r.generatedAt)
			if err != nil {
				t.Fatal(err)
			}
		}
		data, err := renderReconciliation(reconciliationReport{members: []reconciliationStatement{r}})
		if err != nil {
			t.Fatal(err)
		}
		for _, marker := range []string{"%PDF-", "/ToUnicode", "/FontFile2", "/MediaBox [0 0 595.28 841.89]"} {
			if !bytes.Contains(data, []byte(marker)) {
				t.Fatalf("PDF missing %q", marker)
			}
		}
		if dir := os.Getenv("BUSINESS_RECONCILIATION_PDF_DIR"); dir != "" {
			if err := os.WriteFile(dir+"/reconciliation-"+variant+".pdf", data, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestBusinessGroupedReconciliation(t *testing.T) {
	s := reconciliationFixture()
	second, empty, outsider := fixtureParty(), fixtureParty(), fixtureParty()
	second.ID, second.Name, second.INN = "payer-two", "ООО Тестовая мастерская", "7701234501"
	empty.ID, empty.Name, empty.INN = "payer-three", "ИП Тестовый", "770123450002"
	outsider.ID, outsider.Name, outsider.INN = "other", "Другой плательщик", "7701234503"
	s.Counterparties = append(s.Counterparties, second, empty, outsider)
	group := TenantGroup{ID: "group:sample", Name: "Пример группы", CounterpartyIDs: []string{"payer-one", second.ID, empty.ID}}
	s.TenantGroups = []TenantGroup{group}
	invoice := rentalInvoice("workshop-october", "2026-10", "3", 20000)
	invoice.CounterpartyID = second.ID
	unrelated := rentalInvoice("other-october", "2026-10", "4", 8500)
	unrelated.CounterpartyID = outsider.ID
	s.Invoices = append(s.Invoices, invoice, unrelated)
	shared := rentalPayment("split", "2026-10-22", 10000, "Оплата")
	other := rentalPayment("unrelated", "2026-10-22", 3000, "Оплата")
	other.CounterpartyID, other.PayerINN = outsider.ID, outsider.INN
	s.Payments = append(s.Payments, shared, other)
	s.Allocations = append(s.Allocations,
		Allocation{ID: "split-first", PaymentID: shared.ID, InvoiceID: "october", AmountMinor: 5000},
		Allocation{ID: "split-second", PaymentID: shared.ID, InvoiceID: invoice.ID, AmountMinor: 5000})
	at := time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)
	report, err := buildReconciliationReport(s, group.ID, "2026-10-01", "2026-10-31", at)
	if err != nil || len(report.members) != 3 || report.groupName != group.Name || report.total != (reconciliationBalances{50000, 220000, 160000, 110000}) {
		t.Fatalf("group report = %#v, %v", report, err)
	}
	if report.members[1].buyer.ID != second.ID || report.members[1].closing != 15000 || len(report.members[2].rows) != 0 {
		t.Fatalf("missing legal breakdown: %#v", report.members)
	}
	view := workspaceView(s, "2026-10", group.ID)
	// Part of the October receipt settled a September invoice.
	if view.Summary.InvoiceCount != 2 || view.Summary.InvoicedMinor != 220000 || view.Summary.PaidMinor != 110000 || view.Summary.ReceivedMinor != 160000 || view.Summary.CounterpartyCount != 1 || len(view.Counterparties) != 4 || len(view.Payments) != 3 {
		t.Fatalf("group view = %+v, invoices %d, payments %d", view.Summary, len(view.Invoices), len(view.Payments))
	}
	if all := workspaceView(s, "all", ""); all.Summary.CounterpartyCount != 2 || all.Summary.InvoicedMinor != 328500 {
		t.Fatalf("overall tenant count or charges changed: %+v", all.Summary)
	}
	pdf, err := renderReconciliation(report)
	if err != nil || !bytes.HasPrefix(pdf, []byte("%PDF-")) || !bytes.Contains(pdf, []byte("/Count 4")) {
		t.Fatalf("expected a group summary and three individual acts: %v", err)
	}
	if dir := os.Getenv("BUSINESS_RECONCILIATION_PDF_DIR"); dir != "" {
		if err := os.WriteFile(dir+"/reconciliation-group.pdf", pdf, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBusinessReconciliationPDFOwnerIsolation(t *testing.T) {
	service, owner := testService(t, nil)
	ctx := context.Background()
	if _, err := service.Import(ctx, owner, importFixture()); err != nil {
		t.Fatal(err)
	}
	file, err := service.ReconciliationPDF(ctx, owner, "payer-one", "2026-09-01", "2026-10-31")
	if err != nil || file.MIMEType != "application/pdf" || len(file.Data) == 0 || file.Size != len(file.Data) || !strings.HasSuffix(file.Filename, ".pdf") {
		t.Fatalf("statement file = %#v, %v", file.Document, err)
	}
	other, otherOwner := testService(t, nil)
	_, err = other.ReconciliationPDF(ctx, otherOwner, "payer-one", "2026-09-01", "2026-10-31")
	requireStatus(t, err, 404)
}
