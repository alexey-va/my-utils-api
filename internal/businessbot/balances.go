package businessbot

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"html"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/alexey-va/my-utils-api/internal/business"
)

const (
	balanceBack    = "Назад:balances:summary," + menuButton
	invoiceWarning = "Есть неподтверждённые счета."
)

// Balance buttons contain only a view and page number. Re-read the owner's
// ledger on each tap, including when opening an old card after a new payment.
func (t *Telegram) balances(ctx context.Context, messageID int, screen string) error {
	t.history, t.pending, t.reconciliation = nil, nil, nil
	w, err := t.service.Workspace(ctx, t.owner, "all", "")
	text, buttons := "Не удалось загрузить расчёты.", "Повторить:balances:summary,"+menuButton
	if err == nil {
		now := time.Now().In(notificationZone)
		page, tenants := strings.CutPrefix(screen, "tenants:")
		switch {
		case tenants:
			index, _ := strconv.Atoi(page)
			text, buttons = tenantBalances(w, index)
		case screen == "details":
			text, buttons = balanceDetails(w, now), balanceBack
		default:
			text, buttons = balanceSummary(w, now), "Подробнее:balances:details,"+menuButton
			if w.Summary.OutstandingMinor > 0 {
				buttons = "По арендаторам:balances:tenants:0;" + buttons
			}
		}
	}
	if messageID > 0 && t.bot.EditHTMLMessageWithButtons(ctx, t.userID, messageID, text, buttons) == nil {
		return nil
	}
	if _, err := t.bot.SendProtectedHTMLMessage(ctx, t.userID, text, buttons); err != nil {
		return errors.New("business Telegram message failed")
	}
	return nil
}

func balanceSummary(w business.Workspace, now time.Time) string {
	s, bank := w.Summary, w.Bank
	text := "Действующих счетов нет."
	if s.InvoiceCount > 0 {
		text = "Остаток по счетам\n<b>" + notificationAmount(s.OutstandingMinor) + "</b>"
	}
	switch {
	case s.UnallocatedMinor > s.AdvanceMinor:
		return text + "\n\n🟡 Не распределено " + notificationAmount(s.UnallocatedMinor-s.AdvanceMinor)
	case s.InvoiceCount == 0:
		return text
	case !bank.Connected:
		return text + "\n\nБанк отключён."
	case bank.Error != "":
		return text + "\n\nНе удалось обновить выписку."
	case bank.CoverageStart == "" || bank.CoverageEnd == "":
		return text + "\n\nПериод выписки не подтверждён."
	case bank.CoverageEnd < now.Format(time.DateOnly):
		return text + "\n\nВыписка только по " + html.EscapeString(displayDate(bank.CoverageEnd)) + "."
	case unconfirmedInvoices(w):
		return text + "\n\n" + invoiceWarning
	}
	return text
}

func unconfirmedInvoices(w business.Workspace) bool {
	return slices.ContainsFunc(w.Invoices, func(i business.InvoiceView) bool {
		return i.IsCurrent && (i.ProviderState == "unknown" || i.ProviderState == "pending")
	})
}

func balanceDetails(w business.Workspace, now time.Time) string {
	s := w.Summary
	text := "<b>Счета за все периоды</b>\n\n"
	if s.InvoiceCount == 0 {
		text += "Действующих счетов нет."
	} else {
		text += "Начислено " + notificationAmount(s.InvoicedMinor) +
			"\nЗачтено " + notificationAmount(s.PaidMinor) +
			"\nОстаток <b>" + notificationAmount(s.OutstandingMinor) + "</b>"
	}
	review := s.UnallocatedMinor - s.AdvanceMinor
	var receipts []string
	if s.AdvanceMinor > 0 {
		receipts = append(receipts, "Аванс "+notificationAmount(s.AdvanceMinor))
	}
	if review > 0 {
		receipts = append(receipts, "Не распределено "+notificationAmount(review))
	}
	if len(receipts) > 0 {
		text += "\n\n" + strings.Join(receipts, "\n")
	}
	coverage, warning := notificationCoverage(w.Bank, now, false)
	text += "\n\n" + html.EscapeString(coverage)
	pending := unconfirmedInvoices(w)
	if pending {
		text += "\n" + invoiceWarning
	}
	// A fresh statement can stop before the end of the current service
	// month. Paid and partial invoices need coverage too, despite their status.
	if warning || s.InvoiceCount == 0 {
		return text
	}
	if s.ReconciliationComplete {
		return text + "\nСверено по выписке."
	}
	endsLater := slices.ContainsFunc(w.Invoices, func(i business.InvoiceView) bool {
		return i.IsCurrent && i.PeriodEnd > w.Bank.CoverageEnd
	})
	if endsLater || s.UnreviewedInvoiceCount > 0 || !pending && review == 0 {
		text += "\nВыписка охватывает не все периоды счетов."
	}
	return text
}

func tenantBalances(w business.Workspace, page int) (string, string) {
	owners := make(map[string]catalogChoice, len(w.Counterparties))
	for _, party := range w.Counterparties {
		owners[party.ID] = catalogChoice{ID: party.ID, Name: party.Name}
	}
	for _, group := range w.TenantGroups {
		for _, id := range group.CounterpartyIDs {
			owners[id] = catalogChoice{ID: group.ID, Name: group.Name, Group: true}
		}
	}
	totals := make(map[catalogChoice]int64)
	for _, invoice := range w.Invoices {
		if invoice.IsCurrent && invoice.OutstandingMinor > 0 {
			totals[owners[invoice.CounterpartyID]] += invoice.OutstandingMinor
		}
	}
	if len(totals) == 0 {
		return "Открытых счетов нет.", balanceBack
	}
	tenants := slices.SortedFunc(maps.Keys(totals), func(a, b catalogChoice) int {
		return cmp.Or(cmp.Compare(totals[b], totals[a]), strings.Compare(a.Name, b.Name), strings.Compare(a.ID, b.ID))
	})
	const pageSize = 6
	last := (len(tenants) - 1) / pageSize
	page = min(max(page, 0), last)
	header := "<b>Остатки по арендаторам</b>"
	if last > 0 {
		header += fmt.Sprintf(" · %d из %d", page+1, last+1)
	}
	var rows, navigation []string
	for _, tenant := range tenants[page*pageSize : min((page+1)*pageSize, len(tenants))] {
		name := notificationLabel(tenant.Name)
		if name == "" {
			name = "Плательщик не указан"
		} else if trimmed := limitText(name, 44); len(trimmed) < len(name) {
			name = trimmed + "…"
		}
		rows = append(rows, html.EscapeString(name)+" · <b>"+notificationAmount(totals[tenant])+"</b>")
	}
	if page > 0 {
		navigation = append(navigation, "Предыдущие:balances:tenants:"+strconv.Itoa(page-1))
	}
	if page < last {
		navigation = append(navigation, "Следующие:balances:tenants:"+strconv.Itoa(page+1))
	}
	buttons := balanceBack
	if len(navigation) > 0 {
		buttons = strings.Join(navigation, ",") + ";" + buttons
	}
	return header + "\n\n" + strings.Join(rows, "\n"), buttons
}
