package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	telegramUpdateLifetime = 24 * time.Hour
	inboxConcurrency       = 4
	inboxReplyTimeout      = 3 * time.Second
	inboxDrainTimeout      = 18 * time.Second
	inboxFinishTimeout     = 2 * time.Second
)

type durableInbox struct {
	pool *pgxpool.Pool
	wake chan struct{}
}

type inboxUpdate struct {
	updateID int64
	message  InboundMessage
}

type inboxEntry struct {
	id       int64
	updateID int64
	message  InboundMessage
}

// NewDurableRunner is for the main bot in a single active API process.
func NewDurableRunner(bot Bot, dispatcher Dispatcher, polling bool, pool *pgxpool.Pool) *Runner {
	r := newRunner(bot, dispatcher, polling)
	r.inbox = &durableInbox{pool: pool, wake: make(chan struct{}, 1)}
	return r
}

func (i *durableInbox) recover(ctx context.Context) error {
	result, err := i.pool.Exec(ctx, `
		UPDATE telegram_inbox
		SET state = 'uncertain', payload = NULL, finished_at = now()
		WHERE state = 'running'`)
	if err != nil {
		return fmt.Errorf("recover Telegram inbox: %w", err)
	}
	if count := result.RowsAffected(); count > 0 {
		slog.WarnContext(ctx, "Recovered Telegram inbox with uncertain turns", "count", count)
	}
	return nil
}

func (i *durableInbox) prune(ctx context.Context) {
	// Keep deduplication records past Telegram's 24-hour delivery window.
	_, err := i.pool.Exec(ctx, `DELETE FROM telegram_inbox WHERE finished_at < now() - INTERVAL '2 days'`)
	if err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "Telegram inbox cleanup failed", "error", err)
	}
}

func (r *Runner) persistInboxBatch(updates []Update) bool {
	var pending []inboxUpdate
	var callbacks []string
	for _, update := range updates {
		input, callbackID, ok := decodeUpdate(update)
		if !ok {
			continue
		}
		pending = append(pending, inboxUpdate{updateID: update.UpdateID, message: input})
		if callbackID != "" {
			callbacks = append(callbacks, callbackID)
		}
	}
	if len(pending) == 0 {
		return true
	}
	// Local IDs preserve FIFO when Telegram starts numbering from a new ID.
	sort.SliceStable(pending, func(a, b int) bool { return pending[a].updateID < pending[b].updateID })
	for {
		// SendBatch executes the inserts in one transaction. Each attempt
		// creates a fresh batch and deduplicates already committed updates.
		var batch pgx.Batch
		for _, update := range pending {
			batch.Queue(`
				INSERT INTO telegram_inbox (update_id, chat_id, payload)
				VALUES ($1, $2, $3)
				ON CONFLICT (update_id) DO NOTHING`,
				update.updateID, update.message.ChatID, update.message)
		}
		err := r.inbox.pool.SendBatch(r.ctx, &batch).Close()
		if err == nil {
			break
		}
		if !retryInbox(r.ctx, "persist batch", err) {
			return false
		}
	}
	select {
	case r.inbox.wake <- struct{}{}:
	default:
	}
	if len(callbacks) > 0 {
		ctx, cancel := context.WithTimeout(r.ctx, inboxReplyTimeout)
		defer cancel()
		for _, callbackID := range callbacks {
			_ = r.bot.AnswerCallback(ctx, callbackID)
		}
	}
	return true
}

func (i *durableInbox) next(ctx context.Context) (inboxEntry, error) {
	var entry inboxEntry
	err := i.pool.QueryRow(ctx, `
		SELECT item.id, item.update_id, item.payload
		FROM telegram_inbox AS item
		WHERE item.finished_at IS NULL AND item.state = 'pending'
		  AND NOT EXISTS (
		      SELECT 1
		      FROM telegram_inbox AS older
		      WHERE older.chat_id = item.chat_id AND older.id < item.id AND older.finished_at IS NULL
		  )
		ORDER BY item.id
		LIMIT 1`).Scan(&entry.id, &entry.updateID, &entry.message)
	return entry, err
}

func (r *Runner) consumeInbox() {
	defer r.wait.Done()
	dispatchContext, stopDispatch := inboxDispatchContext(r.ctx)
	defer stopDispatch()
	completed := make(chan struct{}, inboxConcurrency)
	active := 0
	defer func() {
		for ; active > 0; active-- {
			<-completed
		}
	}()
	for r.ctx.Err() == nil {
		if active < cap(completed) {
			entry, err := r.inbox.next(r.ctx)
			switch {
			case err == nil:
				if r.markInboxStarted(entry.id) {
					active++
					go func() {
						defer func() { completed <- struct{}{} }()
						r.dispatchInbox(dispatchContext, entry)
					}()
				}
				continue
			case errors.Is(err, pgx.ErrNoRows):
				// Wait for a committed batch or for a chat's turn to finish.
			default:
				if !retryInbox(r.ctx, "read next update", err) {
					return
				}
				continue
			}
		}
		select {
		case <-r.ctx.Done():
			return
		case <-r.inbox.wake:
		case <-completed:
			active--
		}
	}
}

func inboxDispatchContext(intake context.Context) (context.Context, context.CancelFunc) {
	dispatch, cancel := context.WithCancel(context.WithoutCancel(intake))
	stop := context.AfterFunc(intake, func() {
		timer := time.NewTimer(inboxDrainTimeout)
		defer timer.Stop()
		select {
		case <-timer.C:
			cancel()
		case <-dispatch.Done():
		}
	})
	return dispatch, func() {
		stop()
		cancel()
	}
}

func (r *Runner) markInboxStarted(id int64) bool {
	if r.ctx.Err() != nil {
		return false
	}
	for {
		// The single coordinator owns this entry. A lost commit response
		// permits retrying this marker because Dispatch has yet to run.
		result, err := r.inbox.pool.Exec(r.ctx, `
			UPDATE telegram_inbox
			SET state = 'running'
			WHERE id = $1 AND state IN ('pending', 'running')`, id)
		if err == nil {
			return result.RowsAffected() == 1
		}
		if !retryInbox(r.ctx, "mark update started", err) {
			r.releaseInboxEntry(id)
			return false
		}
	}
}

func (r *Runner) releaseInboxEntry(id int64) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.ctx), inboxFinishTimeout)
	defer cancel()
	_, err := r.inbox.pool.Exec(ctx, `
		UPDATE telegram_inbox SET state = 'pending' WHERE id = $1 AND state = 'running'`, id)
	if err != nil {
		slog.WarnContext(ctx, "Telegram inbox release failed", "id", id, "error", err)
	}
}

func (r *Runner) dispatchInbox(ctx context.Context, entry inboxEntry) {
	if r.ctx.Err() != nil {
		r.releaseInboxEntry(entry.id)
		return
	}
	message := entry.message
	var err error
	if message.Text == "" && message.Voice == nil {
		err = r.rejectUnsupported(ctx, message.ChatID)
	} else {
		err = r.dispatcher.Dispatch(ctx, message)
	}

	state := "done"
	if err != nil {
		state = "uncertain"
		slog.ErrorContext(ctx, "Telegram dispatch outcome uncertain",
			"updateId", entry.updateID, "chatId", message.ChatID, "error", err)
		if ctx.Err() == nil {
			replyContext, cancel := context.WithTimeout(ctx, inboxReplyTimeout)
			_, _ = r.bot.SendHTMLMessage(replyContext, message.ChatID, "❌ Не удалось подтвердить результат. Проверь данные перед повтором.", "")
			cancel()
		}
	}
	for {
		// Record a result even if shutdown cancelled the dispatch context.
		finishContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), inboxFinishTimeout)
		_, err := r.inbox.pool.Exec(finishContext, `
			UPDATE telegram_inbox
			SET state = $2, payload = NULL, finished_at = now()
			WHERE id = $1 AND state = 'running'`, entry.id, state)
		cancel()
		if err == nil || !retryInbox(ctx, "finish update", err) {
			return
		}
	}
}

func retryInbox(ctx context.Context, operation string, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	slog.WarnContext(ctx, "Telegram inbox operation failed", "operation", operation, "error", err)
	return waitToRetry(ctx)
}
