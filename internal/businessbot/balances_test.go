package businessbot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/alexey-va/my-utils-api/internal/business"
	"github.com/alexey-va/my-utils-api/internal/openrouter"
)

func TestBalanceAmountFormatting(t *testing.T) {
	for minor, want := range map[int64]string{
		0: "0\u00a0₽", 1: "0,01\u00a0₽", -1: "-0,01\u00a0₽", 99999: "999,99\u00a0₽",
		100000: "1\u00a0000\u00a0₽", 123456710: "1\u00a0234\u00a0567,10\u00a0₽", -120005: "-1\u00a0200,05\u00a0₽",
	} {
		if got := notificationAmount(minor); got != want {
			t.Errorf("%d kopecks: got %q, want %q", minor, got, want)
		}
	}
}

func TestBalanceFreshStatementKeepsPartialCoverageInDetails(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, notificationZone)
	w := assistantFixture()
	w.Bank = business.Bank{Connected: true, CoverageStart: "2026-01-01", CoverageEnd: "2026-12-26"}
	w.Summary = business.Summary{InvoiceCount: 1, InvoicedMinor: 30000000, PaidMinor: 5470000, OutstandingMinor: 24530000, UnallocatedMinor: 50000, AdvanceMinor: 50000}
	w.Invoices[0].PeriodEnd, w.Invoices[0].Status = "2026-12-31", "partial"
	want := "Остаток по счетам\n<b>245\u00a0300\u00a0₽</b>"
	if got := balanceSummary(w, now); got != want {
		t.Fatalf("unexpected summary %q", got)
	}
	details := balanceDetails(w, now)
	if !strings.Contains(details, "Аванс 500\u00a0₽") || strings.Contains(details, "Не распределено") ||
		!strings.Contains(details, "01.01.2026 — 26.12.2026") || !strings.Contains(details, "Выписка охватывает не все периоды") {
		t.Fatalf("incorrect advance or missing coverage in %q", details)
	}
	t.Logf("Summary and details\n%s\n\n%s", want, details)
	w.Invoices[0].PeriodEnd, w.Summary.ReconciliationComplete = "2026-12-26", true
	if got := balanceDetails(w, now); !strings.Contains(got, "Сверено по выписке.") {
		t.Fatalf("missing completed reconciliation in %q", got)
	}
	w.Summary.ReconciliationComplete = false
	w.Invoices[0].ProviderState = "unknown"
	if got := balanceSummary(w, now); !strings.Contains(got, "неподтверждённые счета") || strings.Contains(balanceDetails(w, now), "не все периоды") {
		t.Fatalf("incorrect issue with invoice confirmation %q", got)
	}
	w.Bank.CoverageEnd = "2026-12-24"
	if got := balanceSummary(w, now); got != want+"\n\nВыписка только по 24.12.2026." {
		t.Fatalf("unexpected stale statement %q", got)
	}
	w.Bank.Error = "fixture-private-error"
	if got := balanceSummary(w, now); !strings.Contains(got, "Не удалось обновить выписку") || strings.Contains(got+balanceDetails(w, now), w.Bank.Error) {
		t.Fatalf("unhelpful or unsafe bank failure %q", got)
	}
}

func TestBalanceShortcutsShowOnlyCurrentOpenInvoicesByTenant(t *testing.T) {
	w := reconciliationGroupWorkspace()
	w.TenantGroups[0].Name = "Орбита <А & Б>"
	w.Counterparties[2].Inactive = true
	w.Invoices = []business.InvoiceView{
		{Invoice: business.Invoice{CounterpartyID: "alpha", IsCurrent: true}, OutstandingMinor: 10000000},
		{Invoice: business.Invoice{CounterpartyID: "beta", IsCurrent: true}, OutstandingMinor: 5000000},
		{Invoice: business.Invoice{CounterpartyID: "gamma", IsCurrent: true}, OutstandingMinor: 9530000},
		{Invoice: business.Invoice{CounterpartyID: "gamma"}, OutstandingMinor: 99999999},
		{Invoice: business.Invoice{CounterpartyID: "alpha", IsCurrent: true}, OutstandingMinor: 0},
	}
	w.Summary = business.Summary{InvoiceCount: 4, OutstandingMinor: 24530000}
	w.Bank = business.Bank{Connected: true, CoverageStart: "2026-01-01", CoverageEnd: time.Now().In(notificationZone).Format(time.DateOnly)}
	service := &reconciliationMenuService{workspace: w}
	sender := &reconciliationMenuSender{t: t}
	bot := NewTelegram("workspace-owner", 42, func(context.Context) bool { return true }, sender, service, nil)
	for _, command := range []string{"расчёты", "Расчеты", " Остаток по счетам "} {
		dispatchReconciliationMenu(t, bot, command, false, 100)
		if got := sender.messages[len(sender.messages)-1].text; got != "Остаток по счетам\n<b>245\u00a0300\u00a0₽</b>" {
			t.Fatalf("shortcut %q showed %q", command, got)
		}
	}
	_, cardID := sender.button("По арендаторам")
	pressReconciliationMenu(t, bot, sender, "По арендаторам")
	tenants := sender.messages[len(sender.messages)-1]
	if tenants.id != cardID || tenants.text != "<b>Остатки по арендаторам</b>\n\nОрбита &lt;А &amp; Б&gt; · <b>150\u00a0000\u00a0₽</b>\nГамма · <b>95\u00a0300\u00a0₽</b>" {
		t.Fatalf("unexpected tenant breakdown %q", tenants.text)
	}
	t.Logf("Tenants\n%s", tenants.text)
	service.workspace.Summary.OutstandingMinor = 0
	pressReconciliationMenu(t, bot, sender, "Назад")
	sender.assertLabels("Подробнее", "Меню")
	if got := sender.messages[len(sender.messages)-1]; got.id != cardID || got.text != "Остаток по счетам\n<b>0\u00a0₽</b>" {
		t.Fatalf("stale balance after payment %q", got.text)
	}
	for _, read := range service.reads {
		if read != [3]string{"workspace-owner", "all", ""} {
			t.Fatalf("wrong balance scope %q", read)
		}
	}
	modelCalls := 0
	bot.assistant = &Assistant{complete: func(context.Context, openrouter.Request) (openrouter.Response, error) {
		modelCalls++
		return openrouter.Response{Message: openrouter.Message{Role: "assistant", Content: "Уточните месяц."}}, nil
	}}
	dispatchReconciliationMenu(t, bot, "Остаток по счетам за октябрь у Альфы?", false, 101)
	if modelCalls != 1 {
		t.Fatal("a scoped question must stay in the conversation")
	}
}

func TestBalanceTenantPagesHandleTiesAndChangedLedger(t *testing.T) {
	w := business.Workspace{}
	for n := 8; n > 0; n-- {
		id := fmt.Sprint(n)
		w.Counterparties = append(w.Counterparties, business.CounterpartyView{Counterparty: business.Counterparty{ID: id, Name: "Арендатор " + id}})
		w.Invoices = append(w.Invoices, business.InvoiceView{Invoice: business.Invoice{CounterpartyID: id, IsCurrent: true}, OutstandingMinor: 100})
	}
	first, next := tenantBalances(w, 0)
	last, prev := tenantBalances(w, 1000)
	if !strings.Contains(first, "1 из 2") || !strings.Contains(first, "Арендатор 6") || strings.Contains(first, "Арендатор 7") ||
		!strings.Contains(last, "2 из 2") || !strings.Contains(last, "Арендатор 7") || strings.Contains(last, "Арендатор 6") ||
		!strings.Contains(next, "Следующие:balances:tenants:1") || !strings.Contains(prev, "Предыдущие:balances:tenants:0") {
		t.Fatalf("tenant navigation %q %q / %q %q", first, next, last, prev)
	}
	if text, back := tenantBalances(business.Workspace{}, 1); text != "Открытых счетов нет." || back != balanceBack {
		t.Fatalf("obsolete page with no open invoices %q %q", text, back)
	}
}

type unavailableBalanceService struct{ telegramService }

func (unavailableBalanceService) Workspace(context.Context, string, string, string) (business.Workspace, error) {
	return business.Workspace{}, errors.New("fixture-private-error")
}

func TestBalanceRetryUpdatesTheSameCard(t *testing.T) {
	sender := &reconciliationMenuSender{t: t}
	bot := NewTelegram("workspace-owner", 42, func(context.Context) bool { return true }, sender, unavailableBalanceService{}, nil)
	dispatchReconciliationMenu(t, bot, "balances", true, 100)
	sender.assertLabels("Повторить", "Меню")
	if got := sender.messages[0].text; got != "Не удалось загрузить расчёты." {
		t.Fatalf("unsafe balance error %q", got)
	}
	bot.service = &reconciliationMenuService{}
	pressReconciliationMenu(t, bot, sender, "Повторить")
	if got := sender.messages[1]; got.id != sender.messages[0].id || got.text != "Действующих счетов нет." {
		t.Fatalf("retry failed to replace the error with an empty ledger %q", got.text)
	}
}
