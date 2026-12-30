package config

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
)

func validEnv() map[string]string {
	return map[string]string{
		"FREETOKEN_ENV":           "production",
		"FREETOKEN_DATABASE_URL":  "postgres://ft:secret@db.example.com:5432/freetoken?sslmode=require",
		"FREETOKEN_MASTER_KEY":    base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)),
		"FREETOKEN_COOKIE_SECURE": "true",
	}
}

func lookup(m map[string]string) Getenv {
	return func(k string) string { return m[k] }
}

func TestLoadValidProduction(t *testing.T) {
	cfg, err := LoadFrom(lookup(validEnv()))
	if err != nil {
		t.Fatalf("expected valid config, got %v", err)
	}
	if !cfg.IsProduction() || cfg.Addr != ":8080" || cfg.ConsoleAddr != "127.0.0.1:8081" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if len(cfg.MasterKey) != 32 || cfg.Region != "global" || !cfg.SeedCatalog {
		t.Fatalf("unexpected parsed values: %+v", cfg)
	}
}

func TestLoadDefaultsToProduction(t *testing.T) {
	env := validEnv()
	delete(env, "FREETOKEN_ENV")
	env["FREETOKEN_COOKIE_SECURE"] = "true"
	cfg, err := LoadFrom(lookup(env))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cfg.IsProduction() {
		t.Fatalf("empty FREETOKEN_ENV must default to production")
	}
}

func TestLoadRejectsBadConfig(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(map[string]string)
		wantSub string
	}{
		{"missing master key", func(m map[string]string) { delete(m, "FREETOKEN_MASTER_KEY") }, "FREETOKEN_MASTER_KEY is required"},
		{"short master key", func(m map[string]string) {
			m["FREETOKEN_MASTER_KEY"] = base64.StdEncoding.EncodeToString([]byte("short"))
		}, "exactly 32 bytes"},
		{"zero master key", func(m map[string]string) {
			m["FREETOKEN_MASTER_KEY"] = base64.StdEncoding.EncodeToString(make([]byte, 32))
		}, "all zeroes"},
		{"missing database url", func(m map[string]string) { delete(m, "FREETOKEN_DATABASE_URL") }, "FREETOKEN_DATABASE_URL is required"},
		{"mysql database url", func(m map[string]string) { m["FREETOKEN_DATABASE_URL"] = "mysql://u:p@localhost/db" }, "postgres"},
		{"console exposed in production", func(m map[string]string) { m["FREETOKEN_CONSOLE_ADDR"] = "0.0.0.0:8081" }, "FREETOKEN_CONSOLE_EXPOSE"},
		{"insecure cookie in production", func(m map[string]string) { m["FREETOKEN_COOKIE_SECURE"] = "false" }, "FREETOKEN_COOKIE_SECURE must be true"},
		{"private egress in production", func(m map[string]string) { m["FREETOKEN_ALLOW_PRIVATE_EGRESS"] = "true" }, "only allowed in development"},
		{"invalid region", func(m map[string]string) { m["FREETOKEN_REGION"] = "eu" }, "FREETOKEN_REGION"},
		{"invalid env", func(m map[string]string) { m["FREETOKEN_ENV"] = "staging" }, "FREETOKEN_ENV"},
		{"bad origin", func(m map[string]string) { m["FREETOKEN_ALLOWED_ORIGINS"] = "not-a-url" }, "ALLOWED_ORIGINS"},
		{"bad session ttl", func(m map[string]string) { m["FREETOKEN_SESSION_TTL"] = "5m" }, "SESSION_TTL"},
		{"bad addr", func(m map[string]string) { m["FREETOKEN_ADDR"] = "8080" }, "host:port"},
		{"bad upstream proxy scheme", func(m map[string]string) { m["FREETOKEN_UPSTREAM_PROXY"] = "ftp://127.0.0.1:21" }, "UPSTREAM_PROXY scheme"},
		{"upstream proxy without host", func(m map[string]string) { m["FREETOKEN_UPSTREAM_PROXY"] = "http://" }, "UPSTREAM_PROXY"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := validEnv()
			tc.mutate(env)
			_, err := LoadFrom(lookup(env))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("expected error containing %q, got %q", tc.wantSub, err.Error())
			}
		})
	}
}

func TestLoadUpstreamProxy(t *testing.T) {
	for _, raw := range []string{"http://127.0.0.1:7890", "socks5://127.0.0.1:1080", "socks5h://user:pass@proxy.example.com:1080"} {
		env := validEnv()
		env["FREETOKEN_UPSTREAM_PROXY"] = raw
		cfg, err := LoadFrom(lookup(env))
		if err != nil {
			t.Fatalf("proxy %q should be accepted: %v", raw, err)
		}
		if cfg.UpstreamProxy != raw {
			t.Fatalf("expected %q, got %q", raw, cfg.UpstreamProxy)
		}
	}
}

func TestLoadCustomProvidersFlag(t *testing.T) {
	cfg, err := LoadFrom(lookup(validEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AllowCustomProviders {
		t.Fatal("custom providers must be disabled by default")
	}
	env := validEnv()
	env["FREETOKEN_ALLOW_CUSTOM_PROVIDERS"] = "true"
	cfg, err = LoadFrom(lookup(env))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.AllowCustomProviders {
		t.Fatal("FREETOKEN_ALLOW_CUSTOM_PROVIDERS=true should enable custom providers")
	}
}

func TestLoadBYOKFlag(t *testing.T) {
	cfg, err := LoadFrom(lookup(validEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AllowBYOK {
		t.Fatal("BYOK must be disabled by default")
	}
	env := validEnv()
	env["FREETOKEN_ALLOW_BYOK"] = "true"
	cfg, err = LoadFrom(lookup(env))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.AllowBYOK {
		t.Fatal("FREETOKEN_ALLOW_BYOK=true should enable BYOK")
	}
}

func TestLoadAllowsExplicitConsoleExpose(t *testing.T) {
	env := validEnv()
	env["FREETOKEN_CONSOLE_ADDR"] = "0.0.0.0:8081"
	env["FREETOKEN_CONSOLE_EXPOSE"] = "true"
	cfg, err := LoadFrom(lookup(env))
	if err != nil {
		t.Fatalf("expected explicit expose to be allowed, got %v", err)
	}
	if !cfg.ConsoleExpose {
		t.Fatal("ConsoleExpose should be true")
	}
}

func TestLoadDevelopmentAllowsHTTPOrigins(t *testing.T) {
	env := validEnv()
	env["FREETOKEN_ENV"] = "development"
	env["FREETOKEN_COOKIE_SECURE"] = "false"
	env["FREETOKEN_ALLOW_PRIVATE_EGRESS"] = "true"
	env["FREETOKEN_ALLOWED_ORIGINS"] = "http://localhost:8081, http://127.0.0.1:5173/"
	cfg, err := LoadFrom(lookup(env))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.CookieSecure || !cfg.AllowPrivateEgress || len(cfg.AllowedOrigins) != 2 {
		t.Fatalf("unexpected dev config: %+v", cfg)
	}
	if cfg.AllowedOrigins[1] != "http://127.0.0.1:5173" {
		t.Fatalf("origin was not normalized: %q", cfg.AllowedOrigins[1])
	}
}

func TestLoadSignupBonusValidation(t *testing.T) {
	cfg, err := LoadFrom(lookup(validEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SignupBonusMicro != 0 {
		t.Fatalf("default signup bonus = %d, want 0", cfg.SignupBonusMicro)
	}
	for _, raw := range []string{"-1", "abc", "1000000000001"} {
		env := validEnv()
		env["FREETOKEN_SIGNUP_BONUS_MICRO"] = raw
		if _, err := LoadFrom(lookup(env)); err == nil {
			t.Fatalf("FREETOKEN_SIGNUP_BONUS_MICRO=%q should be rejected", raw)
		}
	}
	env := validEnv()
	env["FREETOKEN_SIGNUP_BONUS_MICRO"] = "1000000"
	cfg, err = LoadFrom(lookup(env))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SignupBonusMicro != 1_000_000 {
		t.Fatalf("signup bonus = %d, want 1000000", cfg.SignupBonusMicro)
	}
}
