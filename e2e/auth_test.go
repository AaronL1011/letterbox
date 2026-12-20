//go:build e2e

package e2e_test

import (
	"regexp"
	"testing"

	"github.com/go-rod/rod/lib/proto"

	"github.com/aaronl1011/letterbox/e2e"
)

var magicRe = regexp.MustCompile(`https?://\S+?/auth/magic\?t=[A-Za-z0-9_-]+`)

func signedIn(p *e2e.Page) bool {
	return p.JS(`() => !!document.querySelector('form[action="/auth/logout"]')`).Bool()
}

// A visitor heading for a members' page signs in by email, makes a workspace and
// lands where they were going.
func TestMagicLinkSignIn(t *testing.T) {
	app := e2e.Start(t)
	p := app.Visitor(t).Motion().Goto("/example") // with page transitions
	p.Wait("sent to sign in", func() bool { return p.Path() == "/login" })
	p.MustElement(`input[name=email]`).MustInput("alice@example.com")
	p.MustElementR("button", "Email me a sign-in link").MustClick()
	p.Wait("check your email", func() bool { return p.Has("Check your email") })

	p.MustNavigate(app.MailLink(t, "alice@example.com", "auth.magic_link", magicRe)).MustWaitLoad()
	p.MustElementR("button", "Continue").MustClick()
	p.Wait("new user → /workspaces", func() bool { return p.Path() == "/workspaces" && signedIn(p) })
	p.MustElement(`input[name=name]`).MustInput("Acme")
	p.MustElement(`form[action="/workspaces"] button`).MustClick()
	p.Wait("back on /example in Acme", func() bool { return p.Path() == "/example" && p.Has("Acme") })
	p.Live()
}

// Register a passkey on /account, sign out, and sign back in with it: through the
// email field's autofill, then through the button.
func TestPasskeys(t *testing.T) {
	app := e2e.Start(t)
	p := app.Member(t, "alice@example.com", "Acme")
	_ = proto.WebAuthnEnable{}.Call(p)
	if _, err := (proto.WebAuthnAddVirtualAuthenticator{Options: &proto.WebAuthnVirtualAuthenticatorOptions{
		Protocol: proto.WebAuthnAuthenticatorProtocolCtap2, Transport: proto.WebAuthnAuthenticatorTransportInternal,
		HasResidentKey: true, HasUserVerification: true, IsUserVerified: true, AutomaticPresenceSimulation: true,
	}}).Call(p); err != nil {
		t.Fatal(err)
	}
	p.Goto("/account")
	add := p.MustElementR("passkey-register button", "Add a passkey")
	if add.MustProperty("hidden").Bool() {
		t.Fatal("add-passkey button not revealed")
	}
	add.MustClick()
	p.Wait("passkey listed", func() bool { return p.Count(`form[action="/account/passkeys/remove"]`) == 1 })

	p.Reveal(`form[action="/auth/logout"]`).MustElement(`form[action="/auth/logout"] button`).MustClick()
	// The virtual authenticator confirms at once, so Chrome completes the
	// conditional (autofill) request as soon as the login page loads.
	p.Wait("signed in again by autofill", func() bool { return p.Path() == "/" && signedIn(p) })

	// The button, where the browser offers no autofill.
	p.MustEvalOnNewDocument(`PublicKeyCredential.isConditionalMediationAvailable = async () => false`)
	p.Reveal(`form[action="/auth/logout"]`).MustElement(`form[action="/auth/logout"] button`).MustClick()
	p.Wait("signed out", func() bool { return p.Path() == "/login" })
	p.MustWaitLoad()
	p.MustElementR("passkey-login button", "passkey").MustClick()
	p.Wait("signed in by the button", func() bool { return p.Path() == "/" && signedIn(p) })
}

// Leaving a streaming page by a link ends its stream without a console error, and
// coming back (bfcache or not) is live again.
func TestBackForwardStaysLive(t *testing.T) {
	app := e2e.Start(t)
	p := app.Member(t, "alice@example.com", "Acme").Motion()
	p.Goto("/example").Live()
	p.Reveal(`a.btn[href="/account"]`).MustElement(`a.btn[href="/account"]`).MustClick() // (the palette has one too, hidden)
	p.Wait("on /account", func() bool { return p.Path() == "/account" })
	p.MustNavigateBack()
	p.Wait("back on /example", func() bool { return p.Path() == "/example" })
	p.Live()
}
