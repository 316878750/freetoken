package auth

import (
	"strings"
	"testing"
	"time"
)

func TestTOTPRFC6238Vectors(t *testing.T) {
	// RFC 6238 SHA-1 test secret: ASCII "12345678901234567890".
	secret := "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	cases := []struct {
		unix int64
		want string
	}{
		{59, "287082"},
		{1111111109, "081804"},
		{1234567890, "005924"},
	}
	for _, tc := range cases {
		got, err := TOTPCode(secret, time.Unix(tc.unix, 0))
		if err != nil {
			t.Fatalf("TOTPCode(%d): %v", tc.unix, err)
		}
		if got != tc.want {
			t.Errorf("TOTPCode(%d) = %s, want %s", tc.unix, got, tc.want)
		}
	}
}

func TestVerifyTOTPWindow(t *testing.T) {
	secret, err := GenerateTOTPSecret()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_700_000_000, 0)
	code, err := TOTPCode(secret, now)
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyTOTP(secret, code, now) {
		t.Fatal("current code should verify")
	}
	if !VerifyTOTP(secret, " "+code+" ", now) {
		t.Fatal("surrounding spaces should be tolerated")
	}
	// A code from the previous or next step is accepted (clock skew).
	prev, _ := TOTPCode(secret, now.Add(-30*time.Second))
	next, _ := TOTPCode(secret, now.Add(30*time.Second))
	if !VerifyTOTP(secret, prev, now) || !VerifyTOTP(secret, next, now) {
		t.Fatal("codes within ±1 step should verify")
	}
	// Two steps away is rejected.
	far, _ := TOTPCode(secret, now.Add(90*time.Second))
	if VerifyTOTP(secret, far, now) {
		t.Fatal("code two steps ahead must not verify")
	}
	if VerifyTOTP(secret, "abcdef", now) || VerifyTOTP(secret, "", now) {
		t.Fatal("malformed codes must not verify")
	}
	if VerifyTOTP("not-base32!!", code, now) {
		t.Fatal("malformed secret must not verify")
	}
}

func TestOTPAuthURLAndRecoveryCodes(t *testing.T) {
	u := OTPAuthURL("freetoken", "alice@example.com", "ABCDEFGH")
	if !strings.HasPrefix(u, "otpauth://totp/freetoken:alice@example.com?") {
		t.Fatalf("unexpected otpauth URL: %s", u)
	}
	for _, want := range []string{"secret=ABCDEFGH", "issuer=freetoken", "digits=6", "period=30", "algorithm=SHA1"} {
		if !strings.Contains(u, want) {
			t.Errorf("otpauth URL missing %q: %s", want, u)
		}
	}
	codes, err := GenerateRecoveryCodes(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(codes) != 10 {
		t.Fatalf("expected 10 codes, got %d", len(codes))
	}
	seen := map[string]bool{}
	for _, c := range codes {
		if len(c) != 11 || c[5] != '-' {
			t.Fatalf("unexpected recovery code format: %q", c)
		}
		if seen[c] {
			t.Fatalf("duplicate recovery code %q", c)
		}
		seen[c] = true
		// Normalization and hashing are case/separator insensitive.
		if string(HashRecoveryCode(strings.ToUpper(c))) != string(HashRecoveryCode(strings.ReplaceAll(c, "-", " "))) {
			t.Fatalf("recovery code hashing should normalize case and separators: %q", c)
		}
	}
	if NormalizeRecoveryCode("ABCDE-FGHJK") != "abcdefghjk" {
		t.Fatalf("unexpected normalization: %q", NormalizeRecoveryCode("ABCDE-FGHJK"))
	}
}
