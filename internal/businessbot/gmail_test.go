package businessbot

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/alexey-va/my-utils-api/internal/business"
	"github.com/alexey-va/my-utils-api/internal/openrouter"
	"github.com/alexey-va/my-utils-api/internal/telegram"
)

func gmailFixture(t *testing.T) (*Telegram, *reconciliationMenuService, *reconciliationMenuSender) {
	w := reconciliationGroupWorkspace()
	w.TenantGroups[0].Email = "accounts@example.invalid"
	w.Counterparties[0].Contacts = []business.Contact{{Email: "other@example.invalid", Confirmed: true}}
	service := &reconciliationMenuService{workspace: w}
	sender := &reconciliationMenuSender{t: t}
	bot := NewTelegram("owner", 42, func(context.Context) bool { return true }, sender, service, &Assistant{})
	bot.EnableGmailDrafts()
	bot.gmail = func(context.Context, gmailDraft) (string, error) { t.Fatal("unexpected draft write"); return "", nil }
	return bot, service, sender
}

func requestGmailStatement(t *testing.T, bot *Telegram, sender *reconciliationMenuSender) string {
	t.Helper()
	dispatchReconciliationMenu(t, bot, "/menu", false, 1)
	for _, label := range []string{"Акт сверки", "Орбита", "Все договоры", "Свой период"} {
		pressReconciliationMenu(t, bot, sender, label)
	}
	dispatchReconciliationMenu(t, bot, "01.09.2026 31.10.2026", false, 5)
	pressReconciliationMenu(t, bot, sender, "Сформировать PDF")
	rows, err := telegram.ParseButtons(sender.documentButtons)
	if err != nil || len(rows) != 1 || len(rows[0]) != 1 || rows[0][0].Text != "Черновик Gmail" || !strings.HasPrefix(rows[0][0].CallbackData, "gmail:") {
		t.Fatalf("document buttons %q: %v", sender.documentButtons, err)
	}
	return rows[0][0].CallbackData
}

func TestGmailButtonCreatesOneDraftForTheSelectedStatement(t *testing.T) {
	bot, service, sender := gmailFixture(t)
	first := requestGmailStatement(t, bot, sender)
	second := requestGmailStatement(t, bot, sender)
	if first == second || strings.Contains(first, "@") || !strings.Contains(sender.caption, "выписка") {
		t.Fatal("expected separate opaque callbacks and a private PDF warning")
	}
	for _, msg := range []telegram.InboundMessage{
		{ChatID: 42, UserID: 42, ChatType: "group"},
		{ChatID: 42, UserID: 7, ChatType: "private"},
		{ChatID: 7, UserID: 42, ChatType: "private"},
	} {
		msg.Text, msg.Callback = first, true
		if err := bot.Dispatch(context.Background(), msg); err != nil {
			t.Fatal(err)
		}
	}
	pdfsBefore := len(service.generated)
	calls := 0
	bot.gmail = func(_ context.Context, d gmailDraft) (string, error) {
		calls++
		if d.To != "accounts@example.invalid" || d.Subject != "Акт сверки за 01.09.2026–31.10.2026 · Орбита" ||
			!strings.HasPrefix(d.Body, "Здравствуйте!\n\n") || !strings.Contains(d.Body, "с 01.09.2026 по 31.10.2026") || strings.Contains(d.Body, "выписка") ||
			!strings.HasPrefix(d.Filename, "reconciliation (") || !strings.HasSuffix(d.Filename, ").pdf") || string(d.PDF) != "%PDF-synthetic" {
			t.Fatalf("unexpected statement email %#v", d)
		}
		return gmailTestURL, nil
	}
	dispatchReconciliationMenu(t, bot, first, true, 6)
	msg := sender.messages[len(sender.messages)-1]
	if !strings.Contains(msg.text, "<b>Черновик создан</b>") || !strings.Contains(msg.text, gmailTestURL) {
		t.Fatalf("missing Gmail link %q", msg.text)
	}
	dispatchReconciliationMenu(t, bot, first, true, 6)
	if calls != 1 || len(service.generated) != pdfsBefore || len(bot.offers) != 1 || "gmail:"+bot.offers[0].token != second {
		t.Fatal("replayed write, regenerated statement, or changed the newer button")
	}
}

func TestGmailButtonRechecksScopeAndPaymentChanges(t *testing.T) {
	for _, change := range []string{"recipient", "members", "payment", "expired", "admin disabled"} {
		t.Run(change, func(t *testing.T) {
			bot, service, sender := gmailFixture(t)
			cb := requestGmailStatement(t, bot, sender)
			switch change {
			case "recipient":
				service.workspace.TenantGroups[0].Email = "new@example.invalid"
			case "members":
				service.workspace.TenantGroups[0].CounterpartyIDs = []string{"alpha", "gamma"}
			case "payment":
				service.workspace.Payments[0].AmountMinor++
			case "expired":
				bot.offers[0].expires = time.Now().Add(-time.Minute)
			case "admin disabled":
				bot.ready = func(context.Context) bool { return false }
			}
			dispatchReconciliationMenu(t, bot, cb, true, 6)
		})
	}
}

func TestGmailHidesUnavailableAttachmentAndKeepsTheProtectedPDF(t *testing.T) {
	bot, service, sender := gmailFixture(t)
	d := Draft{Kind: "reconciliation", CounterpartyID: reconciliationTestGroupID, CounterpartyName: reconciliationAllContracts + " · Орбита", From: "2026-09-01", To: "2026-10-31"}
	file, err := service.ReconciliationPDF(context.Background(), "owner", d.CounterpartyID, d.From, d.To)
	if err != nil {
		t.Fatal(err)
	}
	// Linux limits the encoded command argument, not the original PDF.
	file.Data = append(file.Data, make([]byte, 100<<10)...)
	sender.expectedPDF = file.Data
	if err := bot.deliverPDF(context.Background(), d, file, ""); err != nil {
		t.Fatal(err)
	}
	if sender.pdfs != 1 || sender.documentButtons != "" || len(bot.offers) != 0 || !strings.Contains(sender.caption, "вручную") {
		t.Fatal("unusable Gmail button or missing protected PDF")
	}
}

func TestGmailButtonRetriesOnlyBeforeCreation(t *testing.T) {
	for _, tt := range []struct {
		err   error
		retry bool
		reply string
	}{
		{errGmailUnavailable, true, "Нет доступа"},
		{errGmailExisting, false, "уже есть"},
		{errGmailUncertain, false, "Проверьте черновики"},
		{errGmailTooLarge, false, "слишком большой"},
	} {
		t.Run(tt.err.Error(), func(t *testing.T) {
			bot, _, sender := gmailFixture(t)
			cb := requestGmailStatement(t, bot, sender)
			n := 0
			bot.gmail = func(context.Context, gmailDraft) (string, error) { n++; return "https://example.invalid", tt.err }
			dispatchReconciliationMenu(t, bot, cb, true, 6)
			last := sender.messages[len(sender.messages)-1].text
			if !strings.Contains(last, tt.reply) || strings.Contains(last, "https://example.invalid") {
				t.Fatal(last)
			}
			dispatchReconciliationMenu(t, bot, cb, true, 6)
			if (n == 2) != tt.retry {
				t.Fatalf("unexpected retry count %d", n)
			}
		})
	}
}

func TestEmailPlansUseExactInvoiceAndServicePeriods(t *testing.T) {
	bot, service, _ := gmailFixture(t)
	w := &service.workspace
	w.TenantGroups = nil
	inv := &w.Invoices[0]
	inv.PeriodEnd = "2026-10-31"
	inv.IssueDate = "2026-09-01"
	inv.AmountMinor, inv.OutstandingMinor, inv.PaidMinor, inv.Status = 250000, 125050, 124950, "partial"
	w.Bank = business.Bank{Connected: true, CoverageStart: "2026-08-01", CoverageEnd: "2099-12-31"}
	w.Summary.ReconciliationComplete = true
	pdf := []byte("%PDF-1.7\nsynthetic")
	doc := &inv.Documents[0]
	doc.SHA256 = fmt.Sprintf("%x", sha256.Sum256(pdf))
	doc.Filename = "invoice.pdf"
	file := business.File{Document: *doc, Data: pdf}
	d := Draft{Kind: "invoice", CounterpartyID: "alpha", CounterpartyName: "Альфа", TemplateID: "rent", Period: "2026-10", ExistingInvoiceID: inv.ID}
	plan, problem := bot.emailPlan(context.Background(), d, file)
	if problem != "" || plan.to != "other@example.invalid" || plan.subject != "Счёт № 7 за сентябрь–октябрь 2026 · Альфа" || !strings.Contains(plan.body, "1\u00a0250,50\u00a0₽") {
		t.Fatalf("invoice %+v %q", plan, problem)
	}
	firstFilename := plan.filename
	w.Summary.ReconciliationComplete = false
	plan, _ = bot.emailPlan(context.Background(), d, file)
	if strings.Contains(plan.body, "Остаток") || plan.filename == firstFilename {
		t.Fatal("unreviewed receipts must invalidate an old remainder")
	}
	w.Summary.ReconciliationComplete = true
	w.Bank.CoverageEnd = "2026-10-01"
	plan, _ = bot.emailPlan(context.Background(), d, file)
	if strings.Contains(plan.body, "Остаток") {
		t.Fatal("stale bank data entered a draft")
	}
	inv.Status, inv.OutstandingMinor = "paid", 0
	plan, _ = bot.emailPlan(context.Background(), d, file)
	if !strings.HasPrefix(plan.subject, "Копия счёта") || !strings.Contains(plan.body, "оплачен полностью") {
		t.Fatal("paid invoice not labelled")
	}
	inv.IsCurrent = false
	if _, err := bot.emailPlan(context.Background(), d, file); err == "" {
		t.Fatal("archived invoice accepted")
	}
	inv.IsCurrent = true
	w.Counterparties[0].Contacts[0].Confirmed = false
	if _, err := bot.emailPlan(context.Background(), d, file); err == "" {
		t.Fatal("unconfirmed contact accepted")
	}
	w.Counterparties[0].Contacts[0].Confirmed = true
	w.Counterparties[0].Contacts = append(w.Counterparties[0].Contacts, business.Contact{Email: "another@example.invalid", Confirmed: true})
	if _, err := bot.emailPlan(context.Background(), d, file); err == "" {
		t.Fatal("ambiguous contact accepted")
	}
	w.Counterparties[0].Contacts = w.Counterparties[0].Contacts[:1]
	inv.Documents[0].Kind = "act"
	inv.Documents[0].ActPeriod = "2026-10"
	d.Kind = "act"
	plan, problem = bot.emailPlan(context.Background(), d, file)
	if problem != "" || plan.subject != "Акт оказанных услуг за октябрь 2026 · Альфа" || strings.Contains(plan.body, "№") {
		t.Fatalf("act %+v %q", plan, problem)
	}
	oldFilename := plan.filename
	file.Data = []byte("%PDF-different")
	if _, err := bot.emailPlan(context.Background(), d, file); err == "" {
		t.Fatal("different attachment accepted")
	}
	inv.Documents[0].SHA256 = fmt.Sprintf("%x", sha256.Sum256(file.Data))
	plan, problem = bot.emailPlan(context.Background(), d, file)
	if problem != "" || plan.filename == oldFilename {
		t.Fatal("two different acts would reuse the same Gmail draft")
	}
}

func TestFreeRepliesAreFormattedAndCancelReturnsToMenu(t *testing.T) {
	bot, _, sender := gmailFixture(t)
	bot.assistant.complete = func(_ context.Context, req openrouter.Request) (openrouter.Response, error) {
		if !strings.Contains(req.Messages[0].Content.(string), "Черновик Gmail") {
			t.Fatal("draft button missing from instructions")
		}
		return openrouter.Response{Message: openrouter.Message{Role: "assistant", Content: "**Акт услуг**\nЗа месяц\n\n**Акт сверки**\nЗа период"}}, nil
	}
	dispatchReconciliationMenu(t, bot, "В чём разница?", false, 1)
	sender.assertLabels("Меню")
	if got := sender.messages[0].text; got != "<b>Акт услуг</b>\nЗа месяц\n\n<b>Акт сверки</b>\nЗа период" {
		t.Fatal(got)
	}
	pressReconciliationMenu(t, bot, sender, "Меню")
	pressReconciliationMenu(t, bot, sender, "Акт сверки")
	pressReconciliationMenu(t, bot, sender, "Отмена")
	if got := sender.messages[len(sender.messages)-1].text; got != titleHTML(menuText) {
		t.Fatal(got)
	}
}
