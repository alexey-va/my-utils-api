package jobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

type job struct {
	id, kind  string
	chatID    int64
	due, next time.Time
	zone      string
	minute    int
	message   string
	state     ReminderState
	attempts  int
}

func (s *Service) runOne(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	tx, err := s.config.Pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var j job
	now := s.now()
	err = tx.QueryRow(ctx, `
        SELECT id::text,kind,chat_id,due_at,zone_id,minute_of_day,COALESCE(message,''),reminder_state,attempts
        FROM scheduled_jobs
        WHERE due_at<=$1 AND (retry_at IS NULL OR retry_at<=$1)
        ORDER BY due_at,id LIMIT 1 FOR UPDATE SKIP LOCKED`, now).
		Scan(&j.id, &j.kind, &j.chatID, &j.due, &j.zone, &j.minute, &j.message, &j.state, &j.attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	loc, err := time.LoadLocation(j.zone)
	if err != nil {
		return false, err
	}
	j.due = j.due.In(loc)
	j.setSchedule(now.In(loc))

	// Reads and rendering are safe to retry. Keep the row lock across a failed
	// read so the retry delay is recorded before another worker can pick it up.
	if _, err = tx.Exec(ctx, "SAVEPOINT prepare_job"); err != nil {
		return false, err
	}
	consumed := false
	consume := func() error {
		// Telegram has no idempotency key. Commit immediately before the first
		// send; a lost acknowledgement must not replay a message or chart pair.
		consumed = true
		return s.finish(ctx, tx, j)
	}
	// The commit above still uses the original context. Until it succeeds,
	// a shutdown leaves the job pending. Both photos share one grace period.
	sendCtx, release := deliveryContext(ctx)
	defer release()
	err = s.execute(sendCtx, tx, &j, consume)
	if err == nil {
		return true, nil
	}
	if !consumed && ctx.Err() == nil {
		err = errors.Join(err, s.retryPreparation(ctx, tx, j))
	}
	return true, fmt.Errorf("%s job %s (attempt %d): %w", j.kind, j.id, j.attempts+1, err)
}

const deliveryGrace = 8 * time.Second

func deliveryContext(parent context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	stop := context.AfterFunc(parent, func() {
		if parent.Err() == context.Canceled {
			select {
			case <-ctx.Done():
				return
			case <-time.After(deliveryGrace):
			}
		}
		cancel()
	})
	return ctx, func() { stop(); cancel() }
}

func (s *Service) retryPreparation(ctx context.Context, tx pgx.Tx, j job) error {
	if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT prepare_job"); err != nil {
		return err
	}
	if j.attempts >= 2 {
		return s.finish(ctx, tx, j)
	}
	retryAt := s.now().Add(time.Duration(j.attempts+1) * 5 * time.Second)
	if _, err := tx.Exec(ctx, `UPDATE scheduled_jobs SET attempts=$2,retry_at=$3,due_at=$4 WHERE id=$1::uuid`, j.id, j.attempts+1, retryAt, j.due); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Service) finish(ctx context.Context, tx pgx.Tx, j job) error {
	var err error
	if !j.next.IsZero() {
		_, err = tx.Exec(ctx, `UPDATE scheduled_jobs SET due_at=$2,reminder_state=$3,attempts=0,retry_at=NULL
            WHERE id=$1::uuid`, j.id, j.next, j.state)
	} else {
		_, err = tx.Exec(ctx, `DELETE FROM scheduled_jobs WHERE id=$1::uuid`, j.id)
	}
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Coalesce missed periods into the latest occurrence, not a backlog.
// The evening check still enforces the one-hour window and local day.
func (j *job) setSchedule(now time.Time) {
	var latest time.Time
	switch j.kind {
	case "weekly":
		j.next = NextSaturdayNoon(now)
		latest = j.next.AddDate(0, 0, -7)
	case "evening":
		j.next = nextEvening(now, j.minute)
		latest = eveningOn(j.next.AddDate(0, 0, -1), j.minute)
	default:
		return
	}
	if latest.After(j.due) {
		j.due, j.attempts = latest, 0
	}
}

func eveningOn(day time.Time, minute int) time.Time {
	year, month, date := day.Date()
	return time.Date(year, month, date, minute/60, minute%60, 0, 0, day.Location())
}

func nextEvening(now time.Time, minute int) time.Time {
	target := eveningOn(now, minute)
	if !target.After(now) {
		target = eveningOn(now.AddDate(0, 0, 1), minute)
	}
	return target
}

func NextSaturdayNoon(now time.Time) time.Time {
	days := (int(time.Saturday) - int(now.Weekday()) + 7) % 7
	target := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, now.Location()).AddDate(0, 0, days)
	if !target.After(now) {
		target = target.AddDate(0, 0, 7)
	}
	return target
}
