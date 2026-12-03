package businesspush

import (
	"context"
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

const (
	markerRetention = 45 * 24 * time.Hour
	pushTTLSeconds  = 24 * 60 * 60
	vapidSubscriber = "https://utils.alexeyav.ru"
)

var (
	ErrInvalidSubscription = errors.New("invalid web push subscription")
	appleHost              = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+push\.apple\.com$`)

	storeRegistration = redis.NewScript(`
if redis.call("HEXISTS", KEYS[1], ARGV[1]) == 1 then
	return 0
end
for i = 5, #ARGV do
	redis.call("ZADD", KEYS[2], ARGV[3], ARGV[i])
end
redis.call("EXPIRE", KEYS[2], ARGV[4])
return redis.call("HSET", KEYS[1], ARGV[1], ARGV[2])
`)
	removeRegistration = redis.NewScript(`
if redis.call("HGET", KEYS[1], ARGV[1]) == ARGV[2] then
	redis.call("HDEL", KEYS[1], ARGV[1])
	return redis.call("DEL", KEYS[2])
end
return 0
`)
)

type Subscription = webpush.Subscription
type Keys = webpush.Keys

type Notification struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

type Device struct {
	ID         string
	Since      string
	endpointID string
}

type registration struct {
	ID           string       `json:"id"`
	Since        string       `json:"since"`
	Subscription Subscription `json:"subscription"`
}

type Service struct {
	redis      redis.UniversalClient
	http       *http.Client
	privateKey string
	publicKey  string
}

func New(client redis.UniversalClient, privateKey string) (*Service, error) {
	raw, err := decodeKey(strings.TrimSpace(privateKey), 32)
	if err != nil {
		return nil, errors.New("invalid web push private key")
	}
	key, err := ecdh.P256().NewPrivateKey(raw)
	if err != nil {
		return nil, errors.New("invalid web push private key")
	}
	return &Service{
		redis: client,
		http: &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		privateKey: base64.RawURLEncoding.EncodeToString(key.Bytes()),
		publicKey:  base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
	}, nil
}

func (s *Service) PublicKey() string { return s.publicKey }

func (s *Service) Subscribe(ctx context.Context, owner string, sub Subscription, since string, knownPaymentIDs []string) error {
	endpoint, err := normalizeEndpoint(sub.Endpoint)
	if err != nil {
		return err
	}
	sub.Endpoint = endpoint
	point, err := decodeKey(sub.Keys.P256dh, 65)
	if err != nil {
		return ErrInvalidSubscription
	}
	if _, err := ecdh.P256().NewPublicKey(point); err != nil {
		return ErrInvalidSubscription
	}
	if _, err := decodeKey(sub.Keys.Auth, 16); err != nil {
		return ErrInvalidSubscription
	}
	if _, err := time.Parse(time.DateOnly, since); err != nil {
		return ErrInvalidSubscription
	}

	entry := registration{ID: uuid.NewString(), Since: since, Subscription: sub}
	data, err := json.Marshal(entry)
	if err != nil {
		return errors.New("encode web push registration")
	}
	args := make([]any, 0, 4+len(knownPaymentIDs))
	args = append(args, digest(endpoint), data, time.Now().Unix(), int64(markerRetention/time.Second))
	for _, paymentID := range knownPaymentIDs {
		args = append(args, digest(paymentID))
	}
	return storeRegistration.Run(ctx, s.redis, []string{devicesKey(owner), paymentsKey(owner, entry.ID)}, args...).Err()
}

func (s *Service) Unsubscribe(ctx context.Context, owner, endpoint string) error {
	endpoint, err := normalizeEndpoint(endpoint)
	if err != nil {
		return err
	}
	return s.redis.HDel(ctx, devicesKey(owner), digest(endpoint)).Err()
}

func (s *Service) Devices(ctx context.Context, owner string) ([]Device, error) {
	entries, err := s.redis.HGetAll(ctx, devicesKey(owner)).Result()
	if err != nil {
		return nil, err
	}
	devices := make([]Device, 0, len(entries))
	for endpointID, raw := range entries {
		var entry registration
		if err := json.Unmarshal([]byte(raw), &entry); err != nil {
			return nil, errors.New("decode web push registration")
		}
		devices = append(devices, Device{ID: entry.ID, Since: entry.Since, endpointID: endpointID})
	}
	return devices, nil
}

// NotifyPayment assumes the owner's polling lease serializes delivery attempts.
func (s *Service) NotifyPayment(ctx context.Context, owner string, device Device, paymentID string, notice Notification) error {
	key := devicesKey(owner)
	raw, err := s.redis.HGet(ctx, key, device.endpointID).Result()
	if errors.Is(err, redis.Nil) {
		return nil
	}
	if err != nil {
		return err
	}
	var entry registration
	if err := json.Unmarshal([]byte(raw), &entry); err != nil {
		return errors.New("decode web push registration")
	}
	if entry.ID != device.ID {
		return nil
	}
	checkpoint := paymentsKey(owner, device.ID)
	tag := digest(paymentID)
	markedAt, err := s.redis.ZScore(ctx, checkpoint, tag).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return err
	}
	if err == nil && markedAt > float64(time.Now().Add(-markerRetention).Unix()) {
		return nil
	}

	status, err := s.send(ctx, entry.Subscription, tag, notice)
	if err != nil {
		return err
	}
	if status != http.StatusNotFound && status != http.StatusGone && (status < 200 || status >= 300) {
		return fmt.Errorf("web push service returned HTTP %d", status)
	}
	// Give the provider acknowledgement a chance to persist even if polling stops.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if status == http.StatusNotFound || status == http.StatusGone {
		return removeRegistration.Run(saveCtx, s.redis, []string{key, checkpoint}, device.endpointID, raw).Err()
	}
	now := time.Now()
	_, err = s.redis.TxPipelined(saveCtx, func(pipe redis.Pipeliner) error {
		pipe.ZAdd(saveCtx, checkpoint, redis.Z{Score: float64(now.Unix()), Member: tag})
		pipe.ZRemRangeByScore(saveCtx, checkpoint, "-inf", strconv.FormatInt(now.Add(-markerRetention).Unix(), 10))
		pipe.Expire(saveCtx, checkpoint, markerRetention)
		return nil
	})
	return err
}

func (s *Service) send(ctx context.Context, sub Subscription, tag string, notice Notification) (int, error) {
	endpoint, err := normalizeEndpoint(sub.Endpoint)
	if err != nil {
		return 0, err
	}
	sub.Endpoint = endpoint
	payload, err := json.Marshal(struct {
		Notification
		Tag string `json:"tag"`
	}{Notification: notice, Tag: tag})
	if err != nil {
		return 0, errors.New("encode web push notification")
	}
	resp, err := webpush.SendNotificationWithContext(ctx, payload, &sub, &webpush.Options{
		HTTPClient: s.http, Subscriber: vapidSubscriber, TTL: pushTTLSeconds, Topic: tag,
		VAPIDPrivateKey: s.privateKey, VAPIDPublicKey: s.publicKey,
	})
	if err != nil {
		// net/http errors can contain the endpoint and its bearer token.
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return 0, fmt.Errorf("send web push: %w", context.DeadlineExceeded)
		}
		return 0, errors.New("send web push request failed")
	}
	defer resp.Body.Close()
	return resp.StatusCode, nil
}

func normalizeEndpoint(endpoint string) (string, error) {
	if len(endpoint) > 2048 || strings.Contains(endpoint, "#") {
		return "", ErrInvalidSubscription
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" {
		return "", ErrInvalidSubscription
	}
	host := strings.ToLower(u.Hostname())
	authority := strings.ToLower(u.Host)
	if authority != host && authority != host+":443" {
		return "", ErrInvalidSubscription
	}
	if host != "fcm.googleapis.com" && (len(host) > 253 || !appleHost.MatchString(host)) {
		return "", ErrInvalidSubscription
	}
	u.Host = host
	return u.String(), nil
}

func decodeKey(value string, size int) ([]byte, error) {
	encoding := base64.URLEncoding.Strict()
	if len(value) == base64.RawURLEncoding.EncodedLen(size) {
		encoding = base64.RawURLEncoding.Strict()
	} else if len(value) != base64.URLEncoding.EncodedLen(size) {
		return nil, ErrInvalidSubscription
	}
	key, err := encoding.DecodeString(value)
	if err != nil || len(key) != size {
		return nil, ErrInvalidSubscription
	}
	return key, nil
}

func devicesKey(owner string) string { return "myutils:business-push:{" + owner + "}:devices" }

func paymentsKey(owner, deviceID string) string { return devicesKey(owner) + ":payments:" + deviceID }

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	// A Web Push Topic can contain at most 32 base64url characters.
	return base64.RawURLEncoding.EncodeToString(sum[:24])
}
