package webmail_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aaronl1011/letterbox/internal/mail/accounts"
	"github.com/aaronl1011/letterbox/internal/mail/addresses"
	"github.com/aaronl1011/letterbox/internal/mail/discover"
	"github.com/aaronl1011/letterbox/internal/mail/sanitize"
	"github.com/aaronl1011/letterbox/internal/mail/sender"
	"github.com/aaronl1011/letterbox/internal/mail/storage"
	"github.com/aaronl1011/letterbox/internal/mail/syncer"
	"github.com/aaronl1011/letterbox/internal/mail/webmail"
	"github.com/aaronl1011/letterbox/internal/modules/auth"
	"github.com/aaronl1011/letterbox/internal/modules/auth/authtest"
	"github.com/aaronl1011/letterbox/internal/modules/email"
	"github.com/aaronl1011/letterbox/internal/platform/httpx"
	"github.com/aaronl1011/letterbox/internal/platform/kerneltest"
)

func TestWebmailM0Foundation(t *testing.T) {
	var svc *webmail.Service
	h := kerneltest.Start(t,
		email.Module(),
		auth.Module(),
		webmail.Module(&svc),
	)

	// 1. Unauthenticated visitors are redirected to /login on every mail route.
	anon := h.NewClient()
	for _, path := range []string{"/", "/mail/list", "/mail/messages/m1/body", "/mail/stream"} {
		resp := anon.Get(t, path)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(resp.Header.Get("Location"), "/login") {
			t.Fatalf("anon GET %s: status=%d location=%q, want 303 to /login", path, resp.StatusCode, resp.Header.Get("Location"))
		}
	}

	// 2. Sign in Owner A and Owner B.
	ownerA := h.NewClient()
	ownerAID := authtest.SignIn(t, ownerA, "mail@example.com")
	ownerB := h.NewClient()
	_ = authtest.SignIn(t, ownerB, "other@example.org")

	// 3. Persist durable draft + identity ledger + hostile-HTML message for Owner A.
	ctx := context.Background()
	st := svc.Store()
	if err := st.SaveDraft(ctx, storage.Draft{
		ID:          "d1",
		OwnerID:     ownerAID,
		FromAddress: "travel@mail.example.com",
		Subject:     "Re: Cabin",
		BodyText:    "See you Friday!",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordIdentity(ctx, "m1", ownerAID, "acc-personal", "<m1@example.org>", "INBOX", 7, 101); err != nil {
		t.Fatal(err)
	}

	san := sanitize.HTML(
		`<script>alert(1)</script><p>Hello <strong>Alex</strong></p><img src="https://evil.example/pixel.gif" onerror="alert(2)">`,
		sanitize.Options{},
	)
	if _, err := st.UpsertCachedMessage(ctx, storage.CachedMessage{
		LocalMsgID:          "m1",
		OwnerID:             ownerAID,
		AccountID:           "acc-personal",
		SenderName:          "Lakeside Cabin",
		SenderEmail:         "host@example.org",
		DeliveredTo:         "travel@mail.example.com",
		AreaID:              "personal",
		View:                "inbox",
		Subject:             "Check-in details for Friday",
		Preview:             "Hello Alex",
		BodyText:            "Hello Alex",
		SanitizedHTML:       san.HTML,
		BlockedRemoteImages: san.BlockedRemoteImages,
		Unread:              true,
		ReceivedAt:          "2026-04-18T10:14:00Z",
	}); err != nil {
		t.Fatal(err)
	}

	// 4. Shell page carries strict CSP, Letterbox mark, sandboxed iframe, and blocked image notice.
	resp := ownerA.Get(t, "/")
	bodyBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	shellHTML := string(bodyBytes)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /: status=%d", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Security-Policy"); got != httpx.CSP {
		t.Fatalf("GET / CSP = %q, want strict CSP", got)
	}
	for _, want := range []string{
		"letterbox-mark",
		"icon.svg#entrance",
		"icon.svg?pose=full#still",
		"travel@mail.example.com",
		`sandbox="allow-same-origin allow-popups allow-popups-to-escape-sandbox"`,
		`src="/mail/messages/m1/body"`,
		"Outside images are kept off (1 blocked).",
	} {
		if !strings.Contains(shellHTML, want) {
			t.Errorf("GET / missing %q", want)
		}
	}
	if strings.Contains(shellHTML, "allow-scripts") {
		t.Fatal("iframe sandbox must never include allow-scripts")
	}

	// 5. Sandboxed body route carries SandboxedBodyCSP and sanitized HTML only.
	bodyResp := ownerA.Get(t, "/mail/messages/m1/body")
	iframeBytes, _ := io.ReadAll(bodyResp.Body)
	_ = bodyResp.Body.Close()
	iframeHTML := string(iframeBytes)
	if bodyResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /mail/messages/m1/body: status=%d", bodyResp.StatusCode)
	}
	if got := bodyResp.Header.Get("Content-Security-Policy"); got != httpx.SandboxedBodyCSP {
		t.Fatalf("body route CSP = %q, want SandboxedBodyCSP", got)
	}
	if strings.Contains(iframeHTML, "<script") || strings.Contains(iframeHTML, "onerror") || strings.Contains(iframeHTML, "evil.example") {
		t.Fatalf("hostile content escaped into iframe body:\n%s", iframeHTML)
	}
	if !strings.Contains(iframeHTML, "<strong>Alex</strong>") {
		t.Fatalf("expected sanitized content in iframe body:\n%s", iframeHTML)
	}

	// 6. Owner B cannot access Owner A's message body.
	otherResp := ownerB.Get(t, "/mail/messages/m1/body")
	_ = otherResp.Body.Close()
	if otherResp.StatusCode != http.StatusNotFound {
		t.Fatalf("Owner B GET /mail/messages/m1/body: status=%d, want 404", otherResp.StatusCode)
	}

	// 7. Full cache wipe preserves durable drafts & identity ledger while resetting shell cleanly.
	if err := st.ResetCache(ctx); err != nil {
		t.Fatal(err)
	}
	if d, err := st.GetDraft(ctx, ownerAID, "d1"); err != nil || d.BodyText != "See you Friday!" {
		t.Fatalf("draft lost on cache reset: %+v err=%v", d, err)
	}
	if lid, err := st.LookupIdentity(ctx, ownerAID, "acc-personal", "INBOX", 7, 101); err != nil || lid != "m1" {
		t.Fatalf("identity ledger lost on cache reset: %q err=%v", lid, err)
	}
}

func TestHeaderMarkFollowsInbox(t *testing.T) {
	var svc *webmail.Service
	h := kerneltest.Start(t, email.Module(), auth.Module(), webmail.Module(&svc))
	owner := h.NewClient()
	id := authtest.SignIn(t, owner, "owner@example.org")
	check := func(path, ref, pose, entrance string, copies int) {
		t.Helper()
		resp := owner.Get(t, path, "Referer", ref)
		b, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: status %d, err %v", path, resp.StatusCode, err)
		}
		body := string(b)
		if strings.Count(body, pose) != copies {
			t.Errorf("GET %s: want %d instances of %s", path, copies, pose)
		}
		if entrance == "" {
			if strings.Contains(body, "#entrance") {
				t.Errorf("GET %s replayed the entrance", path)
			}
		} else if strings.Count(body, entrance+`"`) != copies {
			t.Errorf("GET %s: want entrance %s", path, entrance)
		}
	}
	const full, empty = "icon.svg?pose=full#still", "icon.svg?pose=empty#empty"
	check("/", "", empty, "#entrance-empty", 2)
	msg := storage.CachedMessage{LocalMsgID: "read", OwnerID: id, AccountID: "a", View: "inbox", Unread: false}
	if _, err := svc.Store().UpsertCachedMessage(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	check("/?view=archive", "", full, "#entrance", 2)
	check("/?q=nomatch", h.URL+"/?view=archive", full, "", 2)
	check("/?area=Work", h.URL+"/", empty, "", 2)
	check("/compose", h.URL+"/", full, "", 1)
	check("/setup", h.URL+"/", full, "", 1)
	check("/mail/list?view=archive", "", full, "", 1)
	msg.View = "archive"
	if _, err := svc.Store().UpsertCachedMessage(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	check("/mail/list?view=archive", "", empty, "", 1)
	check("/?view=archive", h.URL+"/", empty, "", 2)
}

type stubResolver struct{}

func (stubResolver) LookupSRV(_ context.Context, _, _, _ string) (string, []*net.SRV, error) {
	return "", nil, errors.New("none")
}
func (stubResolver) LookupMX(_ context.Context, domain string) ([]*net.MX, error) {
	if domain == "example.com" {
		return []*net.MX{{Host: "aspmx1.migadu.com.", Pref: 10}}, nil
	}
	return nil, errors.New("none")
}
func (stubResolver) LookupIPAddr(_ context.Context, _ string) ([]net.IPAddr, error) {
	return nil, errors.New("none")
}

type okTester struct{}

func (okTester) Test(_ context.Context, cfg accounts.Account, _ string) (accounts.ProbeResult, error) {
	return accounts.ProbeResult{
		SupportsIDLE:   true,
		SupportsMOVE:   true,
		ArchiveMailbox: "Archive",
		SentMailbox:    "Sent",
	}, nil
}

type stubIMAPBackend struct {
	msgs map[uint32]syncer.RemoteMessage
}

func (b *stubIMAPBackend) Connect(_ context.Context, _ accounts.Account, _ string) (syncer.Session, error) {
	return &stubSession{msgs: b.msgs}, nil
}

type stubSession struct {
	msgs     map[uint32]syncer.RemoteMessage
	selected string
}

func (s *stubSession) Select(_ context.Context, mb string) (syncer.MailboxMeta, error) {
	if mb != "INBOX" {
		return syncer.MailboxMeta{}, errors.New("missing")
	}
	s.selected = mb
	return syncer.MailboxMeta{Name: mb, UIDValidity: 42, NumMessages: uint32(len(s.msgs))}, nil
}
func (s *stubSession) SearchAllUIDs(_ context.Context) ([]uint32, error) {
	var out []uint32
	for u := range s.msgs {
		out = append(out, u)
	}
	return out, nil
}
func (s *stubSession) FetchMessages(_ context.Context, uids []uint32) ([]syncer.RemoteMessage, error) {
	var out []syncer.RemoteMessage
	for _, u := range uids {
		if m, ok := s.msgs[u]; ok {
			out = append(out, m)
		}
	}
	return out, nil
}
func (s *stubSession) FetchFlags(_ context.Context, _ []uint32) ([]syncer.FlagSnapshot, error) {
	return nil, nil
}
func (s *stubSession) Idle(ctx context.Context, _ time.Duration, wakeCh <-chan struct{}) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-wakeCh:
		return nil
	}
}
func (s *stubSession) Close() error { return nil }

func TestWebmailM1DiscoverConnectSyncReattributeAndAttachments(t *testing.T) {
	var svc *webmail.Service
	h := kerneltest.Start(t,
		email.Module(),
		auth.Module(),
		webmail.Module(&svc),
	)

	// The provider expands read@ to the mailbox before final delivery.
	rawEml := strings.Join([]string{
		"Delivered-To: mail@example.com",
		"From: Stratechery <ben@stratechery.com>",
		"To: read@example.com",
		"Subject: Deep Dive on Self-Hosting",
		"Message-ID: <deep-dive-1@stratechery.com>",
		"Date: Fri, 20 Mar 2026 11:00:00 +0000",
		"MIME-Version: 1.0",
		"Content-Type: multipart/mixed; boundary=b1",
		"",
		"--b1",
		"Content-Type: text/html; charset=utf-8",
		"",
		`<p>Great read about SQLite. <img src="cid:badge@stratechery.com"></p>`,
		"--b1",
		"Content-Type: image/png; name=\"badge.png\"",
		"Content-Disposition: inline; filename=\"badge.png\"",
		"Content-ID: <badge@stratechery.com>",
		"Content-Transfer-Encoding: base64",
		"",
		"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=",
		"--b1",
		"Content-Type: application/pdf; name=\"notes.pdf\"",
		"Content-Disposition: attachment; filename=\"notes.pdf\"",
		"Content-Transfer-Encoding: base64",
		"",
		"JVBERi0xLjQK",
		"--b1--",
		"",
	}, "\r\n")

	svc.SetTestDependencies(
		&discover.Service{Resolver: stubResolver{}},
		okTester{},
		&stubIMAPBackend{msgs: map[uint32]syncer.RemoteMessage{
			1: {UID: 1, InternalDate: time.Now(), Raw: []byte(rawEml)},
		}},
	)

	ownerA := h.NewClient()
	ownerAID := authtest.SignIn(t, ownerA, "mail@example.com")
	ownerB := h.NewClient()
	_ = authtest.SignIn(t, ownerB, "other@example.org")

	// 1. Auto-discover Migadu from email only.
	discResp := ownerA.Post(t, "/setup/discover", url.Values{"email": {"mail@example.com"}})
	discBody, _ := io.ReadAll(discResp.Body)
	_ = discResp.Body.Close()
	if discResp.StatusCode != http.StatusOK || !strings.Contains(string(discBody), "imap.migadu.com") || !strings.Contains(string(discBody), "Detected Migadu") {
		t.Fatalf("discover failed: status=%d body=%s", discResp.StatusCode, string(discBody))
	}

	// 2. Connect account via /setup/accounts.
	areas, err := svc.Addresses().EnsureDefaultAreas(context.Background(), ownerAID)
	if err != nil {
		t.Fatal(err)
	}
	connResp := ownerA.Post(t, "/setup/accounts", url.Values{
		"email":           {"mail@example.com"},
		"password":        {"secret-pw"},
		"imap_host":       {"imap.migadu.com"},
		"imap_port":       {"993"},
		"imap_tls":        {"tls"},
		"smtp_host":       {"smtp.migadu.com"},
		"smtp_port":       {"465"},
		"smtp_tls":        {"tls"},
		"append_sent":     {"1"},
		"archive_mailbox": {"Archive"},
		"sent_mailbox":    {"Sent"},
		"provider_hint":   {"Migadu"},
		"area_id":         {areas[0].ID},
	})
	_ = connResp.Body.Close()
	if connResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("connect account status=%d, want 303", connResp.StatusCode)
	}

	// Wait briefly for the background worker to finish syncing our 1 stub message.
	var msgs []storage.CachedMessage
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		msgs, _ = svc.Store().ListMessages(context.Background(), ownerAID, "inbox", "all", "")
		if len(msgs) == 1 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if len(msgs) != 1 {
		t.Fatalf("expected 1 synced message in inbox, got %d", len(msgs))
	}
	msgID := msgs[0].LocalMsgID

	// 3. Add read@example.com -> Reading rule and verify immediate re-attribution!
	accts, _ := svc.Accounts().List(context.Background(), ownerAID)
	ruleResp := ownerA.Post(t, "/setup/addresses", url.Values{
		"account_id":          {accts[0].ID},
		"pattern":             {"read@example.com"},
		"friendly_name":       {"Reading"},
		"area_id":             {areas[0].ID},
		"default_destination": {"reading"},
		"send_policy":         {"disabled"},
	})
	_ = ruleResp.Body.Close()
	if ruleResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("save address rule status=%d", ruleResp.StatusCode)
	}

	msg, err := svc.Store().GetMessage(context.Background(), ownerAID, msgID)
	if err != nil || msg.DeliveredTo != "read@example.com" || msg.AttributionConfidence != addresses.ConfidenceHeaderInferred {
		t.Fatalf("after adding alias: delivered to %q, confidence %q, err=%v", msg.DeliveredTo, msg.AttributionConfidence, err)
	}

	// Message should now appear in Reading view and in FTS5 search!
	readResp := ownerA.Get(t, "/?view=reading")
	readHTML, _ := io.ReadAll(readResp.Body)
	_ = readResp.Body.Close()
	if !strings.Contains(string(readHTML), "Deep Dive on Self-Hosting") || !strings.Contains(string(readHTML), "notes.pdf") {
		t.Fatalf("expected message & notes.pdf in Reading view")
	}

	searchResp := ownerA.Get(t, "/?q=SQLite")
	searchHTML, _ := io.ReadAll(searchResp.Body)
	_ = searchResp.Body.Close()
	if !strings.Contains(string(searchHTML), "Deep Dive on Self-Hosting") {
		t.Fatalf("FTS5 search for SQLite did not find message")
	}

	// 4. Verify attachment download + CID inline image + owner-2 404 isolation!
	atts, err := svc.Store().ListAttachments(context.Background(), ownerAID, msgID)
	if err != nil || len(atts) != 1 {
		t.Fatalf("expected 1 downloadable attachment, got %+v err=%v", atts, err)
	}
	attURL := "/mail/messages/" + msgID + "/attachments/" + atts[0].ID
	attResp := ownerA.Get(t, attURL)
	attData, _ := io.ReadAll(attResp.Body)
	_ = attResp.Body.Close()
	if attResp.StatusCode != http.StatusOK || !strings.HasPrefix(string(attData), "%PDF-") || attResp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("attachment download failed: status=%d nosniff=%q data=%q", attResp.StatusCode, attResp.Header.Get("X-Content-Type-Options"), string(attData))
	}
	if otherAtt := ownerB.Get(t, attURL); otherAtt.StatusCode != http.StatusNotFound {
		_ = otherAtt.Body.Close()
		t.Fatalf("Owner B attachment access: status=%d, want 404", otherAtt.StatusCode)
	}

	cidURL := "/mail/messages/" + msgID + "/cid/badge@stratechery.com"
	cidResp := ownerA.Get(t, cidURL)
	_ = cidResp.Body.Close()
	if cidResp.StatusCode != http.StatusOK || cidResp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("CID inline image failed: status=%d ct=%q", cidResp.StatusCode, cidResp.Header.Get("Content-Type"))
	}
	if otherCID := ownerB.Get(t, cidURL); otherCID.StatusCode != http.StatusNotFound {
		_ = otherCID.Body.Close()
		t.Fatalf("Owner B CID access: status=%d, want 404", otherCID.StatusCode)
	}
}

type stubSendTransport struct {
	mu       sync.Mutex
	sentFrom []string
	appended int
}

func (s *stubSendTransport) SendSMTP(_ context.Context, _ sender.SMTPConfig, from string, _ []string, _ []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sentFrom = append(s.sentFrom, from)
	return nil
}

func (s *stubSendTransport) AppendSent(_ context.Context, _ accounts.Account, _ string, _ []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appended++
	return nil
}

func (s *stubSendTransport) snapshot() ([]string, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.sentFrom...), s.appended
}

func TestAmbiguousReplyRequiresExplicitFromConfirmation(t *testing.T) {
	var svc *webmail.Service
	h := kerneltest.Start(t, email.Module(), auth.Module(), webmail.Module(&svc))
	svc.SetTestTransport(&stubSendTransport{}, time.Hour)
	client := h.NewClient()
	owner := authtest.SignIn(t, client, "me@example.org")
	acct, err := svc.Accounts().Create(t.Context(), owner, accounts.CreateInput{
		PrimaryEmail: "me@example.org", Password: "test", IMAPHost: "imap.example.org", IMAPPort: 993, SMTPHost: "smtp.example.org", SMTPPort: 465,
	}, accounts.ProbeResult{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.Store().UpsertCachedMessage(t.Context(), storage.CachedMessage{
		LocalMsgID: "parent", OwnerID: owner, AccountID: acct.ID, SenderEmail: "person@example.org",
		View: "inbox", DeliveredTo: acct.PrimaryEmail, AttributionConfidence: addresses.ConfidenceAmbiguous,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/?m=parent&reply=1", "/compose?reply=parent"} {
		resp := client.Get(t, path)
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if !strings.Contains(string(body), `name="confirm_from"`) || strings.Contains(string(body), "Matched receiving address") {
			t.Fatalf("missing confirmation at %s", path)
		}
	}
	form := url.Values{"reply_to_msg_id": {"parent"}, "account_id": {acct.ID}, "from_address": {acct.PrimaryEmail}, "to": {"person@example.org"}, "body_text": {"keep this text"}}
	resp := client.Post(t, "/mail/send", form)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(body), "keep this text") {
		t.Fatal("unconfirmed reply should return to editor")
	}
	if ops, err := svc.Store().ListActiveOutbound(t.Context(), owner); err != nil || len(ops) != 0 {
		t.Fatal("unconfirmed reply was queued")
	}
	form.Set("confirm_from", "1")
	resp = client.Post(t, "/mail/send", form)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("confirmed send status %d", resp.StatusCode)
	}
}

func TestWebmailM2ReplyComposeDraftsUndoSendAndWriteback(t *testing.T) {
	var svc *webmail.Service
	h := kerneltest.Start(t,
		email.Module(),
		auth.Module(),
		webmail.Module(&svc),
	)

	travelRaw := strings.Join([]string{
		"Delivered-To: travel@mail.example.com",
		"From: Cabin Host <host@travel.example>",
		"To: travel@mail.example.com",
		"Subject: Cabin check-in",
		"Message-ID: <cabin-1@travel.example>",
		"Date: Fri, 20 Mar 2026 11:00:00 +0000",
		"",
		"Key is under the mat.",
	}, "\r\n")
	readRaw := strings.Join([]string{
		"Delivered-To: read@example.com",
		"From: Writer <ben@stratechery.com>",
		"To: read@example.com",
		"Subject: Weekly Notes",
		"Message-ID: <notes-1@stratechery.com>",
		"Date: Fri, 20 Mar 2026 12:00:00 +0000",
		"",
		"Long essay here.",
	}, "\r\n")

	svc.SetTestDependencies(
		&discover.Service{Resolver: stubResolver{}},
		okTester{},
		&stubIMAPBackend{msgs: map[uint32]syncer.RemoteMessage{
			1: {UID: 1, InternalDate: time.Now(), Raw: []byte(travelRaw)},
			2: {UID: 2, InternalDate: time.Now(), Raw: []byte(readRaw)},
		}},
	)
	tr := &stubSendTransport{}
	svc.SetTestTransport(tr, 30*time.Second)

	ownerA := h.NewClient()
	ownerAID := authtest.SignIn(t, ownerA, "mail@example.com")

	areas, err := svc.Addresses().EnsureDefaultAreas(context.Background(), ownerAID)
	if err != nil {
		t.Fatal(err)
	}
	connResp := ownerA.Post(t, "/setup/accounts", url.Values{
		"email": {"mail@example.com"}, "password": {"pw"},
		"imap_host": {"imap.migadu.com"}, "imap_port": {"993"}, "imap_tls": {"tls"},
		"smtp_host": {"smtp.migadu.com"}, "smtp_port": {"465"}, "smtp_tls": {"tls"},
		"append_sent": {"1"}, "archive_mailbox": {"Archive"}, "sent_mailbox": {"Sent"},
		"area_id": {areas[0].ID},
	})
	_ = connResp.Body.Close()

	// Wait for initial sync of 2 messages.
	var msgs []storage.CachedMessage
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		msgs, _ = svc.Store().ListMessages(context.Background(), ownerAID, "inbox", "all", "")
		if len(msgs) == 2 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if len(msgs) != 2 {
		t.Fatalf("expected 2 synced messages, got %d", len(msgs))
	}

	accts, _ := svc.Accounts().List(context.Background(), ownerAID)
	nameResp := ownerA.Post(t, "/account/sender-name", url.Values{"sender_name": {"Alex Smith"}})
	_ = nameResp.Body.Close()
	// Add wildcard subdomain rule (can reply via mailbox) and read@ rule (receive-only).
	for _, r := range []url.Values{
		{
			"account_id": {accts[0].ID}, "pattern": {"*@mail.example.com"},
			"friendly_name": {"Mail subdomain"}, "area_id": {areas[0].ID}, "sender_name": {"Travel Desk"},
			"default_destination": {"inbox"}, "send_policy": {"via_mailbox"},
		},
		{
			"account_id": {accts[0].ID}, "pattern": {"read@example.com"},
			"friendly_name": {"Reading"}, "area_id": {areas[0].ID}, "sender_name": {"Read Only"},
			"default_destination": {"reading"}, "send_policy": {"disabled"},
		},
	} {
		resp := ownerA.Post(t, "/setup/addresses", r)
		_ = resp.Body.Close()
	}

	inboxMsgs, _ := svc.Store().ListMessages(context.Background(), ownerAID, "inbox", "all", "")
	readingMsgs, _ := svc.Store().ListMessages(context.Background(), ownerAID, "reading", "all", "")
	if len(inboxMsgs) != 1 || len(readingMsgs) != 1 {
		t.Fatalf("unexpected view split: inbox=%d reading=%d", len(inboxMsgs), len(readingMsgs))
	}
	cabinID := inboxMsgs[0].LocalMsgID
	notesID := readingMsgs[0].LocalMsgID

	// 1. Inline reply to travel@mail.example.com auto-selects wildcard From address!
	repResp := ownerA.Get(t, "/?m="+cabinID+"&reply=1")
	repHTML, _ := io.ReadAll(repResp.Body)
	_ = repResp.Body.Close()
	if !strings.Contains(string(repHTML), `value="travel@mail.example.com"`) || !strings.Contains(string(repHTML), `Travel Desk &lt;travel@mail.example.com&gt;`) {
		t.Fatalf("expected inline reply From prefilled to travel@mail.example.com")
	}

	// 2. Inline reply to receive-only read@ falls back to mail@ with explicit notice!
	roResp := ownerA.Get(t, "/?view=reading&m="+notesID+"&reply=1")
	roHTML, _ := io.ReadAll(roResp.Body)
	_ = roResp.Body.Close()
	if !strings.Contains(string(roHTML), `value="mail@example.com"`) || !strings.Contains(string(roHTML), "receive-only") {
		t.Fatalf("expected receive-only fallback notice on read@ reply")
	}

	if !strings.Contains(string(roHTML), `Alex Smith &lt;mail@example.com&gt;`) || strings.Contains(string(roHTML), `Read Only &lt;`) {
		t.Fatal("reply should show the fallback mailbox's sender name, not the receive-only alias's")
	}

	// 3. Save durable draft -> appears in Drafts view!
	saveResp := ownerA.Post(t, "/mail/drafts/save", url.Values{
		"draft_id":     {"drf-m2"},
		"from_address": {"travel@mail.example.com"},
		"to":           {"host@travel.example"},
		"subject":      {"Re: Cabin check-in"},
		"body_text":    {"Thanks, arriving at 5pm!"},
	})
	_ = saveResp.Body.Close()
	if saveResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("save draft status=%d", saveResp.StatusCode)
	}
	draftsResp := ownerA.Get(t, "/?view=drafts")
	draftsHTML, _ := io.ReadAll(draftsResp.Body)
	_ = draftsResp.Body.Close()
	if !strings.Contains(string(draftsHTML), "Re: Cabin check-in") {
		t.Fatalf("saved draft missing from Drafts view")
	}

	// 4. Queue send with 30s undo window ->Undo bar appears -> Cancel restores draft!
	sendResp := ownerA.Post(t, "/mail/send", url.Values{
		"draft_id":     {"drf-m2"},
		"revision":     {"1"},
		"from_address": {"travel@mail.example.com"},
		"to":           {"host@travel.example"},
		"subject":      {"Re: Cabin check-in"},
		"body_text":    {"Thanks, arriving at 5pm!"},
	})
	_ = sendResp.Body.Close()
	if sendResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("queue send status=%d", sendResp.StatusCode)
	}
	ops, _ := svc.Store().ListActiveOutbound(context.Background(), ownerAID)
	if len(ops) != 1 || ops[0].Status != "queued" {
		t.Fatalf("expected 1 queued outbound op, got %+v", ops)
	}
	barResp := ownerA.Get(t, "/mail/outbound/bar")
	barHTML, _ := io.ReadAll(barResp.Body)
	_ = barResp.Body.Close()
	if !strings.Contains(string(barHTML), "Undo") || !strings.Contains(string(barHTML), "travel@mail.example.com") {
		t.Fatalf("expected Undo bar, got %s", string(barHTML))
	}

	cancelResp := ownerA.Post(t, "/mail/outbound/"+ops[0].ID+"/cancel", url.Values{})
	_ = cancelResp.Body.Close()
	if cancelResp.StatusCode != http.StatusSeeOther || !strings.Contains(cancelResp.Header.Get("Location"), "/compose?draft=drf-m2") {
		t.Fatalf("cancel redirect=%q status=%d", cancelResp.Header.Get("Location"), cancelResp.StatusCode)
	}
	if sf, _ := tr.snapshot(); len(sf) != 0 {
		t.Fatalf("Undo failed: SMTP fired anyway: %v", sf)
	}

	// 5. Now send with 0s undo window -> background outbound worker submits via SMTP + Sent APPEND!
	svc.SetTestTransport(tr, 0)
	sendNow := ownerA.Post(t, "/mail/send", url.Values{
		"draft_id":     {"drf-m2"},
		"revision":     {"3"},
		"from_address": {"travel@mail.example.com"},
		"to":           {"host@travel.example"},
		"subject":      {"Re: Cabin check-in"},
		"body_text":    {"Thanks, arriving at 5pm!"},
	})
	_ = sendNow.Body.Close()

	sendDeadline := time.Now().Add(3 * time.Second)
	var sentFrom []string
	var appended int
	for time.Now().Before(sendDeadline) {
		sentFrom, appended = tr.snapshot()
		if len(sentFrom) == 1 && appended == 1 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if len(sentFrom) != 1 || sentFrom[0] != "travel@mail.example.com" || appended != 1 {
		t.Fatalf("expected SMTP from travel@ + 1 Sent APPEND, got sentFrom=%v appended=%d", sentFrom, appended)
	}

	// 6. Mark read + Archive writeback endpoints update local cache & enqueue remote_mutations!
	rdResp := ownerA.Post(t, "/mail/messages/"+cabinID+"/read", url.Values{"return_url": {"/?m=" + cabinID}})
	_ = rdResp.Body.Close()
	if m, _ := svc.Store().GetMessage(context.Background(), ownerAID, cabinID); m.Unread {
		t.Fatal("expected cabin message to be marked read")
	}

	archResp := ownerA.Post(t, "/mail/messages/"+cabinID+"/archive", url.Values{"return_url": {"/"}})
	_ = archResp.Body.Close()
	if m, _ := svc.Store().GetMessage(context.Background(), ownerAID, cabinID); m.View != "archive" {
		t.Fatalf("expected cabin message in archive, got view=%q", m.View)
	}
}

func TestWebmailM3CalmWorkflowsScreeningLaterAddressesAndRemoteImages(t *testing.T) {
	var svc *webmail.Service
	h := kerneltest.Start(t,
		email.Module(),
		auth.Module(),
		webmail.Module(&svc),
	)

	henrikRaw := "Delivered-To: mail@example.com\r\n" +
		"From: Henrik Dalgaard <henrik@example.org>\r\n" +
		"To: mail@example.com\r\n" +
		"Subject: A small collaboration\r\n" +
		"Message-ID: <m3-henrik@example.org>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n\r\n" +
		"<p>Hi Alex</p><img src=\"https://cdn.example.org/photo.jpg\" alt=\"Photo\"><script>alert(1)</script>"

	trailRaw := "Delivered-To: trailpeak@mail.example.com\r\n" +
		"From: TrailPeak Outdoor <offers@trailpeak.example>\r\n" +
		"To: trailpeak@mail.example.com\r\n" +
		"Subject: Weekend warehouse clearance\r\n" +
		"Message-ID: <m3-trail@example.org>\r\n\r\n" +
		"Huge sale this weekend."

	receiptRaw := "Delivered-To: shopping@example.com\r\n" +
		"From: Field Notes <orders@fieldnotes.example>\r\n" +
		"To: shopping@example.com\r\n" +
		"Subject: Order FN-2048\r\n" +
		"Message-ID: <m3-shop@example.org>\r\n\r\n" +
		"Your notebooks are on their way."

	svc.SetTestDependencies(
		&discover.Service{Resolver: stubResolver{}},
		okTester{},
		&stubIMAPBackend{msgs: map[uint32]syncer.RemoteMessage{
			1: {UID: 1, InternalDate: time.Now(), Raw: []byte(henrikRaw)},
			2: {UID: 2, InternalDate: time.Now(), Raw: []byte(trailRaw)},
			3: {UID: 3, InternalDate: time.Now(), Raw: []byte(receiptRaw)},
		}},
	)

	owner := h.NewClient()
	ownerID := authtest.SignIn(t, owner, "mail@example.com")
	areas, err := svc.Addresses().EnsureDefaultAreas(context.Background(), ownerID)
	if err != nil {
		t.Fatal(err)
	}
	resp := owner.Post(t, "/setup/accounts", url.Values{
		"email": {"mail@example.com"}, "password": {"pw"},
		"imap_host": {"imap.migadu.com"}, "imap_port": {"993"}, "imap_tls": {"tls"},
		"smtp_host": {"smtp.migadu.com"}, "smtp_port": {"465"}, "smtp_tls": {"tls"},
		"append_sent": {"1"}, "archive_mailbox": {"Archive"}, "sent_mailbox": {"Sent"},
		"area_id": {areas[0].ID},
	})
	_ = resp.Body.Close()

	// Wait for 3 synced messages.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		msgs, _ := svc.Store().ListMessages(context.Background(), ownerID, "inbox", "all", "")
		if len(msgs) == 3 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}

	accts, _ := svc.Accounts().List(context.Background(), ownerID)
	rules, _ := svc.Addresses().ListRulesByAccount(context.Background(), ownerID, accts[0].ID)

	// Enable screen_new_senders on mail@ via the Your addresses drawer POST /mail/addresses/save.
	var primaryRuleID string
	for _, r := range rules {
		if r.Pattern == "mail@example.com" {
			primaryRuleID = r.ID
		}
	}
	rSave := owner.Post(t, "/mail/addresses/save", url.Values{
		"rule_id":             {primaryRuleID},
		"account_id":          {accts[0].ID},
		"friendly_name":       {"Personal"},
		"pattern":             {"mail@example.com"},
		"area_id":             {areas[0].ID},
		"default_destination": {"inbox"},
		"can_send":            {"1"},
		"screen_new_senders":  {"1"},
	})
	_ = rSave.Body.Close()

	// Add wildcard rule (with screening) and shopping@ (Receipts — bypasses screening!).
	for _, vals := range []url.Values{
		{
			"account_id": {accts[0].ID}, "friendly_name": {"One-off services"},
			"pattern": {"*@mail.example.com"}, "area_id": {areas[0].ID},
			"default_destination": {"inbox"}, "can_send": {"1"}, "screen_new_senders": {"1"},
		},
		{
			"account_id": {accts[0].ID}, "friendly_name": {"Shopping"},
			"pattern": {"shopping@example.com"}, "area_id": {areas[0].ID},
			"default_destination": {"receipts"}, "screen_new_senders": {"1"},
		},
	} {
		r := owner.Post(t, "/mail/addresses/save", vals)
		_ = r.Body.Close()
	}

	// 1. Inbox shows "2 new senders" banner while shopping@ landed straight in Receipts.
	inboxResp := owner.Get(t, "/")
	inboxHTMLBytes, _ := io.ReadAll(inboxResp.Body)
	_ = inboxResp.Body.Close()
	inboxHTML := string(inboxHTMLBytes)
	for _, want := range []string{"2 new senders", "Take a look", "Henrik Dalgaard", "TrailPeak Outdoor", `id="addressDialog"`, `id="laterDialog"`, `id="helpDialog"`} {
		if !strings.Contains(inboxHTML, want) {
			t.Errorf("GET / missing %q", want)
		}
	}
	receipts, _ := svc.Store().ListMessages(context.Background(), ownerID, "receipts", "all", "")
	if len(receipts) != 1 || receipts[0].DeliveredTo != "shopping@example.com" {
		t.Fatalf("expected shopping@ in receipts, got %+v", receipts)
	}

	screened, _ := svc.Store().ListScreeningMessages(context.Background(), ownerID, "all")
	if len(screened) != 2 {
		t.Fatalf("expected 2 screening messages, got %d", len(screened))
	}
	var henrikID, trailID string
	for _, m := range screened {
		if m.SenderEmail == "henrik@example.org" {
			henrikID = m.LocalMsgID
		} else {
			trailID = m.LocalMsgID
		}
	}

	// 2. Accept Henrik ("Let them in") -> moves to Inbox; Undo reverts back to New senders; accept again!
	accResp := owner.Post(t, "/mail/screening/"+henrikID, url.Values{"dest": {"inbox"}})
	_ = accResp.Body.Close()
	if m, _ := svc.Store().GetMessage(context.Background(), ownerID, henrikID); m.View != "inbox" {
		t.Fatalf("expected Henrik in inbox, got %q", m.View)
	}
	undoResp := owner.Post(t, "/mail/undo", url.Values{"undo_action": {"undo_screen"}, "undo_id": {henrikID}})
	_ = undoResp.Body.Close()
	if m, _ := svc.Store().GetMessage(context.Background(), ownerID, henrikID); m.View != "screening" {
		t.Fatalf("expected Henrik back in screening after undo, got %q", m.View)
	}
	accResp2 := owner.Post(t, "/mail/screening/"+henrikID, url.Values{"dest": {"inbox"}})
	_ = accResp2.Body.Close()

	// 3. Mute noisy wildcard address trailpeak@mail.example.com -> sparse override -> archive!
	muteResp := owner.Post(t, "/mail/addresses/mute", url.Values{
		"account_id": {accts[0].ID},
		"email":      {"trailpeak@mail.example.com"},
	})
	_ = muteResp.Body.Close()
	if m, _ := svc.Store().GetMessage(context.Background(), ownerID, trailID); m.View != "archive" {
		t.Fatalf("expected muted trailpeak message in archive, got %q", m.View)
	}

	// 4. Defer Henrik to Tomorrow morning -> appears in Later with label -> Undo brings back to Inbox!
	laterResp := owner.Post(t, "/mail/messages/"+henrikID+"/later", url.Values{"preset": {"tomorrow"}})
	_ = laterResp.Body.Close()
	laterPage := owner.Get(t, "/?view=later")
	laterHTMLBytes, _ := io.ReadAll(laterPage.Body)
	_ = laterPage.Body.Close()
	laterHTML := string(laterHTMLBytes)
	if !strings.Contains(laterHTML, "Tomorrow morning") || !strings.Contains(laterHTML, "Set aside for tomorrow morning.") {
		t.Fatalf("Later view missing reminder label or inline info")
	}
	undoLater := owner.Post(t, "/mail/undo", url.Values{"undo_action": {"unlater"}, "undo_id": {henrikID}, "undo_dest": {"inbox"}})
	_ = undoLater.Body.Close()
	if m, _ := svc.Store().GetMessage(context.Background(), ownerID, henrikID); m.View != "inbox" {
		t.Fatalf("expected Henrik back in inbox after undo later, got %q", m.View)
	}

	// 5. Per-message remote-images opt-in toggles CSP & sanitized image output cleanly while keeping scripts stripped.
	bodyOff := owner.Get(t, "/mail/messages/"+henrikID+"/body")
	bodyOffBytes, _ := io.ReadAll(bodyOff.Body)
	_ = bodyOff.Body.Close()
	if bodyOff.Header.Get("Content-Security-Policy") != httpx.SandboxedBodyCSP {
		t.Fatalf("expected strict SandboxedBodyCSP by default, got %q", bodyOff.Header.Get("Content-Security-Policy"))
	}
	if strings.Contains(string(bodyOffBytes), "cdn.example.org") || strings.Contains(string(bodyOffBytes), "<script") {
		t.Fatalf("remote image or script leaked by default: %s", string(bodyOffBytes))
	}

	onResp := owner.Post(t, "/mail/messages/"+henrikID+"/remote-images", url.Values{"allow": {"1"}})
	_ = onResp.Body.Close()
	bodyOn := owner.Get(t, "/mail/messages/"+henrikID+"/body")
	bodyOnBytes, _ := io.ReadAll(bodyOn.Body)
	_ = bodyOn.Body.Close()
	if bodyOn.Header.Get("Content-Security-Policy") != httpx.SandboxedBodyAllowImagesCSP {
		t.Fatalf("expected SandboxedBodyAllowImagesCSP after opt-in, got %q", bodyOn.Header.Get("Content-Security-Policy"))
	}
	if !strings.Contains(string(bodyOnBytes), "https://cdn.example.org/photo.jpg") || strings.Contains(string(bodyOnBytes), "<script") {
		t.Fatalf("expected remote image allowed without scripts, got: %s", string(bodyOnBytes))
	}
}
