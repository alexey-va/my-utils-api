package businessbot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/alexey-va/my-utils-api/internal/business"
	"github.com/alexey-va/my-utils-api/internal/businesspush"
)

type PaymentPush interface {
	Devices(context.Context, string) ([]businesspush.Device, error)
	NotifyPayment(context.Context, string, businesspush.Device, string, businesspush.Notification) error
}

// PushPaymentBaseline includes bank rows already in the ledger, even if an old
// row receives its explicit bank confirmation on a later statement refresh.
func PushPaymentBaseline(workspace business.Workspace) []string {
	var ids []string
	for _, payment := range workspace.Payments {
		if payment.Source == "tochka" {
			ids = append(ids, payment.ID)
		}
	}
	return ids
}

func (n *Notifications) sendPaymentPushes(ctx context.Context, workspace business.Workspace, now time.Time) error {
	devices, err := n.push.Devices(ctx, n.owner)
	if err != nil || len(devices) == 0 {
		return err
	}
	parties := make(map[string]business.CounterpartyView, len(workspace.Counterparties))
	for _, party := range workspace.Counterparties {
		parties[party.ID] = party
	}
	invoices := make(map[string]business.InvoiceView, len(workspace.Invoices))
	for _, invoice := range workspace.Invoices {
		if invoice.IsCurrent {
			invoices[invoice.ID] = invoice
		}
	}
	today := now.In(notificationZone)
	day := today.Format(time.DateOnly)
	oldest := today.AddDate(0, 0, -30).Format(time.DateOnly)
	var deliveryErr error
	for _, device := range devices {
		if device.Since == "" {
			continue
		}
		since := max(device.Since, oldest)
		for i := len(workspace.Payments) - 1; i >= 0; i-- {
			payment := workspace.Payments[i]
			if !payment.BankConfirmed || !externalReceipt(payment, workspace.Seller.INN) || payment.Date < since || payment.Date > day {
				continue
			}
			notice := pushPaymentNotice(payment, parties[payment.CounterpartyID], invoices)
			if end := workspace.Bank.CoverageEnd; end != "" && end < day {
				notice.Body += " Выписка по " + end + "."
			}
			if err := n.push.NotifyPayment(ctx, n.owner, device, payment.ID, notice); err != nil {
				deliveryErr = errors.Join(deliveryErr, err)
				break // Retry this device next time, and continue with the other devices.
			}
		}
	}
	return deliveryErr
}

func pushPaymentNotice(payment business.PaymentView, party business.CounterpartyView, invoices map[string]business.InvoiceView) businesspush.Notification {
	payer := notificationLabel(payment.CounterpartyName)
	balance := "Остаток плательщика неизвестен."
	if party.ID != "" {
		payer = notificationLabel(party.Name)
		balance = "Остаток по счетам " + notificationAmount(party.OutstandingMinor) + "."
		if party.UnreviewedCount > 0 {
			balance = "По реестру осталось " + notificationAmount(party.OutstandingMinor) + ", сверка не завершена."
		}
	}
	if payer == "" {
		payer = "Плательщик не указан"
	}
	lines := []string{"Зачтено по счетам " + notificationAmount(payment.AllocatedMinor) + ". " + balance}
	if payment.AdvanceMinor > 0 {
		lines = append(lines, "Аванс "+notificationAmount(payment.AdvanceMinor)+".")
	}
	if unresolved := payment.UnallocatedMinor - payment.AdvanceMinor; unresolved > 0 {
		lines = append(lines, "Требует сверки "+notificationAmount(unresolved)+".")
	}

	// A receipt may be assigned to the same invoice in multiple allocations.
	amounts := make(map[string]int64)
	var ids []string
	for _, allocation := range payment.Allocations {
		if _, ok := invoices[allocation.InvoiceID]; !ok {
			continue
		}
		if _, exists := amounts[allocation.InvoiceID]; !exists {
			ids = append(ids, allocation.InvoiceID)
		}
		amounts[allocation.InvoiceID] += allocation.AmountMinor
	}
	// Two itemized invoices fit the phone preview. The headline includes every allocation.
	const itemLimit = 2
	for _, id := range ids[:min(len(ids), itemLimit)] {
		invoice := invoices[id]
		label := fmt.Sprintf("№%s (%s) — %s", notificationLabel(invoice.Number), invoice.Period, notificationAmount(amounts[id]))
		switch {
		case invoice.OutstandingMinor > 0:
			label += ", частичная оплата"
		case len(invoice.Allocations) > 0 && invoice.Allocations[len(invoice.Allocations)-1].PaymentID == payment.ID:
			// A later receipt in the same statement may have completed the invoice.
			label += ", счёт закрыт"
		}
		lines = append(lines, label+".")
	}
	if additional := len(ids) - itemLimit; additional > 0 {
		lines = append(lines, fmt.Sprintf("Других счетов — %d.", additional))
	}
	return businesspush.Notification{
		Title: "+" + notificationAmount(payment.AmountMinor) + " · " + payer,
		Body:  strings.Join(lines, " "),
	}
}
