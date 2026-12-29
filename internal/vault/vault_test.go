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
	v, err := New(key, 1)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestCredentialRoundTrip(t *testing.T) {
	v := newTestVault(t)
	dek, err := v.GenerateDEK()
	if err != nil {
		t.Fatal(err)
	}
	nonce, ct, err := v.EncryptCredential(dek, 42, "cred-1", "groq", "gsk_super_secret_key")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(ct, []byte("gsk_super_secret_key")) {
		t.Fatal("ciphertext contains plaintext")
	}
	got, err := v.DecryptCredential(dek, 42, "cred-1", "groq", nonce, ct)
	if err != nil {
		t.Fatal(err)
	}
	if got != "gsk_super_secret_key" {
		t.Fatalf("got %q", got)
	}
}

func TestCredentialAADBindsContext(t *testing.T) {
	v := newTestVault(t)
	dek, _ := v.GenerateDEK()
	nonce, ct, err := v.EncryptCredential(dek, 42, "cred-1", "groq", "secret")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.DecryptCredential(dek, 43, "cred-1", "groq", nonce, ct); err == nil {
		t.Fatal("expected failure for different user id")
	}
	if _, err := v.DecryptCredential(dek, 42, "cred-2", "groq", nonce, ct); err == nil {
		t.Fatal("expected failure for different credential id")
	}
	if _, err := v.DecryptCredential(dek, 42, "cred-1", "cerebras", nonce, ct); err == nil {
		t.Fatal("expected failure for different provider")
	}
	otherDEK, _ := v.GenerateDEK()
	if _, err := v.DecryptCredential(otherDEK, 42, "cred-1", "groq", nonce, ct); err == nil {
		t.Fatal("expected failure for different DEK")
	}
	tampered := append([]byte(nil), ct...)
	tampered[0] ^= 0xff
	if _, err := v.DecryptCredential(dek, 42, "cred-1", "groq", nonce, tampered); err == nil {
		t.Fatal("expected failure for tampered ciphertext")
	}
}

func TestDEKWrapBindsUser(t *testing.T) {
	v := newTestVault(t)
	dek, _ := v.GenerateDEK()
	wrapped, err := v.WrapDEK(7, dek)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(wrapped, dek) {
		t.Fatal("wrapped DEK contains plaintext DEK")
	}
	got, err := v.UnwrapDEK(7, wrapped)
	if err != nil || !bytes.Equal(got, dek) {
		t.Fatalf("unwrap failed: %v", err)
	}
	if _, err := v.UnwrapDEK(8, wrapped); err == nil {
		t.Fatal("expected wrapped DEK to be bound to user id")
	}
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

func TestPlatformKeyRoundTripAndAAD(t *testing.T) {
	v := newTestVault(t)
	const secret = "platform-super-secret-key"
	nonce, ct, err := v.EncryptPlatformKey("key-1", "groq", secret)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(ct, []byte(secret)) {
		t.Fatal("ciphertext contains plaintext")
	}
	got, err := v.DecryptPlatformKey("key-1", "groq", nonce, ct)
	if err != nil || got != secret {
		t.Fatalf("roundtrip failed: %q %v", got, err)
	}
	if _, err := v.DecryptPlatformKey("key-2", "groq", nonce, ct); err == nil {
		t.Fatal("expected failure for different key id")
	}
	if _, err := v.DecryptPlatformKey("key-1", "cerebras", nonce, ct); err == nil {
		t.Fatal("expected failure for different provider")
	}
	// A user credential ciphertext must not decrypt with the platform path and
	// vice versa (domain-separated keys).
	dek, _ := v.GenerateDEK()
	cn, cct, _ := v.EncryptCredential(dek, 1, "key-1", "groq", secret)
	if _, err := v.DecryptPlatformKey("key-1", "groq", cn, cct); err == nil {
		t.Fatal("user credential ciphertext decrypted with platform key")
	}
	if _, err := v.DecryptCredential(dek, 1, "key-1", "groq", nonce, ct); err == nil {
		t.Fatal("platform ciphertext decrypted with user DEK")
	}
}
