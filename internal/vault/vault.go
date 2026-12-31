// Package vault implements envelope encryption for upstream provider API
// keys held by the upstream API key pool.
//
// Layout:
//
//	master key (KEK, from KMS/env, never persisted)
//	  └─ upstream API key ciphertext (AES-256-GCM), AAD binds upstream API key id and provider
//
// The KEK is never written to the database. Losing the KEK makes every stored
// upstream API key unrecoverable, so it must be backed up separately from the
// database.
package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
)

const (
	KeySize   = 32
	nonceSize = 12
)

var (
	ErrDecrypt = errors.New("vault: decryption failed")
	ErrKeySize = errors.New("vault: master key must be 32 bytes")
)

// Vault encrypts platform-held upstream keys with a single master key.
type Vault struct {
	platformAEAD cipher.AEAD
	fpKey        []byte
}

// New builds a Vault from a 32-byte master key. Sub-keys are derived with
// domain separation so the same master key never encrypts two different kinds
// of data under the same key/nonce space.
func New(masterKey []byte) (*Vault, error) {
	if len(masterKey) != KeySize {
		return nil, ErrKeySize
	}
	fpKey := derive(masterKey, "freetoken/vault/fingerprint/v1")

	platformBlock, err := aes.NewCipher(derive(masterKey, "freetoken/platform-credential/v1"))
	if err != nil {
		return nil, err
	}
	platformAEAD, err := cipher.NewGCM(platformBlock)
	if err != nil {
		return nil, err
	}
	return &Vault{platformAEAD: platformAEAD, fpKey: fpKey}, nil
}

// EncryptUpstreamAPIKey encrypts a platform-held upstream API key. The AAD binds
// the ciphertext to the upstream API key id and provider so it cannot be moved to
// another key or provider row.
func (v *Vault) EncryptUpstreamAPIKey(keyID, providerID, plaintext string) (nonce, ciphertext []byte, err error) {
	nonce = make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, fmt.Errorf("vault: nonce: %w", err)
	}
	aad := upstreamAPIKeyAAD(keyID, providerID)
	ciphertext = v.platformAEAD.Seal(nil, nonce, []byte(plaintext), aad)
	return nonce, ciphertext, nil
}

// DecryptUpstreamAPIKey reverses EncryptUpstreamAPIKey.
func (v *Vault) DecryptUpstreamAPIKey(keyID, providerID string, nonce, ciphertext []byte) (string, error) {
	if len(nonce) != nonceSize {
		return "", ErrDecrypt
	}
	aad := upstreamAPIKeyAAD(keyID, providerID)
	plain, err := v.platformAEAD.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return "", ErrDecrypt
	}
	return string(plain), nil
}

// Fingerprint returns a keyed, non-reversible identifier used to reject
// duplicate keys without storing a plain hash of the secret.
func (v *Vault) Fingerprint(providerID, apiKey string) []byte {
	m := hmac.New(sha256.New, v.fpKey)
	m.Write([]byte(providerID))
	m.Write([]byte{0})
	m.Write([]byte(apiKey))
	return m.Sum(nil)
}

// KeyHint returns a display hint that never reveals more than the last four
// characters of a key.
func KeyHint(apiKey string) string {
	r := []rune(apiKey)
	if len(r) <= 4 {
		return "••••"
	}
	return "••••" + string(r[len(r)-4:])
}

func derive(master []byte, label string) []byte {
	m := hmac.New(sha256.New, master)
	m.Write([]byte(label))
	return m.Sum(nil)
}

func upstreamAPIKeyAAD(keyID, providerID string) []byte {
	return []byte("platform|" + keyID + "|" + providerID)
}
