package syncer

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aaronl1011/letterbox/internal/mail/addresses"
	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// Synthetic Migadu-style delivery. LIST changes without an INBOX EXISTS.
type aliasSession struct {
	*fakeSession
	listErr, noStatus, dropBody              bool
	blocked                                  string
	lists, probes, searches, headers, bodies int
}

func (s *aliasSession) ListFolders(ctx context.Context) ([]FolderInfo, error) {
	s.lists++
	if s.listErr {
		return nil, errors.New("LIST unavailable")
	}
	var out []FolderInfo
	for name, mb := range s.data.boxes {
		info := FolderInfo{Name: name, Delimiter: '/'}
		if !s.noStatus {
			info.Stamp = testStamp(mb)
		}
		out = append(out, info)
	}
	return out, nil
}
func testStamp(mb *fakeMailbox) FolderStamp {
	next := uint32(1)
	for uid := range mb.msgs {
		next = max(next, uid+1)
	}
	return FolderStamp{Validity: mb.uidValidity, Next: next, Count: uint32(len(mb.msgs))}
}
func (s *aliasSession) FolderStatus(_ context.Context, name string) (FolderStamp, error) {
	s.probes++
	return testStamp(s.data.boxes[name]), nil
}
func (s *aliasSession) Select(ctx context.Context, name string) (MailboxMeta, error) {
	if name == s.blocked {
		return MailboxMeta{}, errors.New("permission denied")
	}
	return s.fakeSession.Select(ctx, name)
}
func (s *aliasSession) SearchAllUIDs(ctx context.Context) ([]uint32, error) {
	s.searches++
	return s.fakeSession.SearchAllUIDs(ctx)
}
func (s *aliasSession) FetchHeaders(_ context.Context, uids []uint32) (map[uint32][]byte, error) {
	s.headers += len(uids)
	out := map[uint32][]byte{}
	for _, uid := range uids {
		raw, _, _ := strings.Cut(string(s.data.boxes[s.selected].msgs[uid].Raw), "\r\n\r\n")
		out[uid] = []byte(raw + "\r\n\r\n")
	}
	return out, nil
}
func (s *aliasSession) FetchMessages(ctx context.Context, uids []uint32) ([]RemoteMessage, error) {
	s.bodies += len(uids)
	if s.dropBody && s.selected == "audiowizard" {
		return nil, nil
	}
	return s.fakeSession.FetchMessages(ctx, uids)
}
func (s *aliasSession) add(name string) *fakeMailbox {
	mb := &fakeMailbox{uidValidity: 77, msgs: map[uint32]RemoteMessage{}}
	s.data.boxes[name] = mb
	return mb
}
func aliasLetter(uid uint32, recipient string) RemoteMessage {
	return RemoteMessage{UID: uid, Raw: []byte(fmt.Sprintf("Delivered-To: mail@example.com\r\nFrom: sender@example.org\r\nTo: %s\r\nSubject: Signup\r\nMessage-ID: <alias-%d@example.org>\r\n\r\nverification", recipient, uid))}
}
func aliasFixture(t *testing.T) (*mailboxFixture, *aliasSession, addresses.Rule) {
	f := newMailboxFixture(t)
	rule, err := f.mgr.addrs.UpsertRule(t.Context(), addresses.Rule{OwnerID: "owner", AccountID: f.acct.ID, AreaID: f.rule.AreaID, Pattern: "*@mail.example.com", SendPolicy: addresses.SendViaMailbox})
	f.check(err)
	s := &aliasSession{fakeSession: f.session}
	_, err = f.mgr.syncWithSession(t.Context(), f.acct, s)
	f.check(err)
	if s.lists != 0 {
		t.Fatal("upgrade must not silently opt in")
	}
	f.check(f.mgr.SetAliasChoice(t.Context(), "owner", f.acct.ID, "", "on"))
	return f, s, rule
}
func (f *mailboxFixture) poll(s *aliasSession) AliasReport {
	f.t.Helper()
	_, err := f.mgr.syncCycle(f.t.Context(), f.acct, s, &syncCycle{aliasesOnly: true})
	f.check(err)
	r, err := f.mgr.AliasStatus(f.t.Context(), "owner", f.acct.ID)
	f.check(err)
	return r
}

func TestAliasDeliveryAndRecovery(t *testing.T) {
	f, s, rule := aliasFixture(t)
	ctx := t.Context()
	f.poll(s)
	mb := s.add("audiowizard")
	mb.msgs[1] = aliasLetter(1, "audiowizard@mail.example.com")
	mb.msgs[2] = aliasLetter(2, "other@mail.example.com")
	s.add("Trash").msgs[3] = aliasLetter(3, "trash@mail.example.com")
	r := f.poll(s)
	msg := f.one("inbox")
	if r.Matched() != 1 || r.Folders["audiowizard"].Unresolved != 1 || s.headers != 2 || s.bodies != 1 || msg.MatchedRuleID != rule.ID || !msg.Unread || msg.DeliveredTo != "audiowizard@mail.example.com" {
		t.Fatalf("unexpected alias admission: %+v, %d headers %d bodies", r, s.headers, s.bodies)
	}
	results, err := f.mgr.store.ListMessages(ctx, "owner", "inbox", rule.AreaID, "audiowizard")
	f.check(err)
	if len(results) != 1 || results[0].LocalMsgID != msg.LocalMsgID {
		t.Fatal("alias missing from area search")
	}
	before := s.searches
	f.poll(s)
	if s.searches != before || s.headers != 2 {
		t.Fatal("unchanged poll swept mailbox contents")
	}
	second := aliasLetter(4, "audiowizard@mail.example.com")
	second.Flags = []string{`\Seen`}
	mb.msgs[4] = second
	f.poll(s)
	if s.headers != 3 || s.bodies != 2 {
		t.Fatal("re-fetched rejected message or missed repeat delivery")
	}
	results, err = f.mgr.store.ListMessages(ctx, "owner", "inbox", "all", "")
	f.check(err)
	if len(results) != 2 || results[0].Unread == results[1].Unread {
		t.Fatal("repeat delivery lost flags")
	}
	s.listErr = true
	if report := f.poll(s); report.Problem == "" {
		t.Fatal("LIST failure hidden")
	}
	s.listErr = false
	s.blocked = "audiowizard"
	mb.msgs[5] = aliasLetter(5, "audiowizard@mail.example.com")
	f.inbox.msgs[2] = aliasLetter(6, "mail@example.com")
	if r = f.poll(s); r.Problem == "" || r.Folders["audiowizard"].Matched != 2 {
		t.Fatal("partial failure not reported or retired old mail")
	}
	results, err = f.mgr.store.ListMessages(ctx, "owner", "inbox", "all", "")
	f.check(err)
	if len(results) != 3 {
		t.Fatal("failed alias blocked INBOX")
	}
	s.blocked = ""
	_, err = f.mgr.syncWithSession(ctx, f.acct, s)
	f.check(err)
	if r = f.poll(s); r.Problem != "" || r.Folders["audiowizard"].Matched != 3 {
		t.Fatal("manual retry failed")
	}
	delete(s.data.boxes, "audiowizard")
	if r = f.poll(s); !r.Folders["audiowizard"].Missing {
		t.Fatal("first miss was treated as deletion")
	}
	f.poll(s)
	if f.one("inbox").DeliveredTo != "mail@example.com" {
		t.Fatal("removed wrong source")
	}
}

func TestAliasActions(t *testing.T) {
	f, s, _ := aliasFixture(t)
	ctx := t.Context()
	mb := s.add("audiowizard")
	mb.msgs[1] = aliasLetter(1, "audiowizard@mail.example.com")
	f.poll(s)
	id := f.one("inbox").LocalMsgID
	sync := func() { _, err := f.mgr.syncWithSession(ctx, f.acct, s); f.check(err) }
	f.check(f.mgr.MarkUnread(ctx, "owner", id, false))
	sync()
	if !hasFlag(mb.msgs[1].Flags, `\Seen`) {
		t.Fatal("read flag not written to alias")
	}
	f.check(f.mgr.ArchiveMessage(ctx, "owner", id))
	f.check(f.mgr.UnarchiveMessage(ctx, "owner", id))
	sync()
	if len(mb.msgs) != 1 || len(f.archive.msgs) != 0 {
		t.Fatal("immediate undo moved alias")
	}
	f.check(f.mgr.ArchiveMessage(ctx, "owner", id))
	sync()
	if len(mb.msgs) != 0 || f.one("archive").LocalMsgID != id {
		t.Fatal("archive did not follow message")
	}
	_, err := f.mgr.store.PurgeAccountCache(ctx, "owner", f.acct.ID)
	f.check(err)
	sync()
	f.check(f.mgr.UnarchiveMessage(ctx, "owner", id))
	sync()
	if len(mb.msgs) != 1 || len(f.archive.msgs) != 0 || f.one("inbox").LocalMsgID != id {
		t.Fatal("rebuild lost original folder or identity")
	}
	f.check(f.mgr.ArchiveMessage(ctx, "owner", id))
	sync()
	mb.uidValidity++
	sync()
	if f.mgr.UnarchiveMessage(ctx, "owner", id) == nil {
		t.Fatal("restored into a replacement folder")
	}
	f.check(f.mgr.RestoreMessage(ctx, "owner", id, true))
	sync()
	if len(mb.msgs) != 0 || len(f.inbox.msgs) != 2 || f.one("inbox").LocalMsgID != id {
		t.Fatal("explicit INBOX fallback failed")
	}
}

func TestAliasBindingsAndRuleEdits(t *testing.T) {
	f, s, wild := aliasFixture(t)
	ctx := t.Context()
	mb := s.add("audiowizard")
	mb.msgs[1] = aliasLetter(1, "undisclosed-recipients:;")
	mb.msgs[2] = aliasLetter(2, "other@mail.example.com")
	f.poll(s)
	if s.bodies != 0 {
		t.Fatal("guessed Bcc or imported unrelated mail")
	}
	choose := func(choice string) {
		f.check(f.mgr.SetAliasChoice(ctx, "owner", f.acct.ID, "audiowizard", choice))
		f.poll(s)
	}
	if f.mgr.SetAliasChoice(ctx, "other", f.acct.ID, "audiowizard", "ignore") == nil || f.mgr.SetAliasChoice(ctx, "owner", f.acct.ID, "audiowizard", "other@mail.example.com") == nil {
		t.Fatal("accepted unrelated binding")
	}
	choose("audiowizard@mail.example.com")
	msg := f.one("inbox")
	if msg.AttributionConfidence != addresses.ConfidenceAmbiguous || s.bodies != 1 {
		t.Fatal("binding must require reply confirmation")
	}
	wild.ScreenNewSenders = true
	_, err := f.mgr.addrs.UpsertRule(ctx, wild)
	f.check(err)
	_, err = f.mgr.ReattributeAccount(ctx, "owner", f.acct.ID)
	f.check(err)
	if f.one("screening").LocalMsgID != msg.LocalMsgID {
		t.Fatal("screening not applied")
	}
	choose("ignore")
	if _, err = f.mgr.store.GetMessage(ctx, "owner", msg.LocalMsgID); err == nil {
		t.Fatal("ignored membership retained")
	}
	choose("audiowizard@mail.example.com")
	if f.one("screening").LocalMsgID != msg.LocalMsgID {
		t.Fatal("re-enable changed identity")
	}
	f.check(f.mgr.addrs.DeleteRule(ctx, "owner", wild.ID))
	_, err = f.mgr.ReattributeAccount(ctx, "owner", f.acct.ID)
	f.check(err)
	f.poll(s)
	if _, err = f.mgr.store.GetMessage(ctx, "owner", msg.LocalMsgID); err == nil || len(mb.msgs) != 2 {
		t.Fatal("rule removal retained local mail or changed provider")
	}
}

func TestAliasBackfillAndFallback(t *testing.T) {
	f, s, _ := aliasFixture(t)
	s.noStatus = true
	mb := s.add("audiowizard")
	for uid := uint32(1); uid <= 60; uid++ {
		mb.msgs[uid] = aliasLetter(uid, "audiowizard@mail.example.com")
	}
	s.dropBody = true
	if r := f.poll(s); r.Problem == "" || r.Folders["audiowizard"].High != 0 {
		t.Fatal("advanced through a partial fetch")
	}
	s.dropBody = false
	_, err := f.mgr.syncWithSession(t.Context(), f.acct, s)
	f.check(err)
	if r := f.poll(s); !r.Backlog || r.Folders["audiowizard"].Matched != 50 {
		t.Fatal("did not resume backfill")
	}
	mb.msgs[62] = aliasLetter(62, "audiowizard@mail.example.com")
	if r := f.poll(s); r.Backlog || r.Folders["audiowizard"].Matched != 61 || s.probes == 0 {
		t.Fatal("backfill skipped UIDs or missed live tail")
	}
}

type idleAliasSession struct {
	*aliasSession
	idleCalls int
}

func (s *idleAliasSession) Idle(ctx context.Context, wait time.Duration, _ <-chan struct{}) error {
	s.idleCalls++
	if s.selected != "INBOX" || wait > time.Second {
		return fmt.Errorf("unexpected idle: %q for %v", s.selected, wait)
	}
	switch s.idleCalls {
	case 1:
		s.add("shop").msgs[1] = aliasLetter(1, "shop@mail.example.com")
	case 2:
		s.data.boxes["shop"].msgs[2] = aliasLetter(2, "shop@mail.example.com")
	default:
		return context.Canceled
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(wait):
		return nil
	}
}

func TestAliasDiscoveryWithoutInboxTraffic(t *testing.T) {
	f, s, _ := aliasFixture(t)
	f.mgr.aliasWait = 10 * time.Millisecond
	idle := &idleAliasSession{aliasSession: s}
	err := f.mgr.runSessionLoop(t.Context(), f.acct, idle, &workerHandle{wakeCh: make(chan struct{})})
	if !errors.Is(err, context.Canceled) || idle.idleCalls != 3 || s.bodies != 2 {
		t.Fatalf("no-push cycle: idle=%d bodies=%d err=%v", idle.idleCalls, s.bodies, err)
	}
}

func TestAliasPlusTagAndExternalChanges(t *testing.T) {
	f, s, _ := aliasFixture(t)
	ctx := t.Context()
	for _, pattern := range []string{"mail+*@example.com", "mail+shop@example.com"} {
		_, err := f.mgr.addrs.UpsertRule(ctx, addresses.Rule{OwnerID: "owner", AccountID: f.acct.ID, AreaID: f.rule.AreaID, Pattern: pattern, DefaultDestination: addresses.DestReceipts})
		f.check(err)
	}
	mb := s.add("INBOX/shop")
	mb.msgs[4] = aliasLetter(4, "mail+shop@example.com")
	mb.msgs[5] = aliasLetter(5, "shop@mail.example.com")
	conflict := aliasLetter(6, "shop@mail.example.com")
	conflict.Raw = append([]byte("X-Original-To: elsewhere@mail.example.com\r\n"), conflict.Raw...)
	mb.msgs[6] = conflict
	f.poll(s)
	plus, wild := f.one("receipts"), f.one("inbox")
	if plus.MatchedRulePattern != "mail+shop@example.com" || wild.DeliveredTo != "shop@mail.example.com" || s.bodies != 2 {
		t.Fatal("shared folder ignored recipient precedence")
	}
	f.check(s.SetSeen(ctx, "INBOX/shop", 77, 4, true))
	_, err := f.mgr.syncWithSession(ctx, f.acct, s)
	f.check(err)
	if f.one("receipts").Unread {
		t.Fatal("external read flag missed on manual refresh")
	}
	f.check(s.MoveMessage(ctx, "INBOX/shop", 77, 4, "Archive", true))
	f.poll(s)
	if f.one("archive").LocalMsgID != plus.LocalMsgID || f.one("inbox").LocalMsgID != wild.LocalMsgID {
		t.Fatal("external move lost identity")
	}
	f.check(f.mgr.MarkUnread(ctx, "owner", wild.LocalMsgID, false))
	if err := f.mgr.SetAliasChoice(ctx, "owner", f.acct.ID, "", "off"); err == nil {
		t.Fatal("lost pending flag on opt-out")
	}
	f.poll(s)
	f.check(f.mgr.SetAliasChoice(ctx, "owner", f.acct.ID, "", "off"))
	f.check(f.mgr.SetAliasChoice(ctx, "owner", f.acct.ID, "", "on"))
	f.poll(s)
	if msg := f.one("inbox"); msg.LocalMsgID != wild.LocalMsgID || msg.Unread {
		t.Fatal("rapid opt-out/re-enable left stale checkpoint")
	}
}

func TestAliasIdleScale(t *testing.T) {
	f, s, _ := aliasFixture(t)
	for i := 0; i < 500; i++ {
		s.add(fmt.Sprintf("shop%d", i))
	}
	for i := 0; i < 50; i++ {
		if !f.poll(s).Backlog {
			break
		}
	}
	before := s.searches
	r := f.poll(s)
	if r.Backlog || len(r.Folders) != 503 || s.searches != before || s.bodies+s.headers+s.probes != 0 {
		t.Fatal("idle LIST-STATUS poll re-scanned folders")
	}
}

func TestAliasPlanning(t *testing.T) {
	f, _, wild := aliasFixture(t)
	rules := []addresses.Rule{wild, {AccountID: f.acct.ID, Pattern: "mail+*@example.com", MatchKind: addresses.MatchPlusTag}, {AccountID: "different", Pattern: "*@other.example", MatchKind: addresses.MatchWildcardDomain}}
	for _, info := range []FolderInfo{{Name: "Trash"}, {Name: "INBOX.Trash", Delimiter: '.'}, {Name: "INBOX/shop/sub", Delimiter: '/'}, {Name: "Sent"}, {Name: "Papierkorb", Attrs: []imap.MailboxAttr{imap.MailboxAttrTrash}}, {Name: "shared", Attrs: []imap.MailboxAttr{imap.MailboxAttrNoSelect}}} {
		if got := planAlias(f.acct, info, rules, ""); got.active() {
			t.Errorf("accepted %q", info.Name)
		}
	}
	for _, info := range []FolderInfo{{Name: "INBOX.Shop", Delimiter: '.'}, {Name: "INBOX/shop", Delimiter: '/'}, {Name: "Shop"}} {
		got := planAlias(f.acct, info, rules, "")
		if !slices.Equal(got.Candidates, []string{"mail+shop@example.com", "shop@mail.example.com"}) {
			t.Errorf("bad candidates: %+v", got)
		}
	}
}

// Exercise the wire adapter, not just a fake session. No login or real mail.
func TestAliasListStatusAndHeaderPeek(t *testing.T) {
	client, server := net.Pipe()
	defer func() { _ = server.Close() }()
	if err := server.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		defer func() { _ = server.Close() }()
		_, _ = fmt.Fprint(server, "* PREAUTH [CAPABILITY IMAP4rev1 LIST-STATUS SPECIAL-USE NAMESPACE] ready\r\n")
		scanner := bufio.NewScanner(server)
		for scanner.Scan() {
			tag, cmd, _ := strings.Cut(scanner.Text(), " ")
			switch {
			case cmd == "NAMESPACE":
				_, _ = fmt.Fprint(server, "* NAMESPACE ((\"\" \"/\")) NIL ((\"shared/\" \"/\"))\r\n")
			case strings.HasPrefix(cmd, "LIST ") && strings.Contains(cmd, "STATUS ("):
				_, _ = fmt.Fprint(server, "* LIST () \"/\" \"shared/shop\"\r\n* LIST (\\HasNoChildren) \"/\" \"shop\"\r\n* STATUS \"shop\" (MESSAGES 1 UIDNEXT 5 UIDVALIDITY 7)\r\n")
			case strings.HasPrefix(cmd, "UID FETCH ") && strings.Contains(cmd, "BODY.PEEK[HEADER.FIELDS") && strings.Contains(cmd, "<0.65537>"):
				raw := "To: shop@mail.example.com\r\n\r\n"
				_, _ = fmt.Fprintf(server, "* 1 FETCH (UID 4 BODY[HEADER.FIELDS (Delivered-To X-Original-To Envelope-To Received To Cc)]<0> {%d}\r\n%s)\r\n", len(raw), raw)
			default:
				done <- fmt.Errorf("unexpected command %s", cmd)
				return
			}
			_, _ = fmt.Fprintf(server, "%s OK done\r\n", tag)
		}
		done <- scanner.Err()
	}()
	s := &imapSession{client: imapclient.New(client, nil)}
	folders, err := s.ListFolders(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	headers, err := s.FetchHeaders(t.Context(), []uint32{4})
	_ = s.Close()
	if wireErr := <-done; wireErr != nil {
		t.Fatal(wireErr)
	}
	if err != nil || len(folders) != 1 || folders[0].Stamp.Next != 5 || !strings.Contains(string(headers[4]), "shop@mail") {
		t.Fatalf("folders=%+v headers=%v err=%v", folders, headers, err)
	}
}
