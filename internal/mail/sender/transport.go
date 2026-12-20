package sender

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strings"
	"time"

	"github.com/aaronl1011/letterbox/internal/mail/accounts"
	imap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// ErrDeliveryUncertain means the final DATA terminator may have reached the
// server but there was no authoritative acceptance or rejection response.
var ErrDeliveryUncertain = errors.New("SMTP delivery could not be confirmed")

func dataResult(err error) error {
	if err == nil {
		return nil
	}
	var reply *textproto.Error
	if errors.As(err, &reply) && reply.Code >= 400 && reply.Code < 600 {
		return fmt.Errorf("smtp finish DATA: %w", err)
	}
	return fmt.Errorf("%w: %w", ErrDeliveryUncertain, err)
}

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
		// Abort the connection without submitting a truncated message.
		return fmt.Errorf("smtp write body: %w", err)
	}
	if err := dataResult(w.Close()); err != nil {
		return err
	}
	_ = c.Quit()
	return nil
}

// AppendSent appends rawMIME to acct.SentMailbox with the \Seen flag.
func (t LiveTransport) AppendSent(ctx context.Context, acct accounts.Account, password string, rawMIME []byte) error {
	addr := net.JoinHostPort(acct.IMAPHost, fmt.Sprintf("%d", acct.IMAPPort))
	tlsCfg := &tls.Config{ServerName: acct.IMAPHost, MinVersion: tls.VersionTLS12}
	if err := ctx.Err(); err != nil {
		return err
	}
	opts := &imapclient.Options{TLSConfig: tlsCfg, Dialer: &net.Dialer{Timeout: t.timeout()}}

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

	appendCtx, cancel := context.WithTimeout(ctx, t.timeout())
	defer cancel()
	stop := context.AfterFunc(appendCtx, func() { _ = c.Close() })
	defer stop()
	if err := c.Login(loginUser(acct), password).Wait(); err != nil {
		return fmt.Errorf("imap append login: %w", err)
	}
	sentBox := acct.SentMailbox
	if sentBox == "" {
		sentBox = "Sent"
	}
	// An APPEND may have succeeded just before a disconnect or restart.
	// Reconcile by the stable generated Message-ID before appending again.
	msg, err := mail.ReadMessage(bytes.NewReader(rawMIME))
	if err != nil {
		return fmt.Errorf("read sent headers: %w", err)
	}
	id := msg.Header.Get("Message-ID")
	if id == "" {
		return errors.New("cannot reconcile Sent without a Message-ID")
	}
	if _, err := c.Select(sentBox, &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		return fmt.Errorf("select Sent: %w", err)
	}
	found, err := c.UIDSearch(&imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: id}}}, nil).Wait()
	if err != nil {
		return fmt.Errorf("reconcile Sent: %w", err)
	}
	if len(found.AllUIDs()) != 0 {
		return nil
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
