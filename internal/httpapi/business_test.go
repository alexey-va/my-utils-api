package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alexey-va/my-utils-api/internal/business"
)

type businessRoutesService struct {
	BusinessService
	owner, period, party, fileID, token, from, to string
	imported                                      business.ImportRequest
	inactive                                      bool
	statusUpdates                                 int
	invoiceID                                     string
	notification                                  *business.InvoiceNotification
	notificationUpdates                           int
}

func (s *businessRoutesService) Workspace(_ context.Context, owner, period, party string) (business.Workspace, error) {
	s.owner, s.period, s.party = owner, period, party
	return business.Workspace{Invoices: []business.InvoiceView{}, Payments: []business.PaymentView{}, Counterparties: []business.CounterpartyView{}, Periods: []string{}}, nil
}
func (s *businessRoutesService) File(_ context.Context, owner, id string) (business.File, error) {
	s.owner, s.fileID = owner, id
	return business.File{Document: business.Document{ID: id, Filename: "Счёт № 1.pdf", MIMEType: "application/pdf"}, Data: []byte("%PDF-synthetic")}, nil
}
func (s *businessRoutesService) ReconciliationPDF(_ context.Context, owner, party, from, to string) (business.File, error) {
	s.owner, s.party, s.from, s.to = owner, party, from, to
	return business.File{Document: business.Document{Filename: "Сводный акт.pdf", MIMEType: "application/pdf"}, Data: []byte("%PDF-synthetic")}, nil
}
func (s *businessRoutesService) Connect(_ context.Context, owner, token string) (business.Bank, error) {
	s.owner, s.token = owner, token
	return business.Bank{Connected: true, AccountCount: 2}, nil
}
func (s *businessRoutesService) Import(_ context.Context, owner string, body business.ImportRequest) (business.ImportResult, error) {
	s.owner, s.imported = owner, body
	return business.ImportResult{InvoiceCount: len(body.Invoices)}, nil
}
func (s *businessRoutesService) SetCounterpartyInactive(_ context.Context, owner, party string, inactive bool) error {
	s.owner, s.party, s.inactive = owner, party, inactive
	s.statusUpdates++
	return nil
}
func (s *businessRoutesService) UpdateInvoiceNotification(_ context.Context, owner, invoiceID string, notification *business.InvoiceNotification) error {
	s.owner, s.invoiceID, s.notification = owner, invoiceID, notification
	s.notificationUpdates++
	return nil
}
func TestBusinessAllRoutesRequireReadyAdmin(t *testing.T) {
	paths := []struct{ method, path string }{{"GET", ""}, {"PUT", "/counterparties/payer-one/status"}, {"POST", "/invoices"}, {"PUT", "/invoices/sample/notification"}, {"DELETE", "/invoices/sample/notification"}, {"GET", "/files/private-id"}, {"GET", "/reconciliation"}, {"POST", "/allocations"}, {"DELETE", "/allocations/private-id"}, {"POST", "/bank/connect"}, {"DELETE", "/bank/connect"}, {"POST", "/bank/sync"}, {"POST", "/import"}}
	for _, route := range paths {
		for _, token := range []string{"", "user", "bootstrap-admin"} {
			t.Run(route.method+route.path+token, func(t *testing.T) {
				router := NewRouter(Dependencies{Auth: fakeAuth{}, Business: &businessRoutesService{}})
				request := httptest.NewRequest(route.method, "/api/admin/business"+route.path, strings.NewReader(`{}`))
				if token != "" {
					request.Header.Set("Authorization", "Bearer "+token)
				}
				response := httptest.NewRecorder()
				router.ServeHTTP(response, request)
				want := http.StatusForbidden
				if token == "" {
					want = http.StatusUnauthorized
				}
				if response.Code != want {
					t.Fatalf("status %d, want %d", response.Code, want)
				}
			})
		}
	}
}

func TestBusinessInvoiceNotificationRoutesScopeToOwner(t *testing.T) {
	service := &businessRoutesService{}
	router := NewRouter(Dependencies{Auth: fakeAuth{}, Business: service})
	const path = "/api/admin/business/invoices/invoice%3Asample/notification?owner=other"
	for _, body := range []string{`{`, `{} {}`, `{"channel":"email","sentAt":"2026-09-01"}`, `{"channel":"email","sentAt":""}`} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, wireGuardAdminRequest(http.MethodPut, path, body))
		if response.Code != http.StatusBadRequest || service.notificationUpdates != 0 {
			t.Fatalf("invalid notification %s = %d, updates %d", body, response.Code, service.notificationUpdates)
		}
	}
	response := httptest.NewRecorder()
	const body = `{"channel":"email","recipient":"example@example.invalid","sentAt":"2026-09-01T12:34:56+03:00","ownerId":"other"}`
	router.ServeHTTP(response, wireGuardAdminRequest(http.MethodPut, path, body))
	if response.Code != http.StatusNoContent || response.Body.Len() != 0 || service.owner != "admin" || service.invoiceID != "invoice:sample" || service.notificationUpdates != 1 {
		t.Fatalf("set notification = %d, %#v", response.Code, service)
	}
	if notification := service.notification; notification == nil || notification.Channel != "email" || notification.Recipient != "example@example.invalid" || notification.SentAt == nil || notification.SentAt.UTC().Hour() != 9 {
		t.Fatalf("set notification payload = %#v", notification)
	}
	response = httptest.NewRecorder()
	router.ServeHTTP(response, wireGuardAdminRequest(http.MethodDelete, "/api/admin/business/invoices/invoice%253Asample/notification", ""))
	if response.Code != http.StatusNoContent || response.Body.Len() != 0 || service.owner != "admin" || service.invoiceID != "invoice%3Asample" || service.notification != nil || service.notificationUpdates != 2 {
		t.Fatalf("clear notification = %d, %#v", response.Code, service)
	}
}

func TestBusinessCounterpartyStatusRequiresBooleanAndScopesOwner(t *testing.T) {
	service := &businessRoutesService{}
	router := NewRouter(Dependencies{Auth: fakeAuth{}, Business: service})
	const path = "/api/admin/business/counterparties/payer%3Aone/status"
	for _, body := range []string{`{}`, `{"inactive":null}`, `{"inactive":"false"}`, `{"inactive":true} {}`} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, wireGuardAdminRequest(http.MethodPut, path, body))
		if response.Code != http.StatusBadRequest || service.statusUpdates != 0 {
			t.Fatalf("invalid status %s = %d, updates %d", body, response.Code, service.statusUpdates)
		}
	}
	for i, test := range []struct {
		path, body, id string
		inactive       bool
	}{
		{path, `{"inactive":true}`, "payer:one", true},
		{"/api/admin/business/counterparties/payer%253Aone/status", `{"inactive":false}`, "payer%3Aone", false},
	} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, wireGuardAdminRequest(http.MethodPut, test.path, test.body))
		if response.Code != http.StatusNoContent || service.owner != "admin" || service.party != test.id || service.inactive != test.inactive || service.statusUpdates != i+1 {
			t.Fatalf("valid status %s = %d %#v", test.body, response.Code, service)
		}
	}
}

func TestBusinessRoutesScopeToAuthenticatedOwnerAndKeepFilesPrivate(t *testing.T) {
	service := &businessRoutesService{}
	router := NewRouter(Dependencies{Auth: fakeAuth{}, Business: service})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, wireGuardAdminRequest(http.MethodGet, "/api/admin/business?period=2026-09&counterpartyId=payer", ""))
	if response.Code != 200 || service.owner != "admin" || service.period != "2026-09" || service.party != "payer" || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("workspace scope = %d %#v", response.Code, service)
	}
	response = httptest.NewRecorder()
	router.ServeHTTP(response, wireGuardAdminRequest(http.MethodGet, "/api/admin/business/files/private-id", ""))
	if response.Code != 200 || service.owner != "admin" || service.fileID != "private-id" || response.Header().Get("Content-Type") != "application/pdf" || !strings.HasPrefix(response.Header().Get("Content-Disposition"), "attachment;") || strings.ContainsAny(response.Header().Get("Content-Disposition"), "\r\n") || response.Header().Get("Cache-Control") != "no-store" || response.Body.String() != "%PDF-synthetic" {
		t.Fatalf("download = %d %v", response.Code, response.Header())
	}
	response = httptest.NewRecorder()
	router.ServeHTTP(response, wireGuardAdminRequest(http.MethodPost, "/api/admin/business/bank/connect", `{"token":"synthetic-private-token"}`))
	if response.Code != 200 || service.token != "synthetic-private-token" || strings.Contains(response.Body.String(), "synthetic-private-token") {
		t.Fatalf("connect = %d %s", response.Code, response.Body.String())
	}
	response = httptest.NewRecorder()
	router.ServeHTTP(response, wireGuardAdminRequest(http.MethodPost, "/api/admin/business/import", `{"seller":{"name":"Продавец"},"counterparties":[],"invoices":[],"documents":[]}`))
	var result business.ImportResult
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || response.Code != 200 || service.owner != "admin" || service.imported.Seller.Name != "Продавец" {
		t.Fatalf("import = %d %s %v", response.Code, response.Body.String(), err)
	}
}
func TestBusinessImportRejectsMalformedOrTrailingJSON(t *testing.T) {
	for _, body := range []string{`{`, `{} {}`, `{"documents":[{"dataBase64":123}]}`} {
		response := httptest.NewRecorder()
		NewRouter(Dependencies{Auth: fakeAuth{}, Business: &businessRoutesService{}}).ServeHTTP(response, wireGuardAdminRequest(http.MethodPost, "/api/admin/business/import", body))
		if response.Code != 400 {
			t.Fatalf("malformed import = %d %s", response.Code, response.Body.String())
		}
	}
}

func TestBusinessReconciliationDownloadUsesOwnerAndRequestedScope(t *testing.T) {
	service := &businessRoutesService{}
	router := NewRouter(Dependencies{Auth: fakeAuth{}, Business: service})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, wireGuardAdminRequest(http.MethodGet, "/api/admin/business/reconciliation?counterpartyId=group%3Atest&from=2026-10-01&to=2026-10-31&owner=other", ""))
	if response.Code != http.StatusOK || service.owner != "admin" || service.party != "group:test" || service.from != "2026-10-01" || service.to != "2026-10-31" {
		t.Fatalf("reconciliation scope = %d, %#v", response.Code, service)
	}
	if response.Body.String() != "%PDF-synthetic" || response.Header().Get("Content-Type") != "application/pdf" || response.Header().Get("Cache-Control") != "no-store" || !strings.HasPrefix(response.Header().Get("Content-Disposition"), "attachment;") {
		t.Fatalf("reconciliation download = %v", response.Header())
	}
}

func TestBusinessFileDecodesEncodedColonID(t *testing.T) {
	service := &businessRoutesService{}
	router := NewRouter(Dependencies{Auth: fakeAuth{}, Business: service})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, wireGuardAdminRequest(http.MethodGet, "/api/admin/business/files/doc%3Abs%3A012345abcdef", ""))
	if response.Code != http.StatusOK || service.fileID != "doc:bs:012345abcdef" || service.owner != "admin" || response.Body.String() != "%PDF-synthetic" {
		t.Fatalf("encoded private download = %d id %q owner %q body %q", response.Code, service.fileID, service.owner, response.Body.String())
	}
}

func TestBusinessFileKeepsMalformedAndUnsafeIDsRejected(t *testing.T) {
	service, err := business.NewService(nil, strings.Repeat("s", 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	router := NewRouter(Dependencies{Auth: fakeAuth{}, Business: service})
	for _, id := range []string{"private%2Fsecret", "private%5Csecret", "private%00secret", "private%0Asecret"} {
		t.Run(id, func(t *testing.T) {
			response := httptest.NewRecorder()
			router.ServeHTTP(response, wireGuardAdminRequest(http.MethodGet, "/api/admin/business/files/"+id, ""))
			if response.Code != http.StatusNotFound {
				t.Fatalf("unsafe id = %d %s", response.Code, response.Body.String())
			}
		})
	}
	response := httptest.NewRecorder()
	request := wireGuardAdminRequest(http.MethodGet, "/api/admin/business/files/invalid", "")
	request.URL.Path = "/api/admin/business/files/invalid%ZZ"
	router.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("malformed escape = %d", response.Code)
	}
}
