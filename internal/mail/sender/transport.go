package sender

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"strings"
	"time"

	"github.com/aaronl1011/letterbox/internal/mail/accounts"
	imap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// SMTPConfig describes the authenticated SMTP endpoint for one submission.
type SMTPConfig struct {
	Host     string
	Port     int
	TLSMode  string // "tls" | "starttls"
	Username string
	Password string
}

// Transport abstracts SMTP submission and IMAP Sent-folder APPEND for testing.
type Transport interface {
	SendSMTP(ctx context.Context, cfg SMTPConfig, from string, recipients []string, rawMIME []byte) error
	AppendSent(ctx context.Context, acct accounts.Account, password string, rawMIME []byte) error
}

// LiveTransport performs real TLS/STARTTLS SMTP submission and IMAP APPEND.
type LiveTransport struct {
	Timeout time.Duration
}

func (t LiveTransport) timeout() time.Duration {
	if t.Timeout > 0 {
		return t.Timeout
	}
	return 20 * time.Second
}

// SendSMTP connects over implicit TLS or mandatory STARTTLS, authenticates via PLAIN,
// and submits rawMIME with the exact envelope MAIL FROM:<from>. Any SMTP rejection
// (such as 550/553 sender unauthorized) is returned verbatim with zero silent fallback.
func (t LiveTransport) SendSMTP(ctx context.Context, cfg SMTPConfig, from string, recipients []string, rawMIME []byte) error {
	if len(recipients) == 0 {
		return errors.New("smtp: no recipients")
	}
	addr := net.JoinHostPort(cfg.Host, fmt.Sprintf("%d", cfg.Port))
	tlsCfg := &tls.Config{ServerName: cfg.Host, MinVersion: tls.VersionTLS12}
	dialer := &net.Dialer{Timeout: t.timeout()}

	var (
		conn net.Conn
		err  error
	)
	mode := strings.ToLower(strings.TrimSpace(cfg.TLSMode))
	if mode == "" {
		if cfg.Port == 587 {
			mode = "starttls"
		} else {
			mode = "tls"
		}
	}

	if mode == "tls" {
		tlsDialer := &tls.Dialer{NetDialer: dialer, Config: tlsCfg}
		conn, err = tlsDialer.DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("smtp connect %s: %w", addr, err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(t.timeout()))

	c, err := smtp.NewClient(conn, cfg.Host)
	if err != nil {
		return fmt.Errorf("smtp greeting: %w", err)
	}
	defer func() { _ = c.Close() }()

	if mode != "tls" {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return errors.New("smtp: server does not advertise STARTTLS; refusing plaintext auth")
		}
		if err := c.StartTLS(tlsCfg); err != nil {
			return fmt.Errorf("smtp STARTTLS: %w", err)
		}
	}

	auth := smtp.PlainAuth("", cfg.Username, cfg.Password, cfg.Host)
	if err := c.Auth(auth); err != nil {
		return fmt.Errorf("smtp auth: %w", err)
	}
	if err := c.Mail(from); err != nil {
		return fmt.Errorf("smtp MAIL FROM <%s>: %w", from, err)
	}
	for _, rcpt := range recipients {
		if err := c.Rcpt(rcpt); err != nil {
			return fmt.Errorf("smtp RCPT TO <%s>: %w", rcpt, err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("smtp DATA: %w", err)
	}
	if _, err := w.Write(rawMIME); err != nil {
		_ = w.Close()
		return fmt.Errorf("smtp write body: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp finish DATA: %w", err)
	}
	_ = c.Quit()
	return nil
}

// AppendSent appends rawMIME to acct.SentMailbox with the \Seen flag.
func (t LiveTransport) AppendSent(ctx context.Context, acct accounts.Account, password string, rawMIME []byte) error {
	addr := net.JoinHostPort(acct.IMAPHost, fmt.Sprintf("%d", acct.IMAPPort))
	tlsCfg := &tls.Config{ServerName: acct.IMAPHost, MinVersion: tls.VersionTLS12}
	opts := &imapclient.Options{TLSConfig: tlsCfg}

	var (
		c   *imapclient.Client
		err error
	)
	if strings.EqualFold(acct.IMAPTLS, "starttls") {
		c, err = imapclient.DialStartTLS(addr, opts)
	} else {
		c, err = imapclient.DialTLS(addr, opts)
	}
	if err != nil {
		return fmt.Errorf("imap append connect %s: %w", addr, err)
	}
	defer func() { _ = c.Close() }()

	if err := c.Login(loginUser(acct), password).Wait(); err != nil {
		return fmt.Errorf("imap append login: %w", err)
	}
	sentBox := acct.SentMailbox
	if sentBox == "" {
		sentBox = "Sent"
	}
	appendCmd := c.Append(sentBox, int64(len(rawMIME)), &imap.AppendOptions{
		Flags: []imap.Flag{imap.FlagSeen},
		Time:  time.Now(),
	})
	if _, err := appendCmd.Write(rawMIME); err != nil {
		return fmt.Errorf("imap append write: %w", err)
	}
	if err := appendCmd.Close(); err != nil {
		return fmt.Errorf("imap append close: %w", err)
	}
	if _, err := appendCmd.Wait(); err != nil {
		return fmt.Errorf("imap append %s: %w", sentBox, err)
	}
	_ = c.Logout().Wait()
	return nil
}

func loginUser(acct accounts.Account) string {
	if acct.Username != "" {
		return acct.Username
	}
	return acct.PrimaryEmail
}
