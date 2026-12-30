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
	Env                  string
	Addr                 string
	ConsoleAddr          string
	ConsoleExpose        bool
	DatabaseURL          string
	MasterKey            []byte
	CookieSecure         bool
	AllowedOrigins       []string
	Region               string
	SessionTTL           time.Duration
	SeedCatalog          bool
	AllowPrivateEgress   bool
	AllowCustomProviders bool
	// AllowBYOK lets users store their own provider API keys. Off by default:
	// platform users can only use platform-generated ft_... tokens backed by
	// the platform key pool.
	AllowBYOK           bool
	PlatformPoolEnabled bool
	// SignupBonusMicro is credited to a new user's wallet on registration
	// (micro-CNY). Zero disables the bonus.
	SignupBonusMicro int64
	UpstreamProxy    string
	TrustProxy       bool
	UpstreamTimeout  time.Duration
	MaxBodyBytes     int64
	LogLevel         string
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

	cfg.AllowCustomProviders = parseBool(getenv("FREETOKEN_ALLOW_CUSTOM_PROVIDERS"), false)

	// BYOK (users bringing their own provider keys) is disabled by default:
	// platform users create platform tokens and consume platform-pool models.
	// Operators who want self-hosted/BYOK behaviour can opt in.
	cfg.AllowBYOK = parseBool(getenv("FREETOKEN_ALLOW_BYOK"), false)

	// The platform key pool is on by default: with an empty pool it has no
	// effect, and operators can turn it off to hide platform-backed models.
	cfg.PlatformPoolEnabled = parseBool(getenv("FREETOKEN_PLATFORM_POOL_ENABLED"), true)

	// Signup bonus in micro-CNY: 0 disables, 1_000_000 = ¥1.00.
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

	return cfg, nil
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
