package telegram

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

type fakeStatusBot struct {
	sent, edited []string
	deleted      []int
	typing       int
	editErr      error
	onDelete     func(context.Context) error
}

func (f *fakeStatusBot) SendHTMLMessage(_ context.Context, chatID int64, text, _ string) (int, error) {
	f.sent = append(f.sent, text)
	return len(f.sent) + 100, nil
}
func (f *fakeStatusBot) EditHTMLMessage(_ context.Context, _ int64, _ int, text string) error {
	f.edited = append(f.edited, text)
	return f.editErr
}

func TestStatusMessengerDoesNotOrphanStatusWhenEditFails(t *testing.T) {
	t.Parallel()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	bot := &fakeStatusBot{editErr: errors.New("temporary Telegram failure")}
	status := NewStatusMessenger(bot, client)
	ctx := context.Background()

	status.Begin(ctx, 42)
	status.ToolRunning(ctx, 42, "log_workout")

	if len(bot.sent) != 1 {
		t.Fatalf("status messages sent = %d, want one tracked message", len(bot.sent))
	}
	if !server.Exists("agent:status:42") {
		t.Fatal("original status message id was discarded after a transient edit failure")
	}
}
func (f *fakeStatusBot) DeleteMessage(ctx context.Context, _ int64, messageID int) error {
	f.deleted = append(f.deleted, messageID)
	if f.onDelete != nil {
		return f.onDelete(ctx)
	}
	return nil
}
func (f *fakeStatusBot) SendTyping(context.Context, int64) error { f.typing++; return nil }

func TestStatusMessengerKeepsOneEditableMessageAndCleansItUp(t *testing.T) {
	t.Parallel()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	bot := &fakeStatusBot{}
	status := NewStatusMessenger(bot, client)
	ctx := context.Background()

	status.Begin(ctx, 42)
	status.ToolsStarted(ctx, 42, []string{"logWorkout", "log_workout"})
	status.ComposingReply(ctx, 42)
	if len(bot.sent) != 1 || len(bot.edited) != 2 || bot.edited[0] != "⏳ Записываю в дневник…" {
		t.Fatalf("sent=%#v edited=%#v", bot.sent, bot.edited)
	}
	if ttl := server.TTL("agent:status:42"); ttl <= 0 {
		t.Fatalf("status TTL = %s", ttl)
	}
	status.Complete(ctx, 42)
	if len(bot.deleted) != 1 || server.Exists("agent:status:42") {
		t.Fatalf("deleted=%#v redisExists=%v", bot.deleted, server.Exists("agent:status:42"))
	}
}

func TestStatusMessengerCompleteStopsWhenTurnContextIsCanceled(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	bot := &fakeStatusBot{onDelete: func(ctx context.Context) error {
		close(started)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
			return nil
		}
	}}
	status := NewStatusMessenger(bot, client)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	status.Begin(ctx, 42)

	done := make(chan struct{})
	go func() {
		status.Complete(ctx, 42)
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("status deletion did not start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("status deletion did not stop with the turn")
	}
	if !server.Exists("agent:status:42") {
		t.Fatal("the next turn lost the ID of the status message")
	}
}
