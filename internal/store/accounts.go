package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// Email token kinds.
const (
	EmailTokenVerifyEmail   = "verify_email"
	EmailTokenResetPassword = "reset_password"
)

// TwoFAChallenge is a short-lived login challenge issued after a correct
// password when the account has TOTP enabled.
type TwoFAChallenge struct {
	UserID    int64
	ExpiresAt time.Time
	Attempts  int
}

// UpdateUserPassword replaces a user's password hash.
func (s *Store) UpdateUserPassword(ctx context.Context, userID int64, passwordHash string) error {
	_, err := s.pool.Exec(ctx, `update users set password_hash = $2 where id = $1`, userID, passwordHash)
	return err
}

// MarkEmailVerified records that the user's email address is verified.
func (s *Store) MarkEmailVerified(ctx context.Context, userID int64) error {
	_, err := s.pool.Exec(ctx, `update users set email_verified_at = coalesce(email_verified_at, now()) where id = $1`, userID)
	return err
}

// RevokeUserSessions revokes a user's active sessions. When keepTokenHash is
// non-nil that single session (the caller's current one) is preserved.
func (s *Store) RevokeUserSessions(ctx context.Context, userID int64, keepTokenHash []byte) error {
	if keepTokenHash == nil {
		_, err := s.pool.Exec(ctx, `update sessions set revoked_at = now() where user_id = $1 and revoked_at is null`, userID)
		return err
	}
	_, err := s.pool.Exec(ctx, `update sessions set revoked_at = now() where user_id = $1 and revoked_at is null and token_hash <> $2`, userID, keepTokenHash)
	return err
}

// CreateEmailToken stores a single-use email token, invalidating any earlier
// unused tokens of the same kind for the user.
func (s *Store) CreateEmailToken(ctx context.Context, userID int64, kind string, tokenHash []byte, expiresAt time.Time) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `update email_tokens set used_at = now() where user_id = $1 and kind = $2 and used_at is null`, userID, kind); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `insert into email_tokens (user_id, kind, token_hash, expires_at) values ($1, $2, $3, $4)`, userID, kind, tokenHash, expiresAt); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ConsumeEmailToken validates and burns an email token, returning its user id.
// ErrNotFound means the token is unknown, already used or expired.
func (s *Store) ConsumeEmailToken(ctx context.Context, kind string, tokenHash []byte) (int64, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	var id, userID int64
	err = tx.QueryRow(ctx, `select id, user_id from email_tokens
		where token_hash = $1 and kind = $2 and used_at is null and expires_at > now()
		for update`, tokenHash, kind).Scan(&id, &userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `update email_tokens set used_at = now() where id = $1`, id); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `update email_tokens set used_at = now() where user_id = $1 and kind = $2 and used_at is null`, userID, kind); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return userID, nil
}

// SetTOTPSecret stores a pending (not yet enabled) TOTP secret. When a TOTP
// vault is configured the secret is encrypted at rest with user-bound AAD.
func (s *Store) SetTOTPSecret(ctx context.Context, userID int64, secret string) error {
	if secret != "" && s.totpVault != nil {
		enc, err := s.totpVault.EncryptTOTPSecret(userID, secret)
		if err != nil {
			return err
		}
		secret = enc
	}
	_, err := s.pool.Exec(ctx, `update users set totp_secret = $2, totp_enabled = false where id = $1`, userID, secret)
	return err
}

// ResolveTOTPSecret decrypts a user's stored TOTP secret (u.TOTPSecret as loaded
// from the database). Legacy plaintext secrets are transparently re-encrypted
// in place via compare-and-swap so they never persist in cleartext.
func (s *Store) ResolveTOTPSecret(ctx context.Context, u User) (string, error) {
	if u.TOTPSecret == "" || s.totpVault == nil {
		return u.TOTPSecret, nil
	}
	plain, legacy, err := s.totpVault.DecryptTOTPSecret(u.ID, u.TOTPSecret)
	if err != nil {
		return "", err
	}
	if legacy {
		if enc, encErr := s.totpVault.EncryptTOTPSecret(u.ID, plain); encErr == nil {
			_, _ = s.pool.Exec(ctx, `update users set totp_secret = $2 where id = $1 and totp_secret = $3`, u.ID, enc, u.TOTPSecret)
		}
	}
	return plain, nil
}

// EnableTOTP activates 2FA for a user who has a pending secret and replaces
// the stored recovery codes with recoveryHashes.
func (s *Store) EnableTOTP(ctx context.Context, userID int64, recoveryHashes [][]byte) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `update users set totp_enabled = true where id = $1 and totp_secret <> ''`, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if _, err := tx.Exec(ctx, `delete from twofa_recovery_codes where user_id = $1`, userID); err != nil {
		return err
	}
	for _, h := range recoveryHashes {
		if _, err := tx.Exec(ctx, `insert into twofa_recovery_codes (user_id, code_hash) values ($1, $2) on conflict do nothing`, userID, h); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `delete from twofa_challenges where user_id = $1`, userID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// DisableTOTP clears a user's TOTP secret, recovery codes and pending login
// challenges.
func (s *Store) DisableTOTP(ctx context.Context, userID int64) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `update users set totp_secret = '', totp_enabled = false, last_totp_step = 0 where id = $1`, userID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `delete from twofa_recovery_codes where user_id = $1`, userID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `delete from twofa_challenges where user_id = $1`, userID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// CreateTwoFAChallenge stores a hashed login challenge for a user.
func (s *Store) CreateTwoFAChallenge(ctx context.Context, tokenHash []byte, userID int64, expiresAt time.Time) error {
	_, err := s.pool.Exec(ctx, `insert into twofa_challenges (token_hash, user_id, expires_at) values ($1, $2, $3)`, tokenHash, userID, expiresAt)
	return err
}

// ClaimTwoFAAttempt atomically consumes one attempt of a 2FA challenge and
// returns it when attempts remain. Concurrent requests cannot exceed maxAttempts:
// ErrNotFound is returned once the limit is reached or the challenge is gone.
func (s *Store) ClaimTwoFAAttempt(ctx context.Context, tokenHash []byte, maxAttempts int) (TwoFAChallenge, error) {
	var c TwoFAChallenge
	err := s.pool.QueryRow(ctx, `update twofa_challenges set attempts = attempts + 1
		where token_hash = $1 and attempts < $2
		returning user_id, expires_at, attempts`, tokenHash, maxAttempts).
		Scan(&c.UserID, &c.ExpiresAt, &c.Attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return TwoFAChallenge{}, ErrNotFound
	}
	return c, err
}

// ConsumeTwoFAChallenge atomically deletes a challenge and returns its user id.
// Only one concurrent winner can succeed, preventing double session creation.
func (s *Store) ConsumeTwoFAChallenge(ctx context.Context, tokenHash []byte) (int64, error) {
	var userID int64
	err := s.pool.QueryRow(ctx, `delete from twofa_challenges where token_hash = $1 returning user_id`, tokenHash).Scan(&userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNotFound
	}
	return userID, err
}

// ClaimTOTPStep records a successfully used TOTP time step, rejecting replay of
// the same step (or an older step already used). Returns false on replay.
func (s *Store) ClaimTOTPStep(ctx context.Context, userID, step int64) (bool, error) {
	tag, err := s.pool.Exec(ctx, `update users set last_totp_step = $2 where id = $1 and last_totp_step < $2`, userID, step)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// DeleteTwoFAChallenge removes a challenge (after success or lockout).
func (s *Store) DeleteTwoFAChallenge(ctx context.Context, tokenHash []byte) error {
	_, err := s.pool.Exec(ctx, `delete from twofa_challenges where token_hash = $1`, tokenHash)
	return err
}

// UseRecoveryCode burns a one-time recovery code. It returns true when the
// code matched an unused code for the user.
func (s *Store) UseRecoveryCode(ctx context.Context, userID int64, codeHash []byte) (bool, error) {
	tag, err := s.pool.Exec(ctx, `update twofa_recovery_codes set used_at = now() where user_id = $1 and code_hash = $2 and used_at is null`, userID, codeHash)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// CountUnusedRecoveryCodes returns how many recovery codes remain for a user.
func (s *Store) CountUnusedRecoveryCodes(ctx context.Context, userID int64) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `select count(*) from twofa_recovery_codes where user_id = $1 and used_at is null`, userID).Scan(&n)
	return n, err
}
