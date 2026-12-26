package telegram

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"
)

type Bot interface {
	GetUpdates(context.Context, int64, int) ([]Update, error)
	DeleteWebhook(context.Context, bool) error
	AnswerCallback(context.Context, string) error
	SendHTMLMessage(context.Context, int64, string, string) (int, error)
}

type Dispatcher interface {
	Dispatch(context.Context, InboundMessage) error
}

type DispatchFunc func(context.Context, InboundMessage) error

func (f DispatchFunc) Dispatch(ctx context.Context, message InboundMessage) error {
	return f(ctx, message)
}

type InboundMessage struct {
	ChatID    int64
	UserID    int64
	MessageID int
	ChatType  string
	Callback  bool
	Username  string
	FirstName string
	LastName  string
	Text      string
	Voice     *Voice
}

type Runner struct {
	bot        Bot
	dispatcher Dispatcher
	polling    bool
	inbox      *durableInbox
	ctx        context.Context
	cancel     context.CancelFunc
	mu         sync.Mutex
	queues     map[int64]chan InboundMessage
	wait       sync.WaitGroup
	started    bool
}

func NewRunner(bot Bot, dispatcher Dispatcher, polling bool) *Runner {
	r := newRunner(bot, dispatcher, polling)
	r.queues = make(map[int64]chan InboundMessage)
	return r
}

func newRunner(bot Bot, dispatcher Dispatcher, polling bool) *Runner {
	ctx, cancel := context.WithCancel(context.Background())
	return &Runner{bot: bot, dispatcher: dispatcher, polling: polling, ctx: ctx, cancel: cancel}
}

func (r *Runner) Name() string { return "telegram-long-polling" }

func (r *Runner) Warm(ctx context.Context) error {
	if !r.polling {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.started || r.ctx.Err() != nil {
		return nil
	}
	if r.inbox != nil {
		if err := r.inbox.recover(ctx); err != nil {
			return err
		}
		r.cancel()
		r.ctx, r.cancel = context.WithCancel(ctx)
	}
	if err := r.bot.DeleteWebhook(ctx, r.inbox == nil); err != nil {
		slog.WarnContext(ctx, "Telegram deleteWebhook failed; long polling will still start", "error", err)
	}
	r.started = true
	r.wait.Add(1)
	go r.pollLoop()
	if r.inbox != nil {
		r.wait.Add(1)
		go r.consumeInbox()
	}
	return nil
}

func (r *Runner) Close() {
	r.mu.Lock()
	r.cancel()
	r.mu.Unlock()
	r.wait.Wait()
}

func (r *Runner) pollLoop() {
	defer r.wait.Done()
	var offset int64
	var lastReceivedAt, nextPruneAt time.Time
	for r.ctx.Err() == nil {
		if r.inbox != nil {
			now := time.Now()
			if now.Sub(lastReceivedAt) >= telegramUpdateLifetime {
				offset = 0
			}
			if !now.Before(nextPruneAt) {
				r.inbox.prune(r.ctx)
				nextPruneAt = now.Add(time.Hour)
			}
			if r.ctx.Err() != nil {
				return
			}
		}
		updates, err := r.bot.GetUpdates(r.ctx, offset, 30)
		if err != nil {
			if errors.Is(err, context.Canceled) || r.ctx.Err() != nil {
				return
			}
			slog.WarnContext(r.ctx, "Telegram polling failed", "error", err)
			if r.inbox != nil {
				offset = 0
			}
			if !waitToRetry(r.ctx) {
				return
			}
			continue
		}
		if r.inbox != nil {
			lastReceivedAt = time.Now()
			if !r.persistInboxBatch(updates) {
				return
			}
			// A successful empty poll confirmed the last batch. Telegram can
			// start numbering from a new ID after a week without updates.
			offset = 0
		}
		for _, update := range updates {
			if update.UpdateID >= offset {
				offset = update.UpdateID + 1
			}
			if r.inbox == nil {
				r.routeUpdate(update)
			}
		}
	}
}

func waitToRetry(ctx context.Context) bool {
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (r *Runner) routeUpdate(update Update) {
	message, callbackID, ok := decodeUpdate(update)
	if !ok {
		return
	}
	if message.Text == "" && message.Voice == nil {
		_ = r.rejectUnsupported(r.ctx, message.ChatID)
		return
	}
	r.enqueue(message)
	// Dispatch in the existing per-chat queue while Telegram clears its
	// spinner. A slow acknowledgement must not hold up the actual response.
	if message.Callback {
		ctx, cancel := context.WithTimeout(r.ctx, 2*time.Second)
		defer cancel()
		_ = r.bot.AnswerCallback(ctx, callbackID)
	}
}

func (r *Runner) rejectUnsupported(ctx context.Context, chatID int64) error {
	_, err := r.bot.SendHTMLMessage(ctx, chatID, "❌ Я понимаю только текстовые и голосовые сообщения.", "")
	return err
}

func decodeUpdate(update Update) (InboundMessage, string, bool) {
	if callback := update.CallbackQuery; callback != nil {
		if callback.From == nil || callback.Message == nil || strings.TrimSpace(callback.Data) == "" {
			return InboundMessage{}, "", false
		}
		message := inboundMessage(callback.Message.Chat, *callback.From, int(callback.Message.MessageID), callback.Data, nil)
		message.Callback = true
		return message, callback.ID, true
	}
	message := update.Message
	if message == nil {
		message = update.EditedMessage
	}
	if message == nil || message.From == nil {
		return InboundMessage{}, "", false
	}
	input := inboundMessage(message.Chat, *message.From, int(message.MessageID), message.Text, nil)
	if input.Text == "" && message.Voice != nil && strings.TrimSpace(message.Voice.FileID) != "" {
		voice := *message.Voice
		input.Voice = &voice
	}
	return input, "", true
}

func inboundMessage(chat Chat, user User, messageID int, text string, voice *Voice) InboundMessage {
	return InboundMessage{
		ChatID: chat.ID, UserID: user.ID, MessageID: messageID, ChatType: strings.TrimSpace(chat.Type),
		Username: strings.TrimSpace(user.Username), FirstName: strings.TrimSpace(user.FirstName), LastName: strings.TrimSpace(user.LastName),
		Text: strings.TrimSpace(text), Voice: voice,
	}
}

func (r *Runner) enqueue(message InboundMessage) {
	r.mu.Lock()
	queue := r.queues[message.ChatID]
	if queue == nil {
		queue = make(chan InboundMessage, 100)
		r.queues[message.ChatID] = queue
		r.wait.Add(1)
		go r.consume(message.ChatID, queue)
	}
	r.mu.Unlock()
	select {
	case queue <- message:
	case <-r.ctx.Done():
	}
}

func (r *Runner) consume(chatID int64, queue <-chan InboundMessage) {
	defer r.wait.Done()
	for {
		select {
		case <-r.ctx.Done():
			return
		case message := <-queue:
			if err := r.dispatcher.Dispatch(r.ctx, message); err != nil {
				slog.ErrorContext(r.ctx, "Telegram dispatch failed", "chatId", chatID, "error", err)
				_, _ = r.bot.SendHTMLMessage(r.ctx, chatID, "❌ Не удалось обработать запрос. Попробуй ещё раз.", "")
			}
		}
	}
}
