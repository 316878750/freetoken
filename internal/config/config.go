// Package config loads and strictly validates runtime configuration.
//
// Every setting is validated before the process starts listening. Weak or
// placeholder secrets, a publicly exposed console in production, or a
// non-PostgreSQL database URL are fatal errors rather than warnings: the
// audit of comparable projects showed default credentials and accidental
// public exposure are the most common cause of takeovers.
package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	EnvDevelopment = "development"
	EnvProduction  = "production"
)

// Config is the fully validated runtime configuration.
type Config struct {
	Env                string
	Addr               string
	ConsoleAddr        string
	ConsoleExpose      bool
	DatabaseURL        string
	MasterKey          []byte
	CookieSecure       bool
	AllowedOrigins     []string
	Region             string
	SessionTTL         time.Duration
	SeedCatalog        bool
	AllowPrivateEgress bool
	// SignupBonusMicro is credited to a new user's wallet on registration
	// (micro-USD). Zero disables the bonus.
	SignupBonusMicro int64
	UpstreamProxy    string
	TrustProxy       bool
	UpstreamTimeout  time.Duration
	MaxBodyBytes     int64
	LogLevel         string
	// PlanPrices maps paid plans (plus/pro/team) to their price in micro-USD
	// per 30 days, used by the self-service order flow.
	PlanPrices map[string]int64
	// WeChat holds WeChat Pay v3 Native QR credentials; Enabled when all
	// required fields are present. WeChat Pay settles in CNY, so USD prices
	// are converted with CNYRateMicro.
	WeChat WeChatConfig
	// Crypto holds the TRC20 USDT/USDC receiving address and pricing.
	Crypto CryptoConfig
	// SMTP configures outgoing account emails (email verification, password
	// reset). Disabled when Host or From is empty.
	SMTP SMTPConfig
	// ConsolePublicURL is the browser-facing base URL used to build links in
	// outgoing emails (e.g. https://console.example.com).
	ConsolePublicURL string
	// AlertWebhookURL receives alert JSON payloads when non-empty.
	AlertWebhookURL string
	// AlertEmails are additional recipients for alert emails (sent through
	// SMTP when configured).
	AlertEmails []string
	// MetricsToken protects /metrics on both planes when non-empty.
	MetricsToken string
	// HealthInterval is how often enabled upstream API keys are probed.
	// Zero disables the background health checker.
	HealthInterval time.Duration
	// AdminRequire2FA rejects admin API calls from administrators who have
	// not enabled TOTP two-factor authentication.
	AdminRequire2FA bool
}

// SMTPConfig is the outgoing mail relay configuration.
type SMTPConfig struct {
	Host string
	Port int
	User string
	Pass string
	From string
	// TLS is one of "starttls" (default), "ssl" (implicit TLS, usually port
	// 465) or "none".
	TLS string
}

// Enabled reports whether outgoing email is configured.
func (s SMTPConfig) Enabled() bool { return s.Host != "" && s.From != "" }

// WeChatConfig is the WeChat Pay v3 Native merchant configuration.
type WeChatConfig struct {
	MchID         string
	AppID         string
	APIV3Key      string
	SerialNo      string
	PrivateKeyPEM string
	NotifyURL     string
	APIBase       string
	// CNYRateMicro is the CNY-per-USD conversion rate used to charge a
	// USD-priced order (micro-CNY per 1 USD, e.g. 7_200_000 = 7.20).
	CNYRateMicro int64
}

// Enabled reports whether WeChat Pay is fully configured.
func (w WeChatConfig) Enabled() bool {
	return w.MchID != "" && w.AppID != "" && len(w.APIV3Key) == 32 && w.SerialNo != "" && w.PrivateKeyPEM != "" && w.NotifyURL != ""
}

// CryptoConfig is the stablecoin receiving configuration (TRC20 on TRON and
// optionally ERC20 on Ethereum).
type CryptoConfig struct {
	Address     string
	RateMicro   int64 // micro-USD per 1 USDT/USDC (e.g. 1_000_000 = 1.00)
	TronGridURL string
	TronAPIKey  string
	// ERC20 (Ethereum) receiving address and explorer API used to verify
	// ERC20 stablecoin transfers.
	ERC20Address string
	ERC20APIURL  string
	ERC20APIKey  string
	// ERC20RPCURL enables native Ethereum JSON-RPC verification (eth_getLogs
	// + eth_blockNumber) without an explorer API key. Defaults to a public RPC
	// endpoint when no ERC20 API key or explicit API URL is configured.
	ERC20RPCURL string
	// Confirmations required before a crypto transfer is settled. 0 disables
	// the confirmation-depth check (intended for local development/tests).
	TRC20Confirmations int
	ERC20Confirmations int
}

// Enabled reports whether TRC20 crypto payment is configured.
func (c CryptoConfig) Enabled() bool {
	return c.Address != "" && c.RateMicro > 0
}

// ERC20Enabled reports whether ERC20 crypto payment is configured.
func (c CryptoConfig) ERC20Enabled() bool {
	return c.ERC20Address != "" && c.RateMicro > 0
}

// DefaultPlanPrices are used when FREETOKEN_PLAN_PRICES is not set (USD).
func DefaultPlanPrices() map[string]int64 {
	return map[string]int64{"plus": 29_000_000, "pro": 99_000_000, "team": 299_000_000}
}

// Getenv is the environment lookup used by LoadFrom.
type Getenv func(string) string

// Load reads configuration from the process environment.
func Load() (*Config, error) {
	return LoadFrom(os.Getenv)
}

// LoadFrom reads configuration from the given lookup function. It is exported
// so tests can exercise every validation branch without touching the process
// environment.
func LoadFrom(getenv Getenv) (*Config, error) {
	cfg := &Config{}

	cfg.Env = strings.ToLower(strings.TrimSpace(getenv("FREETOKEN_ENV")))
	if cfg.Env == "" {
		cfg.Env = EnvProduction
	}
	if cfg.Env != EnvDevelopment && cfg.Env != EnvProduction {
		return nil, fmt.Errorf("FREETOKEN_ENV must be %q or %q, got %q", EnvDevelopment, EnvProduction, cfg.Env)
	}
	production := cfg.Env == EnvProduction

	cfg.Addr = strings.TrimSpace(getenv("FREETOKEN_ADDR"))
	if cfg.Addr == "" {
		cfg.Addr = ":8080"
	}
	if err := validateListenAddr("FREETOKEN_ADDR", cfg.Addr, false); err != nil {
		return nil, err
	}

	cfg.ConsoleAddr = strings.TrimSpace(getenv("FREETOKEN_CONSOLE_ADDR"))
	if cfg.ConsoleAddr == "" {
		cfg.ConsoleAddr = "127.0.0.1:8081"
	}
	if err := validateListenAddr("FREETOKEN_CONSOLE_ADDR", cfg.ConsoleAddr, true); err != nil {
		return nil, err
	}

	cfg.ConsoleExpose = parseBool(getenv("FREETOKEN_CONSOLE_EXPOSE"), false)
	if production && !isLoopbackListen(cfg.ConsoleAddr) && !cfg.ConsoleExpose {
		return nil, fmt.Errorf("FREETOKEN_CONSOLE_ADDR %q is not loopback; set FREETOKEN_CONSOLE_EXPOSE=true only if a private network or reverse proxy protects it", cfg.ConsoleAddr)
	}

	cfg.DatabaseURL = strings.TrimSpace(getenv("FREETOKEN_DATABASE_URL"))
	if cfg.DatabaseURL == "" {
		return nil, errors.New("FREETOKEN_DATABASE_URL is required (postgres://user:pass@host:5432/db?sslmode=require)")
	}
	if err := validateDatabaseURL(cfg.DatabaseURL); err != nil {
		return nil, err
	}

	rawKey := strings.TrimSpace(getenv("FREETOKEN_MASTER_KEY"))
	if rawKey == "" {
		return nil, errors.New("FREETOKEN_MASTER_KEY is required: generate one with `freetoken genkey` (base64, 32 random bytes)")
	}
	key, err := parseMasterKey(rawKey)
	if err != nil {
		return nil, err
	}
	cfg.MasterKey = key

	cookieSecure := parseBool(getenv("FREETOKEN_COOKIE_SECURE"), production)
	if production && !cookieSecure {
		return nil, errors.New("FREETOKEN_COOKIE_SECURE must be true in production (serve the console behind HTTPS)")
	}
	cfg.CookieSecure = cookieSecure

	if raw := strings.TrimSpace(getenv("FREETOKEN_ALLOWED_ORIGINS")); raw != "" {
		for _, item := range strings.Split(raw, ",") {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			u, err := url.Parse(item)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || (u.Path != "" && u.Path != "/") {
				return nil, fmt.Errorf("FREETOKEN_ALLOWED_ORIGINS contains an invalid origin %q", item)
			}
			cfg.AllowedOrigins = append(cfg.AllowedOrigins, u.Scheme+"://"+u.Host)
		}
	}

	cfg.Region = strings.ToLower(strings.TrimSpace(getenv("FREETOKEN_REGION")))
	if cfg.Region == "" {
		cfg.Region = "global"
	}
	if cfg.Region != "global" && cfg.Region != "cn" {
		return nil, fmt.Errorf("FREETOKEN_REGION must be \"global\" or \"cn\", got %q", cfg.Region)
	}

	cfg.SessionTTL = 7 * 24 * time.Hour
	if raw := strings.TrimSpace(getenv("FREETOKEN_SESSION_TTL")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < time.Hour || d > 90*24*time.Hour {
			return nil, fmt.Errorf("FREETOKEN_SESSION_TTL must be a duration between 1h and 2160h, got %q", raw)
		}
		cfg.SessionTTL = d
	}

	cfg.SeedCatalog = parseBool(getenv("FREETOKEN_SEED_CATALOG"), true)

	cfg.AllowPrivateEgress = parseBool(getenv("FREETOKEN_ALLOW_PRIVATE_EGRESS"), false)
	if production && cfg.AllowPrivateEgress {
		return nil, errors.New("FREETOKEN_ALLOW_PRIVATE_EGRESS is only allowed in development")
	}

	// Signup bonus in micro-USD: 0 disables, 1_000_000 = $1.00.
	cfg.SignupBonusMicro = 0
	if raw := strings.TrimSpace(getenv("FREETOKEN_SIGNUP_BONUS_MICRO")); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 || n > 1_000_000_000_000 {
			return nil, fmt.Errorf("FREETOKEN_SIGNUP_BONUS_MICRO must be an integer between 0 and 1000000000000, got %q", raw)
		}
		cfg.SignupBonusMicro = n
	}

	cfg.UpstreamProxy = strings.TrimSpace(getenv("FREETOKEN_UPSTREAM_PROXY"))
	if cfg.UpstreamProxy != "" {
		u, err := url.Parse(cfg.UpstreamProxy)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("FREETOKEN_UPSTREAM_PROXY must be a proxy URL like http://127.0.0.1:7890, got %q", cfg.UpstreamProxy)
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https", "socks5", "socks5h":
		default:
			return nil, fmt.Errorf("FREETOKEN_UPSTREAM_PROXY scheme must be http, https, socks5 or socks5h, got %q", u.Scheme)
		}
	}

	cfg.TrustProxy = parseBool(getenv("FREETOKEN_TRUST_PROXY"), false)

	cfg.UpstreamTimeout = 90 * time.Second
	if raw := strings.TrimSpace(getenv("FREETOKEN_UPSTREAM_TIMEOUT")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < 5*time.Second || d > 10*time.Minute {
			return nil, fmt.Errorf("FREETOKEN_UPSTREAM_TIMEOUT must be a duration between 5s and 10m, got %q", raw)
		}
		cfg.UpstreamTimeout = d
	}

	cfg.MaxBodyBytes = 1 << 20
	if raw := strings.TrimSpace(getenv("FREETOKEN_MAX_BODY_BYTES")); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 4096 || n > 16<<20 {
			return nil, fmt.Errorf("FREETOKEN_MAX_BODY_BYTES must be between 4096 and 16777216, got %q", raw)
		}
		cfg.MaxBodyBytes = n
	}

	cfg.LogLevel = strings.ToLower(strings.TrimSpace(getenv("FREETOKEN_LOG_LEVEL")))
	if cfg.LogLevel == "" {
		cfg.LogLevel = "info"
	}
	if cfg.LogLevel != "debug" && cfg.LogLevel != "info" && cfg.LogLevel != "warn" && cfg.LogLevel != "error" {
		return nil, fmt.Errorf("FREETOKEN_LOG_LEVEL must be debug, info, warn or error, got %q", cfg.LogLevel)
	}

	cfg.PlanPrices = DefaultPlanPrices()
	if raw := strings.TrimSpace(getenv("FREETOKEN_PLAN_PRICES")); raw != "" {
		prices := map[string]int64{}
		for _, item := range strings.Split(raw, ",") {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			plan, amount, ok := strings.Cut(item, "=")
			plan = strings.ToLower(strings.TrimSpace(plan))
			if !ok || (plan != "plus" && plan != "pro" && plan != "team") {
				return nil, fmt.Errorf("FREETOKEN_PLAN_PRICES entries must look like plus=29,pro=99,team=299; got %q", item)
			}
			micro, err := parseAmountMicro(strings.TrimSpace(amount))
			if err != nil || micro <= 0 || micro > 1_000_000_000_000 {
				return nil, fmt.Errorf("FREETOKEN_PLAN_PRICES %s price is invalid: %q", plan, amount)
			}
			prices[plan] = micro
		}
		if len(prices) > 0 {
			cfg.PlanPrices = prices
		}
	}

	cfg.WeChat = WeChatConfig{
		MchID:     strings.TrimSpace(getenv("FREETOKEN_WECHAT_MCHID")),
		AppID:     strings.TrimSpace(getenv("FREETOKEN_WECHAT_APPID")),
		APIV3Key:  strings.TrimSpace(getenv("FREETOKEN_WECHAT_API_V3_KEY")),
		SerialNo:  strings.TrimSpace(getenv("FREETOKEN_WECHAT_SERIAL_NO")),
		NotifyURL: strings.TrimSpace(getenv("FREETOKEN_WECHAT_NOTIFY_URL")),
		APIBase:   strings.TrimSpace(getenv("FREETOKEN_WECHAT_API_BASE")),
	}
	if keyFile := strings.TrimSpace(getenv("FREETOKEN_WECHAT_PRIVATE_KEY_FILE")); keyFile != "" {
		pem, err := os.ReadFile(keyFile)
		if err != nil {
			return nil, fmt.Errorf("FREETOKEN_WECHAT_PRIVATE_KEY_FILE cannot be read: %w", err)
		}
		cfg.WeChat.PrivateKeyPEM = string(pem)
	}
	if cfg.WeChat.APIBase == "" {
		cfg.WeChat.APIBase = "https://api.mch.weixin.qq.com"
	}
	cfg.WeChat.CNYRateMicro = 7_200_000
	if raw := strings.TrimSpace(getenv("FREETOKEN_WECHAT_CNY_RATE")); raw != "" {
		micro, err := parseAmountMicro(raw)
		if err != nil || micro <= 0 || micro > 1_000_000_000_000 {
			return nil, fmt.Errorf("FREETOKEN_WECHAT_CNY_RATE must be a positive CNY per USD price, got %q", raw)
		}
		cfg.WeChat.CNYRateMicro = micro
	}
	wechatAny := cfg.WeChat.MchID != "" || cfg.WeChat.AppID != "" || cfg.WeChat.APIV3Key != "" || cfg.WeChat.SerialNo != "" || cfg.WeChat.PrivateKeyPEM != ""
	if wechatAny && !cfg.WeChat.Enabled() {
		return nil, errors.New("WeChat Pay is partially configured: set FREETOKEN_WECHAT_MCHID, FREETOKEN_WECHAT_APPID, FREETOKEN_WECHAT_SERIAL_NO, FREETOKEN_WECHAT_API_V3_KEY (32 chars), FREETOKEN_WECHAT_PRIVATE_KEY_FILE and FREETOKEN_WECHAT_NOTIFY_URL")
	}

	cfg.Crypto = CryptoConfig{
		Address:            strings.TrimSpace(getenv("FREETOKEN_CRYPTO_ADDRESS")),
		TronGridURL:        strings.TrimSpace(getenv("FREETOKEN_CRYPTO_TRONGRID_URL")),
		TronAPIKey:         strings.TrimSpace(getenv("FREETOKEN_CRYPTO_TRON_API_KEY")),
		TRC20Confirmations: 19,
		ERC20Confirmations: 12,
	}
	for _, c := range []struct {
		env  string
		dest *int
	}{
		{"FREETOKEN_CRYPTO_TRC20_CONFIRMATIONS", &cfg.Crypto.TRC20Confirmations},
		{"FREETOKEN_CRYPTO_ERC20_CONFIRMATIONS", &cfg.Crypto.ERC20Confirmations},
	} {
		if raw := strings.TrimSpace(getenv(c.env)); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 0 || n > 100000 {
				return nil, fmt.Errorf("%s must be an integer between 0 and 100000 (0 disables confirmation checks), got %q", c.env, raw)
			}
			*c.dest = n
		}
	}
	if cfg.Crypto.TronGridURL == "" {
		cfg.Crypto.TronGridURL = "https://api.trongrid.io"
	}
	cfg.Crypto.RateMicro = 1_000_000
	if raw := strings.TrimSpace(getenv("FREETOKEN_CRYPTO_USDT_RATE")); raw != "" {
		micro, err := parseAmountMicro(raw)
		if err != nil || micro <= 0 || micro > 1_000_000_000_000 {
			return nil, fmt.Errorf("FREETOKEN_CRYPTO_USDT_RATE must be a positive USD per USDT/USDC price, got %q", raw)
		}
		cfg.Crypto.RateMicro = micro
	}
	if cfg.Crypto.Address != "" {
		if len(cfg.Crypto.Address) < 26 || len(cfg.Crypto.Address) > 64 || !strings.HasPrefix(cfg.Crypto.Address, "T") {
			return nil, fmt.Errorf("FREETOKEN_CRYPTO_ADDRESS must be a TRON (TRC20) address starting with T, got %q", cfg.Crypto.Address)
		}
	}
	cfg.Crypto.ERC20Address = strings.TrimSpace(getenv("FREETOKEN_CRYPTO_ERC20_ADDRESS"))
	rawERC20APIURL := strings.TrimSpace(getenv("FREETOKEN_CRYPTO_ERC20_API_URL"))
	cfg.Crypto.ERC20APIURL = rawERC20APIURL
	cfg.Crypto.ERC20APIKey = strings.TrimSpace(getenv("FREETOKEN_CRYPTO_ERC20_API_KEY"))
	if cfg.Crypto.ERC20APIURL == "" {
		cfg.Crypto.ERC20APIURL = "https://api.etherscan.io/v2/api"
	} else {
		u, err := url.Parse(cfg.Crypto.ERC20APIURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("FREETOKEN_CRYPTO_ERC20_API_URL must be an http(s) URL, got %q", cfg.Crypto.ERC20APIURL)
		}
	}
	cfg.Crypto.ERC20RPCURL = strings.TrimSpace(getenv("FREETOKEN_CRYPTO_ERC20_RPC_URL"))
	if cfg.Crypto.ERC20RPCURL != "" {
		u, err := url.Parse(cfg.Crypto.ERC20RPCURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("FREETOKEN_CRYPTO_ERC20_RPC_URL must be an http(s) URL, got %q", cfg.Crypto.ERC20RPCURL)
		}
	} else if rawERC20APIURL == "" && cfg.Crypto.ERC20APIKey == "" {
		// Keyless mode: Etherscan V2 requires an API key and its legacy V1
		// endpoint is deprecated, so default to native JSON-RPC over a public
		// endpoint when the operator has not supplied explorer settings.
		cfg.Crypto.ERC20RPCURL = "https://ethereum-rpc.publicnode.com"
	}
	if cfg.Crypto.ERC20Address != "" {
		if !isEVMAddress(cfg.Crypto.ERC20Address) {
			return nil, fmt.Errorf("FREETOKEN_CRYPTO_ERC20_ADDRESS must be an Ethereum (ERC20) address starting with 0x followed by 40 hex characters, got %q", cfg.Crypto.ERC20Address)
		}
	}

	cfg.ConsolePublicURL = strings.TrimRight(strings.TrimSpace(getenv("FREETOKEN_CONSOLE_PUBLIC_URL")), "/")
	if cfg.ConsolePublicURL == "" {
		cfg.ConsolePublicURL = "http://127.0.0.1:8081"
	} else {
		u, err := url.Parse(cfg.ConsolePublicURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
			return nil, fmt.Errorf("FREETOKEN_CONSOLE_PUBLIC_URL must be an http(s) origin such as https://console.example.com, got %q", cfg.ConsolePublicURL)
		}
	}

	cfg.SMTP = SMTPConfig{
		Host: strings.TrimSpace(getenv("FREETOKEN_SMTP_HOST")),
		User: strings.TrimSpace(getenv("FREETOKEN_SMTP_USER")),
		Pass: getenv("FREETOKEN_SMTP_PASS"),
		From: strings.TrimSpace(getenv("FREETOKEN_SMTP_FROM")),
		Port: 587,
		TLS:  strings.ToLower(strings.TrimSpace(getenv("FREETOKEN_SMTP_TLS"))),
	}
	if raw := strings.TrimSpace(getenv("FREETOKEN_SMTP_PORT")); raw != "" {
		p, err := strconv.Atoi(raw)
		if err != nil || p < 1 || p > 65535 {
			return nil, fmt.Errorf("FREETOKEN_SMTP_PORT must be a port number between 1 and 65535, got %q", raw)
		}
		cfg.SMTP.Port = p
	}
	if cfg.SMTP.TLS == "" {
		cfg.SMTP.TLS = "starttls"
	}
	if cfg.SMTP.TLS != "starttls" && cfg.SMTP.TLS != "ssl" && cfg.SMTP.TLS != "none" {
		return nil, fmt.Errorf("FREETOKEN_SMTP_TLS must be starttls, ssl or none, got %q", cfg.SMTP.TLS)
	}
	if cfg.SMTP.From == "" && strings.Contains(cfg.SMTP.User, "@") {
		cfg.SMTP.From = cfg.SMTP.User
	}
	smtpAny := cfg.SMTP.Host != "" || cfg.SMTP.User != "" || cfg.SMTP.Pass != "" || cfg.SMTP.From != ""
	if smtpAny && !cfg.SMTP.Enabled() {
		return nil, errors.New("SMTP is partially configured: set FREETOKEN_SMTP_HOST and FREETOKEN_SMTP_FROM (and optionally FREETOKEN_SMTP_PORT, FREETOKEN_SMTP_USER, FREETOKEN_SMTP_PASS, FREETOKEN_SMTP_TLS)")
	}
	if cfg.SMTP.Enabled() && !strings.Contains(cfg.SMTP.From, "@") {
		return nil, fmt.Errorf("FREETOKEN_SMTP_FROM must be an email address, got %q", cfg.SMTP.From)
	}

	cfg.AlertWebhookURL = strings.TrimSpace(getenv("FREETOKEN_ALERT_WEBHOOK_URL"))
	if cfg.AlertWebhookURL != "" {
		u, err := url.Parse(cfg.AlertWebhookURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("FREETOKEN_ALERT_WEBHOOK_URL must be an http(s) URL, got %q", cfg.AlertWebhookURL)
		}
	}

	if raw := strings.TrimSpace(getenv("FREETOKEN_ALERT_EMAILS")); raw != "" {
		for _, item := range strings.Split(raw, ",") {
			addr := strings.TrimSpace(item)
			if addr == "" {
				continue
			}
			if !strings.Contains(addr, "@") || strings.ContainsAny(addr, " \t\r\n") {
				return nil, fmt.Errorf("FREETOKEN_ALERT_EMAILS contains an invalid email address %q", addr)
			}
			cfg.AlertEmails = append(cfg.AlertEmails, addr)
		}
	}

	cfg.MetricsToken = strings.TrimSpace(getenv("FREETOKEN_METRICS_TOKEN"))
	if cfg.MetricsToken != "" && (len(cfg.MetricsToken) < 8 || strings.ContainsAny(cfg.MetricsToken, " \t\r\n")) {
		return nil, errors.New("FREETOKEN_METRICS_TOKEN must be at least 8 characters without whitespace")
	}

	cfg.HealthInterval = 15 * time.Minute
	if raw := strings.TrimSpace(getenv("FREETOKEN_HEALTH_INTERVAL")); raw != "" {
		if raw == "0" || strings.EqualFold(raw, "off") || strings.EqualFold(raw, "disabled") {
			cfg.HealthInterval = 0
		} else {
			d, err := time.ParseDuration(raw)
			if err != nil || d < time.Minute || d > 24*time.Hour {
				return nil, fmt.Errorf("FREETOKEN_HEALTH_INTERVAL must be a duration between 1m and 24h (or 0 to disable), got %q", raw)
			}
			cfg.HealthInterval = d
		}
	}

	cfg.AdminRequire2FA = parseBool(getenv("FREETOKEN_ADMIN_REQUIRE_2FA"), false)

	return cfg, nil
}

// isEVMAddress reports whether s is a 0x-prefixed 20-byte hex address.
func isEVMAddress(s string) bool {
	if len(s) != 42 || (s[:2] != "0x" && s[:2] != "0X") {
		return false
	}
	for _, c := range s[2:] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

// parseAmountMicro parses a USD amount with up to 6 decimals into micro-USD.
func parseAmountMicro(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, errors.New("empty amount")
	}
	whole, frac, _ := strings.Cut(raw, ".")
	if whole == "" {
		whole = "0"
	}
	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || w < 0 {
		return 0, fmt.Errorf("invalid amount %q", raw)
	}
	if len(frac) > 6 {
		return 0, fmt.Errorf("amount %q has more than 6 decimals", raw)
	}
	for len(frac) < 6 {
		frac += "0"
	}
	f, err := strconv.ParseInt(frac, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid amount %q", raw)
	}
	return w*1_000_000 + f, nil
}

// IsProduction reports whether the process runs in production mode.
func (c *Config) IsProduction() bool { return c.Env == EnvProduction }

func parseBool(raw string, def bool) bool {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return def
	}
	return raw == "1" || raw == "true" || raw == "yes" || raw == "on"
}

func parseMasterKey(raw string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		if key, err = base64.RawStdEncoding.DecodeString(raw); err != nil {
			return nil, errors.New("FREETOKEN_MASTER_KEY must be base64-encoded 32 random bytes (generate one with `freetoken genkey`)")
		}
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("FREETOKEN_MASTER_KEY must decode to exactly 32 bytes, got %d", len(key))
	}
	allZero := true
	for _, b := range key {
		if b != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		return nil, errors.New("FREETOKEN_MASTER_KEY is all zeroes; generate a random key with `freetoken genkey`")
	}
	return key, nil
}

func validateDatabaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("FREETOKEN_DATABASE_URL is not a valid URL: %w", err)
	}
	if u.Scheme != "postgres" && u.Scheme != "postgresql" {
		return errors.New("FREETOKEN_DATABASE_URL must use the postgres:// or postgresql:// scheme")
	}
	if u.Host == "" {
		return errors.New("FREETOKEN_DATABASE_URL must include a host")
	}
	if u.User == nil || u.User.Username() == "" {
		return errors.New("FREETOKEN_DATABASE_URL must include a username")
	}
	if name := strings.TrimPrefix(u.Path, "/"); name == "" {
		return errors.New("FREETOKEN_DATABASE_URL must include a database name")
	}
	return nil
}

func validateListenAddr(name, addr string, allowEmptyHost bool) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%s must be host:port, got %q", name, addr)
	}
	if !allowEmptyHost && host == "" {
		return nil
	}
	if host != "" && net.ParseIP(host) == nil && host != "localhost" {
		return fmt.Errorf("%s host must be an IP address or localhost, got %q", name, host)
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 1 || p > 65535 {
		return fmt.Errorf("%s has an invalid port %q", name, port)
	}
	return nil
}

func isLoopbackListen(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
