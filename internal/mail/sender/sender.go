package sender

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/aaronl1011/letterbox/internal/mail/accounts"
	"github.com/aaronl1011/letterbox/internal/mail/addresses"
	"github.com/aaronl1011/letterbox/internal/mail/live"
	"github.com/aaronl1011/letterbox/internal/mail/mimeparse"
	"github.com/aaronl1011/letterbox/internal/mail/storage"
)

const DefaultUndoWindow = 7 * time.Second

// SendInput carries the form fields submitted from Compose or Inline Reply.
type SendInput struct {
	ExpectedRevision *int64
	Editor           storage.Editor
	DraftID          string
	AccountID        string
	FromAddress      string
	ToRaw            string
	CcRaw            string
	BccRaw           string
	Subject          string
	BodyText         string
	ReplyToMsgID     string
	InReplyTo        string
	ReferencesHdr    string
}

// SendableOption describes one authorized sending address or wildcard pattern for the UI.
type SendableOption struct {
	Address      string // concrete email or wildcard pattern (*@domain)
	AccountID    string
	Label        string
	IsWildcard   bool
	SendPolicy   string
	PrimaryEmail string
}

// Manager coordinates durable draft→outbound queueing, undo-send cancellation,
// SMTP submission, and Sent IMAP APPEND.
type Manager struct {
	Store      *storage.Store
	Accounts   *accounts.Store
	Addresses  *addresses.Store
	Live       *live.Broker
	Transport  Transport
	UndoWindow time.Duration
	OnSent     func(ownerID, accountID string)
	Log        *slog.Logger

	processMu sync.Mutex // serializes recovery, SMTP and Sent-copy work per worker
	recovered bool
	mu        sync.Mutex
	wakeCh    chan struct{}
	cancel    context.CancelFunc
	wg        sync.WaitGroup
}

// NewManager creates a Manager with LiveTransport and DefaultUndoWindow.
func NewManager(st *storage.Store, accts *accounts.Store, addrs *addresses.Store, broker *live.Broker, log *slog.Logger) *Manager {
	if log == nil {
		log = slog.Default()
	}
	return &Manager{
		Store:      st,
		Accounts:   accts,
		Addresses:  addrs,
		Live:       broker,
		Transport:  LiveTransport{},
		UndoWindow: DefaultUndoWindow,
		Log:        log,
		wakeCh:     make(chan struct{}, 1),
	}
}

// SetTransport safely updates the SMTP/APPEND transport and undo-send window (used by tests).
func (m *Manager) SetTransport(tr Transport, undoWindow time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if tr != nil {
		m.Transport = tr
	}
	m.UndoWindow = undoWindow
}

func (m *Manager) getTransport() Transport {
	m.mu.Lock()
	tr := m.Transport
	m.mu.Unlock()
	if tr == nil {
		return LiveTransport{}
	}
	return tr
}

func (m *Manager) getUndoWindow() time.Duration {
	m.mu.Lock()
	w := m.UndoWindow
	m.mu.Unlock()
	if w < 0 {
		return 0
	}
	return w
}

// Start launches the supervised background outbound worker.
func (m *Manager) Start(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cancel != nil {
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	m.cancel = cancel
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.runLoop(runCtx)
	}()
}

// Stop stops the outbound worker and waits for any in-flight step to exit cleanly.
func (m *Manager) Stop() {
	m.mu.Lock()
	cancel := m.cancel
	m.cancel = nil
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	m.wg.Wait()
}

func (m *Manager) wake() {
	select {
	case m.wakeCh <- struct{}{}:
	default:
	}
}

func (m *Manager) runLoop(ctx context.Context) {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	for {
		for {
			didWork, err := m.ProcessDueOnce(ctx)
			if err != nil && ctx.Err() == nil {
				m.Log.Error("outbound worker error", "err", err)
			}
			if !didWork || ctx.Err() != nil {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-m.wakeCh:
		case <-ticker.C:
		}
	}
}

// Identities is one owner's sending configuration. Compose, replies and the
// queue resolve the same rules, including concrete addresses under a wildcard.
type Identities struct {
	Accounts    []accounts.Account
	Rules       []addresses.Rule
	DefaultName string
}

func (m *Manager) Identities(ctx context.Context, ownerID string) (Identities, error) {
	accts, err := m.Accounts.List(ctx, ownerID)
	if err != nil {
		return Identities{}, err
	}
	rules, err := m.Addresses.ListRules(ctx, ownerID)
	if err != nil {
		return Identities{}, err
	}
	name, err := m.Addresses.DefaultSenderName(ctx, ownerID)
	if err != nil {
		return Identities{}, err
	}
	return Identities{Accounts: accts, Rules: rules, DefaultName: name}, nil
}

// Label is the human-readable From header, never the private mailbox or rule label.
func (ids Identities) Label(preferredAccountID, addr string) string {
	_, rule, err := ids.AuthorizeSender(preferredAccountID, addr)
	if err != nil {
		return ""
	}
	return ids.ruleLabel(rule, strings.ToLower(strings.TrimSpace(addr)))
}

func (ids Identities) ruleLabel(rule addresses.Rule, addr string) string {
	if name := cmp.Or(rule.SenderName, ids.DefaultName); name != "" {
		return name + " <" + addr + ">"
	}
	return addr
}

func (ids Identities) Options(preferredAccountID string) []SendableOption {
	accts, rules := ids.Accounts, ids.Rules
	byAcct := make(map[string]accounts.Account, len(accts))
	for _, a := range accts {
		byAcct[a.ID] = a
	}

	seen := make(map[string]struct{})
	var out []SendableOption
	// First list every connected mailbox primary email.
	for _, a := range accts {
		addr := strings.ToLower(strings.TrimSpace(a.PrimaryEmail))
		if addr == "" {
			continue
		}
		seen[addr] = struct{}{}
		out = append(out, SendableOption{
			Address:      addr,
			AccountID:    a.ID,
			Label:        ids.Label(preferredAccountID, addr),
			SendPolicy:   addresses.SendViaMailbox,
			PrimaryEmail: addr,
		})
	}
	// Then list every enabled alias / wildcard rule.
	for _, r := range rules {
		if !r.CanSend() {
			continue
		}
		acct, ok := byAcct[r.AccountID]
		if !ok {
			continue
		}
		pat := strings.ToLower(strings.TrimSpace(r.Pattern))
		if _, exists := seen[pat]; exists {
			continue
		}
		seen[pat] = struct{}{}
		// The preferred mailbox's exact rule wins outright. Avoid scanning
		// all rules again for every alias in a large single-mailbox setup.
		label := ids.ruleLabel(r, pat)
		if len(accts) > 1 && r.AccountID != preferredAccountID && r.MatchKind == addresses.MatchExact {
			label = ids.Label(preferredAccountID, pat)
		}
		out = append(out, SendableOption{
			Address:      pat,
			AccountID:    r.AccountID,
			Label:        label,
			IsWildcard:   r.MatchKind == addresses.MatchWildcardDomain || r.MatchKind == addresses.MatchPlusTag,
			SendPolicy:   r.SendPolicy,
			PrimaryEmail: acct.PrimaryEmail,
		})
	}
	return out
}

// AuthorizeSender never silently falls back to another From address.
func (ids Identities) AuthorizeSender(preferredAccountID, fromAddr string) (accounts.Account, addresses.Rule, error) {
	addr := strings.ToLower(strings.TrimSpace(fromAddr))
	if addr == "" || !strings.Contains(addr, "@") || strings.ContainsAny(addr, " <>\r\n") {
		return accounts.Account{}, addresses.Rule{}, errors.New("enter a valid From email address")
	}
	accts := ids.Accounts
	if len(accts) == 0 {
		return accounts.Account{}, addresses.Rule{}, errors.New("no connected mailbox available to send mail")
	}

	// Order accounts so preferredAccountID is checked first when provided.
	ordered := make([]accounts.Account, 0, len(accts))
	if preferredAccountID != "" {
		for _, a := range accts {
			if a.ID == preferredAccountID {
				ordered = append(ordered, a)
			}
		}
	}
	for _, a := range accts {
		if a.ID != preferredAccountID {
			ordered = append(ordered, a)
		}
	}

	var receiveOnlyErr error
	for _, a := range ordered {
		rule, ok := addresses.ResolveRule(ids.Rules, a.ID, "", addr)
		if strings.EqualFold(a.PrimaryEmail, addr) {
			// The primary always sends through its mailbox. Only an explicit
			// primary rule may supply its name, never a catch-all on the domain.
			primary := addresses.Rule{AccountID: a.ID, SendPolicy: addresses.SendViaMailbox, Pattern: a.PrimaryEmail}
			if ok && rule.MatchKind == addresses.MatchExact {
				primary.SenderName = rule.SenderName
				primary.Signature = rule.Signature
			}
			return a, primary, nil
		}
		if ok {
			if rule.SendPolicy == addresses.SendViaIdentity && rule.SendSecretRef == "" {
				return accounts.Account{}, addresses.Rule{}, fmt.Errorf("%s needs a dedicated SMTP identity before it can send", addr)
			}
			if rule.CanSend() {
				return a, rule, nil
			}
			receiveOnlyErr = fmt.Errorf("%s is receive-only and cannot be used to send", addr)
		}
	}
	if receiveOnlyErr != nil {
		return accounts.Account{}, addresses.Rule{}, receiveOnlyErr
	}
	return accounts.Account{}, addresses.Rule{}, fmt.Errorf("%s is not an authorized sending address on any connected mailbox", addr)
}

// QueueSend validates sender authorization, freezes an RFC 5322 MIME blob, persists a durable
// outbound_operation delayed by UndoWindow, deletes the active draft, and wakes the worker.
func (m *Manager) QueueSend(ctx context.Context, ownerID string, in SendInput) (storage.OutboundOp, error) {
	from := strings.ToLower(strings.TrimSpace(in.FromAddress))
	ids, err := m.Identities(ctx, ownerID)
	if err != nil {
		return storage.OutboundOp{}, err
	}
	acct, rule, err := ids.AuthorizeSender(in.AccountID, from)
	if err != nil {
		return storage.OutboundOp{}, err
	}

	toList, err := ParseAddressList(in.ToRaw)
	if err != nil {
		return storage.OutboundOp{}, fmt.Errorf("invalid To: %w", err)
	}
	ccList, err := ParseAddressList(in.CcRaw)
	if err != nil {
		return storage.OutboundOp{}, fmt.Errorf("invalid Cc: %w", err)
	}
	bccList, err := ParseAddressList(in.BccRaw)
	if err != nil {
		return storage.OutboundOp{}, fmt.Errorf("invalid Bcc: %w", err)
	}

	// Build deduplicated envelope RCPT TO list (To + Cc + Bcc).
	seen := make(map[string]struct{})
	var rcpts []string
	for _, grp := range [][]string{toList, ccList, bccList} {
		for _, r := range grp {
			if _, dup := seen[r]; dup {
				continue
			}
			seen[r] = struct{}{}
			rcpts = append(rcpts, r)
		}
	}
	if len(rcpts) == 0 {
		return storage.OutboundOp{}, errors.New("add at least one recipient in To, Cc, or Bcc")
	}

	var files []File
	var total int64
	for _, file := range in.Editor.Files {
		total += file.SizeBytes
		if total > mimeparse.MaxRawBytes || file.SizeBytes > mimeparse.MaxAttachmentBytes {
			return storage.OutboundOp{}, fmt.Errorf("%s exceeds the message limit", file.Filename)
		}
		obj, err := m.Store.OpenBlob(ctx, ownerID, file.BlobKey)
		if err != nil {
			return storage.OutboundOp{}, fmt.Errorf("cannot open %s; attach it again", file.Filename)
		}
		data, err := io.ReadAll(io.LimitReader(obj, mimeparse.MaxAttachmentBytes+1))
		_ = obj.Close()
		if err != nil || int64(len(data)) != file.SizeBytes {
			return storage.OutboundOp{}, fmt.Errorf("cannot read %s; attach it again", file.Filename)
		}
		files = append(files, File{file.Filename, file.ContentType, data})
	}
	body := in.BodyText
	for _, block := range []string{in.Editor.Signature, in.Editor.Quote} {
		if block != "" {
			body += "\n\n" + block
		}
	}
	msgID := GenerateMessageID(from)
	rawMIME, err := BuildMIME(OutgoingMessage{
		MessageID:  msgID,
		Date:       time.Now().UTC(),
		From:       from,
		FromName:   cmp.Or(rule.SenderName, ids.DefaultName),
		To:         toList,
		Cc:         ccList,
		Subject:    in.Subject,
		InReplyTo:  in.InReplyTo,
		References: in.ReferencesHdr,
		BodyText:   body, Files: files, Bcc: bccList,
	})
	if err != nil {
		return storage.OutboundOp{}, err
	}

	blobKey, err := m.Store.PutBlob(ctx, ownerID, "message/rfc822", rawMIME)
	if err != nil {
		return storage.OutboundOp{}, err
	}

	rcptJSONBytes, _ := json.Marshal(rcpts)
	toDisplay := strings.Join(toList, ", ")
	if toDisplay == "" {
		toDisplay = strings.Join(rcpts, ", ")
	}
	draftID := strings.TrimSpace(in.DraftID)
	if draftID == "" {
		draftID = newID("drf")
	}

	window := m.getUndoWindow()
	sendAfter := time.Now().UTC().Add(window).Format(time.RFC3339Nano)

	op := storage.OutboundOp{
		ExpectedRevision: in.ExpectedRevision, Files: in.Editor.Files,
		ID:              newID("out"),
		OwnerID:         ownerID,
		DraftID:         draftID,
		AccountID:       acct.ID,
		FromAddress:     from,
		RFCMessageID:    msgID,
		MimeBlobKey:     blobKey,
		RcptJSON:        string(rcptJSONBytes),
		ToDisplay:       toDisplay,
		Subject:         strings.TrimSpace(in.Subject),
		Status:          "queued",
		SendAfter:       sendAfter,
		SentAppendState: "pending",
	}
	if rule.SendPolicy == addresses.SendViaIdentity {
		op.SendUsername, op.SendSecretRef = from, rule.SendSecretRef
	}
	// Keep display names in the private snapshot; the SMTP envelope remains bare.
	in.Editor.To, in.Editor.Cc, in.Editor.Bcc = in.ToRaw, in.CcRaw, in.BccRaw
	addressesJSON := func(list []string) string { raw, _ := json.Marshal(list); return string(raw) }
	snapshot, err := json.Marshal(storage.Draft{
		Editor: in.Editor,
		ID:     draftID, OwnerID: ownerID, AccountID: acct.ID, FromAddress: from,
		ToJSON: addressesJSON(toList), CcJSON: addressesJSON(ccList), BccJSON: addressesJSON(bccList),
		Subject: in.Subject, BodyText: in.BodyText, ReplyToMsgID: in.ReplyToMsgID,
		InReplyTo: in.InReplyTo, ReferencesHdr: in.ReferencesHdr,
	})
	if err != nil {
		return storage.OutboundOp{}, err
	}
	op.DraftSnapshot = string(snapshot)
	if err := m.Store.EnqueueOutbound(ctx, op); err != nil {
		return storage.OutboundOp{}, err
	}
	m.notifyOwner(ctx, ownerID)
	m.wake()
	return op, nil
}

// Cancel attempts to cancel a queued outbound op during the undo-send window.
// If cancelled, the draft is restored to durable.db so the user loses nothing.
func (m *Manager) Cancel(ctx context.Context, ownerID, opID string) (storage.Draft, bool, error) {
	op, cancelled, err := m.Store.CancelOutbound(ctx, ownerID, opID)
	if err != nil {
		return storage.Draft{}, false, err
	}
	if !cancelled {
		return storage.Draft{}, false, nil
	}
	var draft storage.Draft
	if op.DraftSnapshot != "" {
		draft, err = m.Store.GetDraft(ctx, ownerID, op.DraftID)
	} else {
		draft, err = m.restoreDraftFromOp(ctx, op)
	}
	if err != nil {
		return storage.Draft{}, true, err
	}
	m.notifyOwner(ctx, ownerID)
	return draft, true, nil
}

// ProcessDueOnce claims at most one due queued outbound operation, submits it via SMTP,
// runs IMAP Sent APPEND when configured, and notifies SSE. Returns (true, nil) if an op was processed.
func (m *Manager) ProcessDueOnce(ctx context.Context) (bool, error) {
	m.processMu.Lock()
	defer m.processMu.Unlock()
	if !m.recovered {
		owners, err := m.Store.RecoverInterrupted(ctx)
		if err != nil {
			return false, err
		}
		for owner := range owners {
			m.notifyOwner(ctx, owner)
		}
		m.recovered = true
	}
	op, found, err := m.Store.ClaimDueOutbound(ctx, time.Now())
	if err != nil {
		return false, err
	}
	if !found {
		op, found, err = m.Store.ClaimSentAppend(ctx, time.Now())
		if err != nil || !found {
			return false, err
		}
		return true, m.saveSent(ctx, op)
	}
	m.notifyOwner(ctx, op.OwnerID)
	err = m.executeOp(ctx, op)
	if err != nil {
		m.recovered = false
	}
	return true, err
}

func (m *Manager) executeOp(ctx context.Context, op storage.OutboundOp) error {
	fail := func(msg string) error {
		final, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := m.Store.MarkOutboundFailed(final, op.ID, msg); err != nil {
			return err
		}
		defer m.notifyOwner(final, op.OwnerID)
		if op.DraftSnapshot == "" {
			_, err := m.restoreDraftFromOp(final, op)
			return err
		}
		return nil
	}

	acct, err := m.Accounts.Get(ctx, op.OwnerID, op.AccountID)
	if err != nil {
		return fail("connected mailbox not found: " + err.Error())
	}
	var password string
	username := loginUser(acct)
	if op.SendSecretRef != "" {
		raw, err := m.Store.Secrets.Get(ctx, op.OwnerID, op.SendSecretRef)
		if err != nil {
			return fail("load sending credential: " + err.Error())
		}
		password = string(raw)
		username = cmp.Or(op.SendUsername, op.FromAddress)
	} else {
		password, err = m.Accounts.Password(ctx, op.OwnerID, acct.SecretRef)
		if err != nil {
			return fail("load mailbox password: " + err.Error())
		}
	}

	rawMIME, err := m.frozenMessage(ctx, op)
	if err != nil {
		return fail("read frozen message: " + err.Error())
	}

	var rcpts []string
	if err := json.Unmarshal([]byte(op.RcptJSON), &rcpts); err != nil || len(rcpts) == 0 {
		return fail("invalid recipient list")
	}

	transport := m.getTransport()

	// Zero silent fallback: submit with the exact op.FromAddress; surface any SMTP error verbatim.
	smtpCfg := SMTPConfig{
		Host:     acct.SMTPHost,
		Port:     acct.SMTPPort,
		TLSMode:  acct.SMTPTLS,
		Username: username,
		Password: password,
	}
	err = transport.SendSMTP(ctx, smtpCfg, op.FromAddress, rcpts, rawMIME)
	// A shutdown must not discard a known SMTP result. Only use the detached
	// deadline for committing that result, never to start another delivery.
	final, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if errors.Is(err, ErrDeliveryUncertain) {
		defer m.notifyOwner(final, op.OwnerID)
		return m.Store.MarkOutboundUncertain(final, op.ID, err.Error())
	}
	if err != nil {
		return fail(err.Error())
	}
	state := "skipped"
	if acct.AppendSent {
		state = "pending"
	}
	if err := m.Store.MarkOutboundSent(final, op.ID, state, ""); err != nil {
		return err
	}
	m.notifyOwner(final, op.OwnerID)
	if acct.AppendSent {
		return m.saveSent(ctx, op)
	}
	if m.OnSent != nil {
		m.OnSent(op.OwnerID, op.AccountID)
	}
	return nil
}

func (m *Manager) frozenMessage(ctx context.Context, op storage.OutboundOp) ([]byte, error) {
	obj, err := m.Store.OpenBlob(ctx, op.OwnerID, op.MimeBlobKey)
	if err != nil {
		return nil, err
	}
	defer func() { _ = obj.Close() }()
	return io.ReadAll(obj)
}

// saveSent never enters SMTP. IMAP always authenticates as the receiving
// mailbox, even when the SMTP submission used a dedicated sending identity.
func (m *Manager) saveSent(ctx context.Context, op storage.OutboundOp) error {
	err := m.appendSent(ctx, op)
	final, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	defer m.notifyOwner(final, op.OwnerID)
	if err != nil {
		return m.Store.RecordAppendFailure(final, op, err.Error())
	}
	if err := m.Store.MarkOutboundSent(final, op.ID, "done", ""); err != nil {
		return err
	}
	if m.OnSent != nil {
		m.OnSent(op.OwnerID, op.AccountID)
	}
	return nil
}

func (m *Manager) appendSent(ctx context.Context, op storage.OutboundOp) error {
	acct, err := m.Accounts.Get(ctx, op.OwnerID, op.AccountID)
	if err != nil {
		return err
	}
	password, err := m.Accounts.Password(ctx, op.OwnerID, acct.SecretRef)
	if err != nil {
		return err
	}
	raw, err := m.frozenMessage(ctx, op)
	if err != nil {
		return err
	}
	return m.getTransport().AppendSent(ctx, acct, password, raw)
}

// restoreDraftFromOp supports operations queued before draft snapshots existed.
func (m *Manager) restoreDraftFromOp(ctx context.Context, op storage.OutboundOp) (storage.Draft, error) {
	draftID := op.DraftID
	if draftID == "" {
		draftID = newID("drf")
	}
	d := storage.Draft{
		ID:          draftID,
		OwnerID:     op.OwnerID,
		AccountID:   op.AccountID,
		FromAddress: op.FromAddress,
		Subject:     op.Subject,
	}

	if rcObj, err := m.Store.OpenBlob(ctx, op.OwnerID, op.MimeBlobKey); err == nil {
		raw, readErr := io.ReadAll(rcObj)
		_ = rcObj.Close()
		if readErr == nil {
			if parsed, parseErr := mimeparse.Parse(raw); parseErr == nil {
				toList := make([]string, 0, len(parsed.To))
				for _, a := range parsed.To {
					if a.Email != "" {
						toList = append(toList, strings.ToLower(a.Email))
					}
				}
				ccList := make([]string, 0, len(parsed.Cc))
				for _, a := range parsed.Cc {
					if a.Email != "" {
						ccList = append(ccList, strings.ToLower(a.Email))
					}
				}
				toJSON, _ := json.Marshal(toList)
				ccJSON, _ := json.Marshal(ccList)
				d.ToJSON = string(toJSON)
				d.CcJSON = string(ccJSON)
				d.BodyText = parsed.TextBody
				d.InReplyTo = parsed.InReplyTo
				d.ReferencesHdr = strings.Join(parsed.References, " ")
				if parsed.Subject != "" {
					d.Subject = parsed.Subject
				}

				// Recover any Bcc recipients (present in rcpt_json but not in To/Cc headers).
				var allRcpts []string
				if json.Unmarshal([]byte(op.RcptJSON), &allRcpts) == nil {
					headerSet := make(map[string]struct{}, len(toList)+len(ccList))
					for _, a := range toList {
						headerSet[a] = struct{}{}
					}
					for _, a := range ccList {
						headerSet[a] = struct{}{}
					}
					var bccList []string
					for _, r := range allRcpts {
						if _, ok := headerSet[r]; !ok {
							bccList = append(bccList, r)
						}
					}
					if len(bccList) > 0 {
						bccJSON, _ := json.Marshal(bccList)
						d.BccJSON = string(bccJSON)
					}
				}
			}
		}
	}
	if d.ToJSON == "" {
		d.ToJSON = op.RcptJSON
	}
	if err := m.Store.SaveDraft(ctx, d); err != nil {
		return d, err
	}
	return d, nil
}

func (m *Manager) notifyOwner(ctx context.Context, ownerID string) {
	rev, err := m.Store.BumpOwnerRevision(ctx, ownerID)
	if err != nil {
		return
	}
	if m.Live != nil {
		_ = m.Live.Publish(live.Signal{
			OwnerID:  ownerID,
			Revision: rev,
		})
	}
}

func newID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}
