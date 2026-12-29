package egress

import (
	"net/netip"
	"testing"
	"time"
)

func TestCheckURLAllowlist(t *testing.T) {
	g := New(false, time.Second)
	if err := g.SetAllowedBaseURLs([]string{"https://api.groq.com/openai/v1", "https://api.cerebras.ai/v1"}); err != nil {
		t.Fatal(err)
	}
	if err := g.CheckURL("https://api.groq.com/openai/v1/chat/completions"); err != nil {
		t.Fatalf("expected allowlisted host to pass: %v", err)
	}
	if err := g.CheckURL("https://evil.example.com/v1"); err == nil {
		t.Fatal("expected non-allowlisted host to fail")
	}
	if err := g.CheckURL("http://api.groq.com/openai/v1"); err == nil {
		t.Fatal("expected http to be rejected in production mode")
	}
	if err := g.CheckURL("https://user:pass@api.groq.com/openai/v1"); err == nil {
		t.Fatal("expected credentials in URL to be rejected")
	}
}

func TestCheckURLAllowsHTTPInDevOnly(t *testing.T) {
	g := New(true, time.Second)
	if err := g.SetAllowedBaseURLs([]string{"http://127.0.0.1:9999/v1"}); err != nil {
		t.Fatal(err)
	}
	if err := g.CheckURL("http://127.0.0.1:9999/v1/chat/completions"); err != nil {
		t.Fatalf("expected dev loopback http to pass: %v", err)
	}
}

func TestIPAllowedBlocksInternalRanges(t *testing.T) {
	g := New(false, time.Second)
	blocked := []string{
		"127.0.0.1", "10.0.0.5", "172.16.1.1", "192.168.1.1", "169.254.169.254",
		"100.64.0.1", "0.0.0.0", "::1", "fc00::1", "fe80::1", "::ffff:127.0.0.1",
		"64:ff9b::7f00:1", "2002:7f00:1::",
	}
	for _, raw := range blocked {
		ip := netip.MustParseAddr(raw)
		if g.ipAllowed(ip) {
			t.Fatalf("expected %s to be blocked", raw)
		}
	}
	if !g.ipAllowed(netip.MustParseAddr("8.8.8.8")) || !g.ipAllowed(netip.MustParseAddr("2606:4700:4700::1111")) {
		t.Fatal("public addresses should be allowed")
	}
	dev := New(true, time.Second)
	if !dev.ipAllowed(netip.MustParseAddr("127.0.0.1")) {
		t.Fatal("development guard should allow loopback")
	}
}

func TestValidateCustomBaseURL(t *testing.T) {
	prod := New(false, time.Second)
	base, host, err := prod.ValidateCustomBaseURL("https://Relay.Example.com/v1/")
	if err != nil {
		t.Fatalf("valid https url rejected: %v", err)
	}
	if base != "https://relay.example.com/v1" || host != "relay.example.com" {
		t.Fatalf("unexpected normalization: base=%q host=%q", base, host)
	}
	rejected := []string{
		"",
		"http://relay.example.com/v1",
		"ftp://relay.example.com/v1",
		"https://user:pass@relay.example.com/v1",
		"https://relay.example.com/v1?x=1",
		"https://relay.example.com/v1#frag",
		"https:///v1",
		"not a url",
	}
	for _, raw := range rejected {
		if _, _, err := prod.ValidateCustomBaseURL(raw); err == nil {
			t.Fatalf("expected %q to be rejected in production mode", raw)
		}
	}
	dev := New(true, time.Second)
	if _, _, err := dev.ValidateCustomBaseURL("http://127.0.0.1:9000/v1"); err != nil {
		t.Fatalf("development mode should allow http loopback endpoints: %v", err)
	}
}
