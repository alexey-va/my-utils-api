package telegram

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"

	migrations "github.com/alexey-va/my-utils-api/src/main/resources/db/migration"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestDurableRunnerCommitsBatchBeforeAcknowledgingAndKeepsChatOrder(t *testing.T) {
	pool := newInboxTestPool(t)
	execInboxTest(t, pool, `
		CREATE SEQUENCE rejected_insert;
		ALTER TABLE telegram_inbox ADD CONSTRAINT reject_insert
		CHECK (update_id <> 103 OR nextval('rejected_insert') = 0);
	`)

	bot := newInboxTestBot()
	dispatched := make(chan InboundMessage, 10)
	releaseFirst := make(chan struct{})
	startInboxTestRunner(t, bot, pool, func(ctx context.Context, message InboundMessage) error {
		dispatched <- message
		if message.Text == "first" {
			select {
			case <-releaseFirst:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
	if receiveInboxTest(t, bot.dropPending) {
		t.Fatal("DeleteWebhook would drop pending updates")
	}

	text := testInboxText(101, 42, " first ")
	voice := testInboxText(103, 42, "")
	voice.Message.Voice = &Voice{FileID: "test-voice", FileSize: 123, Duration: 4, MimeType: "audio/ogg"}
	edited := Update{UpdateID: 104, EditedMessage: testInboxText(104, 42, " edited ").Message}
	callback := Update{UpdateID: 105, CallbackQuery: &CallbackQuery{
		ID: "test-callback", From: &User{ID: 8}, Message: testInboxText(105, 99, "").Message, Data: " next ",
	}}
	bot.poll(t, 0).response <- []Update{edited, voice, callback, text}

	waitInboxCondition(t, pool, `SELECT is_called FROM rejected_insert`)
	select {
	case poll := <-bot.polls:
		t.Fatalf("getUpdates offset = %d after failed write", poll.offset)
	case message := <-dispatched:
		t.Fatalf("dispatched before the batch committed: %#v", message)
	default:
	}
	waitInboxCondition(t, pool, `SELECT count(*) = 0 FROM telegram_inbox`)
	execInboxTest(t, pool, `ALTER TABLE telegram_inbox DROP CONSTRAINT reject_insert`)
	bot.poll(t, 106).response <- nil

	// A later batch can have a lower Telegram ID after an idle period.
	const afterIdle = "after\x00idle"
	bot.poll(t, 0).response <- []Update{testInboxText(1, 42, afterIdle)}
	bot.poll(t, 2)
	if got := receiveInboxTest(t, bot.callbacks); got != "test-callback" {
		t.Fatalf("callback acknowledgement = %q", got)
	}

	got := make(map[int64]InboundMessage)
	for range 2 {
		message := receiveInboxTest(t, dispatched)
		got[message.ChatID] = message
	}
	if want := (InboundMessage{ChatID: 42, UserID: 7, MessageID: 101, ChatType: "private", Username: "example", FirstName: "Example", Text: "first"}); got[42] != want {
		t.Fatalf("first dispatch = %#v, want %#v", got[42], want)
	}
	if want := (InboundMessage{ChatID: 99, UserID: 8, MessageID: 105, ChatType: "private", Callback: true, Text: "next"}); got[99] != want {
		t.Fatalf("callback dispatch = %#v, want %#v", got[99], want)
	}
	waitInboxCondition(t, pool, `SELECT count(*) = 3 FROM telegram_inbox WHERE chat_id = 42 AND state = 'pending'`)

	close(releaseFirst)
	gotVoice := receiveInboxTest(t, dispatched)
	if gotVoice.ChatID != 42 || gotVoice.MessageID != 103 || gotVoice.Text != "" || !reflect.DeepEqual(gotVoice.Voice, voice.Message.Voice) {
		t.Fatalf("voice dispatch = %#v, voice = %#v", gotVoice, gotVoice.Voice)
	}
	for _, want := range []string{"edited", afterIdle} {
		if got := receiveInboxTest(t, dispatched); got.ChatID != 42 || got.Text != want {
			t.Fatalf("dispatch = %#v, want %q", got, want)
		}
	}
	waitInboxCondition(t, pool, `SELECT count(*) = 5 FROM telegram_inbox WHERE state = 'done' AND payload IS NULL AND finished_at IS NOT NULL`)
}

func TestDurableRunnerRecoversPendingUpdatesAndDeduplicatesRedelivery(t *testing.T) {
	pool := newInboxTestPool(t)
	execInboxTest(t, pool, `
		INSERT INTO telegram_inbox (update_id, chat_id, payload, state, finished_at)
		VALUES
			(220, 42, '{"ChatID":42,"Text":"already started"}', 'running', NULL),
			(221, 42, '{"ChatID":42,"Text":"queued"}', 'pending', NULL),
			(219, 42, NULL, 'done', now() - INTERVAL '25 hours'),
			(218, 42, NULL, 'done', now() - INTERVAL '3 days');
	`)

	bot := newInboxTestBot()
	dispatched := make(chan InboundMessage, 10)
	startInboxTestRunner(t, bot, pool, func(_ context.Context, message InboundMessage) error {
		dispatched <- message
		return nil
	})
	bot.poll(t, 0).response <- []Update{
		testInboxText(219, 42, "old delivery"),
		testInboxText(220, 42, "already started"),
		testInboxText(221, 42, "queued"),
		testInboxText(222, 42, "new"),
	}
	bot.poll(t, 223)
	for _, want := range []string{"queued", "new"} {
		if got := receiveInboxTest(t, dispatched); got.Text != want {
			t.Fatalf("dispatch = %#v, want %q", got, want)
		}
	}
	waitInboxCondition(t, pool, `
		SELECT count(*) = 4
		   AND count(*) FILTER (WHERE state = 'done') = 3
		   AND count(*) FILTER (WHERE update_id = 220 AND state = 'uncertain') = 1
		FROM telegram_inbox WHERE payload IS NULL AND finished_at IS NOT NULL
	`)
	waitInboxCondition(t, pool, `SELECT NOT EXISTS (SELECT 1 FROM telegram_inbox WHERE update_id = 218)`)
	select {
	case got := <-dispatched:
		t.Fatalf("unexpected replay: %#v", got)
	default:
	}
}

func TestDurableRunnerRetriesResultWriteWithoutRunningTheTurnAgain(t *testing.T) {
	pool := newInboxTestPool(t)
	execInboxTest(t, pool, `
		CREATE SEQUENCE rejected_finish;
		ALTER TABLE telegram_inbox ADD CONSTRAINT reject_finish
		CHECK (update_id <> 301 OR state <> 'uncertain' OR nextval('rejected_finish') = 0);
	`)

	bot := newInboxTestBot()
	dispatched := make(chan InboundMessage, 10)
	startInboxTestRunner(t, bot, pool, func(_ context.Context, message InboundMessage) error {
		dispatched <- message
		if message.Text == "write" {
			return errors.New("result lost after applying a change")
		}
		return nil
	})
	first := testInboxText(301, 42, "write")
	bot.poll(t, 0).response <- []Update{first, testInboxText(302, 42, "next")}
	nextPoll := bot.poll(t, 303)
	if got := receiveInboxTest(t, dispatched); got.Text != "write" {
		t.Fatalf("first dispatch = %#v", got)
	}
	if got := receiveInboxTest(t, bot.messages); got != "❌ Не удалось подтвердить результат. Проверь данные перед повтором." {
		t.Fatalf("uncertainty notice = %q", got)
	}
	waitInboxCondition(t, pool, `SELECT is_called FROM rejected_finish`)
	waitInboxCondition(t, pool, `
		SELECT count(*) FILTER (WHERE update_id = 301 AND state = 'running') = 1
		   AND count(*) FILTER (WHERE update_id = 302 AND state = 'pending') = 1
		FROM telegram_inbox
	`)

	execInboxTest(t, pool, `ALTER TABLE telegram_inbox DROP CONSTRAINT reject_finish`)
	if got := receiveInboxTest(t, dispatched); got.Text != "next" {
		t.Fatalf("dispatch = %#v, want next queued message", got)
	}
	nextPoll.response <- []Update{first, testInboxText(303, 42, "after replay")}
	bot.poll(t, 304)
	if got := receiveInboxTest(t, dispatched); got.Text != "after replay" {
		t.Fatalf("dispatch = %#v, want new message", got)
	}
	waitInboxCondition(t, pool, `
		SELECT count(*) = 3 AND count(*) FILTER (WHERE update_id = 301 AND state = 'uncertain') = 1
		FROM telegram_inbox WHERE payload IS NULL AND finished_at IS NOT NULL
	`)
}

func TestDurableRunnerStopsIntakeAndDrainsActiveTurnOnRootCancellation(t *testing.T) {
	pool := newInboxTestPool(t)
	bot := newInboxTestBot()
	processing := make(chan context.Context, 1)
	release := make(chan struct{})
	root, cancel := context.WithCancel(t.Context())
	defer cancel()
	runner := NewDurableRunner(bot, DispatchFunc(func(ctx context.Context, message InboundMessage) error {
		if message.Text != "active" {
			t.Errorf("unexpected dispatch during shutdown: %#v", message)
			return nil
		}
		processing <- ctx
		select {
		case <-release:
			return ctx.Err()
		case <-ctx.Done():
			return ctx.Err()
		}
	}), true, pool)
	t.Cleanup(runner.Close)
	if err := runner.Warm(root); err != nil {
		t.Fatal(err)
	}
	bot.poll(t, 0).response <- []Update{testInboxText(401, 42, "active"), testInboxText(402, 42, "queued")}
	poll := bot.poll(t, 403)
	dispatchContext := receiveInboxTest(t, processing)

	cancel()
	receiveInboxTest(t, poll.canceled)
	if err := dispatchContext.Err(); err != nil {
		t.Fatalf("active turn canceled before its drain: %v", err)
	}
	close(release)
	waitInboxCondition(t, pool, `
		SELECT count(*) FILTER (WHERE update_id = 401 AND state = 'done' AND payload IS NULL) = 1
		   AND count(*) FILTER (WHERE update_id = 402 AND state = 'pending') = 1
		FROM telegram_inbox
	`)
	runner.Close()

	restartedBot := newInboxTestBot()
	dispatched := make(chan InboundMessage, 1)
	startInboxTestRunner(t, restartedBot, pool, func(_ context.Context, message InboundMessage) error {
		dispatched <- message
		return nil
	})
	restartedBot.poll(t, 0)
	if got := receiveInboxTest(t, dispatched); got.Text != "queued" {
		t.Fatalf("dispatch after restart = %#v, want the queued message", got)
	}
}

func newInboxTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	databaseURL := os.Getenv("TEST_POSTGRES_URL")
	if databaseURL == "" {
		t.Skip("TEST_POSTGRES_URL is not set")
	}
	admin, err := pgxpool.New(t.Context(), databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("telegram_inbox_test_%d", time.Now().UnixNano())
	quotedSchema := pgx.Identifier{schema}.Sanitize()
	execInboxTest(t, admin, "CREATE SCHEMA "+quotedSchema)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.Exec(ctx, "DROP SCHEMA "+quotedSchema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	migration, err := migrations.FS.ReadFile("V38__telegram_inbox.sql")
	if err != nil {
		t.Fatal(err)
	}
	execInboxTest(t, pool, string(migration))
	return pool
}

func execInboxTest(t *testing.T, pool *pgxpool.Pool, query string) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), query); err != nil {
		t.Fatal(err)
	}
}

func waitInboxCondition(t *testing.T, pool *pgxpool.Pool, query string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var ok bool
		if err := pool.QueryRow(ctx, query).Scan(&ok); err != nil {
			t.Fatalf("check inbox condition: %v\n%s", err, query)
		}
		if ok {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("inbox condition timed out:\n%s", query)
		case <-ticker.C:
		}
	}
}

func startInboxTestRunner(t *testing.T, bot *inboxTestBot, pool *pgxpool.Pool, dispatch DispatchFunc) {
	t.Helper()
	runner := NewDurableRunner(bot, dispatch, true, pool)
	t.Cleanup(runner.Close)
	if err := runner.Warm(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func testInboxText(updateID, chatID int64, text string) Update {
	return Update{UpdateID: updateID, Message: &Message{
		MessageID: updateID, Chat: Chat{ID: chatID, Type: "private"},
		From: &User{ID: 7, Username: "example", FirstName: "Example"}, Text: text,
	}}
}

type inboxTestPoll struct {
	offset   int64
	response chan []Update
	canceled <-chan struct{}
}

type inboxTestBot struct {
	polls       chan inboxTestPoll
	dropPending chan bool
	callbacks   chan string
	messages    chan string
}

func newInboxTestBot() *inboxTestBot {
	return &inboxTestBot{
		polls: make(chan inboxTestPoll, 1), dropPending: make(chan bool, 1),
		callbacks: make(chan string, 10), messages: make(chan string, 10),
	}
}

func (b *inboxTestBot) poll(t *testing.T, want int64) inboxTestPoll {
	t.Helper()
	poll := receiveInboxTest(t, b.polls)
	if poll.offset != want {
		t.Fatalf("getUpdates offset = %d, want %d", poll.offset, want)
	}
	return poll
}

func (b *inboxTestBot) GetUpdates(ctx context.Context, offset int64, _ int) ([]Update, error) {
	poll := inboxTestPoll{offset: offset, response: make(chan []Update, 1), canceled: ctx.Done()}
	select {
	case b.polls <- poll:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case result := <-poll.response:
		return result, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (b *inboxTestBot) DeleteWebhook(_ context.Context, dropPending bool) error {
	b.dropPending <- dropPending
	return nil
}

func (b *inboxTestBot) AnswerCallback(_ context.Context, id string) error {
	b.callbacks <- id
	return nil
}

func (b *inboxTestBot) SendHTMLMessage(_ context.Context, _ int64, text, _ string) (int, error) {
	b.messages <- text
	return 1, nil
}

func receiveInboxTest[T any](t *testing.T, events <-chan T) T {
	t.Helper()
	select {
	case event := <-events:
		return event
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Telegram inbox")
		var zero T
		return zero
	}
}
