package gateway

import (
	"strings"
	"testing"
)

func TestRedactUpstreamSecrets(t *testing.T) {
	cases := []string{
		`invalid key sk-liveAbCdEf123456789012`,
		`authorization header Bearer tok_1234567890abcdef invalid`,
		`request failed for https://example.com/v1?key=AIzaSyD123456789&x=1`,
		`{"error":"bad","api_key":"abcdef1234567890"}`,
		`digest 0123456789abcdef0123456789abcdef01234567 mismatch`,
	}
	for _, in := range cases {
		out := redactUpstreamSecrets(in)
		for _, secret := range []string{"sk-liveAbCdEf123456789012", "tok_1234567890abcdef", "AIzaSyD123456789", "abcdef1234567890", "0123456789abcdef0123456789abcdef01234567"} {
			if strings.Contains(out, secret) {
				t.Fatalf("secret %q leaked in %q", secret, out)
			}
		}
	}
	s := sanitizeUpstreamMessage(`{"error":{"message":"bad request for api_key=superSecretValue999 sk-test12345678"}}`)
	if strings.Contains(s, "superSecretValue999") || strings.Contains(s, "sk-test12345678") {
		t.Fatalf("sanitizeUpstreamMessage leaked secret: %s", s)
	}
}
