package auth

import (
	"bytes"
	"strings"
	"testing"
)

func TestPasswordHashAndVerify(t *testing.T) {
	hash, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hash, "$argon2id$v=19$m=65536,t=1,p=4$") {
		t.Fatalf("unexpected hash format: %s", hash)
	}
	if strings.Contains(hash, "correct horse") {
		t.Fatal("hash contains plaintext password")
	}
	ok, err := VerifyPassword("correct horse battery staple", hash)
	if err != nil || !ok {
		t.Fatalf("expected verification to succeed: ok=%v err=%v", ok, err)
	}
	ok, err = VerifyPassword("wrong password", hash)
	if err != nil || ok {
		t.Fatalf("expected verification to fail: ok=%v err=%v", ok, err)
	}
	if _, err := VerifyPassword("x", "not-a-hash"); err == nil {
		t.Fatal("expected error for malformed hash")
	}
}

func TestValidatePassword(t *testing.T) {
	for _, pw := range []string{"short", "1234567890", "password123", "admin12345", strings.Repeat("a", 129)} {
		if err := ValidatePassword(pw); err == nil {
			t.Fatalf("expected %q to be rejected", pw)
		}
	}
	if err := ValidatePassword("a-long-and-uncommon-passphrase"); err != nil {
		t.Fatalf("expected strong password to pass: %v", err)
	}
}

func TestValidateEmail(t *testing.T) {
	for _, e := range []string{"a@b.co", "first.last+tag@example.com"} {
		if err := ValidateEmail(e); err != nil {
			t.Fatalf("expected %q valid: %v", e, err)
		}
	}
	for _, e := range []string{"", "nope", "a@b", "a b@c.com", "a@b..com", "@b.com", "a@.com"} {
		if err := ValidateEmail(e); err == nil {
			t.Fatalf("expected %q invalid", e)
		}
	}
	if NormalizeEmail("  Foo@Example.COM ") != "foo@example.com" {
		t.Fatal("normalize failed")
	}
}

func TestNewToken(t *testing.T) {
	plain, hash := NewToken("ft_", 24)
	if !strings.HasPrefix(plain, "ft_") || len(plain) < 30 {
		t.Fatalf("unexpected token %q", plain)
	}
	if !bytes.Equal(hash, HashToken(plain)) {
		t.Fatal("hash mismatch")
	}
	plain2, hash2 := NewToken("ft_", 24)
	if plain == plain2 || bytes.Equal(hash, hash2) {
		t.Fatal("tokens must be unique")
	}
}
