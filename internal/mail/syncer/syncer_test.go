package syncer

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aaronl1011/letterbox/internal/mail/accounts"
	"github.com/aaronl1011/letterbox/internal/mail/addresses"
	"github.com/aaronl1011/letterbox/internal/mail/live"
	"github.com/aaronl1011/letterbox/internal/mail/storage"
	"github.com/aaronl1011/letterbox/internal/platform/bus"
)

type fakeMailbox struct {
	uidValidity uint32
	msgs        map[uint32]RemoteMessage
}

type fakeAccountData struct {
	mu    sync.Mutex
	boxes map[string]*fakeMailbox
}

type fakeBackend struct {
	mu       sync.Mutex
	accounts map[string]*fakeAccountData
}

func (b *fakeBackend) Connect(_ context.Context, acct accounts.Account, _ string) (Session, error) {
	b.mu.Lock()
	data := b.accounts[acct.PrimaryEmail]
	b.mu.Unlock()
	if data == nil {
		return nil, errors.New("unknown test account")
	}
	return &fakeSession{data: data}, nil
}

type fakeSession struct {
	data     *fakeAccountData
	selected string
}

func (s *fakeSession) Select(_ context.Context, mailbox string) (MailboxMeta, error) {
	s.data.mu.Lock()
	defer s.data.mu.Unlock()
	mb, ok := s.data.boxes[mailbox]
	if !ok {
		return MailboxMeta{}, errors.New("mailbox not found")
	}
	s.selected = mailbox
	return MailboxMeta{Name: mailbox, UIDValidity: mb.uidValidity, NumMessages: uint32(len(mb.msgs))}, nil
}

func (s *fakeSession) SearchAllUIDs(_ context.Context) ([]uint32, error) {
	s.data.mu.Lock()
	defer s.data.mu.Unlock()
	mb := s.data.boxes[s.selected]
	var out []uint32
	for u := range mb.msgs {
		out = append(out, u)
	}
	slices.Sort(out)
	return out, nil
}

func (s *fakeSession) FetchMessages(_ context.Context, uids []uint32) ([]RemoteMessage, error) {
	s.data.mu.Lock()
	defer s.data.mu.Unlock()
	mb := s.data.boxes[s.selected]
	var out []RemoteMessage
	for _, u := range uids {
		if m, ok := mb.msgs[u]; ok {
			out = append(out, m)
		}
	}
	return out, nil
}

func (s *fakeSession) FetchFlags(_ context.Context, uids []uint32) ([]FlagSnapshot, error) {
	s.data.mu.Lock()
	defer s.data.mu.Unlock()
	mb := s.data.boxes[s.selected]
	var out []FlagSnapshot
	for _, u := range uids {
		if m, ok := mb.msgs[u]; ok {
			out = append(out, FlagSnapshot{UID: u, Flags: m.Flags})
		}
	}
	return out, nil
}

func (s *fakeSession) Idle(ctx context.Context, _ time.Duration, wakeCh <-chan struct{}) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-wakeCh:
		return nil
	}
}

func (s *fakeSession) SetSeen(_ context.Context, mailbox string, uid uint32, seen bool) error {
	s.data.mu.Lock()
	defer s.data.mu.Unlock()
	mb, ok := s.data.boxes[mailbox]
	if !ok {
		return errors.New("mailbox not found")
	}
	msg, ok := mb.msgs[uid]
	if !ok {
		return errors.New("uid not found")
	}
	var next []string
	for _, f := range msg.Flags {
		if f != `\Seen` {
			next = append(next, f)
		}
	}
	if seen {
		next = append(next, `\Seen`)
	}
	msg.Flags = next
	mb.msgs[uid] = msg
	return nil
}

func (s *fakeSession) MoveMessage(_ context.Context, srcMailbox string, uid uint32, destMailbox string, _ bool) error {
	if IsUnsafeAutoPurgeMailbox(destMailbox) {
		return errors.New("unsafe auto-purge destination")
	}
	s.data.mu.Lock()
	defer s.data.mu.Unlock()
	src, ok := s.data.boxes[srcMailbox]
	if !ok {
		return errors.New("src not found")
	}
	dst, ok := s.data.boxes[destMailbox]
	if !ok {
		dst = &fakeMailbox{uidValidity: 500, msgs: map[uint32]RemoteMessage{}}
		s.data.boxes[destMailbox] = dst
	}
	msg, ok := src.msgs[uid]
	if !ok {
		return errors.New("uid not found")
	}
	var maxUID uint32
	for u := range dst.msgs {
		if u > maxUID {
			maxUID = u
		}
	}
	newUID := maxUID + 1
	msg.UID = newUID
	dst.msgs[newUID] = msg
	delete(src.msgs, uid)
	return nil
}

func (s *fakeSession) Close() error { return nil }

func TestSyncTwoMigaduAccountsAttributionIdempotencyAndUIDValidityReset(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	st, err := storage.Open(ctx, dir, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	b, err := bus.Start(bus.Options{StoreDir: dir + "/nats"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close(ctx) }()
	broker := live.New(b.Conn)

	addrStore := addresses.NewStore(st)
	acctStore := accounts.NewStore(st, addrStore)
	areas, err := addrStore.EnsureDefaultAreas(ctx, "owner-1")
	if err != nil {
		t.Fatal(err)
	}
	personalArea, workArea := areas[0], areas[1]

	personalAcct, err := acctStore.Create(ctx, "owner-1", accounts.CreateInput{
		Name: "Personal", PrimaryEmail: "mail@aaronlewis.online", Password: "pw1",
		IMAPHost: "imap.migadu.com", IMAPPort: 993, SMTPHost: "smtp.migadu.com", SMTPPort: 465,
		AppendSent: true, ArchiveMailbox: "Archive", SentMailbox: "Sent", AreaID: personalArea.ID,
	}, accounts.ProbeResult{SupportsIDLE: true, ArchiveMailbox: "Archive", SentMailbox: "Sent"})
	if err != nil {
		t.Fatal(err)
	}

	workAcct, err := acctStore.Create(ctx, "owner-1", accounts.CreateInput{
		Name: "Work", PrimaryEmail: "work@aaronlewis.online", Password: "pw2",
		IMAPHost: "imap.migadu.com", IMAPPort: 993, SMTPHost: "smtp.migadu.com", SMTPPort: 465,
		AppendSent: true, ArchiveMailbox: "Archive", SentMailbox: "Sent", AreaID: workArea.ID,
	}, accounts.ProbeResult{SupportsIDLE: true, ArchiveMailbox: "Archive", SentMailbox: "Sent"})
	if err != nil {
		t.Fatal(err)
	}

	// Add Migadu aliases + wildcard subdomain rule.
	for _, r := range []addresses.Rule{
		{OwnerID: "owner-1", AccountID: personalAcct.ID, Pattern: "read@aaronlewis.online", FriendlyName: "Reading", AreaID: personalArea.ID, DefaultDestination: addresses.DestReading, SendPolicy: addresses.SendDisabled},
		{OwnerID: "owner-1", AccountID: personalAcct.ID, Pattern: "shopping@aaronlewis.online", FriendlyName: "Shopping", AreaID: personalArea.ID, DefaultDestination: addresses.DestReceipts, SendPolicy: addresses.SendDisabled},
		{OwnerID: "owner-1", AccountID: personalAcct.ID, Pattern: "*@mail.aaronlewis.online", FriendlyName: "Mail subdomain", AreaID: personalArea.ID, DefaultDestination: addresses.DestInbox, SendPolicy: addresses.SendViaMailbox},
		{OwnerID: "owner-1", AccountID: workAcct.ID, Pattern: "dev@aaronlewis.online", FriendlyName: "Dev", AreaID: workArea.ID, DefaultDestination: addresses.DestInbox, SendPolicy: addresses.SendViaIdentity},
	} {
		if _, err := addrStore.UpsertRule(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	personalData := &fakeAccountData{
		boxes: map[string]*fakeMailbox{
			"INBOX": {
				uidValidity: 100,
				msgs: map[uint32]RemoteMessage{
					1: {UID: 1, Flags: nil, InternalDate: time.Now(), Raw: []byte("Delivered-To: read@aaronlewis.online\r\nFrom: Stratechery <ben@stratechery.com>\r\nTo: read@aaronlewis.online\r\nSubject: Weekly Essay\r\nMessage-ID: <essay-1@stratechery.com>\r\n\r\nLong essay about platforms.")},
					2: {UID: 2, Flags: nil, InternalDate: time.Now(), Raw: []byte("Delivered-To: airbnb@mail.aaronlewis.online\r\nFrom: Airbnb <auto@airbnb.com>\r\nTo: airbnb@mail.aaronlewis.online\r\nSubject: Kyoto booking\r\nMessage-ID: <kyoto-1@airbnb.com>\r\n\r\nConfirmed stay.")},
				},
			},
			"Sent": {
				uidValidity: 200,
				msgs: map[uint32]RemoteMessage{
					10: {UID: 10, Flags: []string{`\Seen`}, InternalDate: time.Now(), Raw: []byte("From: airbnb@mail.aaronlewis.online\r\nTo: host@airbnb.com\r\nSubject: Re: Kyoto booking\r\nIn-Reply-To: <kyoto-1@airbnb.com>\r\nMessage-ID: <reply-1@mail.aaronlewis.online>\r\n\r\nThanks, arriving at 4pm!")},
				},
			},
		},
	}
	workData := &fakeAccountData{
		boxes: map[string]*fakeMailbox{
			"INBOX": {
				uidValidity: 300,
				msgs: map[uint32]RemoteMessage{
					5: {UID: 5, Flags: nil, InternalDate: time.Now(), Raw: []byte("Delivered-To: dev@aaronlewis.online\r\nFrom: CI Bot <ci@github.com>\r\nTo: dev@aaronlewis.online\r\nSubject: Build green\r\nMessage-ID: <ci-5@github.com>\r\n\r\nAll tests passed.")},
				},
			},
		},
	}

	fb := &fakeBackend{accounts: map[string]*fakeAccountData{
		"mail@aaronlewis.online": personalData,
		"work@aaronlewis.online": workData,
	}}
	mgr := NewManager(st, acctStore, addrStore, broker, fb, nil)

	// Subscribe to live invalidation signals before syncing.
	sigCh, err := broker.Subscribe(ctx, "owner-1", 0, st.CacheRevision)
	if err != nil {
		t.Fatal(err)
	}

	n1, err := mgr.SyncAccountOnce(ctx, personalAcct)
	if err != nil || n1 != 3 {
		t.Fatalf("personal sync: n=%d err=%v", n1, err)
	}
	n2, err := mgr.SyncAccountOnce(ctx, workAcct)
	if err != nil || n2 != 1 {
		t.Fatalf("work sync: n=%d err=%v", n2, err)
	}

	// Verify live SSE signal fired post-commit.
	select {
	case sig := <-sigCh:
		if sig.Revision == 0 {
			t.Fatalf("expected non-zero revision in signal: %+v", sig)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for live cache invalidation signal")
	}

	// Re-syncing must be idempotent (0 changes, still 4 messages total).
	nAgain, err := mgr.SyncAccountOnce(ctx, personalAcct)
	if err != nil || nAgain != 0 {
		t.Fatalf("expected 0 changes on idempotent resync, got n=%d err=%v", nAgain, err)
	}

	// Check attribution & views in mailcache.db.
	checkMsg := func(rfcID, wantDelivered, wantView, wantArea string) string {
		t.Helper()
		var localID, delivered, view, area string
		err := st.Cache().Read(ctx, func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx,
				`SELECT local_msg_id, delivered_to, view, area_id FROM messages WHERE owner_id = 'owner-1' AND rfc_message_id = ?`,
				rfcID,
			).Scan(&localID, &delivered, &view, &area)
		})
		if err != nil {
			t.Fatalf("query %s: %v", rfcID, err)
		}
		if delivered != wantDelivered || view != wantView || area != wantArea {
			t.Fatalf("%s got (%s, %s, %s), want (%s, %s, %s)", rfcID, delivered, view, area, wantDelivered, wantView, wantArea)
		}
		return localID
	}

	kyotoLocalID := checkMsg("kyoto-1@airbnb.com", "airbnb@mail.aaronlewis.online", "inbox", personalArea.ID)
	checkMsg("essay-1@stratechery.com", "read@aaronlewis.online", "reading", personalArea.ID)
	checkMsg("reply-1@mail.aaronlewis.online", "airbnb@mail.aaronlewis.online", "sent", personalArea.ID)
	checkMsg("ci-5@github.com", "dev@aaronlewis.online", "inbox", workArea.ID)

	// Simulate UIDVALIDITY reset + \Seen flag update on personal INBOX.
	personalData.mu.Lock()
	personalData.boxes["INBOX"].uidValidity = 999
	msg2 := personalData.boxes["INBOX"].msgs[2]
	msg2.UID = 42
	msg2.Flags = []string{`\Seen`}
	delete(personalData.boxes["INBOX"].msgs, 2)
	personalData.boxes["INBOX"].msgs[42] = msg2
	personalData.mu.Unlock()

	if _, err := mgr.SyncAccountOnce(ctx, personalAcct); err != nil {
		t.Fatal(err)
	}

	// local_msg_id for kyoto-1 must stay identical (via identity_ledger), unread must now be 0, total count still 4!
	var count, unread int
	var newLocalID string
	_ = st.Cache().Read(ctx, func(tx *sql.Tx) error {
		_ = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE owner_id = 'owner-1'`).Scan(&count)
		return tx.QueryRowContext(ctx, `SELECT local_msg_id, unread FROM messages WHERE rfc_message_id = 'kyoto-1@airbnb.com'`).Scan(&newLocalID, &unread)
	})
	if count != 4 {
		t.Fatalf("expected 4 total messages after UIDVALIDITY reset (no duplicates), got %d", count)
	}
	if newLocalID != kyotoLocalID || unread != 0 {
		t.Fatalf("UIDVALIDITY reset broke identity or flag sync: id=%s (want %s) unread=%d", newLocalID, kyotoLocalID, unread)
	}

	// FTS5 search works locally!
	var ftsSubject string
	err = st.Cache().Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx,
			`SELECT m.subject FROM messages m JOIN messages_fts f ON f.rowid = m.rowid WHERE m.owner_id = 'owner-1' AND messages_fts MATCH ?`,
			`"platforms"`,
		).Scan(&ftsSubject)
	})
	if err != nil || !strings.Contains(ftsSubject, "Weekly Essay") {
		t.Fatalf("FTS5 search failed: subject=%q err=%v", ftsSubject, err)
	}
}

func TestSyncerWritebackReadUnreadArchiveAndAutoPurgeGuard(t *testing.T) {
	// 1. Auto-purge safety guard.
	for _, bad := range []string{"Trash", "INBOX.Trash", "[Gmail]/Trash", "Spam", "Junk", "Deleted Items", "Bin", ""} {
		if !IsUnsafeAutoPurgeMailbox(bad) {
			t.Errorf("expected %q to be blocked as unsafe auto-purge mailbox", bad)
		}
	}
	for _, okBox := range []string{"Archive", "INBOX.Archive", "All Mail"} {
		if IsUnsafeAutoPurgeMailbox(okBox) {
			t.Errorf("expected %q to be allowed as safe archive mailbox", okBox)
		}
	}

	// 2. Full Read/Unread + Archive + Unarchive writeback & reconciliation.
	ctx := context.Background()
	st, err := storage.Open(ctx, t.TempDir(), []byte("01234567890123456789012345678901"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	addrStore := addresses.NewStore(st)
	acctStore := accounts.NewStore(st, addrStore)
	areas, err := addrStore.EnsureDefaultAreas(ctx, "owner-1")
	if err != nil {
		t.Fatal(err)
	}
	acct, err := acctStore.Create(ctx, "owner-1", accounts.CreateInput{
		PrimaryEmail:   "mail@aaronlewis.online",
		Password:       "pw",
		IMAPHost:       "imap.migadu.com",
		IMAPPort:       993,
		IMAPTLS:        "tls",
		SMTPHost:       "smtp.migadu.com",
		SMTPPort:       465,
		SMTPTLS:        "tls",
		AppendSent:     true,
		ArchiveMailbox: "Archive",
		SentMailbox:    "Sent",
		AreaID:         areas[0].ID,
	}, accounts.ProbeResult{SupportsIDLE: true, SupportsMOVE: true, ArchiveMailbox: "Archive", SentMailbox: "Sent"})
	if err != nil {
		t.Fatal(err)
	}

	data := &fakeAccountData{
		boxes: map[string]*fakeMailbox{
			"INBOX": {
				uidValidity: 10,
				msgs: map[uint32]RemoteMessage{
					1: {UID: 1, Flags: nil, InternalDate: time.Now(), Raw: []byte("Delivered-To: mail@aaronlewis.online\r\nFrom: Alice <alice@example.org>\r\nTo: mail@aaronlewis.online\r\nSubject: Hello\r\nMessage-ID: <wb-1@example.org>\r\n\r\nBody text.")},
				},
			},
			"Archive": {uidValidity: 20, msgs: map[uint32]RemoteMessage{}},
		},
	}
	mgr := NewManager(st, acctStore, addrStore, nil, &fakeBackend{accounts: map[string]*fakeAccountData{
		"mail@aaronlewis.online": data,
	}}, nil)

	if _, err := mgr.SyncAccountOnce(ctx, acct); err != nil {
		t.Fatal(err)
	}
	msgs, err := st.ListMessages(ctx, "owner-1", "inbox", "all", "")
	if err != nil || len(msgs) != 1 || !msgs[0].Unread {
		t.Fatalf("expected 1 unread inbox msg, got %+v err=%v", msgs, err)
	}
	msgID := msgs[0].LocalMsgID

	// Mark read -> immediate cache update + remote IMAP \Seen on next sync!
	if err := mgr.MarkUnread(ctx, "owner-1", msgID, false); err != nil {
		t.Fatal(err)
	}
	m, _ := st.GetMessage(ctx, "owner-1", msgID)
	if m.Unread {
		t.Fatal("expected optimistic unread=false")
	}
	if _, err := mgr.SyncAccountOnce(ctx, acct); err != nil {
		t.Fatal(err)
	}
	if !hasFlag(data.boxes["INBOX"].msgs[1].Flags, `\Seen`) {
		t.Fatalf("expected remote INBOX msg to have \\Seen flag, got %v", data.boxes["INBOX"].msgs[1].Flags)
	}

	// Archive -> immediate local archive + remote INBOX -> Archive move on next sync!
	if err := mgr.ArchiveMessage(ctx, "owner-1", msgID); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.SyncAccountOnce(ctx, acct); err != nil {
		t.Fatal(err)
	}
	if len(data.boxes["INBOX"].msgs) != 0 || len(data.boxes["Archive"].msgs) != 1 {
		t.Fatalf("expected remote INBOX=0 Archive=1, got INBOX=%d Archive=%d", len(data.boxes["INBOX"].msgs), len(data.boxes["Archive"].msgs))
	}
	archived, _ := st.ListMessages(ctx, "owner-1", "archive", "all", "")
	if len(archived) != 1 || archived[0].LocalMsgID != msgID {
		t.Fatalf("expected same local_msg_id in archive after reconciliation, got %+v", archived)
	}

	// Unarchive -> Archive -> INBOX!
	if err := mgr.UnarchiveMessage(ctx, "owner-1", msgID); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.SyncAccountOnce(ctx, acct); err != nil {
		t.Fatal(err)
	}
	if len(data.boxes["INBOX"].msgs) != 1 || len(data.boxes["Archive"].msgs) != 0 {
		t.Fatalf("expected remote INBOX=1 Archive=0 after unarchive, got INBOX=%d Archive=%d", len(data.boxes["INBOX"].msgs), len(data.boxes["Archive"].msgs))
	}
}

func TestSyncerM3ScreeningLaterTimersAndSparseMute(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	key := []byte("01234567890123456789012345678901")
	st, err := storage.Open(ctx, dir, key)
	if err != nil {
		t.Fatal(err)
	}

	addrStore := addresses.NewStore(st)
	acctStore := accounts.NewStore(st, addrStore)
	areas, err := addrStore.EnsureDefaultAreas(ctx, "owner-1")
	if err != nil {
		t.Fatal(err)
	}
	personalArea := areas[0]

	acct, err := acctStore.Create(ctx, "owner-1", accounts.CreateInput{
		PrimaryEmail:   "mail@aaronlewis.online",
		Password:       "pw",
		IMAPHost:       "imap.migadu.com",
		IMAPPort:       993,
		IMAPTLS:        "tls",
		SMTPHost:       "smtp.migadu.com",
		SMTPPort:       465,
		SMTPTLS:        "tls",
		AppendSent:     true,
		ArchiveMailbox: "Archive",
		SentMailbox:    "Sent",
		AreaID:         personalArea.ID,
	}, accounts.ProbeResult{SupportsIDLE: true, SupportsMOVE: true, ArchiveMailbox: "Archive", SentMailbox: "Sent"})
	if err != nil {
		t.Fatal(err)
	}

	// Enable screening on primary mail@ and wildcard *@mail.aaronlewis.online;
	// keep shopping@ -> receipts and read@ -> reading (must bypass screening!).
	rules, _ := addrStore.ListRulesByAccount(ctx, "owner-1", acct.ID)
	for _, r := range rules {
		if r.Pattern == "mail@aaronlewis.online" {
			r.ScreenNewSenders = true
			if _, err := addrStore.UpsertRule(ctx, r); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, r := range []addresses.Rule{
		{OwnerID: "owner-1", AccountID: acct.ID, MatchKind: addresses.MatchWildcardDomain, Pattern: "*@mail.aaronlewis.online", FriendlyName: "One-off services", AreaID: personalArea.ID, DefaultDestination: addresses.DestInbox, ScreenNewSenders: true, SendPolicy: addresses.SendViaMailbox},
		{OwnerID: "owner-1", AccountID: acct.ID, MatchKind: addresses.MatchExact, Pattern: "shopping@aaronlewis.online", FriendlyName: "Shopping", AreaID: personalArea.ID, DefaultDestination: addresses.DestReceipts, ScreenNewSenders: true, SendPolicy: addresses.SendDisabled},
		{OwnerID: "owner-1", AccountID: acct.ID, MatchKind: addresses.MatchExact, Pattern: "read@aaronlewis.online", FriendlyName: "Reading", AreaID: personalArea.ID, DefaultDestination: addresses.DestReading, ScreenNewSenders: true, SendPolicy: addresses.SendDisabled},
	} {
		if _, err := addrStore.UpsertRule(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	data := &fakeAccountData{
		boxes: map[string]*fakeMailbox{
			"INBOX": {
				uidValidity: 100,
				msgs: map[uint32]RemoteMessage{
					1: {UID: 1, InternalDate: time.Now(), Raw: []byte("Delivered-To: mail@aaronlewis.online\r\nFrom: Henrik <henrik@example.org>\r\nTo: mail@aaronlewis.online\r\nSubject: Hello\r\nMessage-ID: <s1@example.org>\r\n\r\nWant to chat?")},
					2: {UID: 2, InternalDate: time.Now(), Raw: []byte("Delivered-To: trailpeak@mail.aaronlewis.online\r\nFrom: TrailPeak <offers@trailpeak.example>\r\nTo: trailpeak@mail.aaronlewis.online\r\nSubject: Clearance\r\nMessage-ID: <s2@example.org>\r\n\r\nBig sale!")},
					3: {UID: 3, InternalDate: time.Now(), Raw: []byte("Delivered-To: shopping@aaronlewis.online\r\nFrom: Field Notes <orders@fieldnotes.example>\r\nTo: shopping@aaronlewis.online\r\nSubject: Order #2048\r\nMessage-ID: <s3@example.org>\r\n\r\nOn its way.")},
					4: {UID: 4, InternalDate: time.Now(), Raw: []byte("Delivered-To: read@aaronlewis.online\r\nFrom: Dense Discovery <news@dense.example>\r\nTo: read@aaronlewis.online\r\nSubject: Issue 290\r\nMessage-ID: <s4@example.org>\r\n\r\nLong essay.")},
				},
			},
		},
	}
	mgr := NewManager(st, acctStore, addrStore, nil, &fakeBackend{accounts: map[string]*fakeAccountData{
		"mail@aaronlewis.online": data,
	}}, nil)
	if _, err := mgr.SyncAccountOnce(ctx, acct); err != nil {
		t.Fatal(err)
	}

	// 1. Unseen senders to mail@ and trailpeak@mail.aaronlewis.online land in screening;
	// shopping@ and read@ bypass screening straight to receipts and reading.
	screened, _ := st.ListScreeningMessages(ctx, "owner-1", "all")
	if len(screened) != 2 {
		t.Fatalf("expected 2 screened messages, got %d: %+v", len(screened), screened)
	}
	receipts, _ := st.ListMessages(ctx, "owner-1", "receipts", "all", "")
	reading, _ := st.ListMessages(ctx, "owner-1", "reading", "all", "")
	if len(receipts) != 1 || len(reading) != 1 {
		t.Fatalf("expected receipts=1 reading=1 bypassing screening, got receipts=%d reading=%d", len(receipts), len(reading))
	}

	// 2. Accept Henrik at mail@ -> moves to inbox; future mail from Henrik at mail@ goes straight to inbox,
	// while Henrik emailing airbnb@mail.aaronlewis.online is STILL screened (address-scoped!).
	var henrikID, trailID string
	for _, m := range screened {
		if m.SenderEmail == "henrik@example.org" {
			henrikID = m.LocalMsgID
		} else {
			trailID = m.LocalMsgID
		}
	}
	if _, err := mgr.ReviewNewSender(ctx, "owner-1", henrikID, "inbox"); err != nil {
		t.Fatal(err)
	}
	inbox, _ := st.ListMessages(ctx, "owner-1", "inbox", "all", "")
	if len(inbox) != 1 || inbox[0].LocalMsgID != henrikID {
		t.Fatalf("expected Henrik in inbox, got %+v", inbox)
	}

	// Undo Henrik's decision -> returns to screening and removes sender_decisions.
	if _, err := mgr.UndoReviewNewSender(ctx, "owner-1", henrikID); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := st.GetSenderDecision(ctx, "owner-1", "mail@aaronlewis.online", "henrik@example.org"); found {
		t.Fatal("expected sender decision to be deleted on undo")
	}
	// Accept Henrik again for follow-up routing check.
	if _, err := mgr.ReviewNewSender(ctx, "owner-1", henrikID, "inbox"); err != nil {
		t.Fatal(err)
	}
	data.boxes["INBOX"].msgs[5] = RemoteMessage{UID: 5, InternalDate: time.Now(), Raw: []byte("Delivered-To: mail@aaronlewis.online\r\nFrom: Henrik <henrik@example.org>\r\nTo: mail@aaronlewis.online\r\nSubject: Follow-up\r\nMessage-ID: <s5@example.org>\r\n\r\nSecond note.")}
	data.boxes["INBOX"].msgs[6] = RemoteMessage{UID: 6, InternalDate: time.Now(), Raw: []byte("Delivered-To: airbnb@mail.aaronlewis.online\r\nFrom: Henrik <henrik@example.org>\r\nTo: airbnb@mail.aaronlewis.online\r\nSubject: Other addr\r\nMessage-ID: <s6@example.org>\r\n\r\nOther address.")}
	if _, err := mgr.SyncAccountOnce(ctx, acct); err != nil {
		t.Fatal(err)
	}
	inbox, _ = st.ListMessages(ctx, "owner-1", "inbox", "all", "")
	if len(inbox) != 2 {
		t.Fatalf("expected Henrik follow-up straight to inbox (2 msgs), got %d", len(inbox))
	}

	// 3. Mute trailpeak@mail.aaronlewis.online -> creates sparse override with suppress_inbox=true,
	// moves its mail to archive locally WITHOUT deleting upstream IMAP INBOX!
	rule, _, err := mgr.MuteDeliveredAddress(ctx, "owner-1", acct.ID, "trailpeak@mail.aaronlewis.online")
	if err != nil {
		t.Fatal(err)
	}
	if !rule.IsOverride || !rule.SuppressInbox {
		t.Fatalf("expected sparse override with suppress_inbox=true, got %+v", rule)
	}
	trailMsg, _ := st.GetMessage(ctx, "owner-1", trailID)
	if trailMsg.View != "archive" {
		t.Fatalf("expected muted trailpeak message in local archive, got %q", trailMsg.View)
	}
	if _, stillOnIMAP := data.boxes["INBOX"].msgs[2]; !stillOnIMAP {
		t.Fatal("muting an address must NEVER delete upstream IMAP mail")
	}

	// 4. Defer Henrik's message to Tomorrow morning -> survives full store restart -> returns to Inbox when due!
	baseNow := time.Date(2026, 4, 18, 14, 0, 0, 0, time.UTC)
	if _, label, err := mgr.DeferMessage(ctx, "owner-1", henrikID, "tomorrow", baseNow); err != nil || label != "Tomorrow morning" {
		t.Fatalf("DeferMessage failed: label=%q err=%v", label, err)
	}
	later, _ := st.ListMessages(ctx, "owner-1", "later", "all", "")
	if len(later) != 1 || later[0].DeferLabel != "Tomorrow morning" {
		t.Fatalf("expected 1 message in Later with label, got %+v", later)
	}
	_ = st.Close()

	// Reopen store (simulating full server restart!) and run ProcessDueLater 24h later.
	st2, err := storage.Open(ctx, dir, key)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st2.Close() }()
	addrStore2 := addresses.NewStore(st2)
	acctStore2 := accounts.NewStore(st2, addrStore2)
	mgr2 := NewManager(st2, acctStore2, addrStore2, nil, nil, nil)

	n, err := mgr2.ProcessDueLater(ctx, baseNow.Add(24*time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("expected 1 Later message returned after restart, got n=%d err=%v", n, err)
	}
	returned, _ := st2.GetMessage(ctx, "owner-1", henrikID)
	if returned.View != "inbox" || !returned.Unread || returned.DeferUntil != "" {
		t.Fatalf("expected returned message in inbox unread with empty defer_until, got %+v", returned)
	}
}
