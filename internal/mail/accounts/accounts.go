// Package accounts manages mail account configurations, encrypted credentials,
// live IMAP/SMTP connection testing, and provider capability probing.
package accounts

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	"github.com/aaronl1011/letterbox/internal/mail/addresses"
	"github.com/aaronl1011/letterbox/internal/mail/discover"
	"github.com/aaronl1011/letterbox/internal/mail/storage"
	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// Account represents a connected IMAP + SMTP mailbox belonging to an owner.
type Account struct {
	ID             string
	OwnerID        string
	Name           string
	PrimaryEmail   string
	Username       string
	IMAPHost       string
	IMAPPort       int
	IMAPTLS        string // tls | starttls
	SMTPHost       string
	SMTPPort       int
	SMTPTLS        string // tls | starttls
	SecretRef      string
	SupportsIDLE   bool
	SupportsMOVE   bool
	AppendSent     bool
	ArchiveMailbox string
	SentMailbox    string
	ProviderHint   string
	Status         string // active | error | paused
	LastError      string
	LastSyncedAt   string
}

// CreateInput holds form/API inputs for connecting a new mail account.
type CreateInput struct {
	Name           string
	PrimaryEmail   string
	Username       string
	Password       string
	IMAPHost       string
	IMAPPort       int
	IMAPTLS        string
	SMTPHost       string
	SMTPPort       int
	SMTPTLS        string
	AppendSent     bool
	ArchiveMailbox string
	SentMailbox    string
	ProviderHint   string
	AreaID         string
}

// ProbeResult captures capabilities and special-use folders discovered during login test.
type ProbeResult struct {
	SupportsIDLE   bool
	SupportsMOVE   bool
	ArchiveMailbox string
	SentMailbox    string
}

// Tester verifies IMAP and SMTP connectivity + credentials before saving an account.
type Tester interface {
	Test(ctx context.Context, cfg Account, password string) (ProbeResult, error)
}

// Store persists accounts in durable.db and secrets in platform/secrets.
type Store struct {
	db    *storage.Store
	addrs *addresses.Store
}

func NewStore(db *storage.Store, addrs *addresses.Store) *Store {
	return &Store{db: db, addrs: addrs}
}

// Create stores a verified account, saves its password in platform/secrets, and seeds
// the primary exact address rule in the chosen Area.
func (s *Store) Create(ctx context.Context, ownerID string, in CreateInput, probe ProbeResult) (Account, error) {
	email := strings.ToLower(strings.TrimSpace(in.PrimaryEmail))
	if email == "" || !strings.Contains(email, "@") {
		return Account{}, errors.New("a valid email address is required")
	}
	if strings.TrimSpace(in.IMAPHost) == "" || in.IMAPPort <= 0 {
		return Account{}, errors.New("IMAP server host and port are required")
	}
	if strings.TrimSpace(in.SMTPHost) == "" || in.SMTPPort <= 0 {
		return Account{}, errors.New("SMTP server host and port are required")
	}
	if in.Password == "" {
		return Account{}, errors.New("mailbox password is required")
	}

	username := strings.TrimSpace(in.Username)
	if username == "" {
		username = email
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = email
	}
	archiveBox := firstNonEmpty(probe.ArchiveMailbox, in.ArchiveMailbox, "Archive")
	sentBox := firstNonEmpty(probe.SentMailbox, in.SentMailbox, "Sent")

	id := newID("acct")
	secretRef, err := s.db.Secrets.Put(ctx, ownerID, "account_password", email, []byte(in.Password))
	if err != nil {
		return Account{}, fmt.Errorf("encrypt mailbox credential: %w", err)
	}

	acct := Account{
		ID:             id,
		OwnerID:        ownerID,
		Name:           name,
		PrimaryEmail:   email,
		Username:       username,
		IMAPHost:       strings.ToLower(strings.TrimSpace(in.IMAPHost)),
		IMAPPort:       in.IMAPPort,
		IMAPTLS:        normalizeTLS(in.IMAPTLS),
		SMTPHost:       strings.ToLower(strings.TrimSpace(in.SMTPHost)),
		SMTPPort:       in.SMTPPort,
		SMTPTLS:        normalizeTLS(in.SMTPTLS),
		SecretRef:      secretRef,
		SupportsIDLE:   probe.SupportsIDLE,
		SupportsMOVE:   probe.SupportsMOVE,
		AppendSent:     in.AppendSent,
		ArchiveMailbox: archiveBox,
		SentMailbox:    sentBox,
		ProviderHint:   strings.TrimSpace(in.ProviderHint),
		Status:         "active",
	}

	now := time.Now().UTC().Format(time.RFC3339)
	err = s.db.Durable.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO accounts (
				id, owner_id, name, primary_email, username,
				imap_host, imap_port, imap_tls, smtp_host, smtp_port, smtp_tls,
				secret_ref, supports_idle, supports_move, append_sent,
				archive_mailbox, sent_mailbox, provider_hint, status, last_error,
				last_synced_at, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'active', '', '', ?, ?)`,
			acct.ID, acct.OwnerID, acct.Name, acct.PrimaryEmail, acct.Username,
			acct.IMAPHost, acct.IMAPPort, acct.IMAPTLS, acct.SMTPHost, acct.SMTPPort, acct.SMTPTLS,
			acct.SecretRef, boolInt(acct.SupportsIDLE), boolInt(acct.SupportsMOVE), boolInt(acct.AppendSent),
			acct.ArchiveMailbox, acct.SentMailbox, acct.ProviderHint, now, now,
		)
		return err
	})
	if err != nil {
		_ = s.db.Secrets.Delete(ctx, ownerID, secretRef)
		return Account{}, fmt.Errorf("save account: %w", err)
	}

	// Seed the account's primary exact address rule.
	areaID := in.AreaID
	if areaID == "" {
		if areas, err := s.addrs.EnsureDefaultAreas(ctx, ownerID); err == nil && len(areas) > 0 {
			areaID = areas[0].ID
		}
	}
	_, _ = s.addrs.UpsertRule(ctx, addresses.Rule{
		OwnerID:            ownerID,
		AccountID:          acct.ID,
		MatchKind:          addresses.MatchExact,
		Pattern:            acct.PrimaryEmail,
		FriendlyName:       acct.Name,
		AreaID:             areaID,
		DefaultDestination: addresses.DestInbox,
		SendPolicy:         addresses.SendViaMailbox,
	})

	return acct, nil
}

func (s *Store) List(ctx context.Context, ownerID string) ([]Account, error) {
	var out []Account
	err := s.db.Durable.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, selectCols+` WHERE owner_id = ? ORDER BY created_at ASC`, ownerID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			a, err := scanAccount(rows)
			if err != nil {
				return err
			}
			out = append(out, a)
		}
		return rows.Err()
	})
	return out, err
}

// ListAllActive returns every active account across owners so the syncer manager can
// supervise one worker per account on server boot.
func (s *Store) ListAllActive(ctx context.Context) ([]Account, error) {
	var out []Account
	err := s.db.Durable.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, selectCols+` WHERE status != 'paused' ORDER BY created_at ASC`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			a, err := scanAccount(rows)
			if err != nil {
				return err
			}
			out = append(out, a)
		}
		return rows.Err()
	})
	return out, err
}

func (s *Store) Get(ctx context.Context, ownerID, id string) (Account, error) {
	var a Account
	err := s.db.Durable.Read(ctx, func(tx *sql.Tx) error {
		var err error
		a, err = scanAccount(tx.QueryRowContext(ctx, selectCols+` WHERE owner_id = ? AND id = ?`, ownerID, id))
		return err
	})
	return a, err
}

// Reconnect tests both protocols before rotating the credential in place.
func (s *Store) Reconnect(ctx context.Context, owner, id, password string, tester Tester) (Account, error) {
	a, err := s.Get(ctx, owner, id)
	if err != nil {
		return a, err
	}
	if password == "" {
		return a, errors.New("missing password")
	}
	probe, err := tester.Test(ctx, a, password)
	if err != nil {
		return a, err
	}
	ref, err := s.db.Secrets.Put(ctx, owner, "account_password", a.PrimaryEmail, []byte(password))
	if err != nil {
		return a, err
	}
	err = s.db.Durable.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE accounts SET secret_ref=?,status='active',last_error='',supports_idle=?,supports_move=?,updated_at=? WHERE owner_id=? AND id=? AND secret_ref=?`, ref, boolInt(probe.SupportsIDLE), boolInt(probe.SupportsMOVE), time.Now().UTC().Format(time.RFC3339Nano), owner, id, a.SecretRef)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errors.New("mailbox changed")
		}
		return nil
	})
	if err != nil {
		_ = s.db.Secrets.Delete(ctx, owner, ref)
		return a, err
	}
	_ = s.db.Secrets.Delete(ctx, owner, a.SecretRef)
	return s.Get(ctx, owner, id)
}

func (s *Store) Password(ctx context.Context, ownerID, secretRef string) (string, error) {
	raw, err := s.db.Secrets.Get(ctx, ownerID, secretRef)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func (s *Store) UpdateSyncStatus(ctx context.Context, ownerID, id, status, lastErr string, syncedAt time.Time) error {
	now := time.Now().UTC().Format(time.RFC3339)
	syncedStr := ""
	if !syncedAt.IsZero() {
		syncedStr = syncedAt.UTC().Format(time.RFC3339)
	}
	return s.db.Durable.Write(ctx, func(tx *sql.Tx) error {
		if syncedStr != "" {
			_, err := tx.ExecContext(ctx,
				`UPDATE accounts SET status = ?, last_error = ?, last_synced_at = ?, updated_at = ?
				 WHERE owner_id = ? AND id = ?`,
				status, lastErr, syncedStr, now, ownerID, id,
			)
			return err
		}
		_, err := tx.ExecContext(ctx,
			`UPDATE accounts SET status = ?, last_error = ?, updated_at = ?
			 WHERE owner_id = ? AND id = ?`,
			status, lastErr, now, ownerID, id,
		)
		return err
	})
}

// Delete removes an account, its encrypted secret, its address rules, and its cached mail.
func (s *Store) Delete(ctx context.Context, ownerID, id string) error {
	acct, err := s.Get(ctx, ownerID, id)
	if err != nil {
		return err
	}
	if err := s.db.Durable.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM address_rules WHERE owner_id = ? AND account_id = ?`, ownerID, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM identity_ledger WHERE owner_id = ? AND account_id = ?`, ownerID, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM accounts WHERE owner_id = ? AND id = ?`, ownerID, id)
		return err
	}); err != nil {
		return err
	}
	_ = s.db.Secrets.Delete(ctx, ownerID, acct.SecretRef)
	_ = s.db.Cache().Write(ctx, func(tx *sql.Tx) error {
		_, _ = tx.ExecContext(ctx, `DELETE FROM message_attachments WHERE owner_id = ? AND local_msg_id IN (SELECT local_msg_id FROM messages WHERE owner_id = ? AND account_id = ?)`, ownerID, ownerID, id)
		_, _ = tx.ExecContext(ctx, `DELETE FROM message_memberships WHERE owner_id = ? AND account_id = ?`, ownerID, id)
		_, _ = tx.ExecContext(ctx, `DELETE FROM messages WHERE owner_id = ? AND account_id = ?`, ownerID, id)
		_, _ = tx.ExecContext(ctx, `DELETE FROM mailboxes WHERE owner_id = ? AND account_id = ?`, ownerID, id)
		return nil
	})
	return nil
}

// --- Live IMAP + SMTP connection tester ---

// LiveTester connects to real IMAP and SMTP servers to verify credentials and probe capabilities.
type LiveTester struct {
	Timeout time.Duration
}

func (t LiveTester) Test(ctx context.Context, cfg Account, password string) (ProbeResult, error) {
	timeout := t.Timeout
	if timeout <= 0 {
		timeout = 12 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	probe, err := testIMAP(ctx, cfg, password)
	if err != nil {
		return ProbeResult{}, fmt.Errorf("IMAP check failed: %w", err)
	}
	if err := testSMTP(ctx, cfg, password); err != nil {
		return ProbeResult{}, fmt.Errorf("SMTP check failed: %w", err)
	}
	return probe, nil
}

func testIMAP(ctx context.Context, cfg Account, password string) (ProbeResult, error) {
	addr := net.JoinHostPort(cfg.IMAPHost, strconv.Itoa(cfg.IMAPPort))
	opts := &imapclient.Options{
		TLSConfig: &tls.Config{ServerName: cfg.IMAPHost, MinVersion: tls.VersionTLS12},
		Dialer:    &net.Dialer{Timeout: 8 * time.Second},
	}

	var (
		c   *imapclient.Client
		err error
	)
	if normalizeTLS(cfg.IMAPTLS) == discover.TLSStartTLS {
		c, err = imapclient.DialStartTLS(addr, opts)
	} else {
		c, err = imapclient.DialTLS(addr, opts)
	}
	if err != nil {
		return ProbeResult{}, err
	}
	defer func() { _ = c.Close() }()

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = c.Close()
		case <-done:
		}
	}()

	if err := c.Login(cfg.Username, password).Wait(); err != nil {
		return ProbeResult{}, err
	}

	caps := c.Caps()
	probe := ProbeResult{
		SupportsIDLE:   caps.Has(imap.CapIdle) || caps.Has(imap.CapIMAP4rev2),
		SupportsMOVE:   caps.Has(imap.CapMove) || caps.Has(imap.CapIMAP4rev2),
		ArchiveMailbox: cfg.ArchiveMailbox,
		SentMailbox:    cfg.SentMailbox,
	}

	// Probe special-use mailboxes (\Sent, \Archive).
	listCmd := c.List("", "*", nil)
	mboxes, listErr := listCmd.Collect()
	if listErr == nil {
		for _, m := range mboxes {
			for _, attr := range m.Attrs {
				switch attr {
				case imap.MailboxAttrSent:
					probe.SentMailbox = m.Mailbox
				case imap.MailboxAttrArchive:
					probe.ArchiveMailbox = m.Mailbox
				}
			}
		}
	}

	_ = c.Logout().Wait()
	return probe, nil
}

func testSMTP(ctx context.Context, cfg Account, password string) error {
	addr := net.JoinHostPort(cfg.SMTPHost, strconv.Itoa(cfg.SMTPPort))
	tlsCfg := &tls.Config{ServerName: cfg.SMTPHost, MinVersion: tls.VersionTLS12}
	dialer := &net.Dialer{Timeout: 8 * time.Second}

	var (
		conn net.Conn
		err  error
	)
	if normalizeTLS(cfg.SMTPTLS) == discover.TLSStartTLS {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	} else {
		tlsDialer := &tls.Dialer{NetDialer: dialer, Config: tlsCfg}
		conn, err = tlsDialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	client, err := smtp.NewClient(conn, cfg.SMTPHost)
	if err != nil {
		_ = conn.Close()
		return err
	}
	defer func() { _ = client.Close() }()

	if normalizeTLS(cfg.SMTPTLS) == discover.TLSStartTLS {
		if ok, _ := client.Extension("STARTTLS"); !ok {
			return errors.New("SMTP server does not support STARTTLS")
		}
		if err := client.StartTLS(tlsCfg); err != nil {
			return err
		}
	}
	if ok, _ := client.Extension("AUTH"); ok {
		auth := smtp.PlainAuth("", cfg.Username, password, cfg.SMTPHost)
		if err := client.Auth(auth); err != nil {
			return err
		}
	}
	return client.Quit()
}

// --- helpers ---

const selectCols = `
	SELECT id, owner_id, name, primary_email, username,
	       imap_host, imap_port, imap_tls, smtp_host, smtp_port, smtp_tls,
	       secret_ref, supports_idle, supports_move, append_sent,
	       archive_mailbox, sent_mailbox, provider_hint, status, last_error, last_synced_at
	FROM accounts`

type scanner interface {
	Scan(dest ...any) error
}

func scanAccount(s scanner) (Account, error) {
	var a Account
	var idle, move, appendSent int
	err := s.Scan(
		&a.ID, &a.OwnerID, &a.Name, &a.PrimaryEmail, &a.Username,
		&a.IMAPHost, &a.IMAPPort, &a.IMAPTLS, &a.SMTPHost, &a.SMTPPort, &a.SMTPTLS,
		&a.SecretRef, &idle, &move, &appendSent,
		&a.ArchiveMailbox, &a.SentMailbox, &a.ProviderHint, &a.Status, &a.LastError, &a.LastSyncedAt,
	)
	if err != nil {
		return Account{}, err
	}
	a.SupportsIDLE = idle != 0
	a.SupportsMOVE = move != 0
	a.AppendSent = appendSent != 0
	if a.Username == "" {
		a.Username = a.PrimaryEmail
	}
	return a, nil
}

func normalizeTLS(mode string) string {
	if strings.EqualFold(strings.TrimSpace(mode), discover.TLSStartTLS) {
		return discover.TLSStartTLS
	}
	return discover.TLSImplicit
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func newID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}
