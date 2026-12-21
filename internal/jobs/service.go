package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type ServiceConfig struct {
	Pool           *pgxpool.Pool
	AllowedChatIDs []int64
	ZoneID         func() string
	ReminderOn     func() bool
	ReminderHour   func() int
	ReminderMinute func() int
}

type Service struct {
	config     ServiceConfig
	activities *Activities
	now        func() time.Time
	mu         sync.Mutex
	cancel     context.CancelFunc
	done       chan struct{}
	wake       chan struct{}
}

func NewService(config ServiceConfig, activities *Activities) *Service {
	return &Service{config: config, activities: activities, now: time.Now, wake: make(chan struct{}, 1)}
}

func (s *Service) Name() string { return "scheduled-jobs" }

func (s *Service) Warm(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		return nil
	}
	if s.config.Pool == nil || s.activities == nil || s.activities.Messenger == nil {
		return errors.New("scheduled jobs require PostgreSQL and Telegram")
	}
	if err := s.RefreshEveningReminders(ctx); err != nil {
		return fmt.Errorf("initialize recurring jobs: %w", err)
	}
	ctx, s.cancel = context.WithCancel(ctx)
	s.done = make(chan struct{})
	go s.run(ctx)
	return nil
}

func (s *Service) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
		<-s.done
		s.cancel = nil
	}
}

func (s *Service) run(ctx context.Context) {
	defer close(s.done)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		processed, err := s.runOne(ctx)
		if err != nil && (processed || ctx.Err() == nil) {
			slog.ErrorContext(ctx, "scheduled job failed", "error", err)
		}
		if processed && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		case <-s.wake:
		}
	}
}

// Reconcile both schedules because a zone change affects Saturday noon too.
// Keep overdue runs and pending retries on restart when the schedule is unchanged.
func (s *Service) RefreshEveningReminders(ctx context.Context) error {
	zone := s.config.ZoneID()
	location, err := time.LoadLocation(zone)
	if err != nil {
		return fmt.Errorf("load schedule zone: %w", err)
	}
	now := s.now().In(location)
	minute := s.config.ReminderHour()*60 + s.config.ReminderMinute()
	var evening *time.Time
	if s.config.ReminderOn() {
		target := nextEvening(now, minute)
		evening = &target
	}
	return pgx.BeginFunc(ctx, s.config.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE scheduled_jobs SET due_at=NULL,attempts=0,retry_at=NULL
             WHERE kind IN ('weekly','evening') AND due_at IS NOT NULL
               AND NOT chat_id=ANY(COALESCE($1::bigint[], '{}'))`, s.config.AllowedChatIDs); err != nil {
			return err
		}
		for _, id := range s.config.AllowedChatIDs {
			_, err := tx.Exec(ctx, `
                INSERT INTO scheduled_jobs(kind,chat_id,due_at,zone_id,minute_of_day) VALUES
                    ('weekly',$1,$2,$3,720), ('evening',$1,$4,$3,$5)
                ON CONFLICT (kind, chat_id) WHERE kind IN ('weekly','evening')
                DO UPDATE SET zone_id=excluded.zone_id, minute_of_day=excluded.minute_of_day,
                    due_at=excluded.due_at, attempts=0, retry_at=NULL
                WHERE scheduled_jobs.zone_id<>excluded.zone_id
                   OR scheduled_jobs.minute_of_day<>excluded.minute_of_day
                   OR (scheduled_jobs.due_at IS NULL)<>(excluded.due_at IS NULL)`,
				id, NextSaturdayNoon(now), zone, evening, minute)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// agent.visibleMutationReceipt strips this suffix from the user-facing reply
// while keeping the ID in tool history for cancellation.
func receipt(text, id string) string {
	return text + " (workflow " + id + ")."
}

func (s *Service) SendNow(ctx context.Context, chatID int64, message string) (string, error) {
	message = strings.TrimSpace(message)
	if message == "" {
		return "", errors.New("текст уведомления пустой")
	}
	id, err := s.enqueue(ctx, "notification", chatID, s.now(), &message)
	if err != nil {
		return "", err
	}
	return receipt("Уведомление отправляется сейчас", id), nil
}

func (s *Service) SendWeeklyReportNow(ctx context.Context, chatID int64) (string, error) {
	id, err := s.enqueue(ctx, "report_now", chatID, s.now(), nil)
	if err != nil {
		return "", err
	}
	return receipt("Субботние графики шагов и веса отправляются сейчас", id), nil
}

func (s *Service) Schedule(ctx context.Context, chatID int64, message, deliverAtRaw string) (string, error) {
	message = strings.TrimSpace(message)
	if message == "" {
		return "", errors.New("текст уведомления пустой")
	}
	at, err := parseDeliveryTime(deliverAtRaw, s.config.ZoneID())
	if err != nil {
		return "", err
	}
	if !at.After(s.now()) {
		return "", errors.New("deliver_at должен быть в будущем")
	}
	id, err := s.enqueue(ctx, "notification", chatID, at, &message)
	if err != nil {
		return "", err
	}
	return receipt("Напоминание запланировано на "+at.Format("02.01.2006 15:04"), id), nil
}

func (s *Service) ready() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel == nil {
		return errors.New("планировщик не запущен")
	}
	return nil
}

func (s *Service) enqueue(ctx context.Context, kind string, chatID int64, at time.Time, message *string) (string, error) {
	if err := s.ready(); err != nil {
		return "", err
	}
	zone := s.config.ZoneID()
	if _, err := time.LoadLocation(zone); err != nil {
		return "", fmt.Errorf("load schedule zone: %w", err)
	}
	var id string
	err := s.config.Pool.QueryRow(ctx, `INSERT INTO scheduled_jobs(kind,chat_id,due_at,zone_id,message)
        VALUES($1,$2,$3,$4,$5) RETURNING id::text`, kind, chatID, at, zone, message).Scan(&id)
	if err != nil {
		return "", err
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return id, nil
}

func (s *Service) Cancel(ctx context.Context, chatID int64, jobID string) (bool, error) {
	if err := s.ready(); err != nil {
		return false, err
	}
	id, err := uuid.Parse(strings.TrimSpace(jobID))
	if err != nil {
		return false, nil
	}
	result, err := s.config.Pool.Exec(ctx, `DELETE FROM scheduled_jobs
        WHERE id=$1 AND chat_id=$2 AND kind='notification'`, id, chatID)
	return result.RowsAffected() == 1, err
}

func parseDeliveryTime(raw, zoneID string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if value, err := time.Parse(time.RFC3339, raw); err == nil {
		return value, nil
	}
	location, err := time.LoadLocation(zoneID)
	if err != nil {
		return time.Time{}, fmt.Errorf("неверный часовой пояс %s", zoneID)
	}
	value, err := time.ParseInLocation("2006-01-02T15:04:05", raw, location)
	if err != nil {
		return time.Time{}, errors.New("неверный deliver_at: нужен ISO datetime")
	}
	return value, nil
}
