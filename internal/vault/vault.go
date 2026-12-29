// Package vault implements envelope encryption for upstream provider
// credentials.
//
// Layout:
//
//	master key (KEK, from KMS/env, never persisted)
//	  └─ per-user DEK (32 random bytes), stored wrapped by the KEK in user_deks
//	       └─ credential ciphertext (AES-256-GCM), AAD binds user, credential and provider
//
// The KEK is never written to the database. Losing the KEK makes every stored
// credential unrecoverable, so it must be backed up separately from the
// database and rotated with the rotate command.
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

// Vault performs envelope encryption with a single master key.
type Vault struct {
	kek          []byte
	wrapAEAD     cipher.AEAD
	platformAEAD cipher.AEAD
	fpKey        []byte
	kekVersion   int
}

// New builds a Vault from a 32-byte master key. Sub-keys are derived with
// domain separation so the same master key never encrypts two different kinds
// of data under the same key/nonce space.
func New(masterKey []byte, kekVersion int) (*Vault, error) {
	if len(masterKey) != KeySize {
		return nil, ErrKeySize
	}
	if kekVersion <= 0 {
		kekVersion = 1
	}
	wrapKey := derive(masterKey, "freetoken/vault/wrap/v1")
	fpKey := derive(masterKey, "freetoken/vault/fingerprint/v1")

	wrapBlock, err := aes.NewCipher(wrapKey)
	if err != nil {
		return nil, err
	}
	wrapAEAD, err := cipher.NewGCM(wrapBlock)
	if err != nil {
		return nil, err
	}
	// Platform-held keys (the platform key pool) use their own sub-key derived
	// from the master KEK, so they never share a key/nonce space with user
	// DEKs or wrapped DEKs.
	platformBlock, err := aes.NewCipher(derive(masterKey, "freetoken/platform-credential/v1"))
	if err != nil {
		return nil, err
	}
	platformAEAD, err := cipher.NewGCM(platformBlock)
	if err != nil {
		return nil, err
	}
	kek := make([]byte, len(masterKey))
	copy(kek, masterKey)
	return &Vault{kek: kek, wrapAEAD: wrapAEAD, platformAEAD: platformAEAD, fpKey: fpKey, kekVersion: kekVersion}, nil
}

// credentialAEAD builds the per-user credential cipher from the user's DEK.
// The DEK never leaves the request scope; a different DEK produces a
// different key, so ciphertext cannot be decrypted with another user's DEK.
func credentialAEAD(dek []byte) (cipher.AEAD, error) {
	if len(dek) != KeySize {
		return nil, ErrKeySize
	}
	block, err := aes.NewCipher(derive(dek, "freetoken/credential/v1"))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// KEKVersion returns the version recorded alongside wrapped DEKs.
func (v *Vault) KEKVersion() int { return v.kekVersion }

// GenerateDEK returns a fresh 32-byte data encryption key.
func (v *Vault) GenerateDEK() ([]byte, error) {
	dek := make([]byte, KeySize)
	if _, err := rand.Read(dek); err != nil {
		return nil, fmt.Errorf("vault: generate DEK: %w", err)
	}
	return dek, nil
}

// WrapDEK encrypts a user's DEK with the KEK. The user id is bound as AAD so a
// wrapped DEK cannot be moved to another user's row.
func (v *Vault) WrapDEK(userID int64, dek []byte) ([]byte, error) {
	if len(dek) != KeySize {
		return nil, ErrKeySize
	}
	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("vault: nonce: %w", err)
	}
	aad := dekAAD(userID, v.kekVersion)
	sealed := v.wrapAEAD.Seal(nil, nonce, dek, aad)
	out := make([]byte, 0, nonceSize+len(sealed))
	out = append(out, nonce...)
	out = append(out, sealed...)
	return out, nil
}

// UnwrapDEK decrypts a wrapped DEK for userID.
func (v *Vault) UnwrapDEK(userID int64, wrapped []byte) ([]byte, error) {
	if len(wrapped) < nonceSize+v.wrapAEAD.Overhead() {
		return nil, ErrDecrypt
	}
	nonce, sealed := wrapped[:nonceSize], wrapped[nonceSize:]
	dek, err := v.wrapAEAD.Open(nil, nonce, sealed, dekAAD(userID, v.kekVersion))
	if err != nil {
		return nil, ErrDecrypt
	}
	return dek, nil
}

// EncryptCredential encrypts an upstream API key under the user's DEK.
// The AAD binds the ciphertext to the owning user, credential id and provider.
func (v *Vault) EncryptCredential(dek []byte, userID int64, credentialID, providerID, plaintext string) (nonce, ciphertext []byte, err error) {
	aead, err := credentialAEAD(dek)
	if err != nil {
		return nil, nil, err
	}
	nonce = make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, fmt.Errorf("vault: nonce: %w", err)
	}
	aad := credentialAAD(userID, credentialID, providerID)
	ciphertext = aead.Seal(nil, nonce, []byte(plaintext), aad)
	return nonce, ciphertext, nil
}

// DecryptCredential reverses EncryptCredential. Any mismatch in user,
// credential id, provider or ciphertext returns ErrDecrypt.
func (v *Vault) DecryptCredential(dek []byte, userID int64, credentialID, providerID string, nonce, ciphertext []byte) (string, error) {
	if len(nonce) != nonceSize {
		return "", ErrDecrypt
	}
	aead, err := credentialAEAD(dek)
	if err != nil {
		return "", ErrDecrypt
	}
	aad := credentialAAD(userID, credentialID, providerID)
	plain, err := aead.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return "", ErrDecrypt
	}
	return string(plain), nil
}

// EncryptPlatformKey encrypts a platform-held upstream API key. The AAD binds
// the ciphertext to the platform key id and provider so it cannot be moved to
// another key or provider row.
func (v *Vault) EncryptPlatformKey(keyID, providerID, plaintext string) (nonce, ciphertext []byte, err error) {
	nonce = make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, fmt.Errorf("vault: nonce: %w", err)
	}
	aad := platformKeyAAD(keyID, providerID)
	ciphertext = v.platformAEAD.Seal(nil, nonce, []byte(plaintext), aad)
	return nonce, ciphertext, nil
}

// DecryptPlatformKey reverses EncryptPlatformKey.
func (v *Vault) DecryptPlatformKey(keyID, providerID string, nonce, ciphertext []byte) (string, error) {
	if len(nonce) != nonceSize {
		return "", ErrDecrypt
	}
	aad := platformKeyAAD(keyID, providerID)
	plain, err := v.platformAEAD.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return "", ErrDecrypt
	}
	return string(plain), nil
}

// Fingerprint returns a keyed, non-reversible identifier used to reject
// duplicate credentials without storing a plain hash of the secret.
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

func dekAAD(userID int64, kekVersion int) []byte {
	return []byte(fmt.Sprintf("freetoken:dek:v%d:user:%d", kekVersion, userID))
}

func credentialAAD(userID int64, credentialID, providerID string) []byte {
	return []byte(fmt.Sprintf("freetoken:cred:v1:user:%d:cred:%s:provider:%s", userID, credentialID, providerID))
}

func platformKeyAAD(keyID, providerID string) []byte {
	return []byte("platform|" + keyID + "|" + providerID)
}
