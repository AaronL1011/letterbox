package webmail_test

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aaronl1011/letterbox/internal/mail/accounts"
	"github.com/aaronl1011/letterbox/internal/mail/syncer"
	"github.com/aaronl1011/letterbox/internal/mail/webmail"
	"github.com/aaronl1011/letterbox/internal/modules/auth"
	"github.com/aaronl1011/letterbox/internal/modules/auth/authtest"
	"github.com/aaronl1011/letterbox/internal/modules/email"
	"github.com/aaronl1011/letterbox/internal/platform/kerneltest"
)

type sortedBackend struct{}

func (sortedBackend) Connect(context.Context, accounts.Account, string) (syncer.Session, error) {
	return &sortedSession{}, nil
}

type sortedSession struct{ stubSession }

const signupHeaders = "Delivered-To: mail@example.com\r\nTo: audiowizard@mail.example.com\r\nFrom: noreply@example.org\r\nMessage-ID: <signup@example.org>\r\nSubject: Confirm signup\r\n\r\n"

func (s *sortedSession) Select(_ context.Context, name string) (syncer.MailboxMeta, error) {
	s.msgs = nil
	if name == "audiowizard" {
		s.msgs = map[uint32]syncer.RemoteMessage{5: {UID: 5, Raw: []byte(signupHeaders + "welcome")}}
	}
	return syncer.MailboxMeta{Name: name, UIDValidity: 17, NumMessages: uint32(len(s.msgs))}, nil
}
func (*sortedSession) ListFolders(context.Context) ([]syncer.FolderInfo, error) {
	return []syncer.FolderInfo{{Name: "audiowizard", Stamp: syncer.FolderStamp{Validity: 17, Next: 6, Count: 1}}}, nil
}
func (*sortedSession) FolderStatus(context.Context, string) (syncer.FolderStamp, error) {
	return syncer.FolderStamp{}, nil
}
func (*sortedSession) FetchHeaders(context.Context, []uint32) (map[uint32][]byte, error) {
	return map[uint32][]byte{5: []byte(signupHeaders)}, nil
}

func TestAliasSetupDeliveryAndOptOut(t *testing.T) {
	var svc *webmail.Service
	h := kerneltest.Start(t, email.Module(), auth.Module(), webmail.Module(&svc))
	svc.SetTestDependencies(nil, okTester{}, sortedBackend{})
	user, other := h.NewClient(), h.NewClient()
	owner := authtest.SignIn(t, user, "mail@example.com")
	authtest.SignIn(t, other, "another@example.net")
	areas, err := svc.Addresses().EnsureDefaultAreas(t.Context(), owner)
	if err != nil {
		t.Fatal(err)
	}
	a, err := svc.Accounts().Create(t.Context(), owner, accounts.CreateInput{PrimaryEmail: "mail@example.com", IMAPHost: "imap.migadu.com", IMAPPort: 993, SMTPHost: "smtp.migadu.com", SMTPPort: 465, Password: "test", AreaID: areas[0].ID}, accounts.ProbeResult{})
	if err != nil {
		t.Fatal(err)
	}
	svc.Syncer().StartAccount(a)
	post := func(path string, values url.Values) {
		t.Helper()
		res := user.Post(t, path, values)
		_ = res.Body.Close()
		if res.StatusCode != http.StatusSeeOther || strings.Contains(res.Header.Get("Location"), "err=") {
			t.Fatalf("post %s: %d %s", path, res.StatusCode, res.Header.Get("Location"))
		}
	}
	page := func(path string) string {
		t.Helper()
		res := user.Get(t, path)
		defer func() { _ = res.Body.Close() }()
		raw, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: %d %v", path, res.StatusCode, err)
		}
		return string(raw)
	}
	post("/setup/addresses", url.Values{"account_id": {a.ID}, "pattern": {"*@mail.example.com"}, "area_id": {areas[0].ID}})
	if !strings.Contains(page("/setup"), "Enable alias folders") {
		t.Fatal("missing opt-in for existing account")
	}
	path := "/setup/accounts/" + a.ID + "/aliases"
	res := other.Post(t, path, url.Values{"choice": {"on"}})
	_ = res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Fatal("cross-owner alias change accepted")
	}
	rev, err := svc.Store().CacheRevision(t.Context(), owner)
	if err != nil {
		t.Fatal(err)
	}
	ch, err := svc.Broker().Subscribe(t.Context(), owner, rev, svc.Store().CacheRevision)
	if err != nil {
		t.Fatal(err)
	}
	post(path, url.Values{"choice": {"on"}})
	select {
	case sig := <-ch:
		if sig.Revision <= rev {
			t.Fatal("stale revision")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing live refresh")
	}
	if body := page("/"); !strings.Contains(body, "Confirm signup") || !strings.Contains(body, "IMAP folder: audiowizard") || !strings.Contains(body, "To: audiowizard@mail.example.com") {
		t.Fatal("reader missing alias delivery details")
	}
	if body := page("/setup"); !strings.Contains(body, "Review folders") || !strings.Contains(body, "Bind to audiowizard@mail.example.com") {
		t.Fatal("setup missing discovered folder")
	}
	post(path, url.Values{"choice": {"off"}})
	if strings.Contains(page("/"), "Confirm signup") {
		t.Fatal("opt-out retained mail in inbox")
	}
}
