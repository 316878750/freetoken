package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/316878750/freetoken/internal/auth"
	"github.com/316878750/freetoken/internal/config"
)

// capturedMail is one message received by the mock SMTP server.
type capturedMail struct {
	From    string
	To      string
	Subject string
	Body    string
	Raw     string
}

// mockSMTP is a minimal plaintext SMTP server that records messages.
type mockSMTP struct {
	ln    net.Listener
	mu    sync.Mutex
	mails []capturedMail
}

func startMockSMTP(t *testing.T) *mockSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("mock smtp listen: %v", err)
	}
	s := &mockSMTP{ln: ln}
	go s.serve()
	t.Cleanup(func() { _ = ln.Close() })
	return s
}

func (s *mockSMTP) port() int { return s.ln.Addr().(*net.TCPAddr).Port }

func (s *mockSMTP) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.mails)
}

func (s *mockSMTP) last(t *testing.T) capturedMail {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.mails) == 0 {
		t.Fatal("no email was delivered to the mock SMTP server")
	}
	return s.mails[len(s.mails)-1]
}

func (s *mockSMTP) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handle(conn)
	}
}

func (s *mockSMTP) handle(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	reply := func(line string) {
		_, _ = w.WriteString(line + "\r\n")
		_ = w.Flush()
	}
	reply("220 mock.smtp ESMTP")
	from, to := "", ""
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		upper := strings.ToUpper(line)
		switch {
		case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
			_, _ = w.WriteString("250-mock.smtp\r\n250 OK\r\n")
			_ = w.Flush()
		case strings.HasPrefix(upper, "MAIL FROM:"):
			from = strings.Trim(strings.TrimSpace(line[len("MAIL FROM:"):]), "<>")
			reply("250 OK")
		case strings.HasPrefix(upper, "RCPT TO:"):
			to = strings.Trim(strings.TrimSpace(line[len("RCPT TO:"):]), "<>")
			reply("250 OK")
		case upper == "DATA":
			reply("354 End data with <CR><LF>.<CR><LF>")
			var b strings.Builder
			for {
				dl, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if dl == ".\r\n" || dl == ".\n" {
					break
				}
				if strings.HasPrefix(dl, "..") {
					dl = dl[1:]
				}
				b.WriteString(dl)
			}
			raw := b.String()
			msg := capturedMail{From: from, To: to, Raw: raw, Body: raw}
			if idx := strings.Index(raw, "\r\n\r\n"); idx >= 0 {
				head := raw[:idx]
				msg.Body = raw[idx+4:]
				for _, hl := range strings.Split(head, "\r\n") {
					k, v, ok := strings.Cut(hl, ":")
					if !ok {
						continue
					}
					switch strings.ToLower(strings.TrimSpace(k)) {
					case "subject":
						msg.Subject = strings.TrimSpace(v)
					case "to":
						msg.To = strings.TrimSpace(v)
					case "from":
						msg.From = strings.TrimSpace(v)
					}
				}
			}
			s.mu.Lock()
			s.mails = append(s.mails, msg)
			s.mu.Unlock()
			reply("250 OK queued")
		case upper == "RSET":
			reply("250 OK")
		case upper == "NOOP":
			reply("250 OK")
		case upper == "QUIT":
			reply("221 Bye")
			return
		default:
			reply("250 OK")
		}
	}
}

func extractMailToken(t *testing.T, body, key string) string {
	t.Helper()
	i := strings.Index(body, key+"=")
	if i < 0 {
		t.Fatalf("email body does not contain %s: %s", key, body)
	}
	rest := body[i+len(key)+1:]
	if j := strings.IndexAny(rest, " \r\n\t\"'<>"); j >= 0 {
		rest = rest[:j]
	}
	if rest == "" {
		t.Fatalf("email body has an empty %s token", key)
	}
	return rest
}

func doClient(t *testing.T, client *http.Client, method, url string, body any, headers map[string]string) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

// TestAccountSecurityFlow covers email verification, password change with
// session revocation, forgot/reset password and TOTP 2FA with recovery codes.
func TestAccountSecurityFlow(t *testing.T) {
	e := setup(t)
	smtpMock := startMockSMTP(t)
	e.cfg.SMTP = config.SMTPConfig{Host: "127.0.0.1", Port: smtpMock.port(), From: "freetoken <no-reply@freetoken.test>", TLS: "none"}
	e.cfg.ConsolePublicURL = "http://console.test"

	const email = "bob@example.com"
	const pass1 = "bob-first-long-password"
	const pass2 = "bob-second-long-password"
	const pass3 = "bob-third-long-password"

	// Features endpoint reflects the configured SMTP relay.
	status, body := e.do(http.MethodGet, e.console.URL+"/api/auth/features", nil, nil)
	if status != http.StatusOK || !strings.Contains(string(body), `"smtp_enabled":true`) || !strings.Contains(string(body), `"totp":true`) {
		t.Fatalf("features: %d %s", status, body)
	}

	// --- register -----------------------------------------------------------
	status, body = e.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{"email": email, "password": pass1}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register: %d %s", status, body)
	}
	user := decodeMap(t, body)["user"].(map[string]any)
	if user["email_verified_at"] != nil || user["totp_enabled"] != false {
		t.Fatalf("fresh user should be unverified without 2FA: %v", user)
	}

	// --- email verification -------------------------------------------------
	status, body = e.do(http.MethodPost, e.console.URL+"/api/auth/email/verify/send", map[string]any{}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("send verify email: %d %s", status, body)
	}
	mail := smtpMock.last(t)
	if mail.To != email || !strings.Contains(mail.Subject, "Verify") {
		t.Fatalf("unexpected verification email: to=%q subject=%q", mail.To, mail.Subject)
	}
	verifyToken := extractMailToken(t, mail.Body, "verify_email")
	if !strings.Contains(mail.Body, "http://console.test/?verify_email=") {
		t.Fatalf("verification email missing console link: %s", mail.Body)
	}
	status, body = e.do(http.MethodPost, e.console.URL+"/api/auth/email/verify", map[string]any{"token": verifyToken}, nil)
	if status != http.StatusOK {
		t.Fatalf("verify email: %d %s", status, body)
	}
	// A used token cannot be replayed.
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/auth/email/verify", map[string]any{"token": verifyToken}, nil)
	if status != http.StatusBadRequest {
		t.Fatalf("replayed verify token: expected 400, got %d", status)
	}
	status, body = e.do(http.MethodGet, e.console.URL+"/api/me", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("me after verify: %d %s", status, body)
	}
	if u := decodeMap(t, body)["user"].(map[string]any); u["email_verified_at"] == nil {
		t.Fatalf("email_verified_at should be set: %v", u)
	}
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/auth/email/verify/send", map[string]any{}, csrfHeader)
	if status != http.StatusBadRequest {
		t.Fatalf("send verify email when already verified: expected 400, got %d", status)
	}

	// --- change password & session revocation -------------------------------
	// Open a second session so we can assert it is revoked by a password change.
	jarB, _ := cookiejar.New(nil)
	clientB := &http.Client{Jar: jarB, Timeout: 30 * time.Second}
	status, body = doClient(t, clientB, http.MethodPost, e.console.URL+"/api/auth/login", map[string]any{"email": email, "password": pass1}, nil)
	if status != http.StatusOK {
		t.Fatalf("second login: %d %s", status, body)
	}
	status, _ = doClient(t, clientB, http.MethodGet, e.console.URL+"/api/me", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("second session should be valid before password change, got %d", status)
	}

	status, body = e.do(http.MethodPost, e.console.URL+"/api/auth/password/change", map[string]any{"current_password": "wrong-password", "new_password": pass2}, csrfHeader)
	if status != http.StatusForbidden {
		t.Fatalf("change password with wrong current: expected 403, got %d %s", status, body)
	}
	status, body = e.do(http.MethodPost, e.console.URL+"/api/auth/password/change", map[string]any{"current_password": pass1, "new_password": pass1}, csrfHeader)
	if status != http.StatusBadRequest {
		t.Fatalf("change password to same value: expected 400, got %d %s", status, body)
	}
	status, body = e.do(http.MethodPost, e.console.URL+"/api/auth/password/change", map[string]any{"current_password": pass1, "new_password": pass2}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("change password: %d %s", status, body)
	}
	// Current session survives, the other one is revoked.
	status, _ = e.do(http.MethodGet, e.console.URL+"/api/me", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("current session should survive password change, got %d", status)
	}
	status, _ = doClient(t, clientB, http.MethodGet, e.console.URL+"/api/me", nil, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("other session should be revoked, got %d", status)
	}

	// --- forgot / reset password --------------------------------------------
	mailsBefore := smtpMock.count()
	status, body = e.do(http.MethodPost, e.console.URL+"/api/auth/password/forgot", map[string]any{"email": "nobody@example.com"}, nil)
	if status != http.StatusOK {
		t.Fatalf("forgot unknown email: %d %s", status, body)
	}
	if smtpMock.count() != mailsBefore {
		t.Fatal("forgot password must not email unknown addresses")
	}
	status, body = e.do(http.MethodPost, e.console.URL+"/api/auth/password/forgot", map[string]any{"email": email}, nil)
	if status != http.StatusOK {
		t.Fatalf("forgot password: %d %s", status, body)
	}
	mail = smtpMock.last(t)
	if mail.To != email || !strings.Contains(mail.Subject, "Reset") {
		t.Fatalf("unexpected reset email: to=%q subject=%q", mail.To, mail.Subject)
	}
	resetToken := extractMailToken(t, mail.Body, "reset_token")
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/auth/password/reset", map[string]any{"token": resetToken, "password": "short"}, nil)
	if status != http.StatusBadRequest {
		t.Fatalf("reset with weak password: expected 400, got %d", status)
	}
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/auth/password/reset", map[string]any{"token": "bogus", "password": pass3}, nil)
	if status != http.StatusBadRequest {
		t.Fatalf("reset with bogus token: expected 400, got %d", status)
	}
	status, body = e.do(http.MethodPost, e.console.URL+"/api/auth/password/reset", map[string]any{"token": resetToken, "password": pass3}, nil)
	if status != http.StatusOK {
		t.Fatalf("reset password: %d %s", status, body)
	}
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/auth/password/reset", map[string]any{"token": resetToken, "password": pass2}, nil)
	if status != http.StatusBadRequest {
		t.Fatalf("replayed reset token: expected 400, got %d", status)
	}
	// Reset revokes every session, including the current one.
	status, _ = e.do(http.MethodGet, e.console.URL+"/api/me", nil, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("session should be revoked after reset, got %d", status)
	}
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/auth/login", map[string]any{"email": email, "password": pass2}, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("old password should fail after reset, got %d", status)
	}
	status, body = e.do(http.MethodPost, e.console.URL+"/api/auth/login", map[string]any{"email": email, "password": pass3}, nil)
	if status != http.StatusOK {
		t.Fatalf("login with reset password: %d %s", status, body)
	}

	// --- TOTP 2FA -----------------------------------------------------------
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/auth/2fa/setup", map[string]any{"current_password": "nope"}, csrfHeader)
	if status != http.StatusForbidden {
		t.Fatalf("2fa setup with wrong password: expected 403, got %d", status)
	}
	status, body = e.do(http.MethodPost, e.console.URL+"/api/auth/2fa/setup", map[string]any{"current_password": pass3}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("2fa setup: %d %s", status, body)
	}
	setupRes := decodeMap(t, body)
	secret, _ := setupRes["secret"].(string)
	otpauth, _ := setupRes["otpauth_url"].(string)
	if secret == "" || !strings.HasPrefix(otpauth, "otpauth://totp/freetoken:bob@example.com?") || !strings.Contains(otpauth, "secret="+secret) {
		t.Fatalf("unexpected 2fa setup response: %s", body)
	}
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/auth/2fa/enable", map[string]any{"code": "000000"}, csrfHeader)
	if status != http.StatusBadRequest {
		t.Fatalf("2fa enable with wrong code: expected 400, got %d", status)
	}
	code, err := auth.TOTPCode(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	status, body = e.do(http.MethodPost, e.console.URL+"/api/auth/2fa/enable", map[string]any{"code": code}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("2fa enable: %d %s", status, body)
	}
	enableRes := decodeMap(t, body)
	rawCodes, _ := enableRes["recovery_codes"].([]any)
	if len(rawCodes) != 10 {
		t.Fatalf("expected 10 recovery codes, got %d", len(rawCodes))
	}
	recovery := make([]string, 0, len(rawCodes))
	for _, c := range rawCodes {
		recovery = append(recovery, c.(string))
	}
	if u := enableRes["user"].(map[string]any); u["totp_enabled"] != true {
		t.Fatalf("user should have totp_enabled=true: %v", u)
	}
	_, body = e.do(http.MethodGet, e.console.URL+"/api/me", nil, nil)
	if decodeMap(t, body)["session_totp_verified"] != true {
		t.Fatalf("session that just enabled 2FA should be marked totp_verified: %s", body)
	}

	// Logout, then login must stop at the 2FA challenge.
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/auth/logout", nil, csrfHeader)
	if status != http.StatusNoContent {
		t.Fatalf("logout: %d", status)
	}
	status, body = e.do(http.MethodPost, e.console.URL+"/api/auth/login", map[string]any{"email": email, "password": pass3}, nil)
	if status != http.StatusOK {
		t.Fatalf("login with 2FA: %d %s", status, body)
	}
	loginRes := decodeMap(t, body)
	if loginRes["twofa_required"] != true {
		t.Fatalf("login should require 2FA: %s", body)
	}
	challenge, _ := loginRes["challenge"].(string)
	if challenge == "" {
		t.Fatalf("missing challenge in %s", body)
	}
	status, _ = e.do(http.MethodGet, e.console.URL+"/api/me", nil, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("no session should exist before 2FA verification, got %d", status)
	}
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/auth/2fa/verify", map[string]any{"challenge": challenge, "code": "123456"}, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("2fa verify wrong code: expected 401, got %d", status)
	}
	// Use the next 30s time step because the enable code's step was already
	// claimed by TOTP replay protection.
	nextStepTime := time.Unix((time.Now().Unix()/30+1)*30, 0).Add(time.Second)
	code, _ = auth.TOTPCode(secret, nextStepTime)
	status, body = e.do(http.MethodPost, e.console.URL+"/api/auth/2fa/verify", map[string]any{"challenge": challenge, "code": code}, nil)
	if status != http.StatusOK {
		t.Fatalf("2fa verify: %d %s", status, body)
	}
	status, _ = e.do(http.MethodGet, e.console.URL+"/api/me", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("session should exist after 2FA verification, got %d", status)
	}

	// Recovery code works once.
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/auth/logout", nil, csrfHeader)
	if status != http.StatusNoContent {
		t.Fatalf("logout: %d", status)
	}
	status, body = e.do(http.MethodPost, e.console.URL+"/api/auth/login", map[string]any{"email": email, "password": pass3}, nil)
	if status != http.StatusOK {
		t.Fatalf("login for recovery: %d %s", status, body)
	}
	challenge2, _ := decodeMap(t, body)["challenge"].(string)
	status, body = e.do(http.MethodPost, e.console.URL+"/api/auth/2fa/verify", map[string]any{"challenge": challenge2, "code": strings.ToUpper(recovery[0])}, nil)
	if status != http.StatusOK {
		t.Fatalf("recovery code login: %d %s", status, body)
	}
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/auth/logout", nil, csrfHeader)
	if status != http.StatusNoContent {
		t.Fatalf("logout: %d", status)
	}
	status, body = e.do(http.MethodPost, e.console.URL+"/api/auth/login", map[string]any{"email": email, "password": pass3}, nil)
	if status != http.StatusOK {
		t.Fatalf("login after recovery: %d %s", status, body)
	}
	challenge3, _ := decodeMap(t, body)["challenge"].(string)
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/auth/2fa/verify", map[string]any{"challenge": challenge3, "code": recovery[0]}, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("reused recovery code: expected 401, got %d", status)
	}
	// Replaying the TOTP code from the earlier login step must fail (F-7).
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/auth/2fa/verify", map[string]any{"challenge": challenge3, "code": code}, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("replayed TOTP code: expected 401, got %d", status)
	}
	// The same challenge can still be completed with a fresh recovery code.
	status, body = e.do(http.MethodPost, e.console.URL+"/api/auth/2fa/verify", map[string]any{"challenge": challenge3, "code": recovery[1]}, nil)
	if status != http.StatusOK {
		t.Fatalf("2fa verify after failed recovery: %d %s", status, body)
	}

	// Disable 2FA requires the password AND a fresh TOTP/recovery code (F-7).
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/auth/2fa/disable", map[string]any{"current_password": "wrong", "code": recovery[2]}, csrfHeader)
	if status != http.StatusForbidden {
		t.Fatalf("disable 2fa with wrong password: expected 403, got %d", status)
	}
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/auth/2fa/disable", map[string]any{"current_password": pass3}, csrfHeader)
	if status != http.StatusBadRequest {
		t.Fatalf("disable 2fa without code: expected 400, got %d", status)
	}
	// A replayed TOTP code cannot be used to disable 2FA either.
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/auth/2fa/disable", map[string]any{"current_password": pass3, "code": code}, csrfHeader)
	if status != http.StatusBadRequest {
		t.Fatalf("disable 2fa with replayed code: expected 400, got %d", status)
	}
	status, body = e.do(http.MethodPost, e.console.URL+"/api/auth/2fa/disable", map[string]any{"current_password": pass3, "code": recovery[2]}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("disable 2fa: %d %s", status, body)
	}
	if u := decodeMap(t, body)["user"].(map[string]any); u["totp_enabled"] != false {
		t.Fatalf("user should have totp_enabled=false: %v", u)
	}
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/auth/logout", nil, csrfHeader)
	if status != http.StatusNoContent {
		t.Fatalf("logout: %d", status)
	}
	status, body = e.do(http.MethodPost, e.console.URL+"/api/auth/login", map[string]any{"email": email, "password": pass3}, nil)
	if status != http.StatusOK {
		t.Fatalf("login after disabling 2FA: %d %s", status, body)
	}
	if decodeMap(t, body)["twofa_required"] == true {
		t.Fatalf("login should no longer require 2FA: %s", body)
	}

	// Audit trail records the security events.
	ctx := context.Background()
	for _, action := range []string{"auth.password_change", "auth.password_reset", "auth.email_verified", "auth.2fa_enabled", "auth.2fa_disabled"} {
		var n int
		if err := e.pool.QueryRow(ctx, `select count(*) from audit_logs where action = $1`, action).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			t.Errorf("expected an audit log entry for %s", action)
		}
	}
}
