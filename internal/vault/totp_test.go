package vault

import (
	"bytes"
	"testing"
)

func TestTOTPSecretEncryption(t *testing.T) {
	v, err := New(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	enc, err := v.EncryptTOTPSecret(42, "JBSWY3DPEHPK3PXP")
	if err != nil {
		t.Fatal(err)
	}
	if !IsEncryptedTOTPSecret(enc) || enc == "JBSWY3DPEHPK3PXP" {
		t.Fatalf("unexpected stored form: %s", enc)
	}
	enc2, _ := v.EncryptTOTPSecret(42, "JBSWY3DPEHPK3PXP")
	if enc == enc2 {
		t.Fatalf("nonce reuse detected: identical ciphertexts for repeated encryptions")
	}
	plain, legacy, err := v.DecryptTOTPSecret(42, enc)
	if err != nil || legacy || plain != "JBSWY3DPEHPK3PXP" {
		t.Fatalf("decrypt: plain=%q legacy=%v err=%v", plain, legacy, err)
	}
	// AAD binds to user id: another user's id must not decrypt it.
	if _, _, err := v.DecryptTOTPSecret(43, enc); err != ErrDecrypt {
		t.Fatalf("expected ErrDecrypt for different user, got %v", err)
	}
	// Legacy plaintext passthrough.
	p, leg, err := v.DecryptTOTPSecret(42, "PLAINBASE32SECRET")
	if err != nil || !leg || p != "PLAINBASE32SECRET" {
		t.Fatalf("legacy passthrough failed: %q %v %v", p, leg, err)
	}
}
