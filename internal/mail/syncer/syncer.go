package syncer

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aaronl1011/letterbox/internal/mail/accounts"
	"github.com/aaronl1011/letterbox/internal/mail/addresses"
	"github.com/aaronl1011/letterbox/internal/mail/live"
	"github.com/aaronl1011/letterbox/internal/mail/mimeparse"
	"github.com/aaronl1011/letterbox/internal/mail/sanitize"
	"github.com/aaronl1011/letterbox/internal/mail/storage"
)

const (
	defaultInitialWindow = 150
	fetchBatchSize       = 25
	idleRestartInterval  = 20 * time.Minute
	maxBackoff           = 2 * time.Minute
)

// Manager supervises one long-lived IMAP sync/IDLE worker per active account.
type Manager struct {
	store     *storage.Store
	accts     *accounts.Store
	addrs     *addresses.Store
	broker    *live.Broker
	backend   Backend
	log       *slog.Logger
	initMax   int
	idleWait  time.Duration
	aliasWait time.Duration

	mu        sync.Mutex
	rootCtx   context.Context
	cancel    context.CancelFunc
	workers   map[string]*workerHandle
	laterOnce sync.Once
	laterDone chan struct{}
}

type workerHandle struct {
	requested atomic.Bool
	manual    atomic.Bool
	cancel    context.CancelFunc
	wakeCh    chan struct{}
	doneCh    chan struct{}
}

// NewManager creates a syncer manager. If backend is nil, IMAPBackend is used.
func NewManager(
	store *storage.Store,
	accts *accounts.Store,
	addrs *addresses.Store,
	broker *live.Broker,
	backend Backend,
	log *slog.Logger,
) *Manager {
	if backend == nil {
		backend = IMAPBackend{}
	}
	if log == nil {
		log = slog.Default()
	}
	rootCtx, cancel := context.WithCancel(context.Background())
	return &Manager{
		store:     store,
		accts:     accts,
		addrs:     addrs,
		broker:    broker,
		backend:   backend,
		log:       log,
		initMax:   defaultInitialWindow,
		idleWait:  idleRestartInterval,
		aliasWait: 30 * time.Second,
		rootCtx:   rootCtx,
		cancel:    cancel,
		workers:   make(map[string]*workerHandle),
	}
}

// StartAll launches workers for every active account in durable.db and starts the
// background Later-reminder ticker so durable deferrals survive restarts.
func (m *Manager) StartAll(ctx context.Context) error {
	m.startLaterLoop()
	list, err := m.accts.ListAllActive(ctx)
	if err != nil {
		return err
	}
	for _, a := range list {
		m.StartAccount(a)
	}
	return nil
}

func (m *Manager) startLaterLoop() {
	m.laterOnce.Do(func() {
		done := make(chan struct{})
		m.mu.Lock()
		m.laterDone = done
		m.mu.Unlock()
		go func() {
			defer close(done)
			_, _ = m.ProcessDueLater(m.rootCtx, time.Now().UTC())
			t := time.NewTicker(30 * time.Second)
			defer t.Stop()
			gcTick := time.NewTicker(time.Hour)
			defer gcTick.Stop()
			for {
				select {
				case <-m.rootCtx.Done():
					return
				case <-t.C:
					_, _ = m.ProcessDueLater(m.rootCtx, time.Now().UTC())
				case <-gcTick.C:
					_, _ = m.store.CollectGarbageBlobs(m.rootCtx, 15*time.Minute)
				}
			}
		}()
	})
}

// StartAccount starts (or restarts) a supervised worker for acct.
func (m *Manager) StartAccount(acct accounts.Account) {
	m.StopAccount(acct.ID)

	m.mu.Lock()
	if m.rootCtx.Err() != nil {
		m.mu.Unlock()
		return
	}
	wCtx, wCancel := context.WithCancel(m.rootCtx)
	h := &workerHandle{
		cancel: wCancel,
		wakeCh: make(chan struct{}, 1),
		doneCh: make(chan struct{}),
	}
	m.workers[acct.ID] = h
	m.mu.Unlock()

	go m.runWorker(wCtx, acct.OwnerID, acct.ID, h)
}

// StopAccount stops the worker for accountID if running.
func (m *Manager) StopAccount(accountID string) {
	m.mu.Lock()
	h, ok := m.workers[accountID]
	if ok {
		delete(m.workers, accountID)
	}
	m.mu.Unlock()
	if ok {
		h.cancel()
		<-h.doneCh
	}
}

// TriggerSync wakes the account's worker immediately (interrupting IDLE if active).
func (m *Manager) TriggerSync(accountID string) {
	m.wake(accountID, false)
}

// SyncNow also retries failed alias checks without waiting for backoff.
func (m *Manager) SyncNow(accountID string) { m.wake(accountID, true) }

func (m *Manager) wake(accountID string, manual bool) {
	m.mu.Lock()
	h := m.workers[accountID]
	m.mu.Unlock()
	if h != nil {
		if manual {
			h.manual.Store(true)
		}
		h.requested.Store(true)
		select {
		case h.wakeCh <- struct{}{}:
		default:
		}
	}
}

// StopAll cancels every running worker and waits for clean exit.
func (m *Manager) StopAll() {
	m.cancel()
	m.mu.Lock()
	handles := make([]*workerHandle, 0, len(m.workers))
	for id, h := range m.workers {
		handles = append(handles, h)
		delete(m.workers, id)
	}
	laterDone := m.laterDone
	m.mu.Unlock()
	for _, h := range handles {
		<-h.doneCh
	}
	if laterDone != nil {
		<-laterDone
	}
}

func (m *Manager) runWorker(ctx context.Context, ownerID, accountID string, h *workerHandle) {
	defer close(h.doneCh)
	backoff := 2 * time.Second

	for {
		if ctx.Err() != nil {
			return
		}
		acct, err := m.accts.Get(ctx, ownerID, accountID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return
			}
			m.sleepBackoff(ctx, h.wakeCh, backoff)
			backoff = min(backoff*2, maxBackoff)
			continue
		}
		password, err := m.accts.Password(ctx, ownerID, acct.SecretRef)
		if err != nil {
			_ = m.accts.UpdateSyncStatus(ctx, ownerID, accountID, "error", "missing encrypted credential", time.Time{})
			m.sleepBackoff(ctx, h.wakeCh, backoff)
			backoff = min(backoff*2, maxBackoff)
			continue
		}

		sess, err := m.backend.Connect(ctx, acct, password)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			m.log.Warn("syncer: connect failed", "account", acct.PrimaryEmail, "err", err)
			_ = m.accts.UpdateSyncStatus(ctx, ownerID, accountID, "error", err.Error(), time.Time{})
			m.sleepBackoff(ctx, h.wakeCh, backoff)
			backoff = min(backoff*2, maxBackoff)
			continue
		}

		backoff = 2 * time.Second
		sessionErr := m.runSessionLoop(ctx, acct, sess, h)
		_ = sess.Close()
		if ctx.Err() != nil {
			return
		}
		if sessionErr != nil {
			m.log.Warn("syncer: session ended", "account", acct.PrimaryEmail, "err", sessionErr)
			_ = m.accts.UpdateSyncStatus(ctx, ownerID, accountID, "error", sessionErr.Error(), time.Time{})
			m.sleepBackoff(ctx, h.wakeCh, backoff)
			backoff = min(backoff*2, maxBackoff)
		}
	}
}

func (m *Manager) runSessionLoop(ctx context.Context, acct accounts.Account, sess Session, h *workerHandle) error {
	var nextAliases, nextFull time.Time
	var timerOnly bool
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Refresh account metadata in case capabilities/folders changed.
		fresh, err := m.accts.Get(ctx, acct.OwnerID, acct.ID)
		if err != nil {
			return err
		}
		requested := h.requested.Swap(false)
		cycle := &syncCycle{aliasesOnly: timerOnly && !requested, force: h.manual.Swap(false)}
		if _, err := m.syncCycle(ctx, fresh, sess, cycle); err != nil {
			return err
		}
		if !cycle.aliasesOnly {
			_ = m.accts.UpdateSyncStatus(ctx, fresh.OwnerID, fresh.ID, "active", "", time.Now().UTC())
			nextFull = time.Now().Add(m.idleWait)
			if s, ok := sess.(*imapSession); ok && !s.canIdle {
				nextFull = time.Now().Add(min(m.idleWait, 45*time.Second))
			}
		}
		switch {
		case !cycle.enabled:
			nextAliases = time.Time{}
		case cycle.backlog:
			nextAliases = time.Now().Add(2 * time.Second)
		case nextAliases.IsZero() || !time.Now().Before(nextAliases):
			jitter := time.Duration(time.Now().Nanosecond()%11-5) * m.aliasWait / 100
			nextAliases = time.Now().Add(m.aliasWait + jitter)
		}

		// INBOX notifications must not postpone a discovery deadline.
		if _, err := sess.Select(ctx, "INBOX"); err != nil {
			return fmt.Errorf("select INBOX for idle: %w", err)
		}
		wait := max(time.Second, time.Until(nextFull))
		if next, ok, err := m.store.NextRemoteRetry(ctx, acct.ID); err != nil {
			return err
		} else if ok {
			wait = min(wait, max(time.Until(next), time.Second))
		}
		aliasTimer := !nextAliases.IsZero() && time.Until(nextAliases) < wait
		if aliasTimer {
			wait = max(time.Millisecond, time.Until(nextAliases))
		}
		if err := sess.Idle(ctx, wait, h.wakeCh); err != nil {
			return err
		}
		timerOnly = aliasTimer && !time.Now().Before(nextAliases)
	}
}

// SyncAccountOnce connects, runs one incremental sync including opted-in aliases,
// and closes the session. Useful for tests and synchronous manual syncs.
func (m *Manager) SyncAccountOnce(ctx context.Context, acct accounts.Account) (int, error) {
	password, err := m.accts.Password(ctx, acct.OwnerID, acct.SecretRef)
	if err != nil {
		return 0, err
	}
	sess, err := m.backend.Connect(ctx, acct, password)
	if err != nil {
		_ = m.accts.UpdateSyncStatus(ctx, acct.OwnerID, acct.ID, "error", err.Error(), time.Time{})
		return 0, err
	}
	defer func() { _ = sess.Close() }()

	changed, err := m.syncWithSession(ctx, acct, sess)
	if err != nil {
		_ = m.accts.UpdateSyncStatus(ctx, acct.OwnerID, acct.ID, "error", err.Error(), time.Time{})
		return changed, err
	}
	_ = m.accts.UpdateSyncStatus(ctx, acct.OwnerID, acct.ID, "active", "", time.Now().UTC())
	return changed, nil
}

type folderTarget struct {
	name       string
	specialUse string // inbox | sent | archive | alias
	required   bool
	alias      *AliasFolder
}

type syncCycle struct{ aliasesOnly, force, enabled, backlog bool }

func (m *Manager) syncWithSession(ctx context.Context, acct accounts.Account, sess Session) (int, error) {
	return m.syncCycle(ctx, acct, sess, &syncCycle{force: true})
}

func (m *Manager) syncCycle(ctx context.Context, acct accounts.Account, sess Session, cycle *syncCycle) (int, error) {
	pass := &syncPass{manager: m, account: acct, aliasOnly: cycle.aliasesOnly}
	defer pass.publish()
	rules, err := m.addrs.ListRulesByAccount(ctx, acct.OwnerID, acct.ID)
	if err != nil {
		return 0, fmt.Errorf("load address rules: %w", err)
	}
	aliases, err := pass.planAliases(ctx, sess, rules, cycle.force)
	if err != nil {
		return 0, err
	}
	cycle.enabled = pass.aliasReport != nil
	if cycle.aliasesOnly && len(aliases) == 0 {
		if cycle.enabled {
			cycle.backlog = pass.aliasReport.Backlog
		}
		return 0, pass.finishAliases(ctx)
	}
	targets := []folderTarget{
		{name: "INBOX", specialUse: "inbox", required: true},
	}
	if !cycle.aliasesOnly && acct.SentMailbox != "" && !strings.EqualFold(acct.SentMailbox, "INBOX") {
		targets = append(targets, folderTarget{name: acct.SentMailbox, specialUse: "sent", required: false})
	}
	if acct.ArchiveMailbox != "" && !strings.EqualFold(acct.ArchiveMailbox, "INBOX") && !strings.EqualFold(acct.ArchiveMailbox, acct.SentMailbox) {
		targets = append(targets, folderTarget{name: acct.ArchiveMailbox, specialUse: "archive", required: false})
	}

	targets = append(targets, aliases...)
	if err := pass.scan(ctx, sess, targets); err != nil {
		return 0, err
	}
	rescan, err := pass.drainRemoteMutations(ctx, sess)
	if err != nil {
		return 0, err
	}
	if rescan {
		if err := pass.scan(ctx, sess, targets); err != nil {
			return 0, err
		}
	}
	if err := pass.loadPendingFlags(ctx); err != nil {
		return 0, err
	}
	totalChanges := 0
	for _, t := range targets {
		if _, ok := pass.folders[t.name]; !ok {
			continue
		}
		n, err := m.syncMailbox(ctx, pass, rules, sess, t)
		totalChanges += n
		if err != nil {
			if t.alias != nil {
				t.alias.failed()
			}
			if !t.required {
				m.log.Debug("syncer: optional mailbox skipped", "account", acct.PrimaryEmail, "mailbox", t.name, "err", err)
				continue
			}
			return totalChanges, fmt.Errorf("sync %s: %w", t.name, err)
		}
	}
	if !cycle.aliasesOnly {
		if err := m.store.IndexSentRecipients(ctx, acct.OwnerID); err != nil {
			m.log.Warn("syncer: recipient history deferred", "account", acct.ID, "err", err)
		}
	}
	if err := pass.finishAliases(ctx); err != nil {
		return totalChanges, err
	}
	if cycle.enabled {
		cycle.backlog = pass.aliasReport.Backlog
	}
	// Initial downloads can overlap an address edit. The edit's re-attribution
	// only saw rows present at that point; include any late arrivals as well.
	if totalChanges > 0 {
		current, err := m.addrs.ListRulesByAccount(ctx, acct.OwnerID, acct.ID)
		if err != nil {
			return totalChanges, err
		}
		if !slices.Equal(current, rules) {
			_, err = m.ReattributeAccount(ctx, acct.OwnerID, acct.ID)
			return totalChanges, err
		}
	}
	return totalChanges, nil
}

func (m *Manager) syncMailbox(
	ctx context.Context,
	pass *syncPass,
	rules []addresses.Rule,
	sess Session,
	target folderTarget,
) (int, error) {
	acct := pass.account
	observed := pass.folders[target.name]
	allUIDs := observed.uids
	meta, err := sess.Select(ctx, target.name)
	if err != nil {
		return 0, err
	}
	if meta.UIDValidity != observed.meta.UIDValidity {
		return 0, errUIDValidityChanged
	}

	mailboxID := fmt.Sprintf("mb_%s_%s", acct.ID, shortHash(target.name))

	// Load existing mailbox checkpoint + currently tracked UIDs.
	var (
		prevUIDValidity uint32
		prevLastUID     uint32
		knownUIDs       = make(map[uint32]string) // uid -> local_msg_id
	)
	err = m.store.Cache().Read(ctx, func(tx *sql.Tx) error {
		var uv, lu int64
		scanErr := tx.QueryRowContext(ctx,
			`SELECT uidvalidity, last_uid FROM mailboxes WHERE id = ? AND owner_id = ?`,
			mailboxID, acct.OwnerID,
		).Scan(&uv, &lu)
		if scanErr == nil {
			prevUIDValidity = uint32(uv)
			prevLastUID = uint32(lu)
		} else if !errors.Is(scanErr, sql.ErrNoRows) {
			return scanErr
		}
		rows, qErr := tx.QueryContext(ctx,
			`SELECT uid, local_msg_id FROM message_memberships
			 WHERE owner_id = ? AND account_id = ? AND mailbox_id = ? AND uidvalidity = ?`,
			acct.OwnerID, acct.ID, mailboxID, meta.UIDValidity,
		)
		if qErr != nil {
			return qErr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var u uint32
			var lid string
			if err := rows.Scan(&u, &lid); err != nil {
				return err
			}
			knownUIDs[u] = lid
		}
		return rows.Err()
	})
	if err != nil {
		return 0, err
	}

	changes := 0
	reset := prevUIDValidity != 0 && prevUIDValidity != meta.UIDValidity

	// Bound initial window to the most recent m.initMax messages when starting fresh.
	windowUIDs := allUIDs
	if target.alias == nil && !reset && prevLastUID == 0 && len(windowUIDs) > m.initMax {
		windowUIDs = windowUIDs[len(windowUIDs)-m.initMax:]
	}

	remoteSet := make(map[uint32]struct{}, len(allUIDs))
	for _, u := range allUIDs {
		remoteSet[u] = struct{}{}
	}

	// 1. Reconcile expunges (messages removed from this upstream mailbox).
	var expungedUIDs []uint32
	for u := range knownUIDs {
		if _, exists := remoteSet[u]; !exists {
			expungedUIDs = append(expungedUIDs, u)
		}
	}
	if len(expungedUIDs) > 0 {
		if err := pass.removeMemberships(ctx, mailboxID, meta.UIDValidity, expungedUIDs); err != nil {
			return changes, err
		}
		changes += len(expungedUIDs)
		for _, u := range expungedUIDs {
			delete(knownUIDs, u)
		}
	}

	// 2. Fetch missing UIDs in bounded batches.
	var missingUIDs []uint32
	for _, u := range windowUIDs {
		if _, have := knownUIDs[u]; !have {
			missingUIDs = append(missingUIDs, u)
		}
	}
	var progress AliasFolder
	if target.alias != nil {
		progress = *target.alias
		fs, ok := sess.(FolderSession)
		if !ok {
			return changes, errors.New("alias header fetch unavailable")
		}
		missingUIDs, err = progress.inspect(ctx, pass, fs, rules, meta.UIDValidity, missingUIDs)
		if err != nil {
			return changes, err
		}
	}
	for i := 0; i < len(missingUIDs); i += fetchBatchSize {
		end := min(i+fetchBatchSize, len(missingUIDs))
		batch := missingUIDs[i:end]
		fetched, err := sess.FetchMessages(ctx, batch)
		if err != nil {
			return changes, fmt.Errorf("fetch batch: %w", err)
		}
		if target.alias != nil {
			seen := make(map[uint32]bool)
			for _, rm := range fetched {
				if !slices.Contains(batch, rm.UID) || seen[rm.UID] {
					return changes, errIncompleteAlias
				}
				seen[rm.UID] = true
			}
			if len(seen) != len(batch) {
				return changes, errIncompleteAlias
			}
		}
		for _, rm := range fetched {
			if err := m.ingestMessage(ctx, pass, rules, target, mailboxID, meta.UIDValidity, rm); err != nil {
				if target.alias != nil || !errors.Is(err, errMalformed) {
					return changes, err
				}
				m.log.Warn("syncer: skip malformed message", "account", acct.PrimaryEmail, "uid", rm.UID, "err", err)
				continue
			}
			changes++
		}
	}

	// 3. Reconcile \Seen flags on existing UIDs in this mailbox.
	// Inventory the core folders for move detection, but don't refetch
	// their flags every time we download a batch of alias history.
	checkFlags := !pass.aliasOnly || (target.alias != nil && (progress.Remaining == 0 || progress.Stamp != progress.Completed))
	if checkFlags && len(knownUIDs) > 0 {
		existingList := make([]uint32, 0, len(knownUIDs))
		for u := range knownUIDs {
			existingList = append(existingList, u)
		}
		slices.Sort(existingList)
		snaps, err := sess.FetchFlags(ctx, existingList)
		if err != nil {
			return changes, err
		}
		flagUpdates, err := pass.reconcileFlags(ctx, mailboxID, meta.UIDValidity, snaps, knownUIDs)
		if err != nil {
			return changes, err
		}
		changes += flagUpdates
	}

	// Only retire old generations once the replacement inventory was fetched.
	if reset {
		if err := pass.removeMemberships(ctx, mailboxID, meta.UIDValidity, nil); err != nil {
			return changes, err
		}
		changes++
	}

	// 4. Persist mailbox checkpoint.
	var maxUID uint32
	if len(allUIDs) > 0 {
		maxUID = allUIDs[len(allUIDs)-1]
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if err := m.store.Cache().Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO mailboxes(id, owner_id, account_id, name, special_use, uidvalidity, highest_modseq, last_uid, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				special_use = excluded.special_use,
				uidvalidity = excluded.uidvalidity,
				last_uid = excluded.last_uid,
				updated_at = excluded.updated_at`,
			mailboxID, acct.OwnerID, acct.ID, target.name, target.specialUse, int64(meta.UIDValidity), int64(maxUID), now,
		)
		return err
	}); err != nil {
		return changes, err
	}
	if target.alias != nil {
		progress.Matched = len(knownUIDs) + len(missingUIDs)
		progress.Unresolved = len(allUIDs) - progress.Matched - progress.Remaining
		if len(allUIDs) == 0 {
			progress.Low, progress.High = 0, 0
		}
		progress.Completed = progress.Stamp
		progress.Completed.Validity = meta.UIDValidity
		progress.Checked = time.Now().Unix()
		progress.Problem, progress.RetryAt = "", 0
		*target.alias = progress
	}
	return changes, nil
}

var errMalformed = errors.New("malformed message")

func (m *Manager) ingestMessage(
	ctx context.Context,
	pass *syncPass,
	rules []addresses.Rule,
	target folderTarget,
	mailboxID string,
	uidValidity uint32,
	rm RemoteMessage,
) error {
	acct := pass.account
	if len(rm.Raw) == 0 {
		return fmt.Errorf("%w: empty raw body", errMalformed)
	}
	parsed, err := mimeparse.Parse(rm.Raw)
	if err != nil {
		return fmt.Errorf("%w: %w", errMalformed, err)
	}
	var attr addresses.Attribution
	isSent := target.specialUse == "sent"
	switch {
	case target.alias != nil:
		var accept bool
		attr, accept = target.alias.attribute(acct, rules, parsed)
		if !accept {
			return errIncompleteAlias
		}
	case isSent:
		attr = addresses.AttributeSent(rules, acct.ID, acct.PrimaryEmail, parsed)
	default:
		attr = addresses.AttributeInbound(rules, acct.ID, acct.PrimaryEmail, parsed)
	}
	rawBlobHash, err := m.store.PutBlob(ctx, acct.OwnerID, "message/rfc822", rm.Raw)
	if err != nil {
		return fmt.Errorf("store raw eml: %w", err)
	}

	// Resolve stable local_msg_id from durable identity_ledger (reusing existing ID on UIDVALIDITY reset or cross-folder move).
	localMsgID, err := pass.resolveLocalMsgID(ctx, parsed.MessageID, target.name, uidValidity, rm.UID)
	if err != nil {
		return err
	}
	// A bound Bcc delivery carries no visible alias when moved to Archive.
	if target.specialUse == "archive" && pass.aliasReport != nil && len(parsed.To)+len(parsed.Cc) == 0 {
		attr, err = m.archivedAlias(ctx, acct, localMsgID, pass.aliasReport, rules, parsed, attr)
		if err != nil {
			return err
		}
	}

	// Store attachments and inline CID parts in owner-scoped content-addressed blobs.
	type storedAtt struct {
		id          string
		filename    string
		contentType string
		contentID   string
		isInline    bool
		sizeBytes   int
		blobKey     string
	}
	atts := make([]storedAtt, 0, len(parsed.Attachments))
	hasVisibleAttachments := false
	for idx, a := range parsed.Attachments {
		hash, putErr := m.store.PutBlob(ctx, acct.OwnerID, a.ContentType, a.Data)
		if putErr != nil {
			continue
		}
		if !a.IsInline {
			hasVisibleAttachments = true
		}
		atts = append(atts, storedAtt{
			id:          fmt.Sprintf("att_%s_%d", shortHash(localMsgID), idx),
			filename:    a.Filename,
			contentType: a.ContentType,
			contentID:   a.ContentID,
			isInline:    a.IsInline,
			sizeBytes:   len(a.Data),
			blobKey:     hash,
		})
	}

	// Sanitize HTML body (remote images blocked by default; cid: resolved to authenticated route).
	var sanitizedHTML string
	var blockedImages int
	if strings.TrimSpace(parsed.HTMLBody) != "" {
		res := sanitize.HTML(parsed.HTMLBody, sanitize.Options{
			CIDResolver: func(cid string) string {
				return fmt.Sprintf("/mail/messages/%s/cid/%s", url.PathEscape(localMsgID), url.PathEscape(cid))
			},
		})
		sanitizedHTML = res.HTML
		blockedImages = res.BlockedRemoteImages
	}
	if sanitizedHTML == "" {
		sanitizedHTML = sanitize.PlainTextToHTML(parsed.TextBody)
	}

	// Compute local view (honoring durable workflow_overrides, passive routing, and per-address new-sender screening).
	view, deferUntil, deferLabel, reviewState := m.computeView(ctx, acct.OwnerID, localMsgID, target.specialUse, parsed.From.Email, attr)

	receivedAt := parsed.Date
	if receivedAt.IsZero() {
		receivedAt = rm.InternalDate
	}
	if receivedAt.IsZero() {
		receivedAt = time.Now().UTC()
	}

	convID := computeConversationID(parsed.MessageID, parsed.InReplyTo, parsed.References, localMsgID)
	unread := pass.unread(localMsgID, rm.Flags)
	flagsJSON, _ := json.Marshal(rm.Flags)

	// Record durable identity ledger mapping.
	if err := m.store.RecordIdentity(ctx, localMsgID, acct.OwnerID, acct.ID, parsed.MessageID, target.name, int64(uidValidity), int64(rm.UID)); err != nil {
		return err
	}

	// Commit message, membership, and attachments in one cache transaction.
	return pass.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO messages (
				local_msg_id, owner_id, account_id, conversation_id, rfc_message_id, in_reply_to,
				sender_name, sender_email, delivered_to, attribution_confidence, matched_rule_id,
				area_id, view, subject, preview, body_text, sanitized_html, blocked_remote_images,
				raw_blob_key, has_attachments, unread, is_sent, received_at,
				to_header, cc_header, references_hdr, attribution_evidence, matched_rule_pattern,
				defer_until, defer_label, sender_review_state,reply_to_header
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(local_msg_id) DO UPDATE SET
				conversation_id = excluded.conversation_id, in_reply_to = excluded.in_reply_to,
				sender_name = excluded.sender_name, sender_email = excluded.sender_email,
				subject = excluded.subject, preview = excluded.preview, body_text = excluded.body_text,
				sanitized_html = excluded.sanitized_html, blocked_remote_images = excluded.blocked_remote_images,
				raw_blob_key = excluded.raw_blob_key, has_attachments = excluded.has_attachments,
				to_header = excluded.to_header, cc_header = excluded.cc_header, reply_to_header=excluded.reply_to_header,
				references_hdr = excluded.references_hdr, received_at = excluded.received_at,
				delivered_to = excluded.delivered_to,
				attribution_confidence = excluded.attribution_confidence,
				matched_rule_id = excluded.matched_rule_id,
				matched_rule_pattern = excluded.matched_rule_pattern,
				attribution_evidence = excluded.attribution_evidence,
				area_id = excluded.area_id,
				view = excluded.view,
				unread = excluded.unread,
				is_sent = excluded.is_sent,
				defer_until = excluded.defer_until,
				defer_label = excluded.defer_label,
				sender_review_state = excluded.sender_review_state`,
			localMsgID, acct.OwnerID, acct.ID, convID, parsed.MessageID, parsed.InReplyTo,
			parsed.From.Name, parsed.From.Email, attr.DeliveredTo, attr.Confidence, attr.Rule.ID,
			attr.Rule.AreaID, view, parsed.Subject, parsed.Preview, parsed.SearchBody, sanitizedHTML, blockedImages,
			rawBlobHash, boolInt(hasVisibleAttachments), boolInt(unread), boolInt(isSent), receivedAt.UTC().Format(time.RFC3339),
			mimeparse.FormatAddresses(parsed.To), mimeparse.FormatAddresses(parsed.Cc),
			strings.Join(parsed.References, " "), attr.Evidence, attr.Rule.Pattern,
			deferUntil, deferLabel, reviewState, mimeparse.FormatAddresses(parsed.ReplyTo),
		)
		if err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO message_memberships(owner_id, account_id, mailbox_id, uidvalidity, uid, local_msg_id, flags_json)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(owner_id, account_id, mailbox_id, uidvalidity, uid) DO UPDATE SET
				local_msg_id = excluded.local_msg_id,
				flags_json = excluded.flags_json`,
			acct.OwnerID, acct.ID, mailboxID, int64(uidValidity), int64(rm.UID), localMsgID, string(flagsJSON),
		); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx,
			`DELETE FROM message_attachments WHERE owner_id = ? AND local_msg_id = ?`,
			acct.OwnerID, localMsgID,
		); err != nil {
			return err
		}
		for _, a := range atts {
			if _, err := tx.ExecContext(ctx, `
					INSERT INTO message_attachments(id, owner_id, local_msg_id, filename, content_type, content_id, is_inline, size_bytes, blob_key)
					VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				a.id, acct.OwnerID, localMsgID, a.filename, a.contentType, a.contentID, boolInt(a.isInline), a.sizeBytes, a.blobKey,
			); err != nil {
				return err
			}
		}
		return nil
	})
}

// ReattributeAccount re-runs mailbox-scoped delivery attribution for all cached messages
// belonging to accountID after the user adds or edits address rules.
func (m *Manager) ReattributeAccount(ctx context.Context, ownerID, accountID string) (int, error) {
	defer m.TriggerSync(accountID)
	acct, err := m.accts.Get(ctx, ownerID, accountID)
	if err != nil {
		return 0, err
	}
	rules, err := m.addrs.ListRulesByAccount(ctx, ownerID, accountID)
	if err != nil {
		return 0, err
	}

	aliases, err := m.AliasStatus(ctx, ownerID, accountID)
	if err != nil {
		return 0, err
	}
	type msgRow struct {
		folder     string
		id         string
		rawBlobKey string
		isSent     bool
		specialUse string
	}
	var rows []msgRow
	err = m.store.Cache().Read(ctx, func(tx *sql.Tx) error {
		q, err := tx.QueryContext(ctx,
			`SELECT m.local_msg_id,m.raw_blob_key,m.is_sent,COALESCE(b.special_use,'inbox'),COALESCE(b.name,'') FROM messages m
			LEFT JOIN mailboxes b ON b.id=(SELECT b2.id FROM message_memberships mm JOIN mailboxes b2 ON b2.id=mm.mailbox_id
			WHERE mm.local_msg_id=m.local_msg_id AND mm.owner_id=m.owner_id AND mm.uidvalidity=b2.uidvalidity LIMIT 1)
			WHERE m.owner_id=? AND m.account_id=?`,
			ownerID, accountID,
		)
		if err != nil {
			return err
		}
		defer func() { _ = q.Close() }()
		for q.Next() {
			var r msgRow
			var sentInt int
			if err := q.Scan(&r.id, &r.rawBlobKey, &sentInt, &r.specialUse, &r.folder); err != nil {
				return err
			}
			r.isSent = sentInt != 0
			rows = append(rows, r)
		}
		return q.Err()
	})
	if err != nil {
		return 0, err
	}

	pass := &syncPass{manager: m, account: acct}
	defer pass.publish()
	updated := 0
	var firstErr error
	for _, r := range rows {
		if err := ctx.Err(); err != nil {
			return updated, err
		}
		if r.rawBlobKey == "" {
			continue
		}
		obj, err := m.store.OpenBlob(ctx, ownerID, r.rawBlobKey)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		raw, readErr := io.ReadAll(io.LimitReader(obj, mimeparse.MaxRawBytes))
		_ = obj.Close()
		if readErr != nil {
			if firstErr == nil {
				firstErr = readErr
			}
			continue
		}
		parsed, pErr := mimeparse.Parse(raw)
		if pErr != nil {
			if firstErr == nil {
				firstErr = pErr
			}
			continue
		}
		var attr addresses.Attribution
		switch {
		case r.isSent:
			r.specialUse = "sent"
			attr = addresses.AttributeSent(rules, acct.ID, acct.PrimaryEmail, parsed)
		case r.specialUse == "alias":
			f := aliases.Folders[r.folder]
			if aliases.Enabled && aliases.Compatible && (f == nil || f.Missing) {
				continue
			}
			var eligible bool
			attr, eligible = f.attribute(acct, rules, parsed)
			if !aliases.Enabled || !eligible {
				if err := pass.write(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `DELETE FROM message_memberships WHERE owner_id=? AND account_id=? AND local_msg_id=? AND mailbox_id=?`, ownerID, accountID, r.id, "mb_"+accountID+"_"+shortHash(r.folder))
					return err
				}); err != nil {
					return updated, err
				}
				continue
			}
		default:
			attr = addresses.AttributeInbound(rules, acct.ID, acct.PrimaryEmail, parsed)
			if r.specialUse == "archive" && aliases.Enabled && len(parsed.To)+len(parsed.Cc) == 0 {
				attr, err = m.archivedAlias(ctx, acct, r.id, &aliases, rules, parsed, attr)
				if err != nil {
					return updated, err
				}
			}
		}
		view, deferUntil, deferLabel, reviewState := m.computeView(ctx, ownerID, r.id, r.specialUse, parsed.From.Email, attr)
		if err := pass.write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `
				UPDATE messages
				SET delivered_to = ?, attribution_confidence = ?, matched_rule_id = ?,
				    matched_rule_pattern = ?, attribution_evidence = ?, area_id = ?, view = ?,
				    defer_until = ?, defer_label = ?, sender_review_state = ?
				WHERE owner_id = ? AND local_msg_id = ?`,
				attr.DeliveredTo, attr.Confidence, attr.Rule.ID,
				attr.Rule.Pattern, attr.Evidence, attr.Rule.AreaID, view,
				deferUntil, deferLabel, reviewState,
				ownerID, r.id,
			)
			return err
		}); err != nil {
			return updated, err
		}
		updated++
	}
	return updated, firstErr
}

func (m *Manager) computeView(
	ctx context.Context,
	ownerID, localMsgID, specialUse, senderEmail string,
	attr addresses.Attribution,
) (view, deferUntil, deferLabel, reviewState string) {
	// Explicit user workflow override in durable.db always wins (when view is set).
	if ov, found, err := m.store.GetWorkflowOverride(ctx, ownerID, localMsgID); err == nil && found && ov.View != "" {
		rs := ov.SenderReviewState
		if rs == "" {
			rs = "none"
		}
		return ov.View, ov.DeferUntil, ov.DeferLabel, rs
	}

	switch specialUse {
	case "sent":
		return "sent", "", "", "none"
	case "archive":
		return "archive", "", "", "none"
	default:
		// A prior decision belongs to this sender and concrete address, even
		// after editing the rule's default destination or screening switch.
		if senderEmail != "" {
			if dec, found, err := m.store.GetSenderDecision(ctx, ownerID, attr.DeliveredTo, senderEmail); err == nil && found {
				rs := "accepted"
				if dec.Destination == "archive" {
					rs = "declined"
				}
				return dec.Destination, "", "", rs
			}
		}
		// One-off or alias muted ("Keep new mail out of my inbox") — passive, never deletes upstream mail.
		if attr.Rule.SuppressInbox {
			return "archive", "", "", "none"
		}
		// Reading and Receipts bypass screening and route passively on arrival.
		if attr.Rule.DefaultDestination == addresses.DestReading || attr.Rule.DefaultDestination == addresses.DestReceipts {
			return attr.Rule.DefaultDestination, "", "", "none"
		}
		// Per-address screening: unseen senders land in New senders until accepted or declined.
		if attr.Rule.ScreenNewSenders && senderEmail != "" {
			if m.store.HasPriorSentTo(ctx, ownerID, senderEmail) {
				return "inbox", "", "", "accepted"
			}
			return "screening", "", "", "pending"
		}
		if attr.Rule.DefaultDestination != "" {
			return attr.Rule.DefaultDestination, "", "", "none"
		}
		return "inbox", "", "", "none"
	}
}

func (p *syncPass) removeMemberships(ctx context.Context, mailboxID string, validity uint32, expunged []uint32) error {
	return p.write(ctx, func(tx *sql.Tx) error {
		if expunged == nil {
			_, err := tx.ExecContext(ctx, `DELETE FROM message_memberships WHERE mailbox_id = ? AND uidvalidity != ?`, mailboxID, validity)
			return err
		}
		for _, u := range expunged {
			if _, err := tx.ExecContext(ctx, `DELETE FROM message_memberships WHERE mailbox_id = ? AND uidvalidity = ? AND uid = ?`, mailboxID, validity, u); err != nil {
				return err
			}
		}
		return nil
	})
}

var errUnchanged = errors.New("no changed flags")

func (p *syncPass) reconcileFlags(ctx context.Context, mailboxID string, uidValidity uint32, snaps []FlagSnapshot, known map[uint32]string) (int, error) {
	ownerID, accountID := p.account.OwnerID, p.account.ID
	updated := 0
	err := p.write(ctx, func(tx *sql.Tx) error {
		for _, s := range snaps {
			localID, ok := known[s.UID]
			if !ok {
				continue
			}
			unread := boolInt(p.unread(localID, s.Flags))
			var prevUnread int
			if err := tx.QueryRowContext(ctx,
				`SELECT unread FROM messages WHERE owner_id = ? AND local_msg_id = ?`,
				ownerID, localID,
			).Scan(&prevUnread); err != nil {
				return err
			}
			if prevUnread != unread {
				flagsJSON, _ := json.Marshal(s.Flags)
				if _, err := tx.ExecContext(ctx,
					`UPDATE messages SET unread = ? WHERE owner_id = ? AND local_msg_id = ?`,
					unread, ownerID, localID,
				); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx,
					`UPDATE message_memberships SET flags_json = ?
					 WHERE owner_id = ? AND account_id = ? AND mailbox_id = ? AND uidvalidity = ? AND uid = ?`,
					string(flagsJSON), ownerID, accountID, mailboxID, int64(uidValidity), int64(s.UID),
				); err != nil {
					return err
				}
				updated++
			}
		}
		if updated == 0 {
			return errUnchanged
		}
		return nil
	})
	if errors.Is(err, errUnchanged) {
		return 0, nil
	}
	return updated, err
}

func (m *Manager) sleepBackoff(ctx context.Context, wakeCh <-chan struct{}, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-wakeCh:
	case <-t.C:
	}
}

func computeConversationID(msgID, inReplyTo string, refs []string, fallback string) string {
	// Root of References chain, else In-Reply-To, else Message-ID (never subject alone).
	root := ""
	switch {
	case len(refs) > 0 && refs[0] != "":
		root = refs[0]
	case inReplyTo != "":
		root = inReplyTo
	case msgID != "":
		root = msgID
	default:
		return "conv_" + fallback
	}
	return "conv_" + shortHash(strings.ToLower(root))
}

func hasFlag(flags []string, want string) bool {
	for _, f := range flags {
		if strings.EqualFold(f, want) {
			return true
		}
	}
	return false
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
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
