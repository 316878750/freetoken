// Package mailer sends transactional account emails over SMTP. When SMTP is
// not configured (development or self-hosted instances without a relay), Send
// becomes a no-op that logs the suppressed message instead of failing the
// calling request.
package mailer

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/smtp"
	"strings"
	"time"

	"github.com/316878750/freetoken/internal/config"
)

// Message is a plain-text email.
type Message struct {
	To      string
	Subject string
	Text    string
}

// Mailer delivers messages using the SMTP settings on cfg. It reads cfg.SMTP
// at send time so configuration can be adjusted after construction.
type Mailer struct {
	cfg    *config.Config
	logger *slog.Logger
}

// New returns a Mailer backed by cfg.
func New(cfg *config.Config, logger *slog.Logger) *Mailer {
	return &Mailer{cfg: cfg, logger: logger}
}

// Enabled reports whether SMTP delivery is configured.
func (m *Mailer) Enabled() bool {
	return m.cfg != nil && m.cfg.SMTP.Enabled()
}

// Send delivers one plain-text email. When SMTP is disabled it logs and
// returns nil so callers can keep anti-enumeration responses uniform.
func (m *Mailer) Send(ctx context.Context, msg Message) error {
	if !m.Enabled() {
		m.logger.Info("email suppressed (SMTP not configured)", "to", msg.To, "subject", msg.Subject)
		return nil
	}
	sc := m.cfg.SMTP
	to := sanitizeHeader(msg.To)
	subject := sanitizeHeader(msg.Subject)
	from := sanitizeHeader(sc.From)
	if to == "" || subject == "" || from == "" {
		return errors.New("mailer: missing recipient, subject or sender")
	}

	addr := net.JoinHostPort(sc.Host, fmt.Sprintf("%d", sc.Port))
	deadline := time.Now().Add(20 * time.Second)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}

	var conn net.Conn
	var err error
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	if sc.TLS == "ssl" {
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, &tls.Config{ServerName: sc.Host, MinVersion: tls.VersionTLS12})
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("mailer: dial %s: %w", addr, err)
	}
	_ = conn.SetDeadline(deadline)
	defer conn.Close()

	client, err := smtp.NewClient(conn, sc.Host)
	if err != nil {
		return fmt.Errorf("mailer: greeting: %w", err)
	}
	defer client.Close()

	if sc.TLS == "starttls" {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(&tls.Config{ServerName: sc.Host, MinVersion: tls.VersionTLS12}); err != nil {
				return fmt.Errorf("mailer: starttls: %w", err)
			}
		} else {
			return errors.New("mailer: server does not support STARTTLS (set FREETOKEN_SMTP_TLS=none or ssl if intentional)")
		}
	}
	if sc.User != "" {
		if err := client.Auth(smtp.PlainAuth("", sc.User, sc.Pass, sc.Host)); err != nil {
			return fmt.Errorf("mailer: auth: %w", err)
		}
	}
	if err := client.Mail(envelopeAddress(from)); err != nil {
		return fmt.Errorf("mailer: MAIL FROM: %w", err)
	}
	if err := client.Rcpt(to); err != nil {
		return fmt.Errorf("mailer: RCPT TO: %w", err)
	}
	wc, err := client.Data()
	if err != nil {
		return fmt.Errorf("mailer: DATA: %w", err)
	}
	body := buildMessage(from, to, subject, msg.Text)
	if _, err := wc.Write([]byte(body)); err != nil {
		return fmt.Errorf("mailer: write body: %w", err)
	}
	if err := wc.Close(); err != nil {
		return fmt.Errorf("mailer: finish body: %w", err)
	}
	_ = client.Quit()
	return nil
}

// buildMessage renders an RFC 5322 plain-text message with CRLF line endings.
func buildMessage(from, to, subject, text string) string {
	var b strings.Builder
	b.WriteString("From: " + from + "\r\n")
	b.WriteString("To: " + to + "\r\n")
	b.WriteString("Subject: " + subject + "\r\n")
	b.WriteString("Date: " + time.Now().UTC().Format(time.RFC1123Z) + "\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	b.WriteString("Content-Transfer-Encoding: 8bit\r\n")
	b.WriteString("\r\n")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\n", "\r\n")
	b.WriteString(text)
	if !strings.HasSuffix(text, "\r\n") {
		b.WriteString("\r\n")
	}
	return b.String()
}

// envelopeAddress extracts the bare address from "Name <addr@example.com>".
func envelopeAddress(from string) string {
	if i := strings.LastIndexByte(from, '<'); i >= 0 {
		if j := strings.LastIndexByte(from, '>'); j > i {
			return strings.TrimSpace(from[i+1 : j])
		}
	}
	return strings.TrimSpace(from)
}

func sanitizeHeader(v string) string {
	v = strings.ReplaceAll(v, "\r", "")
	v = strings.ReplaceAll(v, "\n", "")
	return strings.TrimSpace(v)
}
