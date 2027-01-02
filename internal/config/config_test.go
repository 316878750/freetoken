package config

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
	"time"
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

func TestLoadUSDPricingDefaults(t *testing.T) {
	cfg, err := LoadFrom(lookup(validEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PlanPrices["plus"] != 29_000_000 || cfg.PlanPrices["pro"] != 99_000_000 || cfg.PlanPrices["team"] != 299_000_000 {
		t.Fatalf("unexpected default plan prices: %v", cfg.PlanPrices)
	}
	if cfg.Crypto.RateMicro != 1_000_000 {
		t.Fatalf("default crypto rate = %d, want 1_000_000 (1 USDT = 1 USD)", cfg.Crypto.RateMicro)
	}
	if cfg.WeChat.CNYRateMicro != 7_200_000 {
		t.Fatalf("default wechat CNY rate = %d, want 7_200_000", cfg.WeChat.CNYRateMicro)
	}
	env := validEnv()
	env["FREETOKEN_PLAN_PRICES"] = "plus=19.5,pro=79,team=199"
	env["FREETOKEN_CRYPTO_USDT_RATE"] = "0.99"
	env["FREETOKEN_WECHAT_CNY_RATE"] = "7.1"
	cfg, err = LoadFrom(lookup(env))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PlanPrices["plus"] != 19_500_000 || cfg.PlanPrices["team"] != 199_000_000 {
		t.Fatalf("unexpected plan prices: %v", cfg.PlanPrices)
	}
	if cfg.Crypto.RateMicro != 990_000 || cfg.WeChat.CNYRateMicro != 7_100_000 {
		t.Fatalf("unexpected rates: crypto=%d wechat=%d", cfg.Crypto.RateMicro, cfg.WeChat.CNYRateMicro)
	}
	for _, tc := range []struct{ key, raw string }{
		{"FREETOKEN_CRYPTO_USDT_RATE", "0"},
		{"FREETOKEN_CRYPTO_USDT_RATE", "abc"},
		{"FREETOKEN_WECHAT_CNY_RATE", "0"},
		{"FREETOKEN_WECHAT_CNY_RATE", "-7.2"},
	} {
		bad := validEnv()
		bad[tc.key] = tc.raw
		if _, err := LoadFrom(lookup(bad)); err == nil {
			t.Fatalf("%s=%q should be rejected", tc.key, tc.raw)
		}
	}
}

func TestLoadP1P2Options(t *testing.T) {
	cfg, err := LoadFrom(lookup(validEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Region != "global" || cfg.HealthInterval != 15*time.Minute || cfg.AdminRequire2FA || cfg.MetricsToken != "" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if cfg.Crypto.ERC20Enabled() || cfg.Crypto.ERC20APIURL != "https://api.etherscan.io/v2/api" {
		t.Fatalf("unexpected ERC20 defaults: %+v", cfg.Crypto)
	}
	if cfg.Crypto.ERC20RPCURL != "https://ethereum-rpc.publicnode.com" {
		t.Fatalf("expected keyless public RPC default, got %+v", cfg.Crypto)
	}
	if cfg.Crypto.TRC20Confirmations != 19 || cfg.Crypto.ERC20Confirmations != 12 {
		t.Fatalf("unexpected confirmation defaults: %+v", cfg.Crypto)
	}
	envConf := validEnv()
	envConf["FREETOKEN_CRYPTO_TRC20_CONFIRMATIONS"] = "0"
	envConf["FREETOKEN_CRYPTO_ERC20_CONFIRMATIONS"] = "6"
	cfgConf, err := LoadFrom(lookup(envConf))
	if err != nil || cfgConf.Crypto.TRC20Confirmations != 0 || cfgConf.Crypto.ERC20Confirmations != 6 {
		t.Fatalf("confirmation overrides failed: %v %+v", err, cfgConf.Crypto)
	}

	env := validEnv()
	env["FREETOKEN_REGION"] = "cn"
	env["FREETOKEN_HEALTH_INTERVAL"] = "5m"
	env["FREETOKEN_ADMIN_REQUIRE_2FA"] = "true"
	env["FREETOKEN_ALERT_EMAILS"] = "ops@example.com, sre@example.com"
	env["FREETOKEN_METRICS_TOKEN"] = "super-secret-token"
	env["FREETOKEN_CRYPTO_ERC20_ADDRESS"] = "0x1111111111111111111111111111111111111111"
	env["FREETOKEN_CRYPTO_ERC20_API_URL"] = "http://127.0.0.1:9000/api"
	cfg, err = LoadFrom(lookup(env))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Region != "cn" || cfg.HealthInterval != 5*time.Minute || !cfg.AdminRequire2FA || cfg.MetricsToken != "super-secret-token" {
		t.Fatalf("unexpected overrides: %+v", cfg)
	}
	if len(cfg.AlertEmails) != 2 || !cfg.Crypto.ERC20Enabled() {
		t.Fatalf("unexpected emails/crypto: %+v", cfg.Crypto)
	}
	if cfg.Crypto.ERC20RPCURL != "" {
		t.Fatalf("explicit explorer API URL must not default to RPC: %+v", cfg.Crypto)
	}
	envKey := validEnv()
	envKey["FREETOKEN_CRYPTO_ERC20_API_KEY"] = "abc"
	if cfgKey, err := LoadFrom(lookup(envKey)); err != nil || cfgKey.Crypto.ERC20RPCURL != "" {
		t.Fatalf("explicit ERC20 API key must use explorer API, not default RPC: %+v err=%v", cfgKey.Crypto, err)
	}

	env["FREETOKEN_HEALTH_INTERVAL"] = "0"
	cfg, err = LoadFrom(lookup(env))
	if err != nil || cfg.HealthInterval != 0 {
		t.Fatalf("health interval 0 should disable: %v %+v", err, cfg)
	}

	for _, tc := range []struct{ key, raw string }{
		{"FREETOKEN_HEALTH_INTERVAL", "10s"},
		{"FREETOKEN_HEALTH_INTERVAL", "48h"},
		{"FREETOKEN_METRICS_TOKEN", "short"},
		{"FREETOKEN_ALERT_EMAILS", "not-an-email"},
		{"FREETOKEN_CRYPTO_ERC20_ADDRESS", "TNotAnEVMAddress"},
		{"FREETOKEN_CRYPTO_ERC20_API_URL", "ftp://x"},
		{"FREETOKEN_CRYPTO_ERC20_RPC_URL", "ftp://x"},
		{"FREETOKEN_CRYPTO_TRC20_CONFIRMATIONS", "-1"},
		{"FREETOKEN_CRYPTO_ERC20_CONFIRMATIONS", "abc"},
		{"FREETOKEN_REGION", "us"},
	} {
		bad := validEnv()
		bad[tc.key] = tc.raw
		if _, err := LoadFrom(lookup(bad)); err == nil {
			t.Fatalf("%s=%q should be rejected", tc.key, tc.raw)
		}
	}
}
