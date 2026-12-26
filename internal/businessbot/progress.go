package businessbot

import (
	"context"
	"errors"
	"log/slog"
	"time"
	"unicode/utf8"
)

const (
	statusDelay   = 400 * time.Millisecond
	statusTimeout = 2 * time.Second
	editTimeout   = 5 * time.Second
)

// Fast reads need only the result. Join an in-flight edit before showing that
// result so a late "loading" message can never replace it. The ID is local to
// this request: independent payment notifications must not use it.
func (t *Telegram) delayedStatus(ctx context.Context, id int, text string) func() int {
	done := make(chan struct{})
	timer := time.AfterFunc(statusDelay, func() {
		defer close(done)
		id = t.showStatus(ctx, id, "<i>"+text+"</i>")
	})
	return func() int {
		if !timer.Stop() {
			<-done
		}
		return id
	}
}

func (t *Telegram) showStatus(ctx context.Context, id int, formatted string) int {
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	if ctx.Err() != nil {
		return id
	}
	var err error
	if id > 0 {
		err = t.bot.EditHTMLMessageWithButtons(ctx, t.userID, id, formatted, "")
	} else {
		id, err = t.bot.SendProtectedHTMLMessage(ctx, t.userID, formatted, "")
	}
	if err != nil {
		slog.WarnContext(ctx, "business Telegram progress unavailable")
	}
	return id
}

func (t *Telegram) screen(ctx context.Context, id int, text, buttons string) error {
	return t.finish(ctx, id, titleHTML(text), text, buttons)
}

func (t *Telegram) finish(ctx context.Context, id int, formatted, plain, buttons string) error {
	_, err := t.putHTML(ctx, id, formatted, plain, buttons)
	return err
}

// Only edit the selected bot message or our own protected placeholder.
// If the original is gone, deliver the result without repeating the action.
func (t *Telegram) putHTML(ctx context.Context, id int, formatted, plain, buttons string) (int, error) {
	var err error
	if utf8.RuneCountInString(formatted) > 4096 {
		if id > 0 {
			t.showStatus(ctx, id, "Ответ ниже.")
		}
		id, err = t.bot.SendProtectedMessage(ctx, t.userID, plain, buttons)
	} else {
		if id > 0 {
			editCtx, cancel := context.WithTimeout(ctx, editTimeout)
			err = t.bot.EditHTMLMessageWithButtons(editCtx, t.userID, id, formatted, buttons)
			cancel()
			if err == nil {
				return id, nil
			}
			slog.WarnContext(ctx, "business Telegram edit failed; sending protected result")
		}
		id, err = t.bot.SendProtectedHTMLMessage(ctx, t.userID, formatted, buttons)
	}
	if err != nil {
		return 0, errors.New("business Telegram message failed")
	}
	return id, nil
}
