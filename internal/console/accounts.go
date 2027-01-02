package console

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/316878750/freetoken/internal/auth"
	"github.com/316878750/freetoken/internal/httpx"
	"github.com/316878750/freetoken/internal/mailer"
	"github.com/316878750/freetoken/internal/store"
)

const (
	emailTokenTTLVerify = 24 * time.Hour
	emailTokenTTLReset  = 30 * time.Minute
	twoFAChallengeTTL   = 5 * time.Minute
	twoFAMaxAttempts    = 5
	recoveryCodeCount   = 10
)

// handleAuthFeatures reports which account features are available on this
// deployment (email delivery depends on SMTP configuration).
func (s *Server) handleAuthFeatures(w http.ResponseWriter, _ *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"smtp_enabled":       s.cfg.SMTP.Enabled(),
		"password_reset":     s.cfg.SMTP.Enabled(),
		"email_verification": s.cfg.SMTP.Enabled(),
		"totp":               true,
		"admin_2fa_required": s.cfg.AdminRequire2FA,
	})
}

func (s *Server) sendAccountEmail(ctx context.Context, to, subject, text string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return s.mailer.Send(ctx, mailer.Message{To: to, Subject: subject, Text: text})
}

func (s *Server) consoleLink(query string) string {
	return strings.TrimRight(s.cfg.ConsolePublicURL, "/") + "/?" + query
}

// ---------------------------------------------------------------- password

// handleChangePassword changes the password of the signed-in user after
// verifying the current one, then revokes every other session.
func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	var req struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if status, msg, err := httpx.DecodeJSON(w, r, &req, 8<<10); err != nil {
		httpx.WriteError(w, status, "invalid_request", msg)
		return
	}
	ok, _ := auth.VerifyPassword(req.CurrentPassword, u.PasswordHash)
	if !ok {
		httpx.WriteError(w, http.StatusForbidden, "invalid_password", "current password is incorrect")
		return
	}
	if err := auth.ValidatePassword(req.NewPassword); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "weak_password", err.Error())
		return
	}
	if req.NewPassword == req.CurrentPassword {
		httpx.WriteError(w, http.StatusBadRequest, "password_unchanged", "new password must be different from the current password")
		return
	}
	hash, err := auth.HashPassword(req.NewPassword)
	if err != nil {
		s.logger.Error("password hashing failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if err := s.store.UpdateUserPassword(r.Context(), u.ID, hash); err != nil {
		s.logger.Error("update password failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	var keep []byte
	if cookie, cerr := r.Cookie(sessionCookieName); cerr == nil && cookie.Value != "" {
		keep = auth.HashToken(cookie.Value)
	}
	if err := s.store.RevokeUserSessions(r.Context(), u.ID, keep); err != nil {
		s.logger.Warn("revoke other sessions failed", "user_id", u.ID, "error", err)
	}
	s.audit(r, u.ID, "auth.password_change", "user", strconv.FormatInt(u.ID, 10), nil)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleForgotPassword emails a reset link when the address belongs to an
// active account. The response is always the same to avoid account
// enumeration.
func (s *Server) handleForgotPassword(w http.ResponseWriter, r *http.Request) {
	ip := httpx.ClientIP(r, s.cfg.TrustProxy)
	if !s.forgotLimiter.Allow(ip) {
		httpx.WriteError(w, http.StatusTooManyRequests, "too_many_requests", "too many password reset requests; try again later")
		return
	}
	var req struct {
		Email string `json:"email"`
	}
	if status, msg, err := httpx.DecodeJSON(w, r, &req, 8<<10); err != nil {
		httpx.WriteError(w, status, "invalid_request", msg)
		return
	}
	generic := map[string]any{"ok": true, "message": "If the address belongs to an active account, a reset link has been sent."}
	email := auth.NormalizeEmail(req.Email)
	if !s.cfg.SMTP.Enabled() {
		s.logger.Warn("password reset requested but SMTP is not configured", "email", email)
		httpx.WriteJSON(w, http.StatusOK, generic)
		return
	}
	u, err := s.store.GetUserByEmail(r.Context(), email)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			s.logger.Error("forgot password lookup failed", "error", err)
		}
		httpx.WriteJSON(w, http.StatusOK, generic)
		return
	}
	if u.Status != "active" {
		httpx.WriteJSON(w, http.StatusOK, generic)
		return
	}
	plain, hash := auth.NewToken("ftr_", 32)
	if err := s.store.CreateEmailToken(r.Context(), u.ID, store.EmailTokenResetPassword, hash, time.Now().Add(emailTokenTTLReset)); err != nil {
		s.logger.Error("create reset token failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	link := s.consoleLink("reset_token=" + plain)
	text := fmt.Sprintf("Hello,\n\nWe received a request to reset the password for your freetoken account (%s).\n\nOpen the link below within 30 minutes to choose a new password:\n%s\n\nIf you did not request this, you can ignore this email; your password will not change.\n", u.Email, link)
	if err := s.sendAccountEmail(r.Context(), u.Email, "Reset your freetoken password", text); err != nil {
		s.logger.Error("send reset email failed", "user_id", u.ID, "error", err)
	}
	s.audit(r, u.ID, "auth.password_forgot", "user", strconv.FormatInt(u.ID, 10), nil)
	httpx.WriteJSON(w, http.StatusOK, generic)
}

// handleResetPassword consumes a reset token and sets a new password, then
// revokes all existing sessions.
func (s *Server) handleResetPassword(w http.ResponseWriter, r *http.Request) {
	ip := httpx.ClientIP(r, s.cfg.TrustProxy)
	if !s.forgotLimiter.Allow("reset:" + ip) {
		httpx.WriteError(w, http.StatusTooManyRequests, "too_many_requests", "too many attempts; try again later")
		return
	}
	var req struct {
		Token    string `json:"token"`
		Password string `json:"password"`
	}
	if status, msg, err := httpx.DecodeJSON(w, r, &req, 8<<10); err != nil {
		httpx.WriteError(w, status, "invalid_request", msg)
		return
	}
	if strings.TrimSpace(req.Token) == "" {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_token", "reset link is invalid or has expired")
		return
	}
	if err := auth.ValidatePassword(req.Password); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "weak_password", err.Error())
		return
	}
	userID, err := s.store.ConsumeEmailToken(r.Context(), store.EmailTokenResetPassword, auth.HashToken(strings.TrimSpace(req.Token)))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_token", "reset link is invalid or has expired")
			return
		}
		s.logger.Error("consume reset token failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	hash, err := auth.HashPassword(req.Password)
	if err != nil {
		s.logger.Error("password hashing failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if err := s.store.UpdateUserPassword(r.Context(), userID, hash); err != nil {
		s.logger.Error("update password failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if err := s.store.RevokeUserSessions(r.Context(), userID, nil); err != nil {
		s.logger.Warn("revoke sessions failed", "user_id", userID, "error", err)
	}
	s.audit(r, userID, "auth.password_reset", "user", strconv.FormatInt(userID, 10), nil)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------------------------------------------------------------- email verification

// handleSendVerifyEmail emails a confirmation link to the signed-in user.
func (s *Server) handleSendVerifyEmail(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	if u.EmailVerifiedAt != nil {
		httpx.WriteError(w, http.StatusBadRequest, "already_verified", "email is already verified")
		return
	}
	if !s.cfg.SMTP.Enabled() {
		httpx.WriteError(w, http.StatusServiceUnavailable, "email_unavailable", "email delivery is not configured on this server")
		return
	}
	if !s.emailLimiter.Allow("user:" + strconv.FormatInt(u.ID, 10)) {
		httpx.WriteError(w, http.StatusTooManyRequests, "too_many_requests", "too many verification emails requested; try again later")
		return
	}
	plain, hash := auth.NewToken("ftv_", 32)
	if err := s.store.CreateEmailToken(r.Context(), u.ID, store.EmailTokenVerifyEmail, hash, time.Now().Add(emailTokenTTLVerify)); err != nil {
		s.logger.Error("create verify token failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	link := s.consoleLink("verify_email=" + plain)
	text := fmt.Sprintf("Hello,\n\nPlease confirm that %s is your email address for freetoken by opening the link below (valid for 24 hours):\n%s\n\nIf you did not create an account, you can ignore this email.\n", u.Email, link)
	if err := s.sendAccountEmail(r.Context(), u.Email, "Verify your freetoken email address", text); err != nil {
		s.logger.Error("send verification email failed", "user_id", u.ID, "error", err)
		httpx.WriteError(w, http.StatusBadGateway, "email_failed", "could not send the verification email; try again later")
		return
	}
	s.audit(r, u.ID, "auth.email_verify_send", "user", strconv.FormatInt(u.ID, 10), nil)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleVerifyEmail consumes a verification token.
func (s *Server) handleVerifyEmail(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
	}
	if status, msg, err := httpx.DecodeJSON(w, r, &req, 8<<10); err != nil {
		httpx.WriteError(w, status, "invalid_request", msg)
		return
	}
	if strings.TrimSpace(req.Token) == "" {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_token", "verification link is invalid or has expired")
		return
	}
	userID, err := s.store.ConsumeEmailToken(r.Context(), store.EmailTokenVerifyEmail, auth.HashToken(strings.TrimSpace(req.Token)))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_token", "verification link is invalid or has expired")
			return
		}
		s.logger.Error("consume verify token failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if err := s.store.MarkEmailVerified(r.Context(), userID); err != nil {
		s.logger.Error("mark email verified failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	s.audit(r, userID, "auth.email_verified", "user", strconv.FormatInt(userID, 10), nil)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------------------------------------------------------------- TOTP 2FA

// handle2FASetup generates a pending TOTP secret and returns the otpauth URL.
// The user must confirm a code via /api/auth/2fa/enable before it takes effect.
func (s *Server) handle2FASetup(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	var req struct {
		CurrentPassword string `json:"current_password"`
	}
	if status, msg, err := httpx.DecodeJSON(w, r, &req, 8<<10); err != nil {
		httpx.WriteError(w, status, "invalid_request", msg)
		return
	}
	if ok, _ := auth.VerifyPassword(req.CurrentPassword, u.PasswordHash); !ok {
		httpx.WriteError(w, http.StatusForbidden, "invalid_password", "current password is incorrect")
		return
	}
	if u.TOTPEnabled {
		httpx.WriteError(w, http.StatusConflict, "totp_already_enabled", "two-factor authentication is already enabled")
		return
	}
	secret, err := auth.GenerateTOTPSecret()
	if err != nil {
		s.logger.Error("generate totp secret failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if err := s.store.SetTOTPSecret(r.Context(), u.ID, secret); err != nil {
		s.logger.Error("store totp secret failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	s.audit(r, u.ID, "auth.2fa_setup", "user", strconv.FormatInt(u.ID, 10), nil)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"secret":      secret,
		"otpauth_url": auth.OTPAuthURL("freetoken", u.Email, secret),
	})
}

// handle2FAEnable confirms a TOTP code for the pending secret, turns 2FA on
// and returns one-time recovery codes (shown exactly once).
func (s *Server) handle2FAEnable(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	if !s.twofaMgmtLimiter.Allow("enable:" + strconv.FormatInt(u.ID, 10)) {
		httpx.WriteError(w, http.StatusTooManyRequests, "too_many_attempts", "too many 2FA attempts; try again later")
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if status, msg, err := httpx.DecodeJSON(w, r, &req, 4<<10); err != nil {
		httpx.WriteError(w, status, "invalid_request", msg)
		return
	}
	if u.TOTPEnabled {
		httpx.WriteError(w, http.StatusConflict, "totp_already_enabled", "two-factor authentication is already enabled")
		return
	}
	if u.TOTPSecret == "" {
		httpx.WriteError(w, http.StatusBadRequest, "totp_not_setup", "start two-factor setup first")
		return
	}
	secret, err := s.store.ResolveTOTPSecret(r.Context(), u)
	if err != nil {
		s.logger.Error("decrypt totp secret failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	step, ok := auth.VerifyTOTPStep(secret, req.Code, time.Now())
	if !ok {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_code", "verification code is incorrect")
		return
	}
	claimed, err := s.store.ClaimTOTPStep(r.Context(), u.ID, step)
	if err != nil {
		s.logger.Error("claim totp step failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if !claimed {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_code", "verification code has already been used; wait for the next code")
		return
	}
	codes, err := auth.GenerateRecoveryCodes(recoveryCodeCount)
	if err != nil {
		s.logger.Error("generate recovery codes failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	hashes := make([][]byte, 0, len(codes))
	for _, c := range codes {
		hashes = append(hashes, auth.HashRecoveryCode(c))
	}
	if err := s.store.EnableTOTP(r.Context(), u.ID, hashes); err != nil {
		s.logger.Error("enable totp failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	// This session just proved TOTP possession; other (pre-2FA) sessions are revoked.
	var keep []byte
	if cookie, cerr := r.Cookie(sessionCookieName); cerr == nil && cookie.Value != "" {
		keep = auth.HashToken(cookie.Value)
		if err := s.store.SetSessionTOTPVerified(r.Context(), keep); err != nil {
			s.logger.Warn("mark session totp_verified failed", "user_id", u.ID, "error", err)
		}
	}
	if err := s.store.RevokeUserSessions(r.Context(), u.ID, keep); err != nil {
		s.logger.Warn("revoke pre-2fa sessions failed", "user_id", u.ID, "error", err)
	}
	s.audit(r, u.ID, "auth.2fa_enabled", "user", strconv.FormatInt(u.ID, 10), nil)
	fresh, err := s.store.GetUserByID(r.Context(), u.ID)
	if err != nil {
		fresh = u
		fresh.TOTPEnabled = true
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"recovery_codes": codes, "user": fresh})
}

// handle2FADisable turns off 2FA after confirming both the account password and
// a current TOTP code (or a one-time recovery code).
func (s *Server) handle2FADisable(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	if !s.twofaMgmtLimiter.Allow("disable:" + strconv.FormatInt(u.ID, 10)) {
		httpx.WriteError(w, http.StatusTooManyRequests, "too_many_attempts", "too many 2FA attempts; try again later")
		return
	}
	var req struct {
		CurrentPassword string `json:"current_password"`
		Code            string `json:"code"`
	}
	if status, msg, err := httpx.DecodeJSON(w, r, &req, 8<<10); err != nil {
		httpx.WriteError(w, status, "invalid_request", msg)
		return
	}
	if ok, _ := auth.VerifyPassword(req.CurrentPassword, u.PasswordHash); !ok {
		httpx.WriteError(w, http.StatusForbidden, "invalid_password", "current password is incorrect")
		return
	}
	if !u.TOTPEnabled {
		httpx.WriteError(w, http.StatusConflict, "totp_not_enabled", "two-factor authentication is not enabled")
		return
	}
	code := strings.TrimSpace(req.Code)
	if code == "" {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_code", "an authenticator code or recovery code is required to disable 2FA")
		return
	}
	secret, err := s.store.ResolveTOTPSecret(r.Context(), u)
	if err != nil {
		s.logger.Error("decrypt totp secret failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	valid := false
	if step, ok := auth.VerifyTOTPStep(secret, code, time.Now()); ok {
		claimed, err := s.store.ClaimTOTPStep(r.Context(), u.ID, step)
		if err != nil {
			s.logger.Error("claim totp step failed", "error", err)
			httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		valid = claimed
	}
	if !valid {
		if used, uerr := s.store.UseRecoveryCode(r.Context(), u.ID, auth.HashRecoveryCode(code)); uerr != nil {
			s.logger.Error("recovery code check failed", "error", uerr)
		} else if used {
			valid = true
		}
	}
	if !valid {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_code", "verification code is incorrect or already used")
		return
	}
	if err := s.store.DisableTOTP(r.Context(), u.ID); err != nil {
		s.logger.Error("disable totp failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	s.audit(r, u.ID, "auth.2fa_disabled", "user", strconv.FormatInt(u.ID, 10), nil)
	fresh, err := s.store.GetUserByID(r.Context(), u.ID)
	if err != nil {
		fresh = u
		fresh.TOTPEnabled = false
		fresh.TOTPSecret = ""
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"user": fresh})
}

// handle2FAVerify completes a login that was paused for a TOTP code or a
// recovery code. Attempts are claimed atomically before checking codes and the
// challenge is consumed atomically on success.
func (s *Server) handle2FAVerify(w http.ResponseWriter, r *http.Request) {
	ip := httpx.ClientIP(r, s.cfg.TrustProxy)
	if !s.twofaLimiter.Allow(ip) {
		httpx.WriteError(w, http.StatusTooManyRequests, "too_many_attempts", "too many verification attempts; try again later")
		return
	}
	var req struct {
		Challenge string `json:"challenge"`
		Code      string `json:"code"`
	}
	if status, msg, err := httpx.DecodeJSON(w, r, &req, 8<<10); err != nil {
		httpx.WriteError(w, status, "invalid_request", msg)
		return
	}
	challenge := strings.TrimSpace(req.Challenge)
	code := strings.TrimSpace(req.Code)
	if challenge == "" || code == "" {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_request", "challenge and code are required")
		return
	}
	tokenHash := auth.HashToken(challenge)
	ch, err := s.store.ClaimTwoFAAttempt(r.Context(), tokenHash, twoFAMaxAttempts)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			_ = s.store.DeleteTwoFAChallenge(r.Context(), tokenHash)
			httpx.WriteError(w, http.StatusUnauthorized, "invalid_challenge", "login challenge is invalid, expired or locked; sign in again")
			return
		}
		s.logger.Error("claim twofa attempt failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if !time.Now().Before(ch.ExpiresAt) {
		_ = s.store.DeleteTwoFAChallenge(r.Context(), tokenHash)
		httpx.WriteError(w, http.StatusUnauthorized, "invalid_challenge", "login challenge is invalid, expired or locked; sign in again")
		return
	}
	u, err := s.store.GetUserByID(r.Context(), ch.UserID)
	if err != nil || u.Status != "active" || !u.TOTPEnabled {
		_ = s.store.DeleteTwoFAChallenge(r.Context(), tokenHash)
		httpx.WriteError(w, http.StatusUnauthorized, "invalid_challenge", "login challenge is invalid, expired or locked; sign in again")
		return
	}
	secret, err := s.store.ResolveTOTPSecret(r.Context(), u)
	if err != nil {
		s.logger.Error("decrypt totp secret failed", "error", err)
		_ = s.store.DeleteTwoFAChallenge(r.Context(), tokenHash)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	usedRecovery := false
	valid := false
	if step, ok := auth.VerifyTOTPStep(secret, code, time.Now()); ok {
		claimed, cerr := s.store.ClaimTOTPStep(r.Context(), u.ID, step)
		if cerr != nil {
			s.logger.Error("claim totp step failed", "error", cerr)
		}
		valid = claimed
	}
	if !valid {
		if used, uerr := s.store.UseRecoveryCode(r.Context(), u.ID, auth.HashRecoveryCode(code)); uerr != nil {
			s.logger.Error("recovery code check failed", "error", uerr)
		} else if used {
			valid = true
			usedRecovery = true
		}
	}
	if !valid {
		httpx.WriteError(w, http.StatusUnauthorized, "invalid_code", "verification code is incorrect")
		return
	}
	// Consume the challenge atomically: concurrent winners cannot both mint sessions.
	consumedUser, err := s.store.ConsumeTwoFAChallenge(r.Context(), tokenHash)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusUnauthorized, "invalid_challenge", "login challenge was already used; sign in again")
			return
		}
		s.logger.Error("consume twofa challenge failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if consumedUser != u.ID {
		httpx.WriteError(w, http.StatusUnauthorized, "invalid_challenge", "login challenge is invalid; sign in again")
		return
	}
	s.loginLimiter.Reset(ip)
	if err := s.startSession(w, r, u, ip, true); err != nil {
		s.logger.Error("create session failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	_ = s.store.TouchLastLogin(r.Context(), u.ID)
	s.audit(r, u.ID, "auth.login", "user", strconv.FormatInt(u.ID, 10), map[string]any{"twofa": true, "recovery_code": usedRecovery})
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"user": u})
}
