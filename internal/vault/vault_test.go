package vault

import (
	"bytes"
	"crypto/rand"
	"testing"
)

func newTestVault(t *testing.T) *Vault {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	v, err := New(key)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestFingerprintAndHint(t *testing.T) {
	v := newTestVault(t)
	a := v.Fingerprint("groq", "gsk_abc")
	b := v.Fingerprint("groq", "gsk_abc")
	c := v.Fingerprint("groq", "gsk_abd")
	d := v.Fingerprint("cerebras", "gsk_abc")
	if !bytes.Equal(a, b) || bytes.Equal(a, c) || bytes.Equal(a, d) {
		t.Fatal("fingerprint must be deterministic per provider+key and differ otherwise")
	}
	if got := KeyHint("gsk_1234567890abcd"); got != "••••abcd" {
		t.Fatalf("unexpected hint %q", got)
	}
	if got := KeyHint("abc"); got != "••••" {
		t.Fatalf("short key hint leaked: %q", got)
	}
}

func TestUpstreamAPIKeyRoundTripAndAAD(t *testing.T) {
	v := newTestVault(t)
	const secret = "platform-super-secret-key"
	nonce, ct, err := v.EncryptUpstreamAPIKey("key-1", "groq", secret)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(ct, []byte(secret)) {
		t.Fatal("ciphertext contains plaintext")
	}
	got, err := v.DecryptUpstreamAPIKey("key-1", "groq", nonce, ct)
	if err != nil || got != secret {
		t.Fatalf("roundtrip failed: %q %v", got, err)
	}
	if _, err := v.DecryptUpstreamAPIKey("key-2", "groq", nonce, ct); err == nil {
		t.Fatal("expected failure for different key id")
	}
	if _, err := v.DecryptUpstreamAPIKey("key-1", "cerebras", nonce, ct); err == nil {
		t.Fatal("expected failure for different provider")
	}
	tampered := append([]byte(nil), ct...)
	tampered[0] ^= 0xff
	if _, err := v.DecryptUpstreamAPIKey("key-1", "groq", nonce, tampered); err == nil {
		t.Fatal("expected failure for tampered ciphertext")
	}
}
