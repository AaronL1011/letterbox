// Package syncer runs supervised per-account IMAP sync and IDLE workers,
// persisting synced mail into blobs/ + mailcache.db + durable identity_ledger
// and emitting post-commit cache→SSE invalidation signals.
package syncer

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aaronl1011/letterbox/internal/mail/accounts"
	"github.com/aaronl1011/letterbox/internal/mail/discover"
	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// MailboxMeta is the selected state of an upstream IMAP mailbox.
type MailboxMeta struct {
	Name        string
	UIDValidity uint32
	NumMessages uint32
}

// RemoteMessage is a fetched message from IMAP.
type RemoteMessage struct {
	UID          uint32
	Flags        []string
	InternalDate time.Time
	Raw          []byte
}

// FlagSnapshot captures current UID flags for lightweight reconciliation.
type FlagSnapshot struct {
	UID   uint32
	Flags []string
}

// Session abstracts an authenticated IMAP connection for both production IMAP
// and deterministic unit-test backends.
type Session interface {
	Select(ctx context.Context, mailbox string) (MailboxMeta, error)
	SearchAllUIDs(ctx context.Context) ([]uint32, error)
	FetchMessages(ctx context.Context, uids []uint32) ([]RemoteMessage, error)
	FetchFlags(ctx context.Context, uids []uint32) ([]FlagSnapshot, error)
	// Idle waits on the currently selected mailbox until the server reports a
	// mailbox change, wakeCh receives, ctx is cancelled, or maxWait elapses.
	Idle(ctx context.Context, maxWait time.Duration, wakeCh <-chan struct{}) error
	Close() error
}

// WriteSession is optionally implemented by Session backends that support
// explicit remote IMAP writeback (Read/Unread flags and safe Archive moves).
type WriteSession interface {
	SetSeen(ctx context.Context, mailbox string, validity, uid uint32, seen bool) error
	MoveMessage(ctx context.Context, srcMailbox string, validity, uid uint32, destMailbox string, supportsMove bool) error
}

// IsUnsafeAutoPurgeMailbox returns true if mailbox names an auto-purging folder
// (Trash, Spam, Junk, Deleted, Bin). Letterbox must NEVER move archived or suppressed mail there.
func IsUnsafeAutoPurgeMailbox(mailbox string) bool {
	norm := strings.ToLower(strings.TrimSpace(mailbox))
	// Strip common IMAP prefixes like INBOX. or [Gmail]/
	if idx := strings.LastIndexAny(norm, "./"); idx >= 0 {
		norm = norm[idx+1:]
	}
	switch norm {
	case "", "trash", "deleted", "deleted items", "deleted messages", "bin", "spam", "junk", "junk e-mail", "bulk mail":
		return true
	}
	return false
}

// Backend opens authenticated IMAP sessions for an account.
type Backend interface {
	Connect(ctx context.Context, acct accounts.Account, password string) (Session, error)
}

// IMAPBackend connects to real IMAP servers via go-imap/v2.
type IMAPBackend struct {
	DialTimeout time.Duration
}

func (b IMAPBackend) Connect(ctx context.Context, acct accounts.Account, password string) (Session, error) {
	timeout := b.DialTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	notifyCh := make(chan struct{}, 1)
	signalChange := func() {
		select {
		case notifyCh <- struct{}{}:
		default:
		}
	}

	opts := &imapclient.Options{
		TLSConfig: &tls.Config{ServerName: acct.IMAPHost, MinVersion: tls.VersionTLS12},
		Dialer:    &net.Dialer{Timeout: timeout},
		UnilateralDataHandler: &imapclient.UnilateralDataHandler{
			Expunge: func(uint32) { signalChange() },
			Mailbox: func(*imapclient.UnilateralDataMailbox) { signalChange() },
			Fetch:   func(*imapclient.FetchMessageData) { signalChange() },
		},
	}

	addr := net.JoinHostPort(acct.IMAPHost, strconv.Itoa(acct.IMAPPort))
	var (
		c   *imapclient.Client
		err error
	)
	if acct.IMAPTLS == discover.TLSStartTLS {
		c, err = imapclient.DialStartTLS(addr, opts)
	} else {
		c, err = imapclient.DialTLS(addr, opts)
	}
	if err != nil {
		return nil, fmt.Errorf("imap dial %s: %w", addr, err)
	}

	// Cancel login if ctx expires.
	loginDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = c.Close()
		case <-loginDone:
		}
	}()
	err = c.Login(acct.Username, password).Wait()
	close(loginDone)
	if err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("imap login: %w", err)
	}

	return &imapSession{
		client:   c,
		notifyCh: notifyCh,
		canIdle:  c.Caps().Has(imap.CapIdle) || c.Caps().Has(imap.CapIMAP4rev2),
	}, nil
}

type imapSession struct {
	client         *imapclient.Client
	notifyCh       chan struct{}
	canIdle        bool
	closeMu        sync.Once
	selected       string
	namespaces     *imap.NamespaceData
	plainList      bool
	inbox, scanned inboxCheckpoint
}

type inboxCheckpoint struct{ validity, nextUID, count uint32 }

func (s *imapSession) Select(ctx context.Context, mailbox string) (MailboxMeta, error) {
	if err := ctx.Err(); err != nil {
		return MailboxMeta{}, err
	}
	data, err := s.client.Select(mailbox, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return MailboxMeta{}, err
	}
	s.selected = mailbox
	if mailbox == "INBOX" {
		s.inbox = inboxCheckpoint{data.UIDValidity, uint32(data.UIDNext), data.NumMessages}
	}
	return MailboxMeta{
		Name:        mailbox,
		UIDValidity: data.UIDValidity,
		NumMessages: data.NumMessages,
	}, nil
}

func (s *imapSession) SearchAllUIDs(ctx context.Context) ([]uint32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.selected == "INBOX" {
		// Only notifications preceding this inventory are stale. Anything
		// arriving during another folder's scan must wake the next pass.
		select {
		case <-s.notifyCh:
		default:
		}
		s.scanned = s.inbox
	}
	data, err := s.client.UIDSearch(&imap.SearchCriteria{}, nil).Wait()
	if err != nil {
		return nil, err
	}
	raw := data.AllUIDs()
	out := make([]uint32, len(raw))
	for i, u := range raw {
		out[i] = uint32(u)
	}
	slices.Sort(out)
	return out, nil
}

func (s *imapSession) FetchMessages(ctx context.Context, uids []uint32) ([]RemoteMessage, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var set imap.UIDSet
	for _, u := range uids {
		set.AddNum(imap.UID(u))
	}
	bodySec := &imap.FetchItemBodySection{Peek: true}
	opts := &imap.FetchOptions{
		UID:          true,
		Flags:        true,
		InternalDate: true,
		BodySection:  []*imap.FetchItemBodySection{bodySec},
	}
	bufs, err := s.client.Fetch(set, opts).Collect()
	if err != nil {
		return nil, err
	}
	out := make([]RemoteMessage, 0, len(bufs))
	for _, buf := range bufs {
		flags := make([]string, len(buf.Flags))
		for i, f := range buf.Flags {
			flags[i] = string(f)
		}
		out = append(out, RemoteMessage{
			UID:          uint32(buf.UID),
			Flags:        flags,
			InternalDate: buf.InternalDate.UTC(),
			Raw:          buf.FindBodySection(bodySec),
		})
	}
	return out, nil
}

func (s *imapSession) FetchFlags(ctx context.Context, uids []uint32) ([]FlagSnapshot, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var set imap.UIDSet
	for _, u := range uids {
		set.AddNum(imap.UID(u))
	}
	bufs, err := s.client.Fetch(set, &imap.FetchOptions{UID: true, Flags: true}).Collect()
	if err != nil {
		return nil, err
	}
	out := make([]FlagSnapshot, 0, len(bufs))
	for _, buf := range bufs {
		flags := make([]string, len(buf.Flags))
		for i, f := range buf.Flags {
			flags[i] = string(f)
		}
		out = append(out, FlagSnapshot{
			UID:   uint32(buf.UID),
			Flags: flags,
		})
	}
	return out, nil
}

func (s *imapSession) Idle(ctx context.Context, maxWait time.Duration, wakeCh <-chan struct{}) error {
	if maxWait <= 0 {
		maxWait = 20 * time.Minute
	}
	if !s.canIdle {
		// Fallback short poll for servers without IDLE.
		poll := min(maxWait, 45*time.Second)
		timer := time.NewTimer(poll)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wakeCh:
			return nil
		case <-timer.C:
			return nil
		}
	}

	if s.inbox != s.scanned {
		return nil
	}

	idleCmd, err := s.client.Idle()
	if err != nil {
		return err
	}
	timer := time.NewTimer(maxWait)
	defer timer.Stop()

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- idleCmd.Wait()
	}()

	select {
	case err := <-doneCh:
		return err
	case <-s.notifyCh:
		if err := idleCmd.Close(); err != nil {
			return err
		}
		return <-doneCh
	case <-wakeCh:
		if err := idleCmd.Close(); err != nil {
			return err
		}
		return <-doneCh
	case <-timer.C:
		if err := idleCmd.Close(); err != nil {
			return err
		}
		return <-doneCh
	case <-ctx.Done():
		_ = idleCmd.Close()
		_ = s.Close()
		return ctx.Err()
	}
}

var errUIDValidityChanged = errors.New("mailbox UIDVALIDITY changed; reconcile before writeback")

// Check the SELECT that actually establishes the read-write session, not
// metadata from an earlier sync or another connection.
func (s *imapSession) selectForWrite(ctx context.Context, mailbox string, validity uint32) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	meta, err := s.client.Select(mailbox, &imap.SelectOptions{ReadOnly: false}).Wait()
	if err != nil {
		return fmt.Errorf("select %s read-write: %w", mailbox, err)
	}
	if validity == 0 || meta.UIDValidity != validity {
		return errUIDValidityChanged
	}
	return nil
}

func (s *imapSession) SetSeen(ctx context.Context, mailbox string, validity, uid uint32, seen bool) error {
	if err := s.selectForWrite(ctx, mailbox, validity); err != nil {
		return err
	}
	var set imap.UIDSet
	set.AddNum(imap.UID(uid))
	op := imap.StoreFlagsAdd
	if !seen {
		op = imap.StoreFlagsDel
	}
	return s.client.Store(set, &imap.StoreFlags{
		Op:     op,
		Silent: true,
		Flags:  []imap.Flag{imap.FlagSeen},
	}, nil).Close()
}

func (s *imapSession) MoveMessage(ctx context.Context, srcMailbox string, validity, uid uint32, destMailbox string, supportsMove bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if IsUnsafeAutoPurgeMailbox(destMailbox) {
		return fmt.Errorf("refusing unsafe auto-purge destination mailbox %q", destMailbox)
	}
	if strings.EqualFold(srcMailbox, destMailbox) {
		return nil
	}
	if err := s.selectForWrite(ctx, srcMailbox, validity); err != nil {
		return err
	}
	var set imap.UIDSet
	set.AddNum(imap.UID(uid))

	if supportsMove && (s.client.Caps().Has(imap.CapMove) || s.client.Caps().Has(imap.CapIMAP4rev2)) {
		if _, err := s.client.Move(set, destMailbox).Wait(); err != nil {
			return fmt.Errorf("imap MOVE %s -> %s: %w", srcMailbox, destMailbox, err)
		}
		return nil
	}

	// Refuse before COPY: a mailbox-wide EXPUNGE would also destroy mail
	// marked deleted by another client.
	if !s.client.Caps().Has(imap.CapUIDPlus) && !s.client.Caps().Has(imap.CapIMAP4rev2) {
		return permanentMutationError{errors.New("safe move requires MOVE or UIDPLUS")}
	}
	if _, err := s.client.Copy(set, destMailbox).Wait(); err != nil {
		return fmt.Errorf("imap COPY %s -> %s: %w", srcMailbox, destMailbox, err)
	}
	if err := s.client.Store(set, &imap.StoreFlags{
		Op:     imap.StoreFlagsAdd,
		Silent: true,
		Flags:  []imap.Flag{imap.FlagDeleted},
	}, nil).Close(); err != nil {
		return fmt.Errorf("imap mark deleted after copy: %w", err)
	}
	if err := s.client.UIDExpunge(set).Close(); err != nil {
		return fmt.Errorf("imap UID EXPUNGE: %w", err)
	}
	return nil
}

func (s *imapSession) Close() error {
	var err error
	s.closeMu.Do(func() {
		err = s.client.Close()
	})
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}
