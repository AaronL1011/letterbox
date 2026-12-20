package app_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/aaronl1011/letterbox/internal/app"
	"github.com/aaronl1011/letterbox/internal/modules/auth/authtest"
	"github.com/aaronl1011/letterbox/internal/platform/kerneltest"
)

// TestLetterboxWholeAppSmoke boots the exact production app.Modules() composition
// and verifies readiness, auth gating, single-owner lock, branded auth email,
// and authenticated webmail + setup routes.
func TestLetterboxWholeAppSmoke(t *testing.T) {
	h := kerneltest.StartWith(t, kerneltest.Options{
		Env: map[string]string{"LETTERBOX_OWNER_EMAIL": "owner@example.org"},
	}, app.Modules()...)

	anon := h.NewClient()
	// 1. /readyz responds 204.
	if resp := anon.Get(t, "/readyz"); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("GET /readyz = %d, want 204", resp.StatusCode)
	}
	// 2. Unauthenticated / redirects to /login.
	if resp := anon.Get(t, "/"); resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(resp.Header.Get("Location"), "/login") {
		t.Fatalf("unauthenticated GET / = %d loc=%q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// 3. Single-owner lock silently refuses non-owner sign-in (no email sent, no enumeration).
	stranger := h.NewClient()
	resp := stranger.Post(t, "/auth/magic", url.Values{"email": {"stranger@example.org"}})
	_ = resp.Body.Close()
	if _, devMail := stranger.Page(t, "/_dev/mail"); strings.Contains(devMail, "stranger@example.org") {
		t.Fatalf("single-owner lock leaked a magic link to stranger@example.org")
	}

	// 4. Owner signs in via magic link and accesses Letterbox shell + /setup.
	owner := h.NewClient()
	authtest.SignIn(t, owner, "owner@example.org")

	code, body := owner.Page(t, "/")
	if code != http.StatusOK {
		t.Fatalf("authenticated GET / = %d, want 200", code)
	}
	for _, want := range []string{"letterbox", "Inbox", "Your addresses", "Write a message"} {
		if !strings.Contains(body, want) {
			t.Errorf("GET / missing %q", want)
		}
	}

	setupCode, setupBody := owner.Page(t, "/setup")
	if setupCode != http.StatusOK || !strings.Contains(setupBody, "Connect a mailbox") {
		t.Fatalf("GET /setup = %d (missing Connect a mailbox)", setupCode)
	}
}
