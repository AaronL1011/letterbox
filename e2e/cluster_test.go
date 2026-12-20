//go:build e2e

package e2e_test

import (
	"testing"

	"github.com/go-rod/rod/lib/input"

	"github.com/aaronl1011/letterbox/e2e"
)

// The M7 exit criterion, in browsers: tabs on different nodes of a cluster
// share live edits, and a tab whose node goes down carries on through another
// one without missing anything.
func TestTabsOnDifferentNodesShareLiveEdits(t *testing.T) {
	nodes := e2e.StartCluster(t, 3)
	alice := nodes[0].Member(t, "alice@example.com", "Acme")
	bob := nodes[1].Join(t, alice, "bob@example.com")
	alice.Goto("/example").Live()
	bob.Goto("/example").Live()
	has := func(p *e2e.Page, title string) bool {
		return p.Count(`#notes > li[data-title="`+title+`"]`) == 1
	}
	add := func(p *e2e.Page, title string) {
		p.MustElement("#new-note").MustInput(title).MustType(input.Enter)
	}

	add(bob, "from node 1")
	alice.Wait("alice, on node 0, sees bob's note", func() bool { return has(alice, "from node 1") })
	add(alice, "from node 0")
	bob.Wait("bob, on node 1, sees alice's note", func() bool { return has(bob, "from node 0") })

	// Bob's node goes down. His tab's stream moves to another node and resumes
	// where it was, so it gets what happened in between.
	bob.Allow("htmx:sse:error").Allow("net::ERR_")
	nodes[1].Stop(t)
	add(alice, "while bob moved")
	bob.Wait("bob's tab, now on another node, sees it", func() bool { return has(bob, "while bob moved") })
	add(bob, "bob, elsewhere")
	alice.Wait("alice sees bob's note from his new node", func() bool { return has(alice, "bob, elsewhere") })
	bob.Shot("moved")
}
