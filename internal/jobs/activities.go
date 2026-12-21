package jobs

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/alexey-va/my-utils-api/internal/health"
	"github.com/alexey-va/my-utils-api/internal/report"
	"github.com/alexey-va/my-utils-api/internal/telegram"
	"github.com/alexey-va/my-utils-api/internal/workout"
	"github.com/jackc/pgx/v5"
)

type Activities struct {
	Workout    *workout.Service
	Health     *health.Service
	Messenger  report.Messenger
	Renderer   report.WeeklyHealthRenderer
	Allowed    map[int64]bool
	ReminderOn func() bool
}

func (s *Service) execute(ctx context.Context, tx pgx.Tx, j *job, consume func() error) error {
	a := *s.activities
	switch j.kind {
	case "weekly", "report_now":
		if j.kind == "weekly" && !a.Allowed[j.chatID] {
			return consume()
		}
		if a.Health == nil || a.Renderer == nil {
			return errors.New("weekly report delivery is not configured")
		}
		messenger := &reportMessenger{Messenger: a.Messenger, beforeSend: consume}
		year, month, day := j.due.Date()
		// The renderer parses observation dates as UTC midnights.
		reportDate := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
		return report.SendWeeklyHealthReport(ctx, a.Health.WithTx(tx), a.Renderer, messenger, j.chatID, reportDate, 90)
	case "evening":
		input := ReminderInput{ChatID: j.chatID, ZoneID: j.zone, State: j.state}
		today, due, err := a.eveningReminderTime(input, j.due, s.now())
		if err != nil {
			return err
		}
		if !due {
			return consume()
		}
		if a.Workout == nil || a.Health == nil {
			return errors.New("reminder diary is not configured")
		}
		a.Workout, a.Health = a.Workout.WithTx(tx), a.Health.WithTx(tx)
		decision, err := a.chooseReminder(ctx, input, today)
		if err != nil {
			return err
		}
		_, due, err = a.eveningReminderTime(input, j.due, s.now())
		if err != nil {
			return err
		}
		if !due || decision.Message == "" {
			return consume()
		}
		j.message, j.state = decision.Message, decision.State
	}
	if err := consume(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	send := func() error {
		_, err := a.Messenger.SendHTMLMessage(ctx, j.chatID, j.message, "")
		return err
	}
	if j.kind == "evening" {
		return send()
	}
	return deliver(ctx, send)
}

// The shared report sender prepares both charts before sending either. Mark the
// job consumed once, then retry only the specific photo known not to have been accepted.
type reportMessenger struct {
	report.Messenger
	beforeSend func() error
}

func (m *reportMessenger) SendPhoto(ctx context.Context, chatID int64, png []byte, caption string) error {
	if m.beforeSend != nil {
		if err := m.beforeSend(); err != nil {
			return err
		}
		m.beforeSend = nil
	}
	return deliver(ctx, func() error { return m.Messenger.SendPhoto(ctx, chatID, png, caption) })
}

func deliver(ctx context.Context, send func() error) error {
	for attempt := 1; ; attempt++ {
		err := send()
		if attempt >= 3 || !safeToRetry(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt) * time.Second):
		}
	}
}

// A read or write timeout can follow successful delivery. A failed
// connection to Telegram or its HTTP proxy happens before the Bot API call.
func safeToRetry(err error) bool {
	var apiError *telegram.APIError
	if errors.As(err, &apiError) {
		return apiError.Code == http.StatusTooManyRequests
	}
	var op *net.OpError
	return errors.As(err, &op) && (op.Op == "dial" || op.Op == "proxyconnect")
}
