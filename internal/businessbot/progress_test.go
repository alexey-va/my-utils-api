package businessbot

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alexey-va/my-utils-api/internal/business"
	"github.com/alexey-va/my-utils-api/internal/openrouter"
)

func TestMenuPromptsAreImmediateAndCarryIntentIntoNextMessage(t *testing.T) {
	for _, tt := range []struct{ callback, heading, intent string }{
		{"invoice", "Счёт", "выставить счёт"},
		{"act", "Акт услуг", "акт оказанных услуг"},
		{"contract", "Договор аренды", "обсудить договор"},
	} {
		t.Run(tt.callback, func(t *testing.T) {
			bot, service, sender := gmailFixture(t)
			bot.assistant = nil // neither the model nor the catalog is needed yet
			bot.pending = &Draft{Kind: "invoice"}
			bot.reconciliation = &reconciliationMenu{}
			dispatchReconciliationMenu(t, bot, tt.callback, true, 71)
			if len(sender.messages) != 1 || sender.messages[0].id != 71 ||
				!strings.HasPrefix(sender.messages[0].text, "<b>"+tt.heading+"</b>\n\n") ||
				len(service.reads) != 0 || bot.pending != nil || bot.reconciliation != nil {
				t.Fatalf("menu did not immediately replace the old card: %+v", sender.messages)
			}
			sender.assertLabels("Меню")
			bot.assistant = &Assistant{complete: func(_ context.Context, req openrouter.Request) (openrouter.Response, error) {
				if len(req.Messages) != 4 || !strings.Contains(req.Messages[1].Content.(string), tt.intent) ||
					!strings.Contains(req.Messages[2].Content.(string), tt.heading) || req.Messages[3].Content != "Альфа, за ноябрь" {
					t.Fatal("the typed reply lost the selected action")
				}
				return openrouter.Response{Message: openrouter.Message{Role: "assistant", Content: "Ответ"}}, nil
			}}
			dispatchReconciliationMenu(t, bot, "Альфа, за ноябрь", false, 72)
			if len(sender.messages) != 2 || sender.messages[1].id == 72 || sender.messages[1].text != "Ответ" {
				t.Fatalf("fast answer should skip progress and never edit a user message: %+v", sender.messages)
			}
		})
	}
}

func TestAnswerJustBeforeDelaySkipsStatus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bot, _, sender := gmailFixture(t)
		bot.assistant.complete = func(context.Context, openrouter.Request) (openrouter.Response, error) {
			time.Sleep(statusDelay - time.Nanosecond)
			return openrouter.Response{Message: openrouter.Message{Role: "assistant", Content: "Ответ"}}, nil
		}
		dispatchReconciliationMenu(t, bot, "Вопрос", false, 100)
		time.Sleep(time.Second)
		synctest.Wait()
		if len(sender.messages) != 1 || sender.messages[0].text != "Ответ" {
			t.Fatalf("unexpected progress on a fast response: %+v", sender.messages)
		}
	})
}

func TestSlowAnswerReplacesOnlyItsOwnPlaceholder(t *testing.T) {
	for _, fail := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			bot, _, sender := gmailFixture(t)
			bot.assistant.complete = func(ctx context.Context, req openrouter.Request) (openrouter.Response, error) {
				time.Sleep(statusDelay)
				synctest.Wait()
				if len(sender.messages) != 1 || sender.messages[0].text != "<i>Думаю…</i>" || len(sender.messages[0].buttons) != 0 {
					t.Fatalf("missing progress during model call: %+v", sender.messages)
				}
				if err := bot.Send(ctx, "Поступление\n100 ₽"); err != nil {
					t.Fatal(err)
				}
				time.Sleep(10*time.Second - statusDelay)
				if fail {
					return openrouter.Response{}, errors.New("private upstream error")
				}
				return openrouter.Response{Message: openrouter.Message{Role: "assistant", Content: "**Ответ**"}}, nil
			}
			dispatchReconciliationMenu(t, bot, "Вопрос", false, 100)
			got := sender.messages
			if len(got) != 3 || got[0].id == 100 || got[0].id != got[2].id || got[1].id == got[2].id || strings.Contains(got[2].text, "private") {
				t.Fatalf("placeholder or intervening notification overwritten: %+v", got)
			}
			if fail && !strings.Contains(got[2].text, "Не удалось") || !fail && got[2].text != "<b>Ответ</b>" {
				t.Fatalf("missing final response: %+v", got)
			}
		})
	}
}

type slowLedger struct{ *reconciliationMenuService }

func (s slowLedger) Workspace(ctx context.Context, owner, period, party string) (business.Workspace, error) {
	time.Sleep(statusDelay + time.Millisecond)
	return s.reconciliationMenuService.Workspace(ctx, owner, period, party)
}

type slowProgressEdit struct{ *reconciliationMenuSender }

func (s slowProgressEdit) EditHTMLMessageWithButtons(ctx context.Context, chatID int64, id int, text, buttons string) error {
	if strings.Contains(text, "Загружаю") {
		time.Sleep(200 * time.Millisecond)
	}
	return s.reconciliationMenuSender.EditHTMLMessageWithButtons(ctx, chatID, id, text, buttons)
}

func TestSlowReadsJoinInFlightEditAndReturnToSameMenu(t *testing.T) {
	for _, action := range []string{"balances", "reconciliation"} {
		synctest.Test(t, func(t *testing.T) {
			bot, service, sender := gmailFixture(t)
			bot.service, bot.bot = slowLedger{service}, slowProgressEdit{sender}
			dispatchReconciliationMenu(t, bot, action, true, 51)
			synctest.Wait()
			if len(sender.messages) != 2 || !strings.Contains(sender.messages[0].text, "Загружаю") || len(sender.messages[0].buttons) > 0 ||
				len(sender.messages[1].buttons) == 0 || len(service.reads) != 1 {
				t.Fatalf("late progress replaced result or repeated lookup: %+v", sender.messages)
			}
			if action == "balances" {
				pressReconciliationMenu(t, bot, sender, "Меню")
			} else {
				pressReconciliationMenu(t, bot, sender, "Отмена")
			}
			for _, msg := range sender.messages {
				if msg.id != 51 {
					t.Fatal("navigation sent another message")
				}
			}
			if sender.messages[2].text != titleHTML(menuText) {
				t.Fatal("missing menu")
			}
		})
	}
}

func TestPDFAndDraftButtonsAreReplacedBeforeWork(t *testing.T) {
	bot, service, sender := gmailFixture(t)
	cb := requestGmailStatement(t, bot, sender)
	before := sender.messages[len(sender.messages)-2]
	after := sender.messages[len(sender.messages)-1]
	if before.id != after.id || !strings.Contains(before.text, "Готовлю PDF") || !strings.Contains(before.text, "Все договоры · Орбита") ||
		len(before.buttons) != 0 || !strings.Contains(after.text, "PDF готов") || len(service.generated) != 1 {
		t.Fatalf("wanted in-place PDF progress and final state: %+v, %+v", before, after)
	}
	bot.offers[0].caption = "🟡 Примечание <1> & договор"
	calls := 0
	bot.gmail = func(context.Context, gmailDraft) (string, error) {
		calls++
		if !strings.Contains(sender.caption, "Готовлю черновик…") || !strings.Contains(sender.caption, "&lt;1&gt; &amp; договор") || sender.documentButtons != "" {
			t.Fatalf("button still active or notes lost at Gmail write: %q, %q", sender.caption, sender.documentButtons)
		}
		return gmailTestURL, nil
	}
	dispatchReconciliationMenu(t, bot, cb, true, 87)
	progress, final := sender.messages[len(sender.messages)-2], sender.messages[len(sender.messages)-1]
	if progress.id != 87 || final.id != 87 || !strings.Contains(final.text, "Черновик создан") || !strings.Contains(final.text, gmailTestURL) ||
		!strings.Contains(final.text, "&lt;1&gt; &amp; договор") || sender.documentButtons != menuButton {
		t.Fatalf("wrong PDF caption state: %+v", final)
	}
	dispatchReconciliationMenu(t, bot, cb, true, 87)
	if calls != 1 || sender.caption != final.text {
		t.Fatal("a second tap changed the saved result")
	}
}

type noEdits struct{ *reconciliationMenuSender }

func (noEdits) EditHTMLMessageWithButtons(context.Context, int64, int, string, string) error {
	return errors.New("message missing")
}
func (noEdits) EditHTMLCaptionWithButtons(context.Context, int64, int, string, string) error {
	return errors.New("caption unavailable")
}

func TestFailedEditsFallBackWithoutRepeatingBusinessActions(t *testing.T) {
	bot, service, sender := gmailFixture(t)
	bot.bot = noEdits{sender}
	cb := requestGmailStatement(t, bot, sender)
	calls := 0
	bot.gmail = func(context.Context, gmailDraft) (string, error) { calls++; return gmailTestURL, nil }
	dispatchReconciliationMenu(t, bot, cb, true, 99)
	final := sender.messages[len(sender.messages)-1]
	if calls != 1 || len(service.generated) != 1 || sender.pdfs != 1 || final.id == 99 || !strings.Contains(final.text, gmailTestURL) {
		t.Fatalf("wrong fallback after failed edit: %+v", final)
	}
}

type blockedFinalEdit struct {
	*reconciliationMenuSender
	failFallback bool
}

func (s blockedFinalEdit) EditHTMLMessageWithButtons(ctx context.Context, chatID int64, id int, text, buttons string) error {
	if strings.Contains(text, "PDF готов") {
		<-ctx.Done()
		return ctx.Err()
	}
	return s.reconciliationMenuSender.EditHTMLMessageWithButtons(ctx, chatID, id, text, buttons)
}

func (s blockedFinalEdit) SendProtectedHTMLMessage(ctx context.Context, chatID int64, text, buttons string) (int, error) {
	if err := ctx.Err(); err != nil {
		s.t.Fatal("edit exhausted the fallback context")
	}
	if s.failFallback && strings.Contains(text, "PDF готов") {
		return 0, errors.New("connection lost")
	}
	return s.reconciliationMenuSender.SendProtectedHTMLMessage(ctx, chatID, text, buttons)
}

func TestBlockedFinalEditDoesNotBlockOrRepeatDelivery(t *testing.T) {
	for _, failFallback := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			bot, service, sender := gmailFixture(t)
			bot.bot = blockedFinalEdit{sender, failFallback}
			start := time.Now()
			requestGmailStatement(t, bot, sender)
			if time.Since(start) != editTimeout || len(service.generated) != 1 || sender.pdfs != 1 {
				t.Fatal("blocked final edit exhausted the request or repeated the PDF")
			}
			if !failFallback && !strings.Contains(sender.messages[len(sender.messages)-1].text, "PDF готов") {
				t.Fatal("missing protected fallback after blocked edit")
			}
		})
	}
}

func TestDraftRetryNeedsAnAvailableButtonOrInstructions(t *testing.T) {
	for _, failEdit := range []bool{false, true} {
		bot, _, sender := gmailFixture(t)
		cb := requestGmailStatement(t, bot, sender)
		if failEdit {
			bot.bot = noEdits{sender}
		}
		bot.gmail = func(context.Context, gmailDraft) (string, error) { return "", errGmailUnavailable }
		dispatchReconciliationMenu(t, bot, cb, true, 87)
		if failEdit {
			if !strings.Contains(sender.messages[len(sender.messages)-1].text, "запросите PDF заново") {
				t.Fatal("missing recovery instructions")
			}
		} else if sender.documentButtons != "Черновик Gmail:"+cb {
			t.Fatal("pre-write failure did not restore the retry button")
		}
	}
}
