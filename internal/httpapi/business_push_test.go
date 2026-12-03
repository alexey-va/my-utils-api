package httpapi

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alexey-va/my-utils-api/internal/businesspush"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestBusinessPushRoutesRequireOwnerAndManageSubscription(t *testing.T) {
	redisClient := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = redisClient.Close() })
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	service, err := businesspush.New(redisClient, base64.RawURLEncoding.EncodeToString(key.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	workspace := &businessRoutesService{}
	router := NewRouter(Dependencies{
		Auth: fakeAuth{}, Business: workspace,
		BusinessPush: BusinessPushConfig{Owner: "admin", Service: service},
	})
	const path = "/api/admin/business/push"
	call := func(handler http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	for token, expected := range map[string]int{"": 401, "user": 403, "bootstrap-admin": 403} {
		got := call(router, http.MethodGet, path, token, "")
		if got.Code != expected {
			t.Fatalf("public key with role %q = %d, want %d", token, got.Code, expected)
		}
	}
	otherOwner := NewRouter(Dependencies{
		Auth: fakeAuth{}, Business: workspace,
		BusinessPush: BusinessPushConfig{Owner: "other", Service: service},
	})
	if got := call(otherOwner, http.MethodGet, path+"?owner=admin", "ready-admin", ""); got.Code != 404 {
		t.Fatalf("other workspace key = %d", got.Code)
	}
	if got := call(router, http.MethodGet, path, "ready-admin", ""); got.Code != 200 ||
		got.Header().Get("Cache-Control") != "no-store" || !strings.Contains(got.Body.String(), service.PublicKey()) {
		t.Fatalf("owner key status = %d", got.Code)
	}
	const subscriptions = path + "/subscriptions"
	if got := call(router, http.MethodPut, subscriptions, "ready-admin", `{"endpoint":"https://localhost/a"}`); got.Code != 400 {
		t.Fatalf("invalid endpoint status = %d", got.Code)
	}
	const endpoint = "https://fcm.googleapis.com/fcm/send/synthetic"
	body, err := json.Marshal(businesspush.Subscription{
		Endpoint: endpoint,
		Keys: businesspush.Keys{
			P256dh: base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
			Auth:   base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{1}, 16)),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := call(router, http.MethodPut, subscriptions, "ready-admin", string(body)); got.Code != 204 ||
		workspace.owner != "admin" || workspace.period != "all" {
		t.Fatalf("owner subscribe status = %d, workspace = %+v", got.Code, workspace)
	}
	if got := call(router, http.MethodDelete, subscriptions, "ready-admin", `{"endpoint":"`+endpoint+`"}`); got.Code != 204 {
		t.Fatalf("owner unsubscribe status = %d", got.Code)
	}
	if devices, err := service.Devices(t.Context(), "admin"); err != nil || len(devices) != 0 {
		t.Fatalf("remaining device count = %d, error = %v", len(devices), err)
	}
}
