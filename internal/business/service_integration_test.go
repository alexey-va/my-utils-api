package business

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexey-va/my-utils-api/internal/workout"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testService(t *testing.T, bank *BankClient) (*Service, string) {
	t.Helper()
	databaseURL := os.Getenv("TEST_POSTGRES_URL")
	if databaseURL == "" {
		t.Skip("TEST_POSTGRES_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	owner := uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO users(id,email,password_hash,username,role) VALUES($1::uuid,$2,'unused',$3,'ADMIN')`, owner, owner+"@business-test.invalid", "business-"+owner); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1::uuid`, owner); err != nil {
			t.Error(err)
		}
	})
	service, err := NewService(pool, strings.Repeat("synthetic-secret-", 3), bank)
	if err != nil {
		t.Fatal(err)
	}
	service.now = func() time.Time { return time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC) }
	return service, owner
}
func importFixture() ImportRequest {
	current := fixtureInvoice("current", "2026-09", true)
	current.Documents = []Document{{ID: "original-file", Kind: "invoice"}}
	old := fixtureInvoice("archived", "2026-09", false)
	old.Documents = []Document{{ID: "same-file-other-id", Kind: "invoice"}}
	data := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4\nsynthetic original document\n%%EOF"))
	return ImportRequest{Seller: fixtureSeller(), Counterparties: []Counterparty{fixtureParty()}, Invoices: []Invoice{current, old}, Payments: []Payment{{ID: "payment-1", Date: "2026-10-02", AmountMinor: 6000, Currency: "RUB", CounterpartyID: "payer-one", PayerINN: "7701234567"}, {ID: "payment-2", Date: "2026-10-03", AmountMinor: 5000, Currency: "RUB", CounterpartyID: "payer-one", PayerINN: "7701234567"}}, Documents: []ImportDocument{{ID: "original-file", Filename: "исходный счёт.pdf", MIMEType: "application/pdf", DataBase64: data}, {ID: "same-file-other-id", Filename: "копия.pdf", MIMEType: "application/pdf", DataBase64: data}}}
}
func requireStatus(t *testing.T, err error, status int) {
	t.Helper()
	var domain *workout.Error
	if !errors.As(err, &domain) || domain.Status != status {
		t.Fatalf("error = %v, want status %d", err, status)
	}
}

func TestBusinessImportMonthlyActOnCumulativeInvoice(t *testing.T) {
	const monthlyPDF = "%PDF-1.4\nsynthetic monthly act\n%%EOF"
	s, owner := testService(t, nil)
	ctx := context.Background()
	s.now = func() time.Time { return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC) }
	var reference Document
	if err := json.Unmarshal([]byte(`{"id":"monthly-act","kind":"act","actPeriod":"2026-11"}`), &reference); err != nil {
		t.Fatal(err)
	}
	monthlyActImport := func() ImportRequest {
		request := importFixture()
		request.Invoices[0].PeriodEnd = "2026-11-30"
		request.Documents = append(request.Documents, ImportDocument{
			ID: "monthly-act", Filename: "act.pdf", MIMEType: "application/pdf",
			DataBase64: base64.StdEncoding.EncodeToString([]byte(monthlyPDF)),
		})
		request.Invoices[0].Documents = append(request.Invoices[0].Documents, reference)
		return request
	}
	request := monthlyActImport()
	initial, err := s.Import(ctx, owner, request)
	if err != nil {
		t.Fatal(err)
	}
	for _, retry := range []ImportRequest{monthlyActImport(), {Invoices: request.Invoices}} {
		if result, err := s.Import(ctx, owner, retry); err != nil || result != initial {
			t.Fatalf("repeat import = %+v, %v, want %+v", result, err, initial)
		}
	}
	for _, test := range []struct {
		name, kind, month string
	}{
		{"invalid month format", "act", "2026-1"},
		{"month outside service dates", "act", "2026-12"},
		{"month on invoice file", "invoice", "2026-11"},
	} {
		t.Run(test.name, func(t *testing.T) {
			invoice := request.Invoices[0]
			invoice.ID = "invalid"
			invoice.Documents = []Document{{ID: reference.ID, Kind: test.kind, ActPeriod: test.month}}
			_, err := s.Import(ctx, owner, ImportRequest{Invoices: []Invoice{invoice}})
			requireStatus(t, err, http.StatusBadRequest)
		})
	}
	altered := monthlyActImport()
	altered.Invoices[0].Documents[1].ActPeriod = "2026-10"
	_, err = s.Import(ctx, owner, altered)
	requireStatus(t, err, http.StatusConflict)

	view, err := s.Workspace(ctx, owner, "all", "")
	if err != nil {
		t.Fatal(err)
	}
	if view.PreviousPeriod != "2026-11" || len(view.Counterparties) != 1 || view.Counterparties[0].PreviousPeriodDocuments != (PeriodDocuments{Invoice: true, Act: true}) {
		t.Fatalf("previous period %q counterparties = %+v, want November invoice and act", view.PreviousPeriod, view.Counterparties)
	}
	current := view.Invoices[0]
	if !current.IsCurrent || current.Period != "2026-09" || len(current.Documents) != 2 || current.Documents[1].ActPeriod != "2026-11" {
		t.Fatalf("current invoice period and attachments = %q %+v", current.Period, current.Documents)
	}
	monthlyAct, err := s.ServiceActPDF(ctx, owner, current.ID, "2026-11")
	if err != nil || monthlyAct.Document != current.Documents[1] || string(monthlyAct.Data) != monthlyPDF {
		t.Fatalf("monthly act download = %+v, %v", monthlyAct.Document, err)
	}
	_, err = s.ServiceActPDF(ctx, owner, current.ID, "2026-10")
	requireStatus(t, err, http.StatusNotFound)
	act, err := s.ServiceActPDF(ctx, owner, current.ID, current.Period)
	if err != nil || !act.GeneratedServiceAct || act.ID == reference.ID {
		t.Fatalf("act for original invoice period = %+v, %v", act.Document, err)
	}
	again, err := s.ServiceActPDF(ctx, owner, current.ID, current.Period)
	if err != nil || again.ID != act.ID || again.SHA256 != act.SHA256 {
		t.Fatal("the original act must remain available alongside the monthly PDF", err)
	}
}

func TestBusinessImportUpdatesOnlyMonthlyActAttachments(t *testing.T) {
	s, owner := testService(t, nil)
	ctx := context.Background()
	s.now = func() time.Time { return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC) }
	legacy := ImportDocument{
		ID: "legacy-act", Filename: "legacy-act.docx", MIMEType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		DataBase64: base64.StdEncoding.EncodeToString([]byte("PK\x03\x04synthetic legacy act")),
	}
	monthly := ImportDocument{
		ID: "november-act", Filename: "november-act.pdf", MIMEType: "application/pdf",
		DataBase64: base64.StdEncoding.EncodeToString([]byte("%PDF-1.4\nsynthetic November act\n%%EOF")),
	}
	archivedAct := ImportDocument{
		ID: "archive-act", Filename: "archive-act.pdf", MIMEType: "application/pdf",
		DataBase64: base64.StdEncoding.EncodeToString([]byte("%PDF-1.4\nsynthetic archive act\n%%EOF")),
	}
	request := importFixture()
	request.Invoices[0].PeriodEnd = "2026-11-30"
	request.Invoices[0].Documents = append(request.Invoices[0].Documents, Document{ID: legacy.ID, Kind: "act"})
	request.Invoices[1].Documents = append(request.Invoices[1].Documents, Document{ID: archivedAct.ID, Kind: "act"})
	request.Payments[0].AmountMinor = 10000
	request.Documents = append(request.Documents, legacy, archivedAct)
	if _, err := s.Import(ctx, owner, request); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Allocate(ctx, owner, AllocateRequest{InvoiceID: "current", PaymentID: "payment-1", AmountMinor: 10000}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateInvoiceNotification(ctx, owner, "current", &InvoiceNotification{Channel: "email", Recipient: "recipient@example.invalid"}); err != nil {
		t.Fatal(err)
	}
	generated, err := s.ServiceActPDF(ctx, owner, "current", "2026-09")
	if err != nil || !generated.GeneratedServiceAct {
		t.Fatalf("original generated act = %+v, %v", generated.Document, err)
	}

	invoice := request.Invoices[0]
	invoice.Documents[1].ActPeriod = "2026-09"
	invoice.Documents = append(invoice.Documents, Document{ID: monthly.ID, Kind: "act", ActPeriod: "2026-11"})
	amendment := ImportRequest{Invoices: []Invoice{invoice}, Documents: []ImportDocument{monthly}}
	for range 2 {
		result, err := s.Import(ctx, owner, amendment)
		if err != nil || result.InvoiceCount != 2 || result.DocumentCount != 5 {
			t.Fatalf("monthly act import = %+v, %v", result, err)
		}
	}
	changed := invoice
	changed.Number = "different"
	_, err = s.Import(ctx, owner, ImportRequest{Invoices: []Invoice{changed}})
	requireStatus(t, err, http.StatusConflict)
	changed = invoice
	changed.Documents = append(changed.Documents, Document{ID: archivedAct.ID, Kind: "act", ActPeriod: "2026-10"})
	_, err = s.Import(ctx, owner, ImportRequest{Invoices: []Invoice{changed}})
	requireStatus(t, err, http.StatusConflict)
	archived := request.Invoices[1]
	archived.Documents[1].ActPeriod = "2026-09"
	_, err = s.Import(ctx, owner, ImportRequest{Invoices: []Invoice{archived}})
	requireStatus(t, err, http.StatusConflict)

	view, err := s.Workspace(ctx, owner, "all", "")
	if err != nil || len(view.Invoices) != 2 {
		t.Fatalf("workspace invoices = %d, %v", len(view.Invoices), err)
	}
	current := view.Invoices[0]
	if current.Status != "paid" || current.OutstandingMinor != 0 || current.Notification == nil || current.Notification.Recipient != "recipient@example.invalid" {
		t.Fatal("import changed the paid invoice or its notification")
	}
	if current.Number != invoice.Number || len(current.Documents) != 4 || current.Documents[1].ActPeriod != "2026-09" || current.Documents[2] != generated.Document || current.Documents[3].ActPeriod != "2026-11" || len(view.Invoices[1].Documents) != 2 || view.Invoices[1].Documents[1].ActPeriod != "" {
		t.Fatalf("saved current and archived documents = %+v and %+v", current.Documents, view.Invoices[1].Documents)
	}
}

func TestBusinessImportRejectsSharedMonthlyActInEitherOrder(t *testing.T) {
	s, owner := testService(t, nil)
	ctx := context.Background()
	request := importFixture()
	request.Invoices[0].PeriodEnd = "2026-11-30"
	if _, err := s.Import(ctx, owner, request); err != nil {
		t.Fatal(err)
	}
	monthly := ImportDocument{
		ID: "shared-act", Filename: "shared-act.pdf", MIMEType: "application/pdf",
		DataBase64: base64.StdEncoding.EncodeToString([]byte("%PDF-1.4\nsynthetic shared act\n%%EOF")),
	}
	alias := monthly
	alias.ID = "alias-act"
	current := request.Invoices[0]
	current.Documents = append(current.Documents, Document{ID: monthly.ID, Kind: "act", ActPeriod: "2026-11"})
	party := fixtureParty()
	party.ID, party.INN = "payer-two", "7701234570"
	other := fixtureInvoice("other", "2026-11", true)
	other.CounterpartyID = party.ID
	other.Documents = []Document{{ID: alias.ID, Kind: "act", ActPeriod: "2026-11"}}
	for _, test := range []struct {
		name     string
		invoices []Invoice
	}{
		{"updated invoice first", []Invoice{current, other}},
		{"new invoice first", []Invoice{other, current}},
	} {
		t.Run(test.name, func(t *testing.T) {
			for i := range test.invoices {
				test.invoices[i].Documents = slices.Clone(test.invoices[i].Documents)
			}
			_, err := s.Import(ctx, owner, ImportRequest{
				Invoices: test.invoices, Counterparties: []Counterparty{party}, Documents: []ImportDocument{monthly, alias},
			})
			requireStatus(t, err, http.StatusConflict)
			_, err = s.File(ctx, owner, monthly.ID)
			requireStatus(t, err, http.StatusNotFound)
		})
	}
}

func TestBusinessInvoiceNotificationLifecycle(t *testing.T) {
	s, owner := testService(t, nil)
	_, otherOwner := testService(t, nil)
	ctx := context.Background()
	billing := importFixture()
	if _, err := s.Import(ctx, owner, billing); err != nil {
		t.Fatal(err)
	}
	read := func(owner string) (Workspace, map[string]InvoiceView) {
		t.Helper()
		view, err := s.Workspace(ctx, owner, "all", "")
		if err != nil {
			t.Fatal(err)
		}
		invoices := map[string]InvoiceView{}
		for _, invoice := range view.Invoices {
			invoices[invoice.ID] = invoice
		}
		return view, invoices
	}
	before, invoices := read(owner)
	data, err := json.Marshal(invoices["current"])
	if err != nil || !strings.Contains(string(data), `"id":"current"`) || strings.Contains(string(data), `"notification"`) {
		t.Fatalf("unmarked invoice JSON = %s, %v", data, err)
	}
	for _, invalid := range []InvoiceNotification{
		{Channel: "telegram"},
		{Channel: "email"},
		{Channel: "email", Recipient: "Display Name <recipient@example.invalid>"},
		{Channel: "email", Recipient: "not-an-address"},
		{Channel: "other", Recipient: "name\nother"},
		{Channel: "max", Recipient: strings.Repeat("a", 255)},
	} {
		requireStatus(t, s.UpdateInvoiceNotification(ctx, owner, "current", &invalid), http.StatusBadRequest)
	}
	sentAt := time.Date(2026, 9, 1, 12, 34, 56, 0, time.FixedZone("UTC+3", 3*60*60))
	email := InvoiceNotification{Channel: "email", Recipient: " recipient@example.invalid ", SentAt: &sentAt}
	requireStatus(t, s.UpdateInvoiceNotification(ctx, otherOwner, "current", &email), http.StatusNotFound)
	requireStatus(t, s.UpdateInvoiceNotification(ctx, otherOwner, "current", nil), http.StatusNotFound)
	requireStatus(t, s.UpdateInvoiceNotification(ctx, "invalid-owner", "current", &email), http.StatusNotFound)
	requireStatus(t, s.UpdateInvoiceNotification(ctx, owner, "current/other", &email), http.StatusNotFound)
	for range 2 {
		if err := s.UpdateInvoiceNotification(ctx, owner, "current", &email); err != nil {
			t.Fatal(err)
		}
	}
	start := s.now()
	whatsApp := InvoiceNotification{Channel: "whatsapp"}
	if err := s.UpdateInvoiceNotification(ctx, owner, "archived", &whatsApp); err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return start.Add(time.Hour) }
	if err := s.UpdateInvoiceNotification(ctx, owner, "archived", &whatsApp); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Import(ctx, owner, billing); err != nil {
		t.Fatal(err)
	}
	after, invoices := read(owner)
	data, err = json.Marshal(invoices["current"].Notification)
	if err != nil || string(data) != `{"sentAt":"2026-09-01T09:34:56Z","channel":"email","recipient":"recipient@example.invalid"}` {
		t.Fatalf("saved notification = %s, %v", data, err)
	}
	if saved := invoices["archived"].Notification; saved == nil || saved.SentAt == nil || !saved.SentAt.Equal(start) || saved.Channel != "whatsapp" || saved.Recipient != "" {
		t.Fatalf("retry changed the original default timestamp: %#v", saved)
	}
	if before.Summary != after.Summary || len(invoices["current"].Documents) != 1 {
		t.Fatal("notification changed accounting or invoice attachments")
	}
	if _, err := s.Import(ctx, otherOwner, billing); err != nil {
		t.Fatal(err)
	}
	if _, invoices := read(otherOwner); invoices["current"].Notification != nil || invoices["archived"].Notification != nil {
		t.Fatal("another owner saw saved notifications for the same invoice IDs")
	}
	for range 2 {
		if err := s.UpdateInvoiceNotification(ctx, owner, "current", nil); err != nil {
			t.Fatal(err)
		}
	}
	_, invoices = read(owner)
	if invoices["current"].Notification != nil || invoices["archived"].Notification == nil {
		t.Fatal("clear was not scoped to the selected invoice ID")
	}
}

func TestBusinessImportedTenantGroupsPreservePayerIdentity(t *testing.T) {
	service, owner := testService(t, nil)
	_, otherOwner := testService(t, nil)
	ctx := context.Background()
	billing := importFixture()
	second := fixtureParty()
	second.ID, second.INN = "payer-two", "7701234570"
	billing.Counterparties = append(billing.Counterparties, second)
	if _, err := service.Import(ctx, owner, billing); err != nil {
		t.Fatal(err)
	}
	group := TenantGroup{ID: "group:sample", Name: "Пример", Email: "group@example.invalid", CounterpartyIDs: []string{"payer-one", second.ID}}
	importGroup := func(group TenantGroup) error {
		_, err := service.Import(ctx, owner, ImportRequest{TenantGroups: []TenantGroup{group}})
		return err
	}
	if err := importGroup(group); err != nil {
		t.Fatal(err)
	}
	group.Email = "office@example.invalid"
	if err := importGroup(group); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Import(ctx, owner, billing); err != nil {
		t.Fatal(err)
	}
	newInvoice := fixtureInvoice("later-file", "2026-10", true)
	newInvoice.CounterpartyID = second.ID
	if _, err := service.Import(ctx, owner, ImportRequest{Invoices: []Invoice{newInvoice}}); err != nil {
		t.Fatal(err)
	}
	view, err := service.Workspace(ctx, owner, "all", group.ID)
	if err != nil || len(view.TenantGroups) != 1 || view.TenantGroups[0].Email != group.Email || view.Summary.InvoiceCount != 2 || len(view.Invoices) != 3 || len(view.Counterparties) != 2 || view.Invoices[0].CounterpartyID != second.ID {
		t.Fatalf("updated group and original invoice scopes = %#v, %v", view, err)
	}
	legal, err := service.Workspace(ctx, owner, "all", second.ID)
	if err != nil || len(legal.Invoices) != 1 || legal.Invoices[0].ID != newInvoice.ID {
		t.Fatalf("individual payer scope = %#v, %v", legal.Invoices, err)
	}
	file, err := service.ReconciliationPDF(ctx, owner, group.ID, "2026-09-01", "2026-10-31")
	if err != nil || !strings.HasPrefix(file.Filename, "Сводный акт сверки") || file.Size == 0 {
		t.Fatalf("group PDF = %+v, %v", file.Document, err)
	}
	_, err = service.Workspace(ctx, otherOwner, "all", group.ID)
	requireStatus(t, err, http.StatusNotFound)
	_, err = service.ReconciliationPDF(ctx, otherOwner, group.ID, "2026-09-01", "2026-10-31")
	requireStatus(t, err, http.StatusNotFound)
	_, err = service.ReconciliationPDF(ctx, owner, group.ID, "2026-10-31", "2026-09-01")
	requireStatus(t, err, http.StatusBadRequest)

	for _, test := range []struct {
		group TenantGroup
		code  int
	}{
		{TenantGroup{ID: "sample", Name: "Без префикса", CounterpartyIDs: group.CounterpartyIDs}, 400},
		{TenantGroup{ID: "group:new", Name: "Неизвестный", CounterpartyIDs: []string{"other-owner"}}, 400},
		{TenantGroup{ID: group.ID, Name: "Пустая группа"}, 400},
		{TenantGroup{ID: group.ID, Name: "Повтор", CounterpartyIDs: []string{second.ID, second.ID}}, 409},
		{TenantGroup{ID: "group:overlap", Name: "Пересечение", CounterpartyIDs: []string{second.ID}}, 409},
		{TenantGroup{ID: group.ID, Name: "Группа", CounterpartyIDs: group.CounterpartyIDs, Email: "bad-address"}, 400},
	} {
		requireStatus(t, importGroup(test.group), test.code)
	}
	_, err = service.Import(ctx, owner, ImportRequest{TenantGroups: []TenantGroup{group, group}})
	requireStatus(t, err, http.StatusConflict)
	view, err = service.Workspace(ctx, owner, "all", group.ID)
	if err != nil || len(view.TenantGroups) != 1 || view.TenantGroups[0].Email != group.Email || len(view.TenantGroups[0].CounterpartyIDs) != 2 {
		t.Fatalf("failed import changed existing group: %+v, %v", view.TenantGroups, err)
	}
	if err := service.SetCounterpartyInactive(ctx, owner, group.ID, true); err == nil {
		t.Fatal("group accepted as a legal payer")
	}
}

func TestBusinessCounterpartyActivitySurvivesImportAndPeriodScope(t *testing.T) {
	s, owner := testService(t, nil)
	_, otherOwner := testService(t, nil)
	ctx := context.Background()
	// It is already January in Moscow while the UTC date is still in December.
	s.now = func() time.Time { return time.Date(2026, 12, 31, 21, 0, 0, 0, time.UTC) }
	party, otherParty := fixtureParty(), fixtureParty()
	otherParty.ID = "payer-two"
	request := ImportRequest{Seller: fixtureSeller(), Counterparties: []Counterparty{party, otherParty}}
	if _, err := s.Import(ctx, owner, request); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateInvoice(ctx, owner, CreateInvoiceRequest{
		CounterpartyID: party.ID, TemplateID: "rent", Period: "2026-12", IssueDate: "2027-01-01", Items: fixtureItems(),
	}); err != nil {
		t.Fatal(err)
	}
	view, err := s.Workspace(ctx, owner, "all", "")
	if err != nil || len(view.Counterparties) != 2 || view.Counterparties[0].Inactive {
		t.Fatalf("import default activity = %+v, %v", view.Counterparties, err)
	}
	requireStatus(t, s.SetCounterpartyInactive(ctx, otherOwner, party.ID, true), http.StatusNotFound)
	if err := s.SetCounterpartyInactive(ctx, owner, party.ID, true); err != nil {
		t.Fatal(err)
	}
	party.Name += " (обновлённые реквизиты)"
	if _, err := s.Import(ctx, owner, ImportRequest{Counterparties: []Counterparty{party}}); err != nil {
		t.Fatal(err)
	}
	view, err = s.Workspace(ctx, owner, "2026-11", otherParty.ID)
	if err != nil || view.PreviousPeriod != "2026-12" || len(view.Invoices) != 0 || len(view.Counterparties) != 2 {
		t.Fatalf("filtered workspace = %+v, %v", view, err)
	}
	if got := view.Counterparties[0]; !got.Inactive || got.Name != party.Name || got.PreviousPeriodDocuments != (PeriodDocuments{Invoice: true}) {
		t.Fatalf("counterparty after reimport = %+v", got)
	}
	if err := s.SetCounterpartyInactive(ctx, owner, party.ID, false); err != nil {
		t.Fatal(err)
	}
	view, err = s.Workspace(ctx, owner, "all", "")
	if err != nil || len(view.Counterparties) != 2 || view.Counterparties[0].Inactive || len(view.Invoices) != 1 {
		t.Fatalf("reactivated counterparty and its history = %+v, %v", view, err)
	}
}

func TestBusinessImportIsolationIdempotencyAndAllocationTransactions(t *testing.T) {
	s, owner := testService(t, nil)
	ctx := context.Background()
	request := importFixture()
	result, err := s.Import(ctx, owner, request)
	if err != nil {
		t.Fatal(err)
	}
	if result.InvoiceCount != 2 || result.DocumentCount != 1 || result.PaymentCount != 2 {
		t.Fatalf("import = %#v", result)
	}
	allocation, err := s.Allocate(ctx, owner, AllocateRequest{InvoiceID: "current", PaymentID: "payment-1", AmountMinor: 6000})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Import(ctx, owner, importFixture()); err != nil {
		t.Fatalf("idempotent re-import: %v", err)
	}
	v, err := s.Workspace(ctx, owner, "2026-09", "")
	if err != nil {
		t.Fatal(err)
	}
	if v.Summary.InvoicedMinor != 10000 || v.Summary.PaidMinor != 6000 || v.Summary.ReceivedMinor != 0 || v.Summary.InvoiceCount != 1 || v.Summary.PartialInvoiceCount != 1 {
		t.Fatalf("summary = %#v", v.Summary)
	}
	_, err = s.Allocate(ctx, owner, AllocateRequest{InvoiceID: "current", PaymentID: "payment-2", AmountMinor: 4001})
	requireStatus(t, err, 409)
	_, err = s.Allocate(ctx, owner, AllocateRequest{InvoiceID: "current", PaymentID: "payment-1", AmountMinor: 1})
	requireStatus(t, err, 409)
	_, err = s.Allocate(ctx, owner, AllocateRequest{InvoiceID: "archived", PaymentID: "payment-2", AmountMinor: 1})
	requireStatus(t, err, 409)
	second, err := s.Allocate(ctx, owner, AllocateRequest{InvoiceID: "current", PaymentID: "payment-2", AmountMinor: 4000})
	if err != nil {
		t.Fatal(err)
	}
	v, _ = s.Workspace(ctx, owner, "all", "")
	if v.Summary.PaidMinor != 10000 || v.Summary.UnallocatedMinor != 1000 {
		t.Fatalf("multiple allocations = %#v", v.Summary)
	}
	if err := s.ReverseAllocation(ctx, owner, allocation.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.ReverseAllocation(ctx, owner, second.ID); err != nil {
		t.Fatal(err)
	}
	v, _ = s.Workspace(ctx, owner, "all", "")
	if v.Summary.PaidMinor != 0 || v.Summary.OutstandingMinor != 10000 || v.Invoices[0].Status != "unreviewed" {
		t.Fatalf("reversal = %#v", v.Summary)
	}
	other, otherOwner := testService(t, nil)
	otherView, err := other.Workspace(ctx, otherOwner, "all", "")
	if err != nil || len(otherView.Invoices) != 0 {
		t.Fatalf("other workspace = %#v, %v", otherView, err)
	}
	_, err = other.File(ctx, otherOwner, "original-file")
	requireStatus(t, err, 404)
	_, err = other.Allocate(ctx, otherOwner, AllocateRequest{InvoiceID: "current", PaymentID: "payment-1", AmountMinor: 1})
	requireStatus(t, err, 404)
	file, err := s.File(ctx, owner, "original-file")
	if err != nil || file.Size == 0 || file.SHA256 == "" {
		t.Fatalf("private file = %#v, %v", file.Document, err)
	}
	bad := importFixture()
	bad.Invoices[0].ID = "rollback-invoice"
	bad.Invoices[0].Documents[0].ID = "missing-file"
	bad.Documents = []ImportDocument{{ID: "rollback-file", Filename: "new.pdf", MIMEType: "application/pdf", DataBase64: base64.StdEncoding.EncodeToString([]byte("%PDF-1.4\ndifferent\n%%EOF"))}}
	_, err = s.Import(ctx, owner, bad)
	requireStatus(t, err, 400)
	_, err = s.File(ctx, owner, "rollback-file")
	requireStatus(t, err, 404)
	duplicate := importFixture()
	duplicate.Invoices = []Invoice{fixtureInvoice("second-current", "2026-09", true)}
	duplicate.Documents = nil
	_, err = s.Import(ctx, owner, duplicate)
	requireStatus(t, err, 409)
}
func TestBusinessLocalCreationIsAtomicAndAvailableForPerson(t *testing.T) {
	s, owner := testService(t, nil)
	ctx := context.Background()
	request := importFixture()
	request.Invoices = nil
	request.Payments = nil
	request.Documents = nil
	request.Counterparties[0].EntityType = "person"
	request.Counterparties[0].INN = ""
	if _, err := s.Import(ctx, owner, request); err != nil {
		t.Fatal(err)
	}
	create := CreateInvoiceRequest{CounterpartyID: "payer-one", TemplateID: "rent", Period: "2026-11", IssueDate: "2026-11-03", Items: fixtureItems()}
	var success, duplicates atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.CreateInvoice(ctx, owner, create)
			if err == nil {
				success.Add(1)
			} else {
				var domain *workout.Error
				if errors.As(err, &domain) && domain.Status == 409 {
					duplicates.Add(1)
				} else {
					t.Errorf("create: %v", err)
				}
			}
		}()
	}
	wg.Wait()
	if success.Load() != 1 || duplicates.Load() != 1 {
		t.Fatalf("concurrent creates = success %d duplicate %d", success.Load(), duplicates.Load())
	}
	v, err := s.Workspace(ctx, owner, "all", "")
	if err != nil || v.Summary.InvoiceCount != 1 || v.Invoices[0].Number != "1" || len(v.Invoices[0].Documents) != 1 || v.Bank.Connected {
		t.Fatalf("local result = %#v, %v", v, err)
	}
	create.Period = "2026-12"
	create.Provider = "tochka"
	_, err = s.CreateInvoice(ctx, owner, create)
	requireStatus(t, err, 400)
}
func TestBusinessBankWriteUncertaintyBlocksRetryBut403AllowsLocal(t *testing.T) {
	for _, mode := range []string{"unknown", "rejected"} {
		t.Run(mode, func(t *testing.T) {
			var writes atomic.Int32
			bank := testBankClient(t, func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet {
					return bankResponse(200, accountsJSON), nil
				}
				writes.Add(1)
				if mode == "rejected" {
					return bankResponse(403, `{"message":"synthetic private upstream body"}`), nil
				}
				return nil, errors.New("synthetic response lost")
			})
			s, owner := testService(t, bank)
			ctx := context.Background()
			request := importFixture()
			request.Invoices = nil
			request.Payments = nil
			request.Documents = nil
			if _, err := s.Import(ctx, owner, request); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Connect(ctx, owner, "synthetic-token"); err != nil {
				t.Fatal(err)
			}
			var data, nonce, snapshot []byte
			if err := s.pool.QueryRow(ctx, `SELECT bank_token_ciphertext,bank_token_nonce,snapshot FROM business_workspaces WHERE owner_id=$1::uuid`, owner).Scan(&data, &nonce, &snapshot); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), "synthetic-token") || strings.Contains(string(snapshot), "synthetic-token") {
				t.Fatal("token leaked at rest")
			}
			create := CreateInvoiceRequest{CounterpartyID: "payer-one", TemplateID: "rent", Period: "2026-11", IssueDate: "2026-11-03", Items: fixtureItems(), Provider: "tochka"}
			created, err := s.CreateInvoice(ctx, owner, create)
			if mode == "unknown" {
				if err != nil || created.ProviderState != "unknown" {
					t.Fatalf("uncertain create = %#v %v", created, err)
				}
				_, err = s.CreateInvoice(ctx, owner, create)
				requireStatus(t, err, 409)
				create.Provider = "local"
				_, err = s.CreateInvoice(ctx, owner, create)
				requireStatus(t, err, 409)
			} else {
				requireStatus(t, err, 400)
				create.Provider = "local"
				local, err := s.CreateInvoice(ctx, owner, create)
				if err != nil || !local.IsCurrent || local.Provider != "local" {
					t.Fatalf("local after 403 = %#v %v", local, err)
				}
			}
			if writes.Load() != 1 {
				t.Fatalf("bank POST retried %d times", writes.Load())
			}
			if err := s.Disconnect(ctx, owner); err != nil {
				t.Fatal(err)
			}
			view, _ := s.Workspace(ctx, owner, "all", "")
			if view.Bank.Connected || len(view.Invoices) == 0 {
				t.Fatal("disconnect erased history or retained connection")
			}
			if _, err := s.loadToken(ctx, owner); err == nil {
				t.Fatal("disconnect retained token")
			}
		})
	}
}
func TestBusinessBankSyncDeduplicatesAndDoesNotUndoReversal(t *testing.T) {
	bank := testBankClient(t, func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/accounts"):
			return bankResponse(200, accountsJSON), nil
		case r.Method == http.MethodPost:
			return bankResponse(200, `{"Data":{"Statement":{"accountId":"40817810802000000008/044525104","statementId":"statement","status":"Created"}}}`), nil
		default:
			return bankResponse(200, `{"Data":{"Statement":[{"accountId":"40817810802000000008/044525104","statementId":"statement","status":"Ready","startDateTime":"2026-09-01","endDateTime":"2026-09-30","Transaction":[{"transactionId":"credit","creditDebitIndicator":"Credit","status":"Booked","documentProcessDate":"2026-09-02","description":"Оплата по счёту № 17 от 01.09.2026","Amount":{"amount":100,"currency":"RUB"},"DebtorParty":{"inn":"7701234567","name":"Тестовый плательщик"}}]}]},"Meta":{"totalPages":1}}`), nil
		}
	})
	s, owner := testService(t, bank)
	ctx := context.Background()
	request := importFixture()
	request.Payments = nil
	if _, err := s.Import(ctx, owner, request); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Connect(ctx, owner, "synthetic-token"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sync(ctx, owner, "2026-09-01", "2026-09-30"); err != nil {
		t.Fatal(err)
	}
	v, _ := s.Workspace(ctx, owner, "all", "")
	if len(v.Payments) != 1 || !v.Payments[0].BankConfirmed || len(v.Payments[0].Allocations) != 1 || !v.Summary.ReconciliationComplete {
		t.Fatalf("first sync = %#v", v.Summary)
	}
	if err := s.ReverseAllocation(ctx, owner, v.Payments[0].Allocations[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sync(ctx, owner, "2026-09-01", "2026-09-30"); err != nil {
		t.Fatal(err)
	}
	v, _ = s.Workspace(ctx, owner, "all", "")
	if len(v.Payments) != 1 || v.Summary.PaidMinor != 0 || v.Summary.UnallocatedMinor != 10000 {
		t.Fatalf("repeat sync undid reversal = %#v", v.Summary)
	}
	encoded, _ := json.Marshal(v)
	if strings.Contains(string(encoded), "synthetic-token") {
		t.Fatal("token leaked to client")
	}
}

func TestImportedPaymentCannotClaimLiveBankConfirmation(t *testing.T) {
	s, owner := testService(t, nil)
	ctx := context.Background()
	request := importFixture()
	request.Payments[0].Source = "tochka"
	request.Payments[0].BankConfirmed = true
	if _, err := s.Import(ctx, owner, request); err != nil {
		t.Fatal(err)
	}
	workspace, err := s.Workspace(ctx, owner, "all", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, payment := range workspace.Payments {
		if payment.BankConfirmed {
			t.Fatalf("imported payment %q reported as verified by the bank", payment.ID)
		}
	}
}

func TestBusinessPartialBankFailureDoesNotClaimCoverage(t *testing.T) {
	bank := testBankClient(t, func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/accounts") {
			return bankResponse(200, `{"Data":{"Account":[{"accountId":"40817810802000000008/044525104","customerCode":"300000092","status":"Enabled","currency":"RUB","accountType":"Business"},{"accountId":"40817810802000000009/044525104","customerCode":"300000092","status":"Enabled","currency":"RUB","accountType":"Business"}]},"Meta":{"totalPages":1}}`), nil
		}
		if r.Method == http.MethodPost {
			var body struct {
				Data struct {
					Statement struct {
						AccountID string `json:"accountId"`
					} `json:"Statement"`
				} `json:"Data"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			return bankResponse(200, `{"Data":{"Statement":{"accountId":"`+body.Data.Statement.AccountID+`","statementId":"statement","status":"Created"}}}`), nil
		}
		if strings.Contains(r.URL.Path, secondAccount) {
			return bankResponse(500, `private bank response must not leak`), nil
		}
		return bankResponse(200, `{"Data":{"Statement":[{"accountId":"40817810802000000008/044525104","statementId":"statement","status":"Ready","startDateTime":"2026-09-01","endDateTime":"2026-09-30","Transaction":[{"transactionId":"partial-credit","creditDebitIndicator":"Credit","status":"Booked","documentProcessDate":"2026-09-02","Amount":{"amount":100,"currency":"RUB"},"DebtorParty":{"inn":"7701234567"}}]}]},"Meta":{"totalPages":1}}`), nil
	})
	s, owner := testService(t, bank)
	ctx := context.Background()
	request := importFixture()
	request.Payments = nil
	request.Bank = &Bank{CoverageStart: "2026-08-01", CoverageEnd: "2026-08-31", AccountCount: 2}
	request.Invoices[1].PeriodEnd = "2026-12-31"
	if _, err := s.Connect(ctx, owner, "synthetic-token"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Import(ctx, owner, request); err != nil {
		t.Fatal(err)
	}
	_, err := s.Sync(ctx, owner, "2026-09-01", "2026-09-30")
	requireStatus(t, err, 502)
	v, err := s.Workspace(ctx, owner, "all", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Payments) != 0 || v.Bank.CoverageStart != "2026-08-01" || v.Bank.CoverageEnd != "2026-08-31" || v.Bank.LastSyncedAt != "" || v.Bank.Error == "" || v.Summary.ReconciliationComplete {
		t.Fatalf("partial bank read changed ledger = %#v %#v", v.Summary, v.Bank)
	}
	for _, invoice := range v.Invoices {
		if invoice.DueDate != "" {
			t.Fatal("an absent source deadline was invented")
		}
		if invoice.ID == "archived" && invoice.PeriodEnd != "2026-12-31" {
			t.Fatal("cumulative historical period was lost")
		}
	}
}

func TestBusinessBankReconnectInvalidatesCoverageButPreservesHistory(t *testing.T) {
	for _, replacement := range []string{"additional account", "different account same count"} {
		t.Run(replacement, func(t *testing.T) {
			const firstAccount = "40817810802000000008/044525104"
			accountIDs := []string{firstAccount}
			bank := testBankClient(t, func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/accounts") {
					if r.Header.Get("Authorization") == "Bearer rejected-token" {
						return bankResponse(403, `{"message":"private bank rejection"}`), nil
					}
					var response struct {
						Data struct {
							Accounts []BankAccount `json:"Account"`
						} `json:"Data"`
						Meta bankMeta `json:"Meta"`
					}
					for _, id := range accountIDs {
						response.Data.Accounts = append(response.Data.Accounts, BankAccount{ID: id, CustomerCode: "300000092", Status: "Enabled", Currency: "RUB", Type: "Business"})
					}
					response.Meta.TotalPages = 1
					data, err := json.Marshal(response)
					if err != nil {
						t.Fatal(err)
					}
					return bankResponse(200, string(data)), nil
				}
				if r.Method == http.MethodPost {
					var body struct {
						Data struct {
							Statement struct {
								AccountID string `json:"accountId"`
							} `json:"Statement"`
						} `json:"Data"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Fatal(err)
					}
					return bankResponse(200, `{"Data":{"Statement":{"accountId":"`+body.Data.Statement.AccountID+`","statementId":"statement","status":"Created"}}}`), nil
				}
				id := secondAccount
				if strings.Contains(r.URL.Path, firstAccount) {
					id = firstAccount
				}
				statement := bankStatement{AccountID: id, ID: "statement", Status: "Ready", From: "2026-09-01", To: "2026-09-30", Transactions: []bankTransaction{}}
				if id == firstAccount {
					credit := bankTransaction{ID: "credit", Direction: "Credit", Status: "Booked", Date: "2026-09-02", Description: "Оплата по счёту № 17 от 01.09.2026"}
					credit.Amount.Amount = json.RawMessage(`100`)
					credit.Amount.Currency = "RUB"
					credit.Debtor.INN = "7701234567"
					credit.Debtor.Name = "Тестовый плательщик"
					statement.Transactions = append(statement.Transactions, credit)
				}
				var response struct {
					Data struct {
						Statements []bankStatement `json:"Statement"`
					} `json:"Data"`
					Meta bankMeta `json:"Meta"`
				}
				response.Data.Statements = []bankStatement{statement}
				response.Meta.TotalPages = 1
				data, err := json.Marshal(response)
				if err != nil {
					t.Fatal(err)
				}
				return bankResponse(200, string(data)), nil
			})
			s, owner := testService(t, bank)
			ctx := context.Background()
			request := importFixture()
			request.Payments = nil
			if _, err := s.Import(ctx, owner, request); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Connect(ctx, owner, "initial-token"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Sync(ctx, owner, "2026-09-01", "2026-09-30"); err != nil {
				t.Fatal(err)
			}
			before, err := s.Workspace(ctx, owner, "all", "")
			if err != nil {
				t.Fatal(err)
			}
			if !before.Summary.ReconciliationComplete || len(before.Payments) != 1 || len(before.Payments[0].Allocations) != 1 || before.Bank.LastSyncedAt == "" {
				t.Fatalf("initial scope = %#v %#v", before.Summary, before.Bank)
			}
			if _, err := s.Connect(ctx, owner, "rejected-token"); err == nil {
				t.Fatal("failed connection unexpectedly succeeded")
			}
			unchanged, err := s.Workspace(ctx, owner, "all", "")
			if err != nil {
				t.Fatal(err)
			}
			if unchanged.Bank != before.Bank || unchanged.Summary != before.Summary {
				t.Fatal("failed connection invalidated the established scope")
			}
			if token, err := s.loadToken(ctx, owner); err != nil || token != "initial-token" {
				t.Fatalf("failed connection changed credential: %v", err)
			}
			accountIDs = []string{firstAccount, secondAccount}
			if replacement == "different account same count" {
				accountIDs = []string{secondAccount}
			}
			connected, err := s.Connect(ctx, owner, "replacement-token")
			if err != nil {
				t.Fatal(err)
			}
			if connected.CoverageStart != "" || connected.CoverageEnd != "" || connected.LastSyncedAt != "" || connected.AccountCount != len(accountIDs) {
				t.Fatalf("new connection retained old proof: %#v", connected)
			}
			after, err := s.Workspace(ctx, owner, "all", "")
			if err != nil {
				t.Fatal(err)
			}
			if after.Summary.ReconciliationComplete || after.Summary.PaidMinor != before.Summary.PaidMinor || len(after.Payments) != 1 || len(after.Payments[0].Allocations) != 1 {
				t.Fatalf("replacement erased history or retained proof = %#v", after.Summary)
			}
			if _, err := s.Sync(ctx, owner, "2026-09-01", "2026-09-30"); err != nil {
				t.Fatal(err)
			}
			refreshed, err := s.Workspace(ctx, owner, "all", "")
			if err != nil {
				t.Fatal(err)
			}
			if !refreshed.Summary.ReconciliationComplete || len(refreshed.Payments) != 1 || len(refreshed.Payments[0].Allocations) != 1 || refreshed.Bank.AccountCount != len(accountIDs) {
				t.Fatalf("new full scope was not established = %#v %#v", refreshed.Summary, refreshed.Bank)
			}
		})
	}
}

func TestBusinessExistingBankCreditResolvesPayerWithoutReplayingAllocation(t *testing.T) {
	for _, enrichVia := range []string{"sync", "import"} {
		t.Run(enrichVia, func(t *testing.T) {
			bank := testBankClient(t, func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/accounts") {
					return bankResponse(200, accountsJSON), nil
				}
				if r.Method == http.MethodPost {
					return bankResponse(200, `{"Data":{"Statement":{"accountId":"40817810802000000008/044525104","statementId":"statement","status":"Created"}}}`), nil
				}
				return bankResponse(200, `{"Data":{"Statement":[{"accountId":"40817810802000000008/044525104","statementId":"statement","status":"Ready","startDateTime":"2026-09-01","endDateTime":"2026-09-30","Transaction":[{"transactionId":"credit","creditDebitIndicator":"Credit","status":"Booked","documentProcessDate":"2026-09-02","description":"Оплата по счёту № 17 от 01.09.2026","Amount":{"amount":100,"currency":"RUB"},"DebtorParty":{"inn":"7701234567","name":"Тестовый плательщик"}}]}]},"Meta":{"totalPages":1}}`), nil
			})
			s, owner := testService(t, bank)
			ctx := context.Background()
			request := importFixture()
			request.Payments = nil
			request.Counterparties[0].INN = "7700000000"
			if _, err := s.Import(ctx, owner, request); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Connect(ctx, owner, "synthetic-token"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Sync(ctx, owner, "2026-09-01", "2026-09-30"); err != nil {
				t.Fatal(err)
			}
			unknown, err := s.Workspace(ctx, owner, "all", "")
			if err != nil {
				t.Fatal(err)
			}
			if len(unknown.Payments) != 1 || unknown.Payments[0].CounterpartyID != "" {
				t.Fatal("unknown payer was guessed")
			}
			original := unknown.Payments[0].Payment
			allocation, err := s.Allocate(ctx, owner, AllocateRequest{InvoiceID: "current", PaymentID: original.ID, AmountMinor: 10000})
			if err != nil {
				t.Fatal(err)
			}
			if err := s.ReverseAllocation(ctx, owner, allocation.ID); err != nil {
				t.Fatal(err)
			}
			party := fixtureParty()
			party.ID = "newly-known"
			matchingInvoice := fixtureInvoice("known-party-invoice", "2026-09", true)
			matchingInvoice.CounterpartyID = party.ID
			if _, err := s.Import(ctx, owner, ImportRequest{Counterparties: []Counterparty{party}, Invoices: []Invoice{matchingInvoice}}); err != nil {
				t.Fatal(err)
			}
			if enrichVia == "import" {
				enriched := original
				enriched.CounterpartyID = party.ID
				if _, err := s.Import(ctx, owner, ImportRequest{Payments: []Payment{enriched}}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.Sync(ctx, owner, "2026-09-01", "2026-09-30"); err != nil {
				t.Fatalf("existing credit failed after payer discovery: %v", err)
			}
			resolved, err := s.Workspace(ctx, owner, "all", "")
			if err != nil {
				t.Fatal(err)
			}
			if len(resolved.Payments) != 1 || resolved.Payments[0].CounterpartyID != party.ID || len(resolved.Payments[0].Allocations) != 0 || resolved.Summary.PaidMinor != 0 {
				t.Fatalf("credit enrichment duplicated or reallocated payment: %#v", resolved.Payments)
			}
			// Both an old archive without the later association and an incoming
			// derived alternative must preserve the established non-empty link.
			alternative := original
			alternative.CounterpartyID = "payer-one"
			for _, incoming := range []Payment{original, alternative} {
				if _, err := s.Import(ctx, owner, ImportRequest{Payments: []Payment{incoming}}); err != nil {
					t.Fatal(err)
				}
			}
			after, err := s.Workspace(ctx, owner, "all", "")
			if err != nil {
				t.Fatal(err)
			}
			if len(after.Payments) != 1 || after.Payments[0].CounterpartyID != party.ID || len(after.Payments[0].Allocations) != 0 {
				t.Fatal("idempotent import reassigned or reallocated a stored credit")
			}
		})
	}
}

func TestBusinessSyncCoverageDescribesOnlyLatestFullRetrieval(t *testing.T) {
	from, to := "", ""
	bank := testBankClient(t, func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/accounts") {
			return bankResponse(200, accountsJSON), nil
		}
		if r.Method == http.MethodPost {
			var body struct {
				Data struct {
					Statement struct {
						From string `json:"startDateTime"`
						To   string `json:"endDateTime"`
					} `json:"Statement"`
				} `json:"Data"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			from, to = body.Data.Statement.From, body.Data.Statement.To
			return bankResponse(200, `{"Data":{"Statement":{"accountId":"40817810802000000008/044525104","statementId":"statement","status":"Created"}}}`), nil
		}
		statement := bankStatement{AccountID: "40817810802000000008/044525104", ID: "statement", Status: "Ready", From: from, To: to, Transactions: []bankTransaction{}}
		if from == "2026-09-01" {
			credit := bankTransaction{ID: "september-credit", Direction: "Credit", Status: "Booked", Date: "2026-09-02", Description: "Оплата по счёту № 17 от 01.09.2026"}
			credit.Amount.Amount = json.RawMessage(`100`)
			credit.Amount.Currency = "RUB"
			credit.Debtor.INN = "7701234567"
			credit.Debtor.Name = "Тестовый плательщик"
			statement.Transactions = append(statement.Transactions, credit)
		}
		var response struct {
			Data struct {
				Statements []bankStatement `json:"Statement"`
			} `json:"Data"`
			Meta bankMeta `json:"Meta"`
		}
		response.Data.Statements = []bankStatement{statement}
		response.Meta.TotalPages = 1
		data, err := json.Marshal(response)
		if err != nil {
			t.Fatal(err)
		}
		return bankResponse(200, string(data)), nil
	})
	s, owner := testService(t, bank)
	ctx := context.Background()
	request := importFixture()
	request.Payments = nil
	template := request.Counterparties[0].Templates[0]
	template.ID = "second-rent"
	request.Counterparties[0].Templates = append(request.Counterparties[0].Templates, template)
	unpaid := fixtureInvoice("unpaid-september", "2026-09", true)
	unpaid.TemplateID = template.ID
	unpaid.Number = "18"
	request.Invoices = append(request.Invoices, unpaid)
	if _, err := s.Import(ctx, owner, request); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Connect(ctx, owner, "synthetic-token"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sync(ctx, owner, "2026-09-01", "2026-09-30"); err != nil {
		t.Fatal(err)
	}
	before, err := s.Workspace(ctx, owner, "all", "")
	if err != nil {
		t.Fatal(err)
	}
	if !before.Summary.ReconciliationComplete || before.Bank.CoverageStart != "2026-09-01" || before.Bank.CoverageEnd != "2026-09-30" {
		t.Fatalf("first retrieval = %#v %#v", before.Summary, before.Bank)
	}
	if _, err := s.Sync(ctx, owner, "2026-10-01", "2026-10-31"); err != nil {
		t.Fatal(err)
	}
	after, err := s.Workspace(ctx, owner, "all", "")
	if err != nil {
		t.Fatal(err)
	}
	if after.Summary.ReconciliationComplete || after.Bank.CoverageStart != "2026-10-01" || after.Bank.CoverageEnd != "2026-10-31" || len(after.Payments) != 1 || len(after.Payments[0].Allocations) != 1 || after.Summary.PaidMinor != 10000 {
		t.Fatalf("latest retrieval retained old proof or lost history: %#v %#v", after.Summary, after.Bank)
	}
	for _, invoice := range after.Invoices {
		if invoice.ID == unpaid.ID && invoice.Status != "unreviewed" {
			t.Fatalf("old uncovered invoice status = %s", invoice.Status)
		}
	}
}

func TestBotInvoiceRechecksConfirmedTemplateInsideWrite(t *testing.T) {
	s, owner := testService(t, nil)
	ctx := context.Background()
	if _, err := s.Import(ctx, owner, importFixture()); err != nil {
		t.Fatal(err)
	}
	read := func() Workspace {
		t.Helper()
		w, err := s.Workspace(ctx, owner, "all", "")
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	initial := read()
	party := initial.Counterparties[0].Counterparty
	template := party.Templates[0]
	req := CreateInvoiceRequest{CounterpartyID: party.ID, TemplateID: template.ID, Period: "2026-10", IssueDate: "2026-10-01",
		ConfirmedTemplateLabel: template.Label, Basis: &template.Basis, Items: slices.Clone(template.Items)}
	party.Templates[0].Items[0].PriceMinor += 123
	if _, err := s.Import(ctx, owner, ImportRequest{Counterparties: []Counterparty{party}}); err != nil {
		t.Fatal(err)
	}
	_, err := s.CreateInvoice(ctx, owner, req)
	requireStatus(t, err, http.StatusConflict)
	updated := read()
	if len(updated.Invoices) != len(initial.Invoices) {
		t.Fatal("stale confirmation wrote an invoice")
	}
	req.Items = updated.Counterparties[0].Templates[0].Items
	wrongBasis := "Другое основание"
	req.Basis = &wrongBasis
	_, err = s.CreateInvoice(ctx, owner, req)
	requireStatus(t, err, http.StatusConflict)
	req.Basis = &template.Basis
	if err := s.SetCounterpartyInactive(ctx, owner, party.ID, true); err != nil {
		t.Fatal(err)
	}
	_, err = s.CreateInvoice(ctx, owner, req)
	requireStatus(t, err, http.StatusConflict)
	if err := s.SetCounterpartyInactive(ctx, owner, party.ID, false); err != nil {
		t.Fatal(err)
	}
	created, err := s.CreateInvoice(ctx, owner, req)
	if err != nil || created.AmountMinor != 10123 || len(read().Invoices) != len(initial.Invoices)+1 {
		t.Fatalf("freshly confirmed invoice amount = %d, err = %v", created.AmountMinor, err)
	}
}
