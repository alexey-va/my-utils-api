package businessbot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"html"
	"log/slog"
	"net/mail"
	"slices"
	"strings"
	"time"

	"github.com/alexey-va/my-utils-api/internal/business"
	"github.com/google/uuid"
)

// Each protected PDF gets its own short-lived, single-use button. Bind the
// reviewed bytes and recipient to that button, never to the most recent chat turn.
type gmailOffer struct {
	token   string
	expires time.Time
	draft   Draft
	file    business.File
	plan    emailPlan
	caption string
}

type emailPlan struct {
	to, subject, body, filename string
}

func (p emailPlan) message(pdf []byte) gmailDraft {
	return gmailDraft{To: p.to, Subject: p.subject, Body: p.body, Filename: p.filename, PDF: pdf}
}

func (t *Telegram) EnableGmailDrafts() {
	t.gmail = createGmailDraft
	t.assistant.gmailDrafts = true
}

func (t *Telegram) deliverPDF(ctx context.Context, d Draft, file business.File, caption string) error {
	if t.gmail == nil {
		return t.bot.SendProtectedDocument(ctx, t.userID, file.Data, file.Filename, file.MIMEType, caption)
	}
	plan, problem := t.emailPlan(ctx, d, file)
	if problem == "" {
		if _, _, err := gmailDraftArgs(plan.message(file.Data)); err != nil {
			problem = "Прикрепите этот файл в Gmail вручную."
		}
	}
	if problem != "" {
		if caption != "" {
			caption += "\n"
		}
		return t.bot.SendProtectedDocument(ctx, t.userID, file.Data, file.Filename, file.MIMEType, caption+problem)
	}
	now := time.Now()
	t.offers = slices.DeleteFunc(t.offers, func(o gmailOffer) bool { return !o.expires.After(now) })
	token := uuid.NewString()
	buttons := "Черновик Gmail:gmail:" + token
	if err := t.bot.SendProtectedDocumentWithButtons(ctx, t.userID, file.Data, file.Filename, file.MIMEType, caption, buttons); err != nil {
		return err
	}
	if len(t.offers) >= 8 {
		t.offers = slices.Delete(t.offers, 0, 1)
	}
	t.offers = append(t.offers, gmailOffer{token: token, expires: now.Add(15 * time.Minute), draft: d, file: file, plan: plan, caption: caption})
	return nil
}

const emailChanged = "Данные изменились. Запросите PDF заново."

func (t *Telegram) draftEmail(ctx context.Context, messageID int, token string) error {
	index := slices.IndexFunc(t.offers, func(o gmailOffer) bool { return o.token == token })
	if t.gmail == nil || index < 0 || !t.offers[index].expires.After(time.Now()) {
		return t.reply(ctx, "Кнопка уже использована или устарела. Проверьте черновики Gmail.", menuButton)
	}
	o := t.offers[index]
	// A PDF has a caption, not an editable text message. Keep the original
	// review notes visible on the exact attachment that the owner selected.
	prefix := ""
	if o.caption != "" {
		prefix = html.EscapeString(o.caption) + "\n\n"
	}
	edit := func(timeout time.Duration, body, buttons string) error {
		editCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return t.bot.EditHTMLCaptionWithButtons(editCtx, t.userID, messageID, prefix+body, buttons)
	}
	if err := edit(statusTimeout, "<i>Готовлю черновик…</i>", ""); err != nil {
		slog.WarnContext(ctx, "business Telegram draft progress unavailable")
	}
	finish := func(body, plain, buttons string) error {
		if err := edit(editTimeout, body, buttons); err == nil {
			return nil
		}
		// If the caption is full, restore the original notes and remove the
		// temporary status. Send only the result separately, never retry Gmail.
		slog.WarnContext(ctx, "business Telegram draft caption unavailable")
		if err := edit(statusTimeout, "Результат ниже.", buttons); err != nil && buttons != menuButton {
			plain = "🟡 Нет доступа к Gmail. Проверьте подключение и запросите PDF заново."
			body = plain
		}
		if err := t.replyHTML(ctx, body, plain, menuButton); err != nil {
			// A draft may already exist. Never turn a display failure into
			// the runner's generic instruction to repeat the operation.
			slog.WarnContext(ctx, "business Telegram draft result unavailable")
		}
		return nil
	}
	problemReply := func(text string) error {
		return finish(html.EscapeString(text), text, menuButton)
	}
	plan, problem := t.emailPlan(ctx, o.draft, o.file)
	if problem != "" {
		return problemReply("🟡 " + problem)
	}
	if plan != o.plan {
		return problemReply("🟡 " + emailChanged)
	}
	if o.draft.Kind == "reconciliation" {
		d := o.draft
		revision, err := t.service.ReconciliationRevision(ctx, t.owner, d.CounterpartyID, d.From, d.To)
		if err != nil || revision != o.file.StatementRevision {
			return problemReply("🟡 " + emailChanged)
		}
	}
	// A lost CLI response can mean a draft exists. Consume before the write.
	t.offers = slices.Delete(t.offers, index, index+1)
	url, err := t.gmail(ctx, plan.message(o.file.Data))
	title := "Черновик создан"
	switch {
	case errors.Is(err, errGmailExisting):
		title = "Черновик уже есть"
	case errors.Is(err, errGmailEdited):
		return problemReply("🟡 В Gmail есть похожий черновик с изменениями. Проверьте его вручную.")
	case errors.Is(err, errGmailUnavailable):
		// The initial read failed. Creation was never attempted.
		t.offers = append(t.offers, o)
		const unavailable = "🟡 Нет доступа к Gmail. Проверьте подключение и повторите."
		return finish(unavailable, unavailable, "Черновик Gmail:gmail:"+token)
	case errors.Is(err, errGmailTooLarge):
		return problemReply("PDF слишком большой. Прикрепите его в Gmail вручную.")
	case err != nil:
		return problemReply("🟡 Проверьте черновики Gmail. Не удалось подтвердить результат.")
	}
	link := "https://mail.google.com/mail/u/0/#drafts"
	if safe := safeGmailViewURL(url); safe != "" {
		link = safe
	}
	body := "<b>" + title + "</b>\n" + html.EscapeString(plan.to) + "\n\n<a href=\"" + html.EscapeString(link) + "\">Открыть в Gmail</a>"
	return finish(body, title+"\n"+plan.to, menuButton)
}

func emailRecipient(w business.Workspace, id string) (email, name string) {
	var party *business.Counterparty
	for i := range w.Counterparties {
		if w.Counterparties[i].ID == id {
			party = &w.Counterparties[i].Counterparty
			name = party.Name
			break
		}
	}
	for _, g := range w.TenantGroups {
		if g.ID == id {
			return g.Email, g.Name
		}
		if party != nil && g.Email != "" && slices.Contains(g.CounterpartyIDs, id) {
			return g.Email, name
		}
	}
	if party != nil {
		for _, c := range party.Contacts {
			if !c.Confirmed || c.Email == "" {
				continue
			}
			if email != "" && !strings.EqualFold(email, c.Email) {
				return "", name
			}
			email = c.Email
		}
	}
	return email, name
}

func (t *Telegram) emailPlan(ctx context.Context, d Draft, file business.File) (emailPlan, string) {
	if len(file.Data) >= gmailArgumentSize || file.MIMEType != "application/pdf" {
		return emailPlan{}, "Прикрепите этот файл в Gmail вручную."
	}
	w, err := t.service.Workspace(ctx, t.owner, "all", d.CounterpartyID)
	if err != nil {
		return emailPlan{}, "Не удалось проверить адрес. Запросите PDF заново."
	}
	to, name := emailRecipient(w, d.CounterpartyID)
	addr, err := mail.ParseAddress(to)
	if err != nil || addr.Address != to || !safeGmailSearchTerm(to) {
		return emailPlan{}, "Для Gmail нужен один подтверждённый адрес в «Бизнесе»."
	}
	if name == "" || (d.CounterpartyName != name && d.CounterpartyName != reconciliationAllContracts+" · "+name) {
		return emailPlan{}, emailChanged
	}
	plan := emailPlan{to: to}
	var revision string
	if d.Kind == "reconciliation" {
		if file.StatementRevision == "" {
			return emailPlan{}, emailChanged
		}
		revision = file.StatementRevision
		plan.subject = "Акт сверки за " + displayDate(d.From) + "–" + displayDate(d.To)
		plan.body = "Направляю акт сверки за период с " + displayDate(d.From) + " по " + displayDate(d.To) + ".\nСообщите, пожалуйста, если есть расхождения."
	} else {
		for _, inv := range w.Invoices {
			if inv.CounterpartyID != d.CounterpartyID || inv.TemplateID != d.TemplateID || !inv.AppliesToMonth(d.Period) || (d.ExistingInvoiceID != "" && inv.ID != d.ExistingInvoiceID) {
				continue
			}
			doc, ok := inv.MonthlyActPDFReference(d.Period)
			if d.Kind == "invoice" {
				ok = false
				for _, candidate := range inv.Documents {
					if candidate.Kind == "invoice" && candidate.MIMEType == "application/pdf" && candidate.ID == file.ID {
						doc, ok = candidate, true
						break
					}
				}
			}
			if !ok || doc.ID != file.ID || doc.Filename != file.Filename {
				continue
			}
			digest := sha256.Sum256(file.Data)
			if doc.SHA256 == "" || hex.EncodeToString(digest[:]) != doc.SHA256 {
				continue
			}
			revision = doc.SHA256
			plan.subject, plan.body = invoiceEmail(inv, doc, w, time.Now().In(notificationZone))
			break
		}
	}
	if plan.subject == "" {
		return emailPlan{}, emailChanged
	}
	plan.subject += " · " + notificationLabel(name)
	plan.body = "Здравствуйте!\n\n" + plan.body
	// Gmail's draft API can omit attachment bytes and even metadata. The
	// searchable filename must distinguish contracts, revisions and balances.
	suffix := sha256.Sum256([]byte(revision + "\x00" + plan.body))
	plan.filename = strings.TrimSuffix(file.Filename, ".pdf") + " (" + hex.EncodeToString(suffix[:6]) + ").pdf"
	return plan, ""
}

func invoiceEmail(inv business.InvoiceView, doc business.Document, w business.Workspace, now time.Time) (string, string) {
	if doc.Kind == "act" {
		dates := inv.Invoice
		if doc.ActPeriod != "" {
			first, err := time.Parse(monthLayout, doc.ActPeriod)
			if err != nil {
				return "", ""
			}
			dates.PeriodStart = first.Format(time.DateOnly)
			dates.PeriodEnd = first.AddDate(0, 1, -1).Format(time.DateOnly)
		}
		subject := "Акт оказанных услуг за " + dates.ServicePeriodLabel()
		body := "Направляю акт оказанных услуг за " + dates.ServicePeriodLabel() + "."
		if doc.GeneratedServiceAct {
			body += "\nАкт без номера и подписи."
		}
		return subject, body
	}
	label := "№ " + inv.Number + " за " + inv.ServicePeriodLabel()
	if inv.Status == "paid" && inv.OutstandingMinor == 0 {
		return "Копия счёта " + label, "Во вложении копия счёта " + label + ". Счёт оплачен полностью."
	}
	body := "Во вложении счёт " + label + "."
	bank := w.Bank
	if inv.Status == "partial" && inv.OutstandingMinor > 0 && w.Summary.ReconciliationComplete && bank.Connected && bank.Error == "" && bank.CoverageStart != "" && bank.CoverageStart <= inv.IssueDate && bank.CoverageEnd >= now.Format(time.DateOnly) {
		body += "\nОстаток к оплате — " + notificationAmount(inv.OutstandingMinor) + "."
	}
	return "Счёт " + label, body
}
