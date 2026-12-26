package businessbot

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alexey-va/my-utils-api/internal/business"
	"github.com/alexey-va/my-utils-api/internal/businesspush"
)

type testPaymentPush struct {
	devices []businesspush.Device
	notify  func(string, businesspush.Device, string, businesspush.Notification) error
}

func (s testPaymentPush) Devices(context.Context, string) ([]businesspush.Device, error) {
	return s.devices, nil
}

func (s testPaymentPush) NotifyPayment(_ context.Context, owner string, device businesspush.Device, id string, notice businesspush.Notification) error {
	return s.notify(owner, device, id, notice)
}

func TestPaymentPushUsesRefreshedReceiptsIndependentlyOfTelegram(t *testing.T) {
	ctx := context.Background()
	// The receipt and the activation are already on December 3 in Moscow.
	now := time.Date(2026, 12, 2, 22, 30, 0, 0, time.UTC)
	today := "2026-12-03"
	workspace := business.Workspace{
		Bank:   business.Bank{Connected: true, LastSyncedAt: now.Add(-time.Hour).Format(time.RFC3339)},
		Seller: business.Seller{INN: "owner"},
	}
	payment := func(id, day string) business.PaymentView {
		return business.PaymentView{
			Payment:        business.Payment{ID: id, Date: day, Source: "tochka", BankConfirmed: true, AmountMinor: 7777, CounterpartyName: "Новый плательщик"},
			Classification: "unclassified", UnallocatedMinor: 7777,
		}
	}
	original := payment("known-before-subscribe", today)
	original.BankConfirmed = false // Legacy row included in the device baseline before the next refresh.
	manual := payment("manual", today)
	manual.Source = "manual"
	workspace.Payments = []business.PaymentView{original, manual}
	if got := PushPaymentBaseline(workspace); !slices.Equal(got, []string{original.ID}) {
		t.Fatalf("registration baseline = %q", got)
	}
	n := newTestNotifications(t, &workspace)
	telegramErr := errors.New("Telegram unavailable")
	n.send = func(context.Context, string) error { return telegramErr }
	if err := n.redis.HSet(ctx, n.key, paymentsBaselineField, "2026-01-01").Err(); err != nil {
		t.Fatal(err)
	}
	n.syncBank = func(context.Context, string) (business.Bank, error) {
		own := payment("own", today)
		own.PayerINN = workspace.Seller.INN
		archive := payment("archive", today)
		archive.Classification = "historical"
		outside := payment("outside", today)
		outside.Classification = "outside_period"
		unverified := payment("unverified", today)
		unverified.BankConfirmed = false
		workspace.Payments = []business.PaymentView{
			payment("future", "2026-12-04"), payment("fresh", today), own, archive, outside, unverified, manual, original,
			payment("yesterday", "2026-12-02"), payment("too-old", "2026-11-02"),
		}
		workspace.Bank.LastSyncedAt, workspace.Bank.CoverageEnd = now.Format(time.RFC3339), today
		return workspace.Bank, nil
	}
	phoneErr := errors.New("one push endpoint unavailable")
	received := map[string][]string{}
	n.push = testPaymentPush{
		devices: []businesspush.Device{{ID: "offline", Since: today}, {ID: "new", Since: today}, {ID: "existing", Since: "2025-12-01"}},
		notify: func(owner string, device businesspush.Device, id string, notice businesspush.Notification) error {
			if owner != n.owner {
				t.Errorf("push owner = %q", owner)
			}
			if device.ID == "offline" {
				return phoneErr
			}
			received[device.ID] = append(received[device.ID], id)
			if !strings.Contains(notice.Title, "77,77\u00a0₽ · Новый плательщик") || !strings.Contains(notice.Body, "Остаток плательщика неизвестен") ||
				!strings.Contains(notice.Body, "Требует сверки 77,77\u00a0₽") {
				t.Errorf("unexpected unmatched receipt: %#v", notice)
			}
			return nil
		},
	}
	if err := n.check(ctx, now); !errors.Is(err, telegramErr) || !errors.Is(err, phoneErr) {
		t.Fatalf("channel errors = %v", err)
	}
	if !slices.Equal(received["new"], []string{"fresh"}) || !slices.Equal(received["existing"], []string{"yesterday", "fresh"}) {
		t.Fatalf("eligible push receipts = %v", received)
	}
	// A PWA-only deployment can continue to process devices without a Telegram sender.
	n.send = nil
	if err := n.check(ctx, now.Add(5*time.Minute)); !errors.Is(err, phoneErr) || errors.Is(err, telegramErr) {
		t.Fatalf("PWA-only check = %v", err)
	}
}

func TestPushNoticeItemizesReceiptAndUsesPayerBalance(t *testing.T) {
	const id = "current-receipt"
	party := business.CounterpartyView{Counterparty: business.Counterparty{ID: "payer", Name: "ООО Север"}, OutstandingMinor: 41000}
	invoices := map[string]business.InvoiceView{
		"closed": {
			Invoice:     business.Invoice{ID: "closed", Number: "17", Period: "2026-10"},
			Allocations: []business.Allocation{{PaymentID: "earlier"}, {PaymentID: id}, {PaymentID: id}},
		},
		"later": {
			Invoice:     business.Invoice{ID: "later", Number: "18", Period: "2026-11"},
			Allocations: []business.Allocation{{PaymentID: id}, {PaymentID: "later"}},
		},
	}
	payment := business.PaymentView{
		Payment:        business.Payment{ID: id, AmountMinor: 20000, CounterpartyName: "Банковская запись"},
		AllocatedMinor: 15000, UnallocatedMinor: 5000, AdvanceMinor: 2500,
		Allocations: []business.Allocation{
			{InvoiceID: "closed", AmountMinor: 6000}, {InvoiceID: "closed", AmountMinor: 4000}, {InvoiceID: "later", AmountMinor: 5000},
		},
	}
	notice := pushPaymentNotice(payment, party, invoices)
	if !strings.Contains(notice.Title, "200\u00a0₽ · ООО Север") {
		t.Fatalf("title = %q", notice.Title)
	}
	for _, want := range []string{"Зачтено по счетам 150\u00a0₽", "Остаток по счетам 410\u00a0₽", "Аванс 25\u00a0₽", "Требует сверки 25\u00a0₽",
		"№17 (2026-10) — 100\u00a0₽, счёт закрыт", "№18 (2026-11) — 50\u00a0₽."} {
		if !strings.Contains(notice.Body, want) {
			t.Errorf("notice missing %q in %q", want, notice.Body)
		}
	}
	if count := strings.Count(notice.Body, "счёт закрыт"); count != 1 {
		t.Errorf("receipt claims %d invoice closures", count)
	}
	party.UnreviewedCount = 1
	if body := pushPaymentNotice(payment, party, invoices).Body; !strings.Contains(body, "По реестру осталось 410\u00a0₽, сверка не завершена.") {
		t.Errorf("unreviewed balance lacks its qualification: %q", body)
	}
}
