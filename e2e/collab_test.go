//go:build e2e

package e2e_test

import (
	"regexp"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/input"

	"github.com/aaronl1011/letterbox/e2e"
)

var inviteRe = regexp.MustCompile(`https?://\S+?/invites/[0-9a-f-]{36}`)

// The M2 exit criterion, in browsers: two members of one workspace see each other's
// edits live, someone in another workspace sees nothing, and an access change
// applies to open tabs at once.
func TestMembersShareLiveEditsOthersSeeNothing(t *testing.T) {
	app := e2e.Start(t)
	alice := app.Member(t, "alice@example.com", "Acme")
	carol := app.Member(t, "carol@example.com", "Globex")
	bob := app.SignIn(t, "bob@example.com")

	// Alice invites Bob from the settings page; only Bob can accept.
	alice.Goto("/workspace")
	alice.MustElement(`#inv-email`).MustInput("bob@example.com")
	alice.MustElementR("button", "Send invite").MustClick()
	alice.Wait("invite pending", func() bool { return alice.Has("bob@example.com") && alice.Has("pending") })
	alice.Wait("flash toast", func() bool { return alice.Has("Invite sent") })
	link := app.MailLink(t, "bob@example.com", "tenancy.invite", inviteRe)
	carol.MustNavigate(link).MustWaitLoad()
	if !carol.Has("Can't accept this invite") {
		t.Fatal("carol could accept bob's invite")
	}
	bob.MustNavigate(link).MustWaitLoad()
	bob.MustElementR("button", "Join Acme").MustClick()
	bob.Wait("bob joined", func() bool { return bob.Path() == "/" && bob.Has("Acme") })

	for _, p := range []*e2e.Page{alice, bob, carol} {
		p.Goto("/example").Live()
	}
	notes := func(p *e2e.Page) int { return p.Count("#notes > li") }

	alice.MustElement(`#new-note`).MustInput("Acme secret").MustType(input.Enter)
	bob.Wait("bob sees alice's note", func() bool { return notes(bob) == 1 })
	title := bob.MustElement(`#notes input[name=title]`)
	title.MustSelectAllText().MustInput("Acme plan")
	bob.MustElement(`#new-note`).MustClick() // blur → change → rename
	alice.Wait("alice sees bob's rename", func() bool {
		return alice.JS(`() => document.querySelector("#notes input[name=title]")?.value`).String() == "Acme plan"
	})
	carol.MustElement(`#new-note`).MustInput("Globex note").MustType(input.Enter)
	carol.Wait("carol sees her note", func() bool { return notes(carol) == 1 })
	time.Sleep(300 * time.Millisecond)
	if notes(alice) != 1 || notes(bob) != 1 || carol.Has("Acme plan") {
		t.Fatal("a note crossed workspaces")
	}

	// Alice, in a second tab, makes Bob a viewer: Bob's tab reloads read-only.
	settings := alice.NewTab()
	settings.Goto("/workspace")
	if settings.Count(".dot[data-on]") != 2 {
		t.Fatal("presence: bob isn't shown online")
	}
	bob.JS(`() => { window.__marker = 1 }`)
	settings.MustElement(`select[name=role]`).MustSelect("viewer")
	settings.MustElementR("button", "^Set$").MustClick()
	bob.Wait("bob's tab reloaded", func() bool { return bob.JS(`() => window.__marker === undefined`).Bool() })
	bob.MustWaitLoad()
	if !bob.JS(`() => document.body.dataset.role === "viewer" &&
		getComputedStyle(document.querySelector("form[data-write]")).display === "none" &&
		document.querySelector("#notes form[data-readonly]").inert &&
		document.querySelectorAll("#notes > li").length === 1`).Bool() {
		t.Fatal("bob isn't read-only")
	}
	// A note arriving live is read-only too.
	alice.MustElement(`#new-note`).MustInput("Later").MustType(input.Enter)
	bob.Wait("bob sees it, inert", func() bool {
		return bob.JS(`() => [...document.querySelectorAll("#notes form[data-readonly]")].filter(f => f.inert).length === 2`).Bool()
	})
	bob.Shot("viewer")
}
