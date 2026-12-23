package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const defaultJWTSecret = "change-me-in-production-use-long-random-string-at-least-32-chars"

type LookupEnv func(string) (string, bool)

type Config struct {
	Environment string
	HTTP        HTTP
	Postgres    Postgres
	Redis       Redis
	JWT         JWT
	Session     Session
	Auth        Auth
	CORS        CORS
	Telegram    Telegram
	VPNTelegram VPNTelegram
	OpenRouter  OpenRouter
	WireGuard   WireGuard
	RCNet       RCNet
}

type HTTP struct {
	Address string
}

type Postgres struct {
	Host     string
	Port     int
	Database string
	User     string
	Password string
}

func (p Postgres) URL() string {
	u := &url.URL{
		Scheme: "postgres",
		Host:   net.JoinHostPort(p.Host, strconv.Itoa(p.Port)),
		Path:   p.Database,
	}
	u.User = url.UserPassword(p.User, p.Password)
	q := u.Query()
	q.Set("sslmode", "disable")
	u.RawQuery = q.Encode()
	return u.String()
}

type Redis struct {
	Host string
	Port int
}

func (r Redis) Address() string {
	return net.JoinHostPort(r.Host, strconv.Itoa(r.Port))
}

type JWT struct {
	Secret     string
	Expiration time.Duration
}

type Session struct {
	RedisKeyPrefix        string
	UserSessionsKeyPrefix string
	RefreshKeyPrefix      string
	UserRefreshKeyPrefix  string
	RefreshTTL            time.Duration
	RefreshCookieName     string
	RefreshCookieSecure   bool
}

type Auth struct {
	BootstrapAdmin BootstrapAdmin
}

type BootstrapAdmin struct {
	Enabled  bool
	Username string
	Password string
	Email    string
}

type CORS struct {
	AllowedOrigins []string
}

type Telegram struct {
	Enabled         bool
	PollingEnabled  bool
	BotToken        string
	FileUploadToken string
	AllowedUserIDs  []int64
}

type VPNTelegram struct {
	Enabled        bool
	PollingEnabled bool
	BotToken       string
	AdminUserIDs   []int64
	RelayID        string
	PremiumHost    string
	LegacyHost     string
}

type OpenRouter struct {
	APIKey      string
	BaseURL     string
	HTTPReferer string
	AppTitle    string
	Proxy       HTTPProxy
}

type HTTPProxy struct {
	Enabled bool
	Host    string
	Port    int
}

type WireGuard struct {
	CredentialsEncryptionKey string
}

type RCNet struct {
	URL   string
	Token string
}

func Load(lookup LookupEnv) (Config, error) {
	if lookup == nil {
		return Config{}, errors.New("environment lookup is nil")
	}

	get := func(key, fallback string) string {
		if value, ok := lookup(key); ok {
			return value
		}
		return fallback
	}
	getInt := func(key string, fallback int) (int, error) {
		raw := strings.TrimSpace(get(key, strconv.Itoa(fallback)))
		value, err := strconv.Atoi(raw)
		if err != nil || value <= 0 || value > 65535 {
			return 0, fmt.Errorf("%s must be an integer between 1 and 65535", key)
		}
		return value, nil
	}
	getBool := func(key string, fallback bool) (bool, error) {
		raw := strings.TrimSpace(get(key, strconv.FormatBool(fallback)))
		value, err := strconv.ParseBool(raw)
		if err != nil {
			return false, fmt.Errorf("%s must be true or false", key)
		}
		return value, nil
	}
	environment := strings.ToLower(strings.TrimSpace(get("MYUTILS_ENV", "development")))

	serverPort, err := getInt("SERVER_PORT", 8080)
	if err != nil {
		return Config{}, err
	}
	postgresPort, err := getInt("POSTGRES_PORT", 5432)
	if err != nil {
		return Config{}, err
	}
	redisPort, err := getInt("REDIS_PORT", 6379)
	if err != nil {
		return Config{}, err
	}
	proxyPort, err := getInt("OPENROUTER_PROXY_PORT", 8888)
	if err != nil {
		return Config{}, err
	}
	expirationHours, err := strconv.ParseInt(strings.TrimSpace(get("MYUTILS_JWT_EXPIRATION_HOURS", "24")), 10, 64)
	if err != nil || expirationHours <= 0 {
		return Config{}, errors.New("MYUTILS_JWT_EXPIRATION_HOURS must be a positive integer")
	}
	refreshDays, err := strconv.ParseInt(strings.TrimSpace(get("MYUTILS_REFRESH_SESSION_DAYS", "30")), 10, 64)
	if err != nil || refreshDays <= 0 {
		return Config{}, errors.New("MYUTILS_REFRESH_SESSION_DAYS must be a positive integer")
	}
	refreshCookieSecure, err := getBool("MYUTILS_REFRESH_COOKIE_SECURE", environment == "production")
	if err != nil {
		return Config{}, err
	}
	telegramEnabled, err := getBool("MYUTILS_TELEGRAM_ENABLED", false)
	if err != nil {
		return Config{}, err
	}
	pollingEnabled, err := getBool("MYUTILS_TELEGRAM_POLLING_ENABLED", true)
	if err != nil {
		return Config{}, err
	}
	vpnTelegramEnabled, err := getBool("MYUTILS_VPN_TELEGRAM_ENABLED", false)
	if err != nil {
		return Config{}, err
	}
	vpnTelegramPollingEnabled, err := getBool("MYUTILS_VPN_TELEGRAM_POLLING_ENABLED", true)
	if err != nil {
		return Config{}, err
	}
	proxyEnabled, err := getBool("OPENROUTER_PROXY_ENABLED", false)
	if err != nil {
		return Config{}, err
	}
	bootstrapEnabled, err := getBool("MYUTILS_BOOTSTRAP_ADMIN_ENABLED", true)
	if err != nil {
		return Config{}, err
	}

	rcnetURL := strings.TrimSpace(get("RCNET_URL", ""))
	rcnetToken := strings.TrimSpace(get("RCNET_TOKEN", ""))
	if rcnetURL != "" {
		if tokenFile := strings.TrimSpace(get("RCNET_TOKEN_FILE", "")); tokenFile != "" {
			contents, readErr := os.ReadFile(tokenFile)
			if readErr != nil {
				return Config{}, fmt.Errorf("read RCNET_TOKEN_FILE: %w", readErr)
			}
			rcnetToken = strings.TrimSpace(string(contents))
		}
	}

	cfg := Config{
		Environment: environment,
		HTTP:        HTTP{Address: ":" + strconv.Itoa(serverPort)},
		Postgres: Postgres{
			Host:     strings.TrimSpace(get("POSTGRES_HOST", "localhost")),
			Port:     postgresPort,
			Database: strings.TrimSpace(get("POSTGRES_DB", "myutils")),
			User:     strings.TrimSpace(get("POSTGRES_USER", "myutils")),
			Password: get("POSTGRES_PASSWORD", "myutils"),
		},
		Redis: Redis{
			Host: strings.TrimSpace(get("REDIS_HOST", "localhost")),
			Port: redisPort,
		},
		JWT: JWT{
			Secret:     get("MYUTILS_JWT_SECRET", defaultJWTSecret),
			Expiration: time.Duration(expirationHours) * time.Hour,
		},
		Session: Session{
			RedisKeyPrefix:        get("MYUTILS_SESSION_REDIS_KEY_PREFIX", "myutils:session:"),
			UserSessionsKeyPrefix: get("MYUTILS_SESSION_USER_SESSIONS_KEY_PREFIX", "myutils:user-sessions:"),
			RefreshKeyPrefix:      get("MYUTILS_REFRESH_REDIS_KEY_PREFIX", "myutils:refresh:"),
			UserRefreshKeyPrefix:  get("MYUTILS_USER_REFRESH_REDIS_KEY_PREFIX", "myutils:user-refresh-sessions:"),
			RefreshTTL:            time.Duration(refreshDays) * 24 * time.Hour,
			RefreshCookieName:     strings.TrimSpace(get("MYUTILS_REFRESH_COOKIE_NAME", "myutils_refresh_session")),
			RefreshCookieSecure:   refreshCookieSecure,
		},
		Auth: Auth{BootstrapAdmin: BootstrapAdmin{
			Enabled:  bootstrapEnabled,
			Username: strings.TrimSpace(get("MYUTILS_BOOTSTRAP_ADMIN_USERNAME", "freedeeml")),
			Password: get("MYUTILS_BOOTSTRAP_ADMIN_PASSWORD", "admin"),
			Email:    strings.ToLower(strings.TrimSpace(get("MYUTILS_BOOTSTRAP_ADMIN_EMAIL", "freedeeml@local.invalid"))),
		}},
		CORS: CORS{AllowedOrigins: splitNonEmpty(get("MYUTILS_CORS_ALLOWED_ORIGINS", "http://localhost:5173,http://localhost:4173,http://127.0.0.1:5173"))},
		Telegram: Telegram{
			Enabled:         telegramEnabled,
			PollingEnabled:  pollingEnabled,
			BotToken:        get("TELEGRAM_BOT_TOKEN", ""),
			FileUploadToken: get("TELEGRAM_FILE_UPLOAD_TOKEN", ""),
			AllowedUserIDs:  parseInt64List(get("TELEGRAM_ALLOWED_USER_IDS", "")),
		},
		VPNTelegram: VPNTelegram{
			Enabled:        vpnTelegramEnabled,
			PollingEnabled: vpnTelegramPollingEnabled,
			BotToken:       get("VPN_TELEGRAM_BOT_TOKEN", ""),
			AdminUserIDs:   parseInt64List(get("VPN_TELEGRAM_ADMIN_USER_IDS", "")),
			RelayID:        strings.TrimSpace(get("VPN_TELEGRAM_RELAY_ID", "")),
			PremiumHost:    strings.TrimSuffix(strings.ToLower(strings.TrimSpace(get("VPN_TELEGRAM_PREMIUM_HOST", ""))), "."),
			LegacyHost:     strings.TrimSuffix(strings.ToLower(strings.TrimSpace(get("VPN_TELEGRAM_LEGACY_HOST", ""))), "."),
		},
		OpenRouter: OpenRouter{
			APIKey:      get("OPENROUTER_API_KEY", ""),
			BaseURL:     strings.TrimRight(get("OPENROUTER_BASE_URL", "https://openrouter.ai/api/v1"), "/"),
			HTTPReferer: get("OPENROUTER_HTTP_REFERER", "https://github.com/alexey-va/my-utils"),
			AppTitle:    get("OPENROUTER_APP_TITLE", "my-utils-workout-bot"),
			Proxy: HTTPProxy{
				Enabled: proxyEnabled,
				Host:    strings.TrimSpace(get("OPENROUTER_PROXY_HOST", "")),
				Port:    proxyPort,
			},
		},
		WireGuard: WireGuard{CredentialsEncryptionKey: get("WIREGUARD_CREDENTIALS_ENCRYPTION_KEY", "")},
		RCNet:     RCNet{URL: rcnetURL, Token: rcnetToken},
	}

	if err := cfg.validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c Config) validate() error {
	if c.Postgres.Host == "" || c.Postgres.Database == "" || c.Postgres.User == "" {
		return errors.New("PostgreSQL host, database and user must not be blank")
	}
	if c.Redis.Host == "" {
		return errors.New("Redis host must not be blank")
	}
	if c.Session.RefreshCookieName == "" {
		return errors.New("MYUTILS_REFRESH_COOKIE_NAME must not be blank")
	}
	if len(c.JWT.Secret) < 32 {
		return errors.New("MYUTILS_JWT_SECRET must contain at least 32 bytes")
	}
	if c.Environment == "production" && c.JWT.Secret == defaultJWTSecret {
		return errors.New("MYUTILS_JWT_SECRET must be explicitly configured in production")
	}
	if c.Telegram.Enabled && strings.TrimSpace(c.Telegram.BotToken) == "" {
		return errors.New("TELEGRAM_BOT_TOKEN is required when Telegram is enabled")
	}
	if c.VPNTelegram.Enabled {
		if strings.TrimSpace(c.VPNTelegram.BotToken) == "" {
			return errors.New("VPN_TELEGRAM_BOT_TOKEN is required when VPN Telegram is enabled")
		}
		if len(c.VPNTelegram.AdminUserIDs) == 0 {
			return errors.New("VPN_TELEGRAM_ADMIN_USER_IDS is required when VPN Telegram is enabled")
		}
		if strings.TrimSpace(c.VPNTelegram.RelayID) == "" {
			return errors.New("VPN_TELEGRAM_RELAY_ID is required when VPN Telegram is enabled")
		}
		if host, alias := c.VPNTelegram.PremiumHost, c.VPNTelegram.LegacyHost; host != "" || alias != "" {
			if host == "" || alias == "" || host == alias || strings.ContainsAny(host+alias, " /:\r\n\t") {
				return errors.New("VPN_TELEGRAM_PREMIUM_HOST and VPN_TELEGRAM_LEGACY_HOST must be distinct hostnames")
			}
		}
		if strings.TrimSpace(c.VPNTelegram.BotToken) == strings.TrimSpace(c.Telegram.BotToken) && c.Telegram.Enabled {
			return errors.New("VPN_TELEGRAM_BOT_TOKEN must be different from TELEGRAM_BOT_TOKEN")
		}
	}
	if c.OpenRouter.Proxy.Enabled && c.OpenRouter.Proxy.Host == "" {
		return errors.New("OPENROUTER_PROXY_HOST is required when the proxy is enabled")
	}
	if c.RCNet.URL != "" {
		parsed, err := url.Parse(c.RCNet.URL)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.Opaque != "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (!strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https")) {
			return errors.New("RCNET_URL must be an absolute HTTP(S) URL without credentials, query or fragment")
		}
		if c.RCNet.Token == "" {
			return errors.New("RCNET_TOKEN or RCNET_TOKEN_FILE is required when RCNET_URL is configured")
		}
	}
	return nil
}

func splitNonEmpty(raw string) []string {
	parts := strings.Split(raw, ",")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		if value := strings.TrimSpace(part); value != "" {
			result = append(result, value)
		}
	}
	return result
}

func parseInt64List(raw string) []int64 {
	parts := splitNonEmpty(raw)
	result := make([]int64, 0, len(parts))
	for _, part := range parts {
		value, err := strconv.ParseInt(part, 10, 64)
		if err == nil {
			result = append(result, value)
		}
	}
	return result
}
