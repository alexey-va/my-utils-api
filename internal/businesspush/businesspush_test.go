package businesspush

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestSubscriptionValidation(t *testing.T) {
	service, _, _ := testService(t)
	const apple = "https://web.push.apple.com/token?version=1"
	for _, endpoint := range []string{apple, "https://fcm.googleapis.com/fcm/send/token", "https://region.web.push.apple.com:443/token"} {
		sub, _ := testSubscription(t, endpoint)
		if err := service.Subscribe(t.Context(), "owner", sub, "2026-12-03", nil); err != nil {
			t.Errorf("valid endpoint %q: %v", endpoint, err)
		}
	}
	for _, endpoint := range []string{
		"http://web.push.apple.com/token", "https://web.push.apple.com:8443/token",
		"//fcm.googleapis.com/token", "https:fcm.googleapis.com/token",
		"https://web.push.apple.com.evil.example/token", "https://evilpush.apple.com/token",
		"https://push.apple.com/token", "https://.web.push.apple.com/token",
		"https://fcm.googleapis.com.evil.example/token", "https://user@fcm.googleapis.com/token",
		"https://fcm.googleapis.com@127.0.0.1/token", "https://[fcm.googleapis.com]/token",
		"https://web.push.apple.com/token#", apple + strings.Repeat("a", 2048),
	} {
		if _, err := normalizeEndpoint(endpoint); !errors.Is(err, ErrInvalidSubscription) {
			t.Errorf("endpoint accepted: %.100q", endpoint)
		}
	}

	sub, _ := testSubscription(t, apple)
	for _, keys := range []Keys{
		{P256dh: sub.Keys.P256dh, Auth: strings.Repeat("a", 24)},
		{P256dh: sub.Keys.P256dh, Auth: strings.Repeat("a", 1024)},
		{P256dh: base64.RawURLEncoding.EncodeToString(make([]byte, 65)), Auth: sub.Keys.Auth},
	} {
		if err := service.Subscribe(t.Context(), "owner", Subscription{Endpoint: apple, Keys: keys}, "2026-12-03", nil); !errors.Is(err, ErrInvalidSubscription) {
			t.Errorf("invalid keys accepted: %v", err)
		}
	}
	if _, err := New(service.redis, base64.RawURLEncoding.EncodeToString(make([]byte, 32))); err == nil {
		t.Fatal("accepted an invalid private key scalar")
	}
}

func TestPaymentDeliveryAndCheckpoint(t *testing.T) {
	service, server, privateKey := testService(t)
	ctx := t.Context()
	const owner = "owner"
	sub, clientKey := testSubscription(t, "https://fcm.googleapis.com/fcm/send/token")
	if err := service.Subscribe(ctx, owner, sub, "2026-12-03", []string{"existing"}); err != nil {
		t.Fatal(err)
	}
	device := onlyDevice(t, service, owner)
	retry := sub
	retry.Endpoint = "https://FCM.GOOGLEAPIS.COM:443/fcm/send/token"
	if err := service.Subscribe(ctx, owner, retry, "2026-12-04", []string{"fresh"}); err != nil {
		t.Fatal(err)
	}
	if got := onlyDevice(t, service, owner); got != device || got.Since != "2026-12-03" {
		t.Fatalf("repeat registration changed device: %+v, want %+v", got, device)
	}
	if devices, err := service.Devices(ctx, "other-owner"); len(devices) != 0 || err != nil {
		t.Fatalf("device leaked across owners: %v, %v", devices, err)
	}

	notice := Notification{Title: "Новое поступление", Body: "Аренда"}
	topics := []string{}
	var tag string
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost || req.URL.String() != sub.Endpoint || req.Header.Get("Content-Encoding") != "aes128gcm" ||
			!strings.HasSuffix(req.Header.Get("Authorization"), ", k="+service.PublicKey()) || req.Header.Get("TTL") != "86400" {
			t.Fatal("request lacks expected Web Push headers or endpoint")
		}
		payload := decryptPayload(t, req.Body, sub.Keys.Auth, clientKey)
		var decoded struct {
			Notification
			Tag string `json:"tag"`
		}
		if err := json.Unmarshal(payload, &decoded); err != nil || decoded.Notification != notice {
			t.Fatalf("payload = %q, err = %v", payload, err)
		}
		topic := req.Header.Get("Topic")
		topics = append(topics, topic)
		if len(topic) != 32 || decoded.Tag != topic {
			t.Fatalf("tag %q does not match Topic %q", decoded.Tag, topic)
		}
		if len(topics) == 1 {
			tag = topic
			return response(http.StatusTooManyRequests), nil
		}
		return response(http.StatusCreated), nil
	})
	service.http.Transport = transport
	if err := service.NotifyPayment(ctx, owner, device, "existing", notice); err != nil || len(topics) != 0 {
		t.Fatalf("baseline went to the provider: %v, %v", topics, err)
	}
	if err := service.NotifyPayment(ctx, owner, device, "fresh", notice); err == nil {
		t.Fatal("expected throttled send to fail")
	}
	if err := service.NotifyPayment(ctx, owner, device, "fresh", notice); err != nil {
		t.Fatal(err)
	}
	if len(topics) != 2 || topics[1] != tag {
		t.Fatalf("retry topics = %v", topics)
	}
	if got := server.TTL(paymentsKey(owner, device.ID)); got != markerRetention {
		t.Fatalf("checkpoint TTL = %v, want %v", got, markerRetention)
	}

	restarted, err := New(service.redis, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	restarted.http.Transport = transport
	if err := restarted.NotifyPayment(ctx, owner, onlyDevice(t, restarted, owner), "fresh", notice); err != nil || len(topics) != 2 {
		t.Fatalf("accepted payment retried after restart: %v, %v", topics, err)
	}
	other, _ := testSubscription(t, "https://web.push.apple.com/other-token")
	if err := service.Subscribe(ctx, owner, other, "2026-12-03", nil); err != nil {
		t.Fatal(err)
	}
	devices, err := service.Devices(ctx, owner)
	if err != nil || len(devices) != 2 {
		t.Fatalf("devices = %v, err = %v", devices, err)
	}
	var otherCalls int
	service.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		otherCalls++
		if req.URL.String() != other.Endpoint || req.Header.Get("Topic") != tag {
			t.Fatal("payment acknowledgement on one device affected another")
		}
		return response(http.StatusCreated), nil
	})
	for _, current := range devices {
		if err := service.NotifyPayment(ctx, owner, current, "fresh", notice); err != nil {
			t.Fatal(err)
		}
	}
	if otherCalls != 1 {
		t.Fatalf("payment should reach only the newly registered device, got %d requests", otherCalls)
	}
	if err := service.Unsubscribe(ctx, owner, other.Endpoint); err != nil {
		t.Fatal(err)
	}
	server.FastForward(markerRetention + time.Second)
	if server.Exists(paymentsKey(owner, device.ID)) || onlyDevice(t, restarted, owner) != device {
		t.Fatal("payment checkpoints and active subscriptions must expire independently")
	}
}

func TestExpiredEndpointAndSafeFailures(t *testing.T) {
	service, _, _ := testService(t)
	ctx := t.Context()
	const owner = "owner"
	const secret = "private-endpoint-token"
	sub, _ := testSubscription(t, "https://web.push.apple.com/"+secret)
	subscribe := func() Device {
		t.Helper()
		if err := service.Subscribe(ctx, owner, sub, "2026-12-03", nil); err != nil {
			t.Fatal(err)
		}
		return onlyDevice(t, service, owner)
	}
	device := subscribe()
	var calls int
	service.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		resp := response(http.StatusTemporaryRedirect)
		resp.Header.Set("Location", "https://unexpected.example/"+secret)
		return resp, nil
	})
	notice := Notification{Title: "Новое поступление"}
	if err := service.NotifyPayment(ctx, owner, device, "payment", notice); err == nil || !strings.Contains(err.Error(), "307") || calls != 1 {
		t.Fatalf("redirect was not blocked: %d calls, error %v", calls, err)
	}
	service.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New(secret)
	})
	if err := service.NotifyPayment(ctx, owner, device, "payment", notice); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("request failure exposed the subscription: %v", err)
	}
	service.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		if err := service.Unsubscribe(ctx, owner, sub.Endpoint); err != nil {
			t.Fatal(err)
		}
		subscribe()
		return response(http.StatusGone), nil
	})
	if err := service.NotifyPayment(ctx, owner, device, "payment", notice); err != nil {
		t.Fatal(err)
	}
	replacement := onlyDevice(t, service, owner)
	if replacement.ID == device.ID {
		t.Fatal("re-registration reused the old device")
	}
	service.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return response(http.StatusNotFound), nil
	})
	if err := service.NotifyPayment(ctx, owner, device, "payment", notice); err != nil || calls != 1 {
		t.Fatalf("old device sent to the replacement: %d calls, error %v", calls, err)
	}
	if err := service.NotifyPayment(ctx, owner, replacement, "payment", notice); err != nil || calls != 2 {
		t.Fatalf("unregistered device could not be retired: %d calls, error %v", calls, err)
	}
	if devices, err := service.Devices(ctx, owner); len(devices) != 0 || err != nil {
		t.Fatalf("expired registration not removed: %v, %v", devices, err)
	}
}

func testService(t *testing.T) (*Service, *miniredis.Miniredis, string) {
	t.Helper()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	privateKey, publicKey, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	service, err := New(client, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	if service.PublicKey() != publicKey {
		t.Fatal("public VAPID key does not match private key")
	}
	return service, server, privateKey
}

func testSubscription(t *testing.T, endpoint string) (Subscription, *ecdh.PrivateKey) {
	t.Helper()
	clientKey, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return Subscription{Endpoint: endpoint, Keys: Keys{
		P256dh: base64.RawURLEncoding.EncodeToString(clientKey.PublicKey().Bytes()),
		Auth:   base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef")),
	}}, clientKey
}

func onlyDevice(t *testing.T, service *Service, owner string) Device {
	t.Helper()
	dev, err := service.Devices(t.Context(), owner)
	if err != nil || len(dev) != 1 {
		t.Fatalf("devices = %v, err = %v", dev, err)
	}
	return dev[0]
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

func response(status int) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: http.NoBody}
}

// Read the single RFC 8291 record as a test user agent would.
func decryptPayload(t *testing.T, body io.Reader, auth string, clientKey *ecdh.PrivateKey) []byte {
	t.Helper()
	record, err := io.ReadAll(body)
	if err != nil || len(record) < 21 || len(record) <= 21+int(record[20]) {
		t.Fatalf("invalid encrypted record: size %d, err %v", len(record), err)
	}
	keyEnd := 21 + int(record[20])
	senderKey, err := ecdh.P256().NewPublicKey(record[21:keyEnd])
	if err != nil {
		t.Fatal(err)
	}
	shared, err := clientKey.ECDH(senderKey)
	if err != nil {
		t.Fatal(err)
	}
	derive := func(secret, salt []byte, info string, length int) []byte {
		t.Helper()
		derived, err := hkdf.Key(sha256.New, secret, salt, info, length)
		if err != nil {
			t.Fatal(err)
		}
		return derived
	}
	authSecret, err := base64.RawURLEncoding.DecodeString(auth)
	if err != nil {
		t.Fatal(err)
	}
	ikm := derive(shared, authSecret, "WebPush: info\x00"+string(clientKey.PublicKey().Bytes())+string(senderKey.Bytes()), 32)
	salt := record[:16]
	key := derive(ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	nonce := derive(ikm, salt, "Content-Encoding: nonce\x00", 12)
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := gcm.Open(nil, nonce, record[keyEnd:], nil)
	if err != nil {
		t.Fatal(err)
	}
	plain = bytes.TrimRight(plain, "\x00")
	if len(plain) == 0 || plain[len(plain)-1] != 2 {
		t.Fatal("missing last record delimiter")
	}
	return plain[:len(plain)-1]
}
