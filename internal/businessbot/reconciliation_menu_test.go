package businessbot

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alexey-va/my-utils-api/internal/business"
	"github.com/alexey-va/my-utils-api/internal/telegram"
)

type reconciliationMenuService struct {
	*business.Service
	workspace business.Workspace
	reads     [][3]string
	generated [][4]string
}

func (s *reconciliationMenuService) Workspace(_ context.Context, owner, period, party string) (business.Workspace, error) {
	s.reads = append(s.reads, [3]string{owner, period, party})
	return s.workspace, nil
}

func (s *reconciliationMenuService) ReconciliationPDF(_ context.Context, owner, party, from, to string) (business.File, error) {
	s.generated = append(s.generated, [4]string{owner, party, from, to})
	return business.File{
		StatementRevision: s.fixtureRevision(),
		Document:          business.Document{Filename: "reconciliation.pdf", MIMEType: "application/pdf"},
		Data:              []byte("%PDF-synthetic"),
		ReviewNotes:       []string{"Полная банковская выписка не подтверждена."},
	}, nil
}

func (s *reconciliationMenuService) fixtureRevision() string {
	return fmt.Sprintf("%v %v", s.workspace.TenantGroups, s.workspace.Payments)
}

func (s *reconciliationMenuService) ReconciliationRevision(context.Context, string, string, string, string) (string, error) {
	return s.fixtureRevision(), nil
}

type reconciliationMenuMessage struct {
	id      int
	text    string
	buttons [][]telegram.InlineButton
}

type reconciliationMenuSender struct {
	t               *testing.T
	messages        []reconciliationMenuMessage
	pdfs            int
	caption         string
	documentButtons string
	expectedPDF     []byte
}

func (s *reconciliationMenuSender) SendProtectedHTMLMessage(ctx context.Context, chatID int64, text, buttons string) (int, error) {
	return s.SendProtectedMessage(ctx, chatID, text, buttons)
}

func (s *reconciliationMenuSender) SendProtectedDocumentWithButtons(ctx context.Context, chatID int64, data []byte, filename, mimeType, caption, buttons string) error {
	s.documentButtons = buttons
	return s.SendProtectedDocument(ctx, chatID, data, filename, mimeType, caption)
}

func (s *reconciliationMenuSender) SendProtectedMessage(_ context.Context, chatID int64, text, buttons string) (int, error) {
	s.t.Helper()
	id := len(s.messages) + 1
	return id, s.record(chatID, id, text, buttons)
}

func (s *reconciliationMenuSender) EditHTMLMessageWithButtons(_ context.Context, chatID int64, messageID int, text, buttons string) error {
	s.t.Helper()
	return s.record(chatID, messageID, text, buttons)
}

func (s *reconciliationMenuSender) EditHTMLCaptionWithButtons(_ context.Context, chatID int64, messageID int, text, buttons string) error {
	s.t.Helper()
	s.caption, s.documentButtons = text, buttons
	return s.record(chatID, messageID, text, buttons)
}

func (s *reconciliationMenuSender) record(chatID int64, id int, text, buttons string) error {
	s.t.Helper()
	if chatID != 42 {
		s.t.Fatalf("unexpected chat %d", chatID)
	}
	keyboard, err := telegram.ParseButtons(buttons)
	if err != nil {
		s.t.Fatalf("invalid Telegram buttons %q: %v", buttons, err)
	}
	s.messages = append(s.messages, reconciliationMenuMessage{id, text, keyboard})
	return nil
}

func (s *reconciliationMenuSender) SendProtectedDocument(_ context.Context, chatID int64, data []byte, filename, mimeType, caption string) error {
	s.t.Helper()
	expected := s.expectedPDF
	if expected == nil {
		expected = []byte("%PDF-synthetic")
	}
	if chatID != 42 || !slices.Equal(data, expected) || filename != "reconciliation.pdf" || mimeType != "application/pdf" {
		s.t.Fatalf("unexpected PDF delivery to %d, filename %q, mime %q", chatID, filename, mimeType)
	}
	s.pdfs++
	s.caption = caption
	return nil
}

func (s *reconciliationMenuSender) button(label string) (string, int) {
	s.t.Helper()
	if len(s.messages) == 0 {
		s.t.Fatal("expected a Telegram message")
	}
	msg := s.messages[len(s.messages)-1]
	for _, row := range msg.buttons {
		for _, button := range row {
			if strings.Contains(button.Text, label) {
				return button.CallbackData, msg.id
			}
		}
	}
	s.t.Fatalf("button %q missing in %q with keyboard %#v", label, msg.text, msg.buttons)
	return "", 0
}

func dispatchReconciliationMenu(t *testing.T, bot *Telegram, text string, callback bool, messageID int) {
	t.Helper()
	msg := telegram.InboundMessage{ChatID: 42, UserID: 42, ChatType: "private", Text: text, Callback: callback, MessageID: messageID}
	if err := bot.Dispatch(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
}

func pressReconciliationMenu(t *testing.T, bot *Telegram, sender *reconciliationMenuSender, label string) {
	t.Helper()
	data, id := sender.button(label)
	dispatchReconciliationMenu(t, bot, data, true, id)
}

func (s *reconciliationMenuSender) assertLabels(want ...string) {
	s.t.Helper()
	var got []string
	for _, row := range s.messages[len(s.messages)-1].buttons {
		for _, button := range row {
			got = append(got, button.Text)
		}
	}
	if !slices.Equal(got, want) {
		s.t.Fatalf("picker labels %q, want %q", got, want)
	}
}

const reconciliationTestGroupID = "group:orbit-test"

func reconciliationGroupWorkspace() business.Workspace {
	workspace := assistantFixture()
	workspace.Counterparties = append(workspace.Counterparties, business.CounterpartyView{
		Counterparty: business.Counterparty{ID: "gamma", Name: "Гамма"},
	})
	workspace.TenantGroups = []business.TenantGroup{{ID: reconciliationTestGroupID, Name: "Орбита", CounterpartyIDs: []string{"alpha", "beta"}}}
	return workspace
}

func TestReconciliationGroupMenuOnlyGeneratesTheConfirmedScope(t *testing.T) {
	for _, test := range []struct{ button, id, name string }{
		{"Все договоры", reconciliationTestGroupID, "Все договоры · Орбита"},
		{"Бета", "beta", "Бета"},
	} {
		t.Run(test.button, func(t *testing.T) {
			service := &reconciliationMenuService{workspace: reconciliationGroupWorkspace()}
			sender := &reconciliationMenuSender{t: t}
			bot := NewTelegram("workspace-owner", 42, func(context.Context) bool { return true }, sender, service, nil)

			dispatchReconciliationMenu(t, bot, "reconciliation", true, 100)
			sender.assertLabels("Орбита", "Гамма", "Отмена")
			old, pickerID := sender.button("Орбита")
			dispatchReconciliationMenu(t, bot, old, true, pickerID)
			sender.assertLabels("Все договоры", "Альфа", "Бета", "Назад", "Отмена")
			pressReconciliationMenu(t, bot, sender, test.button)
			pressReconciliationMenu(t, bot, sender, "Назад")
			sender.assertLabels("Все договоры", "Альфа", "Бета", "Назад", "Отмена")
			pressReconciliationMenu(t, bot, sender, "Назад")
			sender.assertLabels("Орбита", "Гамма", "Отмена")
			pressReconciliationMenu(t, bot, sender, "Орбита")
			choice, samePickerID := sender.button(test.button)
			if samePickerID != pickerID {
				t.Fatal("group picker should edit the protected message")
			}
			dispatchReconciliationMenu(t, bot, old, true, pickerID)
			if !strings.Contains(sender.messages[len(sender.messages)-1].text, "устарела") {
				t.Fatal("old top-level button was accepted in the nested picker")
			}
			dispatchReconciliationMenu(t, bot, choice, true, samePickerID)
			pressReconciliationMenu(t, bot, sender, "Свой период")
			dispatchReconciliationMenu(t, bot, "2026-09-01 2026-10-31", false, 101)
			if len(service.generated) != 0 || sender.pdfs != 0 {
				t.Fatal("PDF generated before confirmation")
			}
			preview := sender.messages[len(sender.messages)-1].text
			if preview != "<b>Акт сверки · PDF без подписи</b>\n\n"+test.name+"\n01.09.2026 — 31.10.2026 включительно" {
				t.Fatalf("unexpected reconciliation scope or period: %q", preview)
			}
			// Membership order may change between workspace reads.
			slices.Reverse(service.workspace.TenantGroups[0].CounterpartyIDs)
			pressReconciliationMenu(t, bot, sender, "Сформировать PDF")
			want := [4]string{"workspace-owner", test.id, "2026-09-01", "2026-10-31"}
			if len(service.generated) != 1 || service.generated[0] != want || sender.pdfs != 1 {
				t.Fatalf("generated %#v, sent %d PDF(s), wanted one generation %#v", service.generated, sender.pdfs, want)
			}
		})
	}
}

func TestReconciliationGroupMenuRejectsChangedScope(t *testing.T) {
	for _, test := range []struct {
		name, choice string
		beforePeriod bool
		groups       []business.TenantGroup
	}{
		{name: "removed group before preview", choice: "Все договоры", beforePeriod: true},
		{
			name: "replaced member before confirming group", choice: "Все договоры",
			groups: []business.TenantGroup{{ID: reconciliationTestGroupID, Name: "Орбита", CounterpartyIDs: []string{"alpha", "gamma"}}},
		},
		{
			name: "selected payer moved to another group", choice: "Альфа",
			groups: []business.TenantGroup{
				{ID: reconciliationTestGroupID, Name: "Орбита", CounterpartyIDs: []string{"beta"}},
				{ID: "group:other-test", Name: "Созвездие", CounterpartyIDs: []string{"alpha", "gamma"}},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &reconciliationMenuService{workspace: reconciliationGroupWorkspace()}
			sender := &reconciliationMenuSender{t: t}
			bot := NewTelegram("workspace-owner", 42, func(context.Context) bool { return true }, sender, service, nil)

			dispatchReconciliationMenu(t, bot, "reconciliation", true, 100)
			pressReconciliationMenu(t, bot, sender, "Орбита")
			pressReconciliationMenu(t, bot, sender, test.choice)
			if test.beforePeriod {
				service.workspace.TenantGroups = test.groups
				pressReconciliationMenu(t, bot, sender, "Прошлый месяц")
			} else {
				pressReconciliationMenu(t, bot, sender, "Прошлый месяц")
				service.workspace.TenantGroups = test.groups
				pressReconciliationMenu(t, bot, sender, "Сформировать PDF")
			}
			if len(service.generated) != 0 || sender.pdfs != 0 || bot.pending != nil {
				t.Fatal("stale scope allowed PDF generation")
			}
			if !strings.Contains(sender.messages[len(sender.messages)-1].text, "Состав группы изменился") {
				t.Fatal("stale scope did not prompt the owner to reopen the picker")
			}
		})
	}
}

func TestReconciliationButtonShowsWorkspacePartiesAndDeliversOnlyAfterConfirmation(t *testing.T) {
	service := &reconciliationMenuService{workspace: assistantFixture()}
	service.workspace.Counterparties[0].Name = "ООО «Альфа, К: Бизнес; услуги»"
	sender := &reconciliationMenuSender{t: t}
	// No Assistant is installed here: the entire button flow must work without an LLM.
	bot := NewTelegram("workspace-owner", 42, func(context.Context) bool { return true }, sender, service, nil)

	dispatchReconciliationMenu(t, bot, "/menu", false, 100)
	sender.assertLabels("Расчёты", "Акт сверки", "Счёт", "Акт услуг", "Обсудить договор")
	pressReconciliationMenu(t, bot, sender, "Акт сверки")
	sender.button("Бета")
	pressReconciliationMenu(t, bot, sender, "Альфа")
	pressReconciliationMenu(t, bot, sender, "Прошлый месяц")
	if len(service.generated) != 0 || sender.pdfs != 0 {
		t.Fatal("PDF generated before confirmation")
	}
	confirm, id := sender.button("Сформировать PDF")
	dispatchReconciliationMenu(t, bot, confirm, true, id)
	dispatchReconciliationMenu(t, bot, confirm, true, id)

	today := time.Now().In(time.FixedZone("MSK", 3*3600))
	first := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, today.Location())
	want := [4]string{"workspace-owner", "alpha", first.AddDate(0, -1, 0).Format(time.DateOnly), first.AddDate(0, 0, -1).Format(time.DateOnly)}
	if len(service.generated) != 1 || service.generated[0] != want || sender.pdfs != 1 {
		t.Fatalf("generated %#v, sent %d PDF(s), wanted one generation %#v", service.generated, sender.pdfs, want)
	}
	if sender.caption != "🟡 Полная банковская выписка не подтверждена." {
		t.Fatalf("owner did not receive the reconciliation warning with the PDF: %q", sender.caption)
	}
	if len(service.reads) == 0 {
		t.Fatal("no scoped lookup")
	}
	for _, read := range service.reads {
		if read[0] != "workspace-owner" {
			t.Fatalf("read for wrong owner: %#v", read)
		}
	}
}

func TestReconciliationMenuValidatesCustomRangeAndAllowsCancellation(t *testing.T) {
	service := &reconciliationMenuService{workspace: assistantFixture()}
	sender := &reconciliationMenuSender{t: t}
	bot := NewTelegram("workspace-owner", 42, func(context.Context) bool { return true }, sender, service, nil)

	dispatchReconciliationMenu(t, bot, "reconciliation", true, 100)
	pressReconciliationMenu(t, bot, sender, "Бета")
	pressReconciliationMenu(t, bot, sender, "Назад")
	pressReconciliationMenu(t, bot, sender, "Бета")
	pressReconciliationMenu(t, bot, sender, "Свой период")
	dispatchReconciliationMenu(t, bot, "2026-10-31 2026-09-01", false, 101)
	if len(service.generated) != 0 {
		t.Fatal("invalid range generated a PDF")
	}
	if got := sender.messages[len(sender.messages)-1].text; !strings.Contains(got, "🟡 Дата начала позже даты окончания.\nНапример, ") {
		t.Fatalf("missing correction and date example: %q", got)
	}
	dispatchReconciliationMenu(t, bot, "2026-09-01 2026-10-31", false, 102)
	confirm, id := sender.button("Сформировать PDF")
	pressReconciliationMenu(t, bot, sender, "Отмена")
	dispatchReconciliationMenu(t, bot, confirm, true, id)
	if len(service.generated) != 0 || sender.pdfs != 0 {
		t.Fatal("cancelled confirmation generated a PDF")
	}
}

func TestReconciliationMenuPagesCounterpartiesAndRejectsOldButtons(t *testing.T) {
	service := &reconciliationMenuService{}
	for i := 1; i <= 9; i++ {
		service.workspace.Counterparties = append(service.workspace.Counterparties, business.CounterpartyView{
			Counterparty: business.Counterparty{ID: fmt.Sprintf("party-%d", i), Name: fmt.Sprintf("Контрагент %02d", i)},
		})
	}
	sender := &reconciliationMenuSender{t: t}
	bot := NewTelegram("workspace-owner", 42, func(context.Context) bool { return true }, sender, service, nil)
	dispatchReconciliationMenu(t, bot, "reconciliation", true, 100)
	old, pickerID := sender.button("Контрагент 01")
	pressReconciliationMenu(t, bot, sender, "Следующие")
	last, samePickerID := sender.button("Контрагент 09")
	if pickerID != samePickerID {
		t.Fatal("paging should edit the picker message")
	}
	dispatchReconciliationMenu(t, bot, old, true, pickerID)
	dispatchReconciliationMenu(t, bot, last, true, pickerID)
	pressReconciliationMenu(t, bot, sender, "Прошлый месяц")
	pressReconciliationMenu(t, bot, sender, "Сформировать PDF")
	if len(service.generated) != 1 || service.generated[0][1] != "party-9" {
		t.Fatalf("wanted a PDF only for the current page selection, got %#v", service.generated)
	}
}

func TestBalanceButtonUsesWholeLedgerWithoutAModel(t *testing.T) {
	w := assistantFixture()
	w.Summary.UnallocatedMinor, w.Summary.AdvanceMinor = 2050, 2000
	w.Bank = business.Bank{Connected: true, CoverageStart: "2026-09-01", CoverageEnd: "2026-09-30"}
	service := &reconciliationMenuService{workspace: w}
	sender := &reconciliationMenuSender{t: t}
	bot := NewTelegram("workspace-owner", 42, func(context.Context) bool { return true }, sender, service, nil)
	dispatchReconciliationMenu(t, bot, "/menu", false, 1)
	pressReconciliationMenu(t, bot, sender, "Расчёты")
	if len(service.reads) != 1 || service.reads[0] != [3]string{"workspace-owner", "all", ""} || len(sender.messages) != 2 {
		t.Fatal("balance button must read the owner's all-period ledger once")
	}
	card := sender.messages[1]
	sender.assertLabels("По арендаторам", "Подробнее", "Меню")
	if card.text != "Остаток по счетам\n<b>113,45\u00a0₽</b>\n\n🟡 Не распределено 0,50\u00a0₽" {
		t.Fatalf("unexpected balance card %q", card.text)
	}
	pressReconciliationMenu(t, bot, sender, "Подробнее")
	sender.assertLabels("Назад", "Меню")
	text := sender.messages[2].text
	for _, want := range []string{"все периоды", "Остаток <b>113,45\u00a0₽</b>", "Зачтено 10\u00a0₽", "Начислено 123,45\u00a0₽", "Аванс 20\u00a0₽", "Не распределено 0,50\u00a0₽", "Выписка устарела"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in %q", want, text)
		}
	}
	if sender.messages[2].id != card.id || strings.Contains(text, "fixture-private") {
		t.Fatalf("misleading status or private data in %q", text)
	}
	pressReconciliationMenu(t, bot, sender, "Назад")
	if got := sender.messages[3]; got.id != card.id || got.text != card.text {
		t.Fatalf("unexpected card after returning %q", got.text)
	}
}
