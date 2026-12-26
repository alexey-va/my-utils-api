package businessbot

import (
	"context"
	"errors"
	"html"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/alexey-va/my-utils-api/internal/business"
	"github.com/alexey-va/my-utils-api/internal/openrouter"
	"github.com/alexey-va/my-utils-api/internal/telegram"
	"github.com/alexey-va/my-utils-api/internal/workout"
	"github.com/google/uuid"
)

type telegramSender interface {
	SendProtectedMessage(context.Context, int64, string, string) (int, error)
	SendProtectedHTMLMessage(context.Context, int64, string, string) (int, error)
	SendProtectedDocument(context.Context, int64, []byte, string, string, string) error
	SendProtectedDocumentWithButtons(context.Context, int64, []byte, string, string, string, string) error
	EditHTMLMessageWithButtons(context.Context, int64, int, string, string) error
	EditHTMLCaptionWithButtons(context.Context, int64, int, string, string) error
}

type telegramService interface {
	Workspace(context.Context, string, string, string) (business.Workspace, error)
	CreateInvoice(context.Context, string, business.CreateInvoiceRequest) (business.InvoiceView, error)
	File(context.Context, string, string) (business.File, error)
	ServiceActPDF(context.Context, string, string, string) (business.File, error)
	ReconciliationPDF(context.Context, string, string, string, string) (business.File, error)
	ReconciliationRevision(context.Context, string, string, string, string) (string, error)
}

// Telegram is used by one serialized, private Telegram chat. Pending
// confirmations are intentionally lost on restart and expire after 15 minutes.
type Telegram struct {
	owner          string
	userID         int64
	ready          func(context.Context) bool
	bot            telegramSender
	service        telegramService
	assistant      *Assistant
	history        []openrouter.Message
	pending        *Draft
	pendingID      string
	pendingUntil   time.Time
	reconciliation *reconciliationMenu
	gmail          func(context.Context, gmailDraft) (string, error)
	offers         []gmailOffer
}

func NewTelegram(owner string, userID int64, ready func(context.Context) bool, bot telegramSender, service telegramService, assistant *Assistant) *Telegram {
	return &Telegram{owner: owner, userID: userID, ready: ready, bot: bot, service: service, assistant: assistant}
}

const menuText = "Аренда\nВыберите действие или задайте вопрос."
const menuButton = "Меню:menu"

// Navigation replaces the current screen. On a completed answer or PDF the
// menu opens separately, so the owner can still read the result.
const homeButton = "Меню:home"

func menuKeyboard() string {
	return "Расчёты:balances,Акт сверки:reconciliation;Счёт:invoice,Акт услуг:act;Обсудить договор:contract"
}

func titleHTML(text string) string {
	title, body, found := strings.Cut(text, "\n")
	if !found {
		return html.EscapeString(text)
	}
	return "<b>" + html.EscapeString(title) + "</b>\n\n" + html.EscapeString(strings.TrimSpace(body))
}

func (t *Telegram) replyHTML(ctx context.Context, formatted, plain, buttons string) error {
	return t.finish(ctx, 0, formatted, plain, buttons)
}

func (t *Telegram) Send(ctx context.Context, text string) error {
	if !t.ready(ctx) {
		return errors.New("business bot owner is unavailable")
	}
	return t.replyHTML(ctx, titleHTML(text), text, "")
}

func (t *Telegram) reply(ctx context.Context, text, buttons string) error {
	_, err := t.bot.SendProtectedMessage(ctx, t.userID, text, buttons)
	if err != nil {
		return errors.New("business Telegram message failed")
	}
	return nil
}

func (t *Telegram) Dispatch(ctx context.Context, msg telegram.InboundMessage) error {
	if msg.UserID != t.userID || msg.ChatID != t.userID || msg.ChatType != "private" || !t.ready(ctx) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if msg.Callback {
		switch msg.Text {
		case "home":
			t.history, t.pending, t.reconciliation = nil, nil, nil
			return t.finish(ctx, msg.MessageID, titleHTML(menuText), menuText, menuKeyboard())
		case "menu":
			msg.Text = "/menu"
		case "invoice":
			return t.prompt(ctx, msg.MessageID, "Хочу выставить счёт.", "Счёт\nКому и за какой месяц?")
		case "act":
			return t.prompt(ctx, msg.MessageID, "Хочу сформировать акт оказанных услуг.", "Акт услуг\nДля кого и за какой месяц?")
		case "reconciliation":
			return t.startReconciliation(ctx, msg.MessageID)
		case "contract":
			return t.prompt(ctx, msg.MessageID, "Хочу обсудить договор аренды.", "Договор аренды\nКакой пункт хотите обсудить?")
		case "balances":
			return t.balances(ctx, msg.MessageID, "summary")
		default:
			if token, ok := strings.CutPrefix(msg.Text, "gmail:"); ok {
				return t.draftEmail(ctx, msg.MessageID, token)
			}
			if screen, ok := strings.CutPrefix(msg.Text, "balances:"); ok {
				return t.balances(ctx, msg.MessageID, screen)
			}
			if strings.HasPrefix(msg.Text, "recon:") {
				return t.reconciliationCallback(ctx, msg.Text)
			}
			return t.confirm(ctx, msg.MessageID, msg.Text)
		}
	}
	if msg.Text == "/start" || msg.Text == "/menu" {
		t.history, t.pending, t.reconciliation = nil, nil, nil
		return t.replyHTML(ctx, titleHTML(menuText), menuText, menuKeyboard())
	}
	if msg.Text == "/cancel" {
		menu := t.reconciliation
		t.pending, t.reconciliation = nil, nil
		return t.reconciliationMessage(ctx, menu, menuText, menuKeyboard())
	}
	if t.reconciliation != nil && t.reconciliation.step == "range" {
		return t.reconciliationRange(ctx, msg.Text)
	}
	// Only exact menu shortcuts bypass the assistant. Keep questions with
	// a period, a payer or any other qualifier in the conversation.
	switch strings.ToLower(strings.TrimSpace(msg.Text)) {
	case "расчёты", "расчеты", "остаток по счетам":
		return t.balances(ctx, 0, "summary")
	}
	if msg.Text == "" {
		return t.reply(ctx, "Пришлите запрос текстом.", menuKeyboard())
	}
	t.pending, t.reconciliation = nil, nil
	stop := t.delayedStatus(ctx, 0, "Думаю…")
	result, err := t.assistant.Answer(ctx, t.owner, t.history, msg.Text)
	id := stop()
	if err != nil {
		return t.screen(ctx, id, "🔴 Не удалось получить ответ. Повторите запрос.", menuKeyboard())
	}
	t.history = append(t.history, openrouter.Message{Role: "user", Content: msg.Text}, openrouter.Message{Role: "assistant", Content: result.Reply})
	if len(t.history) > 12 {
		t.history = append([]openrouter.Message(nil), t.history[len(t.history)-12:]...)
	}
	buttons := menuButton
	if draft := result.Draft; draft != nil && draft.Kind != "contract" {
		t.pending, t.pendingID, t.pendingUntil = draft, uuid.NewString(), time.Now().Add(15*time.Minute)
		label := "Сформировать PDF"
		switch {
		case draft.Kind == "invoice" && draft.ExistingInvoiceID == "":
			label = "Создать счёт"
		case draft.Kind == "act" && !draft.ExistingAct:
			label = "Создать акт"
		case draft.Kind == "invoice" || draft.Kind == "act":
			label = "Получить PDF"
		}
		buttons = label + ":confirm:" + t.pendingID + ",Отмена:cancel:" + t.pendingID
	}
	if result.Draft != nil {
		return t.screen(ctx, id, result.Reply, buttons)
	}
	return t.finish(ctx, id, answerHTML(result.Reply), result.Reply, buttons)
}

// A menu tap supplies the intent. Ask for the missing details immediately
// and keep this exchange in history for the owner's next free-text message.
func (t *Telegram) prompt(ctx context.Context, messageID int, intent, question string) error {
	t.pending, t.reconciliation = nil, nil
	t.history = []openrouter.Message{{Role: "user", Content: intent}, {Role: "assistant", Content: question}}
	return t.screen(ctx, messageID, question, homeButton)
}

func (t *Telegram) confirm(ctx context.Context, messageID int, action string) error {
	draft := t.pending
	if draft == nil || time.Now().After(t.pendingUntil) {
		return t.reply(ctx, "🟡 Кнопка устарела. Выберите действие заново.", menuKeyboard())
	}
	if action != "confirm:"+t.pendingID && action != "cancel:"+t.pendingID {
		return t.reply(ctx, "🟡 Кнопка от другого запроса. Вернитесь к последнему подтверждению.", "")
	}
	t.pending = nil
	menu := t.reconciliation
	t.reconciliation = nil
	if strings.HasPrefix(action, "cancel:") {
		return t.screen(ctx, messageID, menuText, menuKeyboard())
	}
	if draft.Kind == "invoice" && draft.InvoiceRequest == nil {
		return t.screen(ctx, messageID, "🟡 Не хватает данных. Запросите счёт заново.", menuKeyboard())
	}
	status := "Готовлю PDF…"
	if draft.Kind == "invoice" && draft.ExistingInvoiceID == "" {
		status = "Создаю счёт…"
	} else if draft.Kind == "act" && !draft.ExistingAct {
		status = "Создаю акт…"
	}
	messageID = t.showStatus(ctx, messageID, titleHTML(draft.reply())+"\n\n<i>"+status+"</i>")
	var file business.File
	var err error
	switch draft.Kind {
	case "invoice":
		file, err = t.invoice(ctx, *draft.InvoiceRequest, draft.ExistingInvoiceID)
	case "act":
		file, err = t.service.ServiceActPDF(ctx, t.owner, draft.ExistingInvoiceID, draft.Period)
	case "reconciliation":
		if menu != nil && menu.groupID != "" {
			choice, checkErr := t.currentReconciliationChoice(ctx, menu)
			if checkErr != nil {
				err = checkErr
				break
			}
			if choice.ID == "" || menu.selectionName(choice.Name) != draft.CounterpartyName {
				return t.reconciliationSelectionChanged(ctx, menu)
			}
		} else if draft.groupMembers != nil {
			workspace, checkErr := t.service.Workspace(ctx, t.owner, "", "")
			if checkErr != nil {
				err = checkErr
				break
			}
			current, _ := resolveDraft(workspace, draftArgs{Kind: draft.Kind, CounterpartyID: draft.CounterpartyID, From: draft.From, To: draft.To}, "")
			if current == nil || current.CounterpartyName != draft.CounterpartyName || !slices.Equal(current.groupMembers, draft.groupMembers) {
				return t.screen(ctx, messageID, "🟡 Состав группы изменился. Выберите группу заново.", menuKeyboard())
			}
		}
		file, err = t.service.ReconciliationPDF(ctx, t.owner, draft.CounterpartyID, draft.From, draft.To)
	default:
		return t.screen(ctx, messageID, "Выберите вид документа.", menuKeyboard())
	}
	if err != nil {
		var domain *workout.Error
		if errors.As(err, &domain) && (domain.Status == http.StatusConflict || domain.Status == http.StatusNotFound) {
			return t.screen(ctx, messageID, "🟡 Условия изменились. Запросите документ заново.", menuKeyboard())
		}
		return t.screen(ctx, messageID, "🔴 Не удалось подготовить PDF. Проверьте данные в разделе «Бизнес».", menuKeyboard())
	}
	caption := strings.Join(file.ReviewNotes, "\n")
	if file.GeneratedServiceAct {
		caption = "Акт без номера и подписи."
	}
	if caption != "" {
		caption = "🟡 " + caption
	}
	if err := t.deliverPDF(ctx, *draft, file, caption); err != nil {
		return t.screen(ctx, messageID, "🟡 PDF готов. Если файл не пришёл, запросите его снова.", menuKeyboard())
	}
	summary := draft.reply() + "\n\nPDF готов"
	if draft.Kind == "reconciliation" {
		summary = reconciliationSummary(draft, "PDF готов")
	}
	// Delivery succeeded. A final UI failure must not prompt the owner to
	// repeat an invoice or act operation that has already completed.
	if err := t.screen(ctx, messageID, summary, menuButton); err != nil {
		slog.WarnContext(ctx, "business Telegram PDF delivered without summary")
	}
	return nil
}

func (t *Telegram) invoice(ctx context.Context, request business.CreateInvoiceRequest, existingID string) (business.File, error) {
	if existingID != "" {
		workspace, err := t.service.Workspace(ctx, t.owner, "all", request.CounterpartyID)
		if err != nil {
			return business.File{}, err
		}
		for _, invoice := range workspace.Invoices {
			if invoice.ID == existingID && invoice.CounterpartyID == request.CounterpartyID && invoice.TemplateID == request.TemplateID && invoice.AppliesToMonth(request.Period) {
				return t.invoiceFile(ctx, invoice)
			}
		}
		return business.File{}, &workout.Error{Status: http.StatusConflict, Message: "Счёт изменился"}
	}
	request.Provider = "local"
	invoice, err := t.service.CreateInvoice(ctx, t.owner, request)
	if err != nil {
		return business.File{}, err
	}
	return t.invoiceFile(ctx, invoice)
}

func (t *Telegram) invoiceFile(ctx context.Context, invoice business.InvoiceView) (business.File, error) {
	for _, document := range invoice.Documents {
		if document.Kind == "invoice" && document.MIMEType == "application/pdf" {
			return t.service.File(ctx, t.owner, document.ID)
		}
	}
	return business.File{}, errors.New("invoice PDF not found")
}
