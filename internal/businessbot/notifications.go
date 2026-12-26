package businessbot

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alexey-va/my-utils-api/internal/business"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

const (
	notificationCheckInterval = 5 * time.Minute
	bankSyncInterval          = 30 * time.Minute
	notificationCheckTimeout  = 4 * time.Minute

	syncAttemptField      = "sync-attempt"
	paymentsBaselineField = "payments-baseline"
	weeklyDateField       = "weekly-date"
	weeklyBatchField      = "weekly-batch"
	weeklyIndexField      = "weekly-index"
	paymentFieldPrefix    = "payment:"

	// Keep each report page within the Telegram sender's message limit.
	maxReportPageBytes = 3800
)

var notificationZone = time.FixedZone("MSK", 3*60*60)

var releaseNotificationLease = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
	return redis.call("DEL", KEYS[1])
end
return 0
`)

// Notifications polls one authorized workspace and delivers to its enabled channels.
type Notifications struct {
	workspace func(context.Context, string, string, string) (business.Workspace, error)
	syncBank  func(context.Context, string) (business.Bank, error)
	redis     redis.UniversalClient
	owner     string
	key       string
	send      func(context.Context, string) error
	ready     func(context.Context) bool
	push      PaymentPush
}

func NewNotifications(service *business.Service, client redis.UniversalClient, owner string, send func(context.Context, string) error, ready func(context.Context) bool, push PaymentPush) *Notifications {
	return &Notifications{
		workspace: service.Workspace, syncBank: service.SyncRecent, redis: client,
		owner: owner, key: "myutils:business-notifications:" + owner, send: send, ready: ready, push: push,
	}
}

func (n *Notifications) Run(ctx context.Context) {
	ticker := time.NewTicker(notificationCheckInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := n.check(ctx, time.Now()); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "business notifications check failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (n *Notifications) check(ctx context.Context, now time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, notificationCheckTimeout)
	defer cancel()
	if n.ready == nil || !n.ready(ctx) {
		return nil
	}

	leaseKey, leaseID := n.key+":lease", uuid.NewString()
	acquired, err := n.redis.SetNX(ctx, leaseKey, leaseID, notificationCheckTimeout+30*time.Second).Result()
	if err != nil || !acquired {
		return err
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = releaseNotificationLease.Run(releaseCtx, n.redis, []string{leaseKey}, leaseID).Err()
	}()

	checkpoint, err := n.redis.HGetAll(ctx, n.key).Result()
	if err != nil {
		return fmt.Errorf("read business notification checkpoint: %w", err)
	}
	now = now.In(notificationZone)
	workspace, err := n.workspace(ctx, n.owner, "all", "")
	if err != nil {
		return fmt.Errorf("read workspace for business notifications: %w", err)
	}

	var syncErr error
	lastAttempt, _ := time.Parse(time.RFC3339, checkpoint[syncAttemptField])
	lastSync, _ := time.Parse(time.RFC3339, workspace.Bank.LastSyncedAt)
	syncFailed := lastAttempt.After(lastSync)
	if workspace.Bank.Connected && !now.Before(lastAttempt.Add(bankSyncInterval)) && !now.Before(lastSync.Add(bankSyncInterval)) {
		if err := n.redis.HSet(ctx, n.key, syncAttemptField, now.UTC().Format(time.RFC3339)).Err(); err != nil {
			return fmt.Errorf("checkpoint business bank sync attempt: %w", err)
		}
		_, syncErr = n.syncBank(ctx, n.owner)
		syncFailed = syncErr != nil
		updated, err := n.workspace(ctx, n.owner, "all", "")
		if err != nil {
			return errors.Join(syncErr, fmt.Errorf("read workspace after bank refresh: %w", err))
		}
		workspace = updated
	}
	var channels sync.WaitGroup
	var pushErr, telegramErr error
	if n.push != nil {
		channels.Go(func() { pushErr = n.sendPaymentPushes(ctx, workspace, now) })
	}
	if n.send != nil {
		telegramErr = n.sendTelegram(ctx, checkpoint, workspace, now, syncFailed)
	}
	channels.Wait()
	return errors.Join(syncErr, pushErr, telegramErr)
}

func (n *Notifications) sendTelegram(ctx context.Context, checkpoint map[string]string, workspace business.Workspace, now time.Time, syncFailed bool) error {
	if checkpoint[weeklyDateField] == "" {
		// Start with the first scheduled report on or after the day of activation.
		checkpoint[weeklyDateField] = weeklyReportTime(now.AddDate(0, 0, -1)).Format(time.DateOnly)
		if err := n.redis.HSet(ctx, n.key, weeklyDateField, checkpoint[weeklyDateField]).Err(); err != nil {
			return fmt.Errorf("initialize weekly report checkpoint: %w", err)
		}
	}
	return errors.Join(
		n.sendNewPayments(ctx, checkpoint, workspace, now, !syncFailed),
		n.sendWeeklyReport(ctx, checkpoint, workspace, now, syncFailed),
	)
}

func (n *Notifications) sendNewPayments(ctx context.Context, checkpoint map[string]string, workspace business.Workspace, now time.Time, syncOK bool) error {
	baseline := checkpoint[paymentsBaselineField]
	if baseline == "" {
		if !syncOK || !workspace.Bank.Connected || workspace.Bank.LastSyncedAt == "" || workspace.Bank.Error != "" {
			return nil
		}
		// Store only IDs and the activation day. A later archive import can add
		// bank rows with old dates, which are outside the alert window.
		fields := map[string]any{paymentsBaselineField: now.Format(time.DateOnly)}
		for _, payment := range workspace.Payments {
			if payment.Source == "tochka" {
				fields[paymentFieldPrefix+payment.ID] = "1"
			}
		}
		return n.redis.HSet(ctx, n.key, fields).Err()
	}

	parties := notificationPayers(workspace)
	// Workspace payments are newest first. Deliver an accumulated batch from
	// oldest to newest so the newest credit ends up last in the chat.
	for i := len(workspace.Payments) - 1; i >= 0; i-- {
		payment := workspace.Payments[i]
		field := paymentFieldPrefix + payment.ID
		if !payment.BankConfirmed || !externalReceipt(payment, workspace.Seller.INN) || payment.Date < baseline || payment.Date > now.Format(time.DateOnly) || checkpoint[field] != "" {
			continue
		}
		payer := notificationLabel(parties[payment.CounterpartyID].Name)
		if payer == "" {
			payer = notificationLabel(payment.CounterpartyName)
		}
		if err := n.deliver(ctx, paymentNotice(payment, payer), field, "1"); err != nil {
			return fmt.Errorf("deliver new business payment: %w", err)
		}
	}
	return nil
}

func externalReceipt(payment business.PaymentView, sellerINN string) bool {
	return payment.Source == "tochka" && payment.Classification != "historical" && payment.Classification != "outside_period" &&
		(payment.PayerINN == "" || payment.PayerINN != sellerINN)
}

func paymentNotice(payment business.PaymentView, payer string) string {
	if payer == "" {
		payer = "Плательщик не указан"
	}
	review := payment.AmountMinor - payment.AllocatedMinor - payment.AdvanceMinor
	status := "🟢"
	if review > 0 {
		status = "🟡"
	}
	text := status + " Поступило " + notificationAmount(payment.AmountMinor) + "\n" + payer + " · " + displayDate(payment.Date)
	switch {
	case payment.AllocatedMinor == payment.AmountMinor:
		return text + "\nВсё зачтено по счетам."
	case payment.AdvanceMinor == payment.AmountMinor:
		return text + "\nВся сумма — аванс."
	case review == payment.AmountMinor:
		return text + "\nПроверьте назначение платежа."
	}
	if payment.AllocatedMinor > 0 {
		text += "\nЗачтено по счетам " + notificationAmount(payment.AllocatedMinor)
	}
	if payment.AdvanceMinor > 0 {
		text += "\nАванс " + notificationAmount(payment.AdvanceMinor)
	}
	if review > 0 {
		text += "\nТребует сверки " + notificationAmount(review)
	}
	return text
}

func weeklyReportTime(now time.Time) time.Time {
	monday := now.Day() - (int(now.Weekday())+6)%7
	scheduled := time.Date(now.Year(), now.Month(), monday, 10, 0, 0, 0, notificationZone)
	if now.Before(scheduled) {
		scheduled = scheduled.AddDate(0, 0, -7)
	}
	return scheduled
}

type weeklyBatch struct {
	Date  string
	Pages []string
}

func (n *Notifications) sendWeeklyReport(ctx context.Context, checkpoint map[string]string, workspace business.Workspace, now time.Time, syncFailed bool) error {
	scheduled := weeklyReportTime(now).Format(time.DateOnly)
	var batch weeklyBatch
	index := 0
	if pending := checkpoint[weeklyBatchField]; pending != "" {
		var err error
		index, err = strconv.Atoi(checkpoint[weeklyIndexField])
		if err != nil || json.Unmarshal([]byte(pending), &batch) != nil || index < 0 || index >= len(batch.Pages) {
			return errors.New("invalid pending business weekly report checkpoint")
		}
	} else {
		if scheduled <= checkpoint[weeklyDateField] {
			return nil
		}
		batch = weeklyBatch{Date: scheduled, Pages: weeklyReportPages(workspace, now, syncFailed)}
		if len(batch.Pages) > 1 {
			// Retain a snapshot only while a multi-message report is in progress,
			// so an intervening payment cannot shift rows between retried pages.
			pending, err := json.Marshal(batch)
			if err != nil {
				return err
			}
			if err := n.redis.HSet(ctx, n.key, weeklyBatchField, pending, weeklyIndexField, index).Err(); err != nil {
				return err
			}
		}
	}
	for ; index < len(batch.Pages); index++ {
		fields := []any{weeklyIndexField, index + 1}
		if index == len(batch.Pages)-1 {
			fields = []any{weeklyDateField, batch.Date, weeklyBatchField, "", weeklyIndexField, ""}
		}
		if err := n.deliver(ctx, batch.Pages[index], fields...); err != nil {
			return fmt.Errorf("deliver business weekly report: %w", err)
		}
	}
	return nil
}

func (n *Notifications) deliver(ctx context.Context, message string, fields ...any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := n.send(ctx, message); err != nil {
		return err
	}
	// Checkpoint after the transport acknowledges receipt. A lost response or
	// crash before this write can still cause a duplicate on the next check.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return n.redis.HSet(saveCtx, n.key, fields...).Err()
}

func weeklyReportPages(workspace business.Workspace, now time.Time, syncFailed bool) []string {
	title := "Счета на " + now.Format("02.01.2006")
	coverage, warning := notificationCoverage(workspace.Bank, now, syncFailed)
	review := workspace.Summary.UnallocatedMinor - workspace.Summary.AdvanceMinor
	parties := notificationPayers(workspace)
	var open []business.InvoiceView
	for _, invoice := range workspace.Invoices {
		if invoice.IsCurrent && invoice.OutstandingMinor > 0 {
			open = append(open, invoice)
		}
	}
	sort.Slice(open, func(i, j int) bool {
		a, b := open[i], open[j]
		return cmp.Or(strings.Compare(parties[a.CounterpartyID].Name, parties[b.CounterpartyID].Name),
			strings.Compare(a.CounterpartyID, b.CounterpartyID), strings.Compare(a.TemplateID, b.TemplateID),
			strings.Compare(a.Period, b.Period), strings.Compare(a.Number, b.Number)) < 0
	})
	first := title
	if len(open) == 0 {
		first += "\nПо реестру открытых счетов нет."
	} else {
		first += "\nОстаток по счетам " + notificationAmount(workspace.Summary.OutstandingMinor)
	}
	if review > 0 {
		first += "\nПроверьте поступления на " + notificationAmount(review)
	} else if !warning && len(open) > 0 && !workspace.Summary.ReconciliationComplete {
		first += "\nСверка не завершена."
	}
	if warning || review > 0 || len(open) > 0 && !workspace.Summary.ReconciliationComplete {
		first = "🟡 " + first
	}
	pages := []string{first + "\n" + coverage}
	for i, invoice := range open {
		state := "платёж не сопоставлен"
		switch {
		case invoice.Provider == "tochka" && (invoice.ProviderState == "pending" || invoice.ProviderState == "unknown" || invoice.ProviderState == "rejected"):
			state = "проверьте выставление"
		case invoice.Status == "partial":
			state = "частичная оплата"
		case invoice.Status == "unreviewed":
			state = "неполная выписка"
		}
		line := fmt.Sprintf("\n№%s · %s · %s · %s", notificationLabel(invoice.Number),
			displayDate(invoice.Period), notificationAmount(invoice.OutstandingMinor), state)
		last := len(pages) - 1
		header := ""
		if i == 0 || open[i-1].CounterpartyID != invoice.CounterpartyID || open[i-1].TemplateID != invoice.TemplateID {
			header = "\n\n" + reportPayer(parties[invoice.CounterpartyID], invoice.TemplateID)
		}
		if len(pages[last])+len(header)+len(line) > maxReportPageBytes {
			pages = append(pages, title+" · продолжение\n\n"+reportPayer(parties[invoice.CounterpartyID], invoice.TemplateID)+line)
		} else {
			pages[last] += header + line
		}
	}
	return pages
}

func reportPayer(party business.CounterpartyView, templateID string) string {
	name := notificationLabel(party.Name)
	if name == "" {
		name = "Плательщик не указан"
	}
	for _, template := range party.Templates {
		if template.ID == templateID && template.Label != "" {
			return name + " · " + notificationLabel(template.Label)
		}
	}
	return name
}

func notificationCoverage(bank business.Bank, now time.Time, syncFailed bool) (string, bool) {
	lines := []string{}
	covered := bank.CoverageStart != "" && bank.CoverageEnd != ""
	if covered {
		lines = append(lines, "Точка · "+displayDate(bank.CoverageStart)+" — "+displayDate(bank.CoverageEnd))
	} else {
		lines = append(lines, "Период выписки не подтверждён.")
	}
	if lastSync, err := time.Parse(time.RFC3339, bank.LastSyncedAt); err == nil {
		lines = append(lines, "Обновлено "+lastSync.In(notificationZone).Format("02.01.2006 15:04")+" МСК")
	}
	warning := ""
	switch {
	case !bank.Connected:
		warning = "Банк отключён."
	case bank.Error != "" || syncFailed:
		warning = "Не удалось обновить выписку."
	case bank.CoverageEnd != "" && bank.CoverageEnd < now.Format(time.DateOnly):
		warning = "Выписка устарела."
	}
	if warning != "" {
		lines = append(lines, warning)
	}
	return strings.Join(lines, "\n"), !covered || warning != ""
}

func notificationPayers(workspace business.Workspace) map[string]business.CounterpartyView {
	parties := make(map[string]business.CounterpartyView, len(workspace.Counterparties))
	for _, party := range workspace.Counterparties {
		parties[party.ID] = party
	}
	return parties
}

func notificationLabel(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if trimmed := limitText(text, 150); len(trimmed) < len(text) {
		return trimmed + "…"
	}
	return text
}

func notificationAmount(minor int64) string {
	rubles, kopecks := minor/100, minor%100
	sign := ""
	if minor < 0 {
		sign, rubles, kopecks = "-", -rubles, -kopecks
	}
	amount := groupRubles(strconv.FormatInt(rubles, 10))
	if kopecks != 0 {
		amount += fmt.Sprintf(",%02d", kopecks)
	}
	return sign + amount + "\u00a0₽"
}

func groupRubles(digits string) string {
	for i := len(digits) - 3; i > 0; i -= 3 {
		digits = digits[:i] + "\u00a0" + digits[i:]
	}
	return digits
}
