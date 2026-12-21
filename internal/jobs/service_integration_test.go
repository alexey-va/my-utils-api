package jobs

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alexey-va/my-utils-api/internal/health"
	"github.com/alexey-va/my-utils-api/internal/migrate"
	"github.com/alexey-va/my-utils-api/internal/report"
	"github.com/alexey-va/my-utils-api/internal/workout"
	migrations "github.com/alexey-va/my-utils-api/src/main/resources/db/migration"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Give the scheduler exclusive test data. Other packages edit the same diary
// and run migrations concurrently against TEST_POSTGRES_URL.
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	databaseURL := os.Getenv("TEST_POSTGRES_URL")
	if databaseURL == "" {
		t.Skip("TEST_POSTGRES_URL is not set")
	}
	ctx := t.Context()
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	schema := "jobs_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	runner, err := migrate.NewRunner(pool, migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if err = runner.Warm(ctx); err != nil {
		t.Fatal(err)
	}
	return pool
}

type testMessenger struct {
	messages                chan string
	failText, errorOnWeight error
	afterSteps              func()
}

func (m *testMessenger) SendHTMLMessage(_ context.Context, chatID int64, text, _ string) (int, error) {
	if chatID != 42 {
		return 0, errors.New("unexpected chat")
	}
	m.messages <- text
	return 1, m.failText
}
func (m *testMessenger) SendPhoto(ctx context.Context, chatID int64, png []byte, caption string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if chatID != 42 || len(png) < 8 || string(png[:4]) != "\x89PNG" {
		return errors.New("wrong report destination or format")
	}
	m.messages <- caption
	if strings.Contains(caption, "Вес") {
		return m.errorOnWeight
	}
	if m.afterSteps != nil {
		m.afterSteps()
	}
	return nil
}
func (m *testMessenger) receive(t *testing.T) string {
	t.Helper()
	select {
	case msg := <-m.messages:
		return msg
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Telegram")
	}
	return ""
}

func testScheduler(t *testing.T, now *time.Time) (*Service, *testMessenger) {
	t.Helper()
	pool := testPool(t)
	messenger := &testMessenger{messages: make(chan string, 12)}
	cfg := ServiceConfig{
		Pool: pool, AllowedChatIDs: []int64{42},
		ZoneID: func() string { return "Europe/Moscow" }, ReminderOn: func() bool { return true },
		ReminderHour: func() int { return 20 }, ReminderMinute: func() int { return 0 },
	}
	s := NewService(cfg, &Activities{Messenger: messenger, Health: health.NewService(pool), Workout: workout.NewService(pool),
		Allowed: map[int64]bool{42: true}, ReminderOn: cfg.ReminderOn, Renderer: report.NewRenderer()})
	s.now = func() time.Time { return *now }
	t.Cleanup(s.Close)
	return s, messenger
}

func TestNotificationsRestartCancellationAndCompetingWorkers(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 9, 16, 17, 0, 0, 0, time.UTC)
	s, m := testScheduler(t, &now)
	if err := s.Warm(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Schedule(ctx, 42, "past", "2026-09-16T20:00:00"); err == nil {
		t.Fatal("accepted a past deadline")
	}
	if _, err := s.SendNow(ctx, 42, "   "); err == nil {
		t.Fatal("accepted an empty message")
	}
	if receipt, err := s.SendNow(ctx, 42, "  now  "); err != nil || !strings.Contains(receipt, " (workflow ") || !strings.HasSuffix(receipt, ").") {
		t.Fatalf("receipt=%q err=%v", receipt, err)
	}
	if msg := m.receive(t); msg != "now" {
		t.Fatalf("message=%q", msg)
	}
	pool := s.config.Pool
	receipt, err := s.Schedule(ctx, 42, "cancel me", "2026-09-16T21:00:00")
	if err != nil {
		t.Fatal(err)
	}
	var id, weeklyID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM scheduled_jobs WHERE message='cancel me'`).Scan(&id); err != nil || !strings.HasSuffix(receipt, " (workflow "+id+").") {
		t.Fatalf("id=%s receipt=%s err=%v", id, receipt, err)
	}
	if err := pool.QueryRow(ctx, `SELECT id::text FROM scheduled_jobs WHERE kind='weekly'`).Scan(&weeklyID); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		chat int64
		id   string
		want bool
	}{
		{42, "unknown", false}, {42, weeklyID, false}, {43, id, false}, {42, id, true}, {42, id, false},
	} {
		ok, err := s.Cancel(ctx, tc.chat, tc.id)
		if err != nil || ok != tc.want {
			t.Fatalf("cancel(%v)=%t,%v", tc, ok, err)
		}
	}
	if _, err := s.Schedule(ctx, 42, "later", "2026-09-16T21:00:00"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := s.SendNow(ctx, 42, "after close"); err == nil {
		t.Fatal("closed scheduler accepted work")
	}
	now = now.Add(time.Hour)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err = tx.Exec(ctx, `SELECT id FROM scheduled_jobs WHERE kind='notification' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.runOne(ctx); ok || err != nil {
		t.Fatalf("locked job was claimed: %t,%v", ok, err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	other := NewService(s.config, s.activities)
	other.now = s.now
	defer other.Close()
	for _, worker := range []*Service{other, s, s} {
		if err := worker.Warm(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if msg := m.receive(t); msg != "later" {
		t.Fatalf("after restart=%q", msg)
	}
	other.Close()
	s.Close()
	var total, ones int
	if err := pool.QueryRow(ctx, `SELECT count(*),count(*) FILTER(WHERE kind='notification') FROM scheduled_jobs`).Scan(&total, &ones); err != nil || total != 2 || ones != 0 || len(m.messages) != 0 {
		t.Fatalf("total=%d retained=%d duplicate messages=%d error=%v", total, ones, len(m.messages), err)
	}
}

func TestEveningReminderKeepsCooldownAfterUnknownDelivery(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 11, 8, 16, 0, 0, 0, time.UTC)
	s, m := testScheduler(t, &now)
	pool := s.config.Pool
	if err := s.RefreshEveningReminders(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
        DELETE FROM workout_entries;
        DELETE FROM health_body_weight;
        INSERT INTO health_body_weight(user_id,weight_date,weight_kg)
            SELECT id,day,80 FROM users CROSS JOIN (VALUES ('2026-11-02'::date),('2026-10-29')) dates(day)
            WHERE email='local@workout';
        UPDATE scheduled_jobs SET reminder_state='{"lastAttempt":"2026-11-04","exerciseDates":{"press":"2026-09-20"}}'
            WHERE kind='evening'`); err != nil {
		t.Fatal(err)
	}
	// The process was down yesterday evening and restarts inside today's window.
	now = now.Add(25*time.Hour + 5*time.Minute)
	m.failText = errors.New("delivery outcome unknown")
	if ok, err := s.runOne(ctx); !ok || !errors.Is(err, m.failText) {
		t.Fatalf("attempt=%t err=%v", ok, err)
	}
	if msg := m.receive(t); !strings.Contains(msg, "вес") {
		t.Fatalf("message=%q", msg)
	}
	if ok, err := s.runOne(ctx); ok || err != nil {
		t.Fatalf("retried uncertain send: %t, %v", ok, err)
	}

	enabled := false
	s.config.ReminderOn = func() bool { return enabled }
	s.activities.ReminderOn = s.config.ReminderOn
	s.config.ZoneID = func() string { return "UTC" }
	s.config.ReminderMinute = func() int { return 15 }
	for _, on := range []bool{false, true} {
		enabled = on
		if err := s.RefreshEveningReminders(ctx); err != nil {
			t.Fatal(err)
		}
		var due *time.Time
		var state ReminderState
		if err := pool.QueryRow(ctx, `SELECT due_at, reminder_state FROM scheduled_jobs WHERE kind='evening'`).Scan(&due, &state); err != nil {
			t.Fatal(err)
		}
		if (due != nil) != on || on && !due.Equal(time.Date(2026, 11, 9, 20, 15, 0, 0, time.UTC)) ||
			state.LastAttempt != "2026-11-09" || state.WeightDate != "2026-11-02" || state.ExerciseDates["press"] != "2026-09-20" {
			t.Fatalf("enabled=%t due=%v state=%+v", on, due, state)
		}
	}
	now = now.Add(3*time.Hour + 10*time.Minute)
	if ok, err := s.runOne(ctx); !ok || err != nil || len(m.messages) != 0 {
		t.Fatalf("cooldown lost: %t %v", ok, err)
	}
	s.config.AllowedChatIDs = nil
	if err := s.RefreshEveningReminders(ctx); err != nil {
		t.Fatal(err)
	}
	var active int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM scheduled_jobs WHERE due_at IS NOT NULL`).Scan(&active); err != nil || active != 0 {
		t.Fatalf("active after removal=%d err=%v", active, err)
	}
}

func TestSaturdayAndRequestedReportsUseSamePairWithoutReplayingFirstPhoto(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 9, 16, 22, 30, 0, 0, time.UTC)
	s, m := testScheduler(t, &now)
	s.config.ReminderOn = func() bool { return false }
	if err := s.Warm(ctx); err != nil {
		t.Fatal(err)
	}
	if receipt, err := s.SendWeeklyReportNow(ctx, 42); err != nil || !strings.Contains(receipt, " (workflow ") || !strings.HasSuffix(receipt, ").") {
		t.Fatalf("receipt=%q err=%v", receipt, err)
	}
	checkPair := func(date string) {
		t.Helper()
		for _, name := range []string{"Шаги", "Вес"} {
			msg := m.receive(t)
			if !strings.Contains(msg, name) || !strings.Contains(msg, "До "+date+" · последние 90 дней") {
				t.Fatalf("caption=%q", msg)
			}
		}
	}
	checkPair("17.09.2026")
	s.Close()

	// Restart after missing multiple Saturdays. A lost answer on the second photo must not repeat
	// either chart, and a weekly failure must not stop next week's report.
	now = time.Date(2026, 10, 3, 9, 0, 0, 0, time.UTC)
	if err := s.RefreshEveningReminders(ctx); err != nil {
		t.Fatal(err)
	}
	m.errorOnWeight = errors.New("response lost")
	if ok, err := s.runOne(ctx); !ok || !errors.Is(err, m.errorOnWeight) {
		t.Fatalf("weekly attempt=%t err=%v", ok, err)
	}
	checkPair("03.10.2026")
	if ok, err := s.runOne(ctx); ok || err != nil || len(m.messages) != 0 {
		t.Fatalf("duplicate weekly run=%t err=%v", ok, err)
	}
	var next time.Time
	var manual int
	if err := s.config.Pool.QueryRow(ctx, `
        SELECT due_at,(SELECT count(*) FROM scheduled_jobs WHERE kind='report_now')
        FROM scheduled_jobs WHERE kind='weekly'`).Scan(&next, &manual); err != nil || manual != 0 || !next.Equal(now.AddDate(0, 0, 7)) {
		t.Fatalf("next=%v manual=%d err=%v", next, manual, err)
	}
}

func TestPreparationRetriesSurviveRestartAndStopAfterThreeAttempts(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 9, 19, 8, 59, 0, 0, time.UTC)
	s, m := testScheduler(t, &now)
	pool := s.config.Pool
	if err := s.RefreshEveningReminders(ctx); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	// An actual SQL failure leaves the transaction aborted until rollback.
	if _, err := pool.Exec(ctx, `ALTER TABLE health_steps RENAME TO unavailable_steps`); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 3; attempt++ {
		if ok, err := s.runOne(ctx); !ok || err == nil {
			t.Fatalf("attempt %d processed=%t err=%v", attempt, ok, err)
		}
		if err := s.RefreshEveningReminders(ctx); err != nil {
			t.Fatal(err)
		}
		if ok, err := s.runOne(ctx); ok || err != nil {
			t.Fatalf("hot loop on attempt %d: %t %v", attempt, ok, err)
		}
		now = now.Add(time.Duration(attempt) * 5 * time.Second)
	}
	var next time.Time
	var attempts int
	if err := pool.QueryRow(ctx, `SELECT due_at, attempts FROM scheduled_jobs WHERE kind='weekly' AND retry_at IS NULL`).Scan(&next, &attempts); err != nil || !next.Equal(time.Date(2026, 9, 26, 9, 0, 0, 0, time.UTC)) || attempts != 0 || len(m.messages) > 0 {
		t.Fatalf("next=%v attempts=%d messages=%d err=%v", next, attempts, len(m.messages), err)
	}
}

func TestShutdownBetweenWeeklyPhotosFinishesPair(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	now := time.Date(2026, 9, 19, 8, 59, 0, 0, time.UTC)
	s, m := testScheduler(t, &now)
	if err := s.RefreshEveningReminders(ctx); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	m.afterSteps = cancel
	if ok, err := s.runOne(ctx); !ok || err != nil || len(m.messages) != 2 {
		t.Fatalf("shutdown interrupted weekly pair: processed=%t err=%v sent=%d", ok, err, len(m.messages))
	}
	if ok, err := s.runOne(t.Context()); ok || err != nil {
		t.Fatalf("replayed drained job: %t %v", ok, err)
	}
}
