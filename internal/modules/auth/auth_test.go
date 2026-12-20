package auth_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/descope/virtualwebauthn"

	"github.com/aaronl1011/letterbox/internal/app/example"
	"github.com/aaronl1011/letterbox/internal/modules/auth"
	"github.com/aaronl1011/letterbox/internal/modules/auth/authtest"
	"github.com/aaronl1011/letterbox/internal/modules/email"
	"github.com/aaronl1011/letterbox/internal/modules/ratelimit"
	"github.com/aaronl1011/letterbox/internal/platform/kerneltest"
)

func start(t *testing.T) *kerneltest.Harness {
	return kerneltest.Start(t, email.Module(), auth.Module(), example.Module())
}

func TestMagicLinkSignInOutAndSingleUse(t *testing.T) {
	h := start(t)
	c := h.NewClient()

	// Signed out: pages that need a user send you to sign in, and come back after.
	resp := c.Get(t, "/example")
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login?next=%2Fexample" {
		t.Fatalf("visitor: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	if r := c.Do(t, "example.create.v1", map[string]any{"title": "x"}); r.Status != http.StatusUnauthorized {
		t.Fatalf("visitor action: %d", r.Status)
	}

	link := authtest.MagicLink(t, c, "ada@example.com")
	u, _ := url.Parse(link)
	// Opening the link (or a mail scanner doing so) doesn't use it up.
	for range 2 {
		if code, body := c.Page(t, u.RequestURI()); code != http.StatusOK || !strings.Contains(body, "Sign in as ada@example.com") {
			t.Fatalf("confirm page: %d", code)
		}
	}
	tok := u.Query().Get("t")
	resp = c.Post(t, "/auth/magic/confirm", url.Values{"t": {tok}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("confirm: %d", resp.StatusCode)
	}
	if resp := c.Post(t, "/auth/magic/confirm", url.Values{"t": {tok}}); resp.StatusCode != http.StatusGone {
		t.Fatalf("reuse: %d, want 410", resp.StatusCode)
	}

	code, body := c.Page(t, "/account")
	if code != http.StatusOK || !strings.Contains(body, "ada@example.com") {
		t.Fatalf("account: %d", code)
	}
	c.MustDo(t, "example.create.v1", map[string]any{"title": "signed in"})

	if resp := c.Post(t, "/auth/logout", nil); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("logout: %d", resp.StatusCode)
	}
	if resp := c.Get(t, "/account"); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("after logout: %d", resp.StatusCode)
	}

	// The same address signs in to the same user.
	a := authtest.SignIn(t, c, "ada@example.com")
	b := authtest.SignIn(t, h.NewClient(), "ADA@example.com ")
	if a != b {
		t.Fatalf("one address, two users: %s %s", a, b)
	}
}

func TestConcurrentFirstSignInsMakeOneUser(t *testing.T) {
	h := start(t)
	const n = 6
	links := make([]string, n)
	cs := make([]*kerneltest.Client, n)
	for i := range n {
		cs[i] = h.NewClient()
		links[i] = authtest.MagicLink(t, cs[i], "race@example.com")
	}
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			u, _ := url.Parse(links[i])
			resp := cs[i].Post(t, "/auth/magic/confirm", url.Values{"t": {u.Query().Get("t")}})
			if resp.StatusCode != http.StatusSeeOther {
				t.Errorf("confirm %d: %d", i, resp.StatusCode)
			}
		})
	}
	wg.Wait()
	for i := range n {
		if _, body := cs[i].Page(t, "/account"); !strings.Contains(body, "race@example.com") {
			t.Fatalf("client %d not signed in", i)
		}
	}
	// One user, with all n sessions.
	_, body := cs[0].Page(t, "/account")
	if got := strings.Count(body, `action="/account/sessions/revoke"`); got != n { // n-1 others + "everywhere else"
		t.Fatalf("sessions listed: %d, want %d", got, n)
	}
}

func TestRevokeOtherSession(t *testing.T) {
	h := start(t)
	laptop, phone := h.NewClient(), h.NewClient()
	authtest.SignIn(t, laptop, "bo@example.com")
	authtest.SignIn(t, phone, "bo@example.com")
	s := phone.Stream(t, "", "", example.Channel)

	resp := laptop.Post(t, "/account/sessions/revoke", url.Values{"id": {"others"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("revoke: %d", resp.StatusCode)
	}
	s.Reset(t) // the phone's open tab is told to reload…
	if resp := phone.Get(t, "/account"); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("revoked session still works: %d", resp.StatusCode) // …and finds itself signed out
	}
	if code, _ := laptop.Page(t, "/account"); code != http.StatusOK {
		t.Fatalf("this session was revoked too: %d", code)
	}
}

func TestPasskeyRegisterAndSignIn(t *testing.T) {
	h := start(t)
	c := h.NewClient()
	authtest.SignIn(t, c, "pk@example.com")

	rp := virtualwebauthn.RelyingParty{Name: "bootstrap", ID: h.K.Config.PublicURL.Hostname(), Origin: strings.TrimSuffix(h.URL, "/")}
	cred := virtualwebauthn.NewCredential(virtualwebauthn.KeyTypeEC2)

	// Register (signed in).
	var begun struct {
		Ceremony  string          `json:"ceremony"`
		PublicKey json.RawMessage `json:"publicKey"`
	}
	code, body := c.PostJSON(t, "/auth/passkey/register/begin", struct{}{})
	if code != http.StatusOK || json.Unmarshal(body, &begun) != nil {
		t.Fatalf("register begin: %d %s", code, body)
	}
	opts, err := virtualwebauthn.ParseAttestationOptions(string(begun.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	authr := virtualwebauthn.NewAuthenticatorWithOptions(virtualwebauthn.AuthenticatorOptions{UserHandle: []byte(opts.UserID)})
	att := virtualwebauthn.CreateAttestationResponse(rp, authr, cred, *opts)
	if code, body := c.PostJSON(t, "/auth/passkey/register/finish?c="+begun.Ceremony, json.RawMessage(att)); code != http.StatusOK {
		t.Fatalf("register finish: %d %s", code, body)
	}
	authr.AddCredential(cred)
	// The ceremony is single use.
	if code, _ := c.PostJSON(t, "/auth/passkey/register/finish?c="+begun.Ceremony, json.RawMessage(att)); code == http.StatusOK {
		t.Fatal("ceremony reused")
	}
	if _, body := c.Page(t, "/account"); !strings.Contains(body, `action="/account/passkeys/remove"`) {
		t.Fatal("passkey not listed")
	}

	// Sign in on a fresh client with the passkey alone.
	fresh := h.NewClient()
	code, body = fresh.PostJSON(t, "/auth/passkey/login/begin", struct{}{})
	if code != http.StatusOK || json.Unmarshal(body, &begun) != nil {
		t.Fatalf("login begin: %d %s", code, body)
	}
	aopts, err := virtualwebauthn.ParseAssertionOptions(string(begun.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	asr := virtualwebauthn.CreateAssertionResponse(rp, authr, cred, *aopts)
	code, body = fresh.PostJSON(t, "/auth/passkey/login/finish?next=%2Fexample&c="+begun.Ceremony, json.RawMessage(asr))
	if code != http.StatusOK || !strings.Contains(string(body), `"/example"`) {
		t.Fatalf("login finish: %d %s", code, body)
	}
	if _, body := fresh.Page(t, "/account"); !strings.Contains(body, "pk@example.com") {
		t.Fatal("passkey sign-in didn't sign in")
	}

	// An unknown passkey is refused.
	other := virtualwebauthn.NewCredential(virtualwebauthn.KeyTypeEC2)
	stranger := virtualwebauthn.NewAuthenticatorWithOptions(virtualwebauthn.AuthenticatorOptions{UserHandle: []byte("nobody-nobody-00")})
	stranger.AddCredential(other)
	_, body = h.NewClient().PostJSON(t, "/auth/passkey/login/begin", struct{}{})
	_ = json.Unmarshal(body, &begun)
	aopts, _ = virtualwebauthn.ParseAssertionOptions(string(begun.PublicKey))
	asr = virtualwebauthn.CreateAssertionResponse(rp, stranger, other, *aopts)
	if code, _ = h.NewClient().PostJSON(t, "/auth/passkey/login/finish?c="+begun.Ceremony, json.RawMessage(asr)); code != http.StatusUnauthorized {
		t.Fatalf("stranger: %d", code)
	}
}

func TestMagicLinkRateLimitedPerEmail(t *testing.T) {
	h := kerneltest.Start(t, email.Module(), ratelimit.Module(), auth.Module())
	c := h.NewClient()
	for i := range 6 {
		resp := c.Post(t, "/auth/magic", url.Values{"email": {"spam@example.com"}})
		want := http.StatusOK
		if i == 5 {
			want = http.StatusTooManyRequests
		}
		if resp.StatusCode != want {
			b, _ := io.ReadAll(resp.Body)
			t.Fatalf("request %d: %d, want %d: %s", i+1, resp.StatusCode, want, b)
		}
	}
	if n := len(h.K.Mailer.(*email.Mailbox).Messages("spam@example.com")); n != 5 {
		t.Fatalf("sent %d, want 5", n)
	}
}
