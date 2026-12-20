//go:build e2e

// Package e2e drives the whole app in a real browser (Chrome via go-rod), the way
// users do: several signed-in users at once, live streams, keyboard and pointer
// input, passkeys through a virtual authenticator, JavaScript on or off.
//
//	func TestSomething(t *testing.T) {
//	    app := e2e.Start(t)                       // app.Modules() on a fresh data dir
//	    alice := app.Member(t, "alice@example.com", "Acme")
//	    alice.Goto("/example").Live()
//	    alice.MustElement("#new-note").MustInput("hi").MustType(input.Enter)
//	    alice.Wait("note shown", func() bool { return alice.Count("#notes > li") == 1 })
//	}
//
// Every page fails its test on a console error or uncaught exception, unless the
// test allows it (Allow). Run with `make e2e`. It uses the installed Chrome or
// Chromium (E2E_BROWSER overrides the path), and skips when there is none, except
// in CI. E2E_HEADFUL=1 shows the browser; E2E_SHOTS=dir keeps screenshots.
package e2e

import (
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
	"github.com/ysmood/gson"

	"github.com/aaronl1011/letterbox/internal/app"
	"github.com/aaronl1011/letterbox/internal/app/example"
	"github.com/aaronl1011/letterbox/internal/modules/auth/authtest"
	"github.com/aaronl1011/letterbox/internal/platform/kernel"
	"github.com/aaronl1011/letterbox/internal/platform/kerneltest"
)

const (
	// Timeout bounds every Wait.
	Timeout = 8 * time.Second
	// PageTimeout bounds a page's whole life, so a stuck browser call fails the
	// test instead of hanging it.
	PageTimeout = 60 * time.Second
)

var (
	browserOnce sync.Once
	browser     *rod.Browser
	browserErr  error
	launch      *launcher.Launcher
)

// Main runs the package's tests and closes the browser afterwards. Call it from
// TestMain.
func Main(m *testing.M) int {
	code := m.Run()
	if browser != nil {
		_ = browser.Close()
	}
	if launch != nil {
		launch.Kill()
	}
	return code
}

func sharedBrowser(t *testing.T) *rod.Browser {
	t.Helper()
	browserOnce.Do(func() {
		bin := os.Getenv("E2E_BROWSER")
		if bin == "" {
			bin, _ = launcher.LookPath()
		}
		if bin == "" {
			browserErr = errNoBrowser
			return
		}
		launch = launcher.New().Bin(bin).Headless(os.Getenv("E2E_HEADFUL") == "").Set("disable-gpu")
		u, err := launch.Launch()
		if err != nil {
			browserErr = err
			return
		}
		browser = rod.New().ControlURL(u)
		browserErr = browser.Connect()
	})
	if errors.Is(browserErr, errNoBrowser) && os.Getenv("CI") == "" {
		t.Skip("e2e: no Chrome or Chromium found (set E2E_BROWSER)")
	}
	if browserErr != nil {
		t.Fatalf("e2e: browser: %v", browserErr)
	}
	return browser
}

var errNoBrowser = errors.New("no Chrome or Chromium found (set E2E_BROWSER)")

// App is the running app plus the browser. In a cluster (StartCluster) it's
// one node, and its pages talk to that node.
type App struct {
	*kerneltest.Harness
	browser *rod.Browser
	// failover: other nodes this node's pages move to when it's down.
	failover []string
}

// StartCluster boots the app's modules on n nodes that form one cluster, and
// returns one App per node. Pages opened from nodes[i] talk to node i, and to
// the next nodes when it's down (as through a load balancer).
func StartCluster(t *testing.T, n int) []*App {
	t.Helper()
	b := sharedBrowser(t)
	hs := kerneltest.Cluster(t, n, func(int) []kernel.Module { return example.With(app.Modules()) })
	apps := make([]*App, n)
	for i, h := range hs {
		apps[i] = &App{Harness: h, browser: b}
	}
	for i, a := range apps {
		for j := 1; j < n; j++ {
			a.failover = append(a.failover, hs[(i+j)%n].URL)
		}
	}
	return apps
}

// NeedsOfflineExample skips a test that queues the example's actions offline when
// internal/app/app.go doesn't serve the example. The tests still boot it as their
// fixture, but the client's offline rules (web/gen) are generated from the app's
// own module list, so the browser can't queue its actions.
func NeedsOfflineExample(t *testing.T) {
	t.Helper()
	for _, m := range app.Modules() {
		if m.Name() == "example" {
			return
		}
	}
	t.Skip("e2e: the example isn't in internal/app/app.go, so the generated client has no offline rules for it")
}

// Start boots the app's modules in a fresh data directory.
func Start(t *testing.T) *App {
	t.Helper()
	b := sharedBrowser(t)
	h := kerneltest.Start(t, example.With(app.Modules())...)
	if !h.K.Assets.Has("app.js") {
		t.Fatal("e2e: web assets aren't built: run make web")
	}
	return &App{Harness: h, browser: b}
}

// Visitor opens a page for someone who isn't signed in, in a fresh browser profile
// with its own network link to the app (see Offline).
func (a *App) Visitor(t *testing.T) *Page {
	t.Helper()
	l := newLink(t, a.URL, a.failover...)
	res, err := proto.TargetCreateBrowserContext{
		ProxyServer:     l.url,
		ProxyBypassList: "<-loopback>", // proxy localhost too
	}.Call(a.browser)
	if err != nil {
		t.Fatal(err)
	}
	ctx := *a.browser
	ctx.BrowserContextID = res.BrowserContextID
	t.Cleanup(func() { _ = ctx.Close() })
	p := &Page{t: t, app: a, ctx: &ctx, HTTP: a.NewClient(), prof: &profile{link: l}}
	p.Page = p.open(&ctx)
	return p
}

// profile is what a profile's tabs share.
type profile struct {
	link *link
	mu   sync.Mutex
	tabs []*Page
}

// offlineNoise is what a page logs when its network goes: failed loads, and htmx
// reporting the stream's failed reconnects.
var offlineNoise = []string{"net::ERR_", "Failed to fetch", "htmx:sse:error"}

// Offline cuts this browser profile off from the app, as losing the network does:
// open connections (streams too) drop, and nothing new gets through, from its
// pages or its service worker. Its tabs report navigator.onLine = false. Other
// users are unaffected. From then on the profile's tabs tolerate network errors
// in the console.
func (p *Page) Offline() *Page {
	p.setOnline(false)
	return p
}

// Online restores the profile's network.
func (p *Page) Online() *Page {
	p.setOnline(true)
	return p
}

func (p *Page) setOnline(up bool) {
	p.prof.link.set(up)
	p.prof.mu.Lock()
	defer p.prof.mu.Unlock()
	for _, tab := range p.prof.tabs {
		if !up {
			for _, s := range offlineNoise {
				tab.Allow(s)
			}
		}
		_ = proto.NetworkEmulateNetworkConditions{Offline: !up, DownloadThroughput: -1, UploadThroughput: -1}.Call(tab)
	}
}

// SignIn opens a page for email, signed in (through the magic-link flow over
// HTTP, which is quicker than the UI; TestMagicLink covers the UI).
func (a *App) SignIn(t *testing.T, email string) *Page {
	t.Helper()
	p := a.Visitor(t)
	authtest.SignIn(t, p.HTTP, email)
	p.syncCookies()
	return p
}

// Member opens a page for email, signed in, in a new workspace of their own.
func (a *App) Member(t *testing.T, email, workspace string) *Page {
	t.Helper()
	p := a.SignIn(t, email)
	resp := p.HTTP.Post(t, "/workspaces", url.Values{"name": {workspace}, "next": {"/"}})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("create workspace %s: %d", workspace, resp.StatusCode)
	}
	p.syncCookies()
	return p
}

// Join opens a page for email, signed in and a member of host's current
// workspace (invited and accepted over HTTP; TestMembersShareLiveEditsOthersSeeNothing
// covers the UI).
func (a *App) Join(t *testing.T, host *Page, email string) *Page {
	t.Helper()
	host.HTTP.MustDo(t, "tenancy.invite.v1", map[string]any{"email": email, "role": "member"})
	link := a.MailLink(t, email, "tenancy.invite", inviteRe)
	p := a.SignIn(t, email)
	u, _ := url.Parse(link)
	resp := p.HTTP.Post(t, u.Path, url.Values{})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("accept invite for %s: %d", email, resp.StatusCode)
	}
	p.syncCookies()
	return p
}

var inviteRe = regexp.MustCompile(`https?://\S+?/invites/[0-9a-f-]{36}`)

// Mail returns the text of the newest email to addr with tag, waiting for it.
func (a *App) Mail(t *testing.T, addr, tag string) string {
	t.Helper()
	return authtest.Mail(t, a.Harness, addr, tag).Text
}

// MailLink returns the first match of re in the newest email to addr with tag.
func (a *App) MailLink(t *testing.T, addr, tag string, re *regexp.Regexp) string {
	t.Helper()
	l := re.FindString(a.Mail(t, addr, tag))
	if l == "" {
		t.Fatalf("no link in the %s mail to %s", tag, addr)
	}
	return l
}

// Page is one browser tab. It embeds *rod.Page; Must* calls fail the test.
type Page struct {
	*rod.Page
	// HTTP shares the user's session for quick setup outside the browser (cookies
	// are copied into the browser once, at sign-in).
	HTTP *kerneltest.Client

	t     *testing.T
	app   *App
	ctx   *rod.Browser
	prof  *profile
	mu    sync.Mutex
	allow []string
	probs []string
}

// NewTab opens another tab in the same browser profile (same session).
func (p *Page) NewTab() *Page {
	p.t.Helper()
	q := &Page{t: p.t, app: p.app, ctx: p.ctx, HTTP: p.HTTP, prof: p.prof}
	q.Page = q.open(p.ctx)
	return q
}

func (p *Page) open(ctx *rod.Browser) *rod.Page {
	t := p.t
	page, err := ctx.Page(proto.TargetCreateTarget{URL: "about:blank"})
	if err != nil {
		t.Fatal(err)
	}
	// A hard bound on everything the page does (a Must* call can otherwise wait forever).
	page = page.Timeout(PageTimeout).WithPanic(func(v any) { t.Fatalf("browser: %v (at %s)", v, testLine()) })
	p.prof.mu.Lock()
	p.prof.tabs = append(p.prof.tabs, p)
	p.prof.mu.Unlock()
	_ = proto.EmulationSetFocusEmulationEnabled{Enabled: true}.Call(page)
	// Still by default: no page transitions (they swallow clicks while they run) or
	// animations to wait out. Motion turns them back on.
	_ = proto.EmulationSetEmulatedMedia{Features: []*proto.EmulationMediaFeature{{Name: "prefers-reduced-motion", Value: "reduce"}}}.Call(page)
	_ = proto.LogEnable{}.Call(page)
	_ = proto.RuntimeEnable{}.Call(page)
	go page.EachEvent(func(e *proto.RuntimeConsoleAPICalled) {
		if e.Type != proto.RuntimeConsoleAPICalledTypeError && e.Type != proto.RuntimeConsoleAPICalledTypeWarning {
			return
		}
		var parts []string
		for _, a := range e.Args {
			if a.Description != "" {
				parts = append(parts, a.Description)
			} else {
				parts = append(parts, a.Value.String())
			}
		}
		p.problem("console: " + strings.Join(parts, " "))
	}, func(e *proto.LogEntryAdded) {
		if e.Entry.Level == proto.LogLogEntryLevelError || e.Entry.Level == proto.LogLogEntryLevelWarning {
			p.problem("log: " + e.Entry.Text + " " + e.Entry.URL)
		}
	}, func(e *proto.RuntimeExceptionThrown) {
		d := e.ExceptionDetails.Text
		if e.ExceptionDetails.Exception != nil {
			d += " " + e.ExceptionDetails.Exception.Description
		}
		p.problem("exception: " + d)
	})()
	t.Cleanup(func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, pr := range p.probs {
			t.Errorf("e2e page problem: %s", pr)
		}
	})
	return page
}

// testLine is the innermost _test.go caller, for failures raised inside rod.
func testLine() string {
	pc := make([]uintptr, 32)
	frames := runtime.CallersFrames(pc[:runtime.Callers(2, pc)])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.File, "_test.go") {
			return filepath.Base(f.File) + ":" + strconv.Itoa(f.Line)
		}
		if !more {
			return "?"
		}
	}
}

// Expected noise: 4xx answers are how actions report errors, and an address-bar
// navigation (CDP Page.navigate) cancels a live stream's fetch before any page
// event, which htmx logs once.
var benign = []string{"the server responded with a status of 4", "htmx:sse:error: network error"}

// Motion turns animations and view transitions back on for this page (they're off
// by default, as under prefers-reduced-motion).
func (p *Page) Motion() *Page {
	_ = proto.EmulationSetEmulatedMedia{Features: []*proto.EmulationMediaFeature{{Name: "prefers-reduced-motion", Value: "no-preference"}}}.Call(p)
	return p
}

// Allow tolerates console messages containing s on this page.
func (p *Page) Allow(s string) *Page {
	p.mu.Lock()
	p.allow = append(p.allow, s)
	p.mu.Unlock()
	return p
}

func (p *Page) problem(msg string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ok := range append(benign, p.allow...) {
		if strings.Contains(msg, ok) {
			return
		}
	}
	p.probs = append(p.probs, msg)
}

// syncCookies copies the HTTP client's cookies into the browser profile.
func (p *Page) syncCookies() {
	u, _ := url.Parse(p.app.URL)
	var cs []*proto.NetworkCookieParam
	for _, c := range p.HTTP.HTTP.Jar.Cookies(u) {
		cs = append(cs, &proto.NetworkCookieParam{Name: c.Name, Value: c.Value, URL: p.app.URL, HTTPOnly: true})
	}
	if err := p.ctx.SetCookies(cs); err != nil {
		p.t.Fatal(err)
	}
}

// Goto navigates to a path and waits for the load.
func (p *Page) Goto(path string) *Page {
	p.t.Helper()
	p.MustNavigate(p.app.URL + path).MustWaitLoad()
	return p
}

// Reveal opens the menus (<details>) around the element matching sel, so it can
// be clicked: an app's shell may tuck the account items into one.
func (p *Page) Reveal(sel string) *Page {
	p.t.Helper()
	p.JS(`(s) => { for (let d = document.querySelector(s)?.closest("details"); d; d = d.parentElement?.closest("details")) d.open = true }`, sel)
	return p
}

// Click clicks the centre of the element matching sel with the mouse. Unlike
// rod's MustClick it uses no page script, so it works with JavaScript off.
func (p *Page) Click(sel string) *Page {
	p.t.Helper()
	var last, pt *proto.Point
	p.Wait("still and visible: "+sel, func() bool { // (a page transition moves things)
		el, err := p.Sleeper(rod.NotFoundSleeper).Element(sel)
		if err != nil {
			return false
		}
		shape, err := el.Shape()
		if err != nil || len(shape.Quads) == 0 {
			return false
		}
		last, pt = pt, shape.OnePointInside()
		return last != nil && *last == *pt
	})
	p.Mouse.MustMoveTo(pt.X, pt.Y).MustClick(proto.InputMouseButtonLeft)
	return p
}

// Type inserts text at the focus, as a keyboard would (with JavaScript off too).
func (p *Page) Type(text string) *Page {
	p.t.Helper()
	p.MustInsertText(text)
	return p
}

// Path is the current URL's path.
func (p *Page) Path() string {
	u, _ := url.Parse(p.MustInfo().URL)
	return u.Path
}

// JS evaluates a function expression, e.g. `() => document.title`.
func (p *Page) JS(js string, args ...any) gson.JSON {
	return p.MustEval(js, args...)
}

// Has reports whether the page's visible text contains s.
func (p *Page) Has(s string) bool {
	return p.JS(`(s) => document.body.innerText.includes(s)`, s).Bool()
}

// Count is the number of elements matching a selector.
func (p *Page) Count(sel string) int {
	return p.JS(`(s) => document.querySelectorAll(s).length`, sel).Int()
}

// Wait polls f until it's true, or fails the test.
func (p *Page) Wait(what string, f func() bool) *Page {
	p.t.Helper()
	end := time.Now().Add(Timeout)
	for !f() {
		if time.Now().After(end) {
			p.Shot("timeout")
			p.t.Fatalf("timed out waiting: %s (at %s)", what, p.Path())
		}
		time.Sleep(40 * time.Millisecond)
	}
	return p
}

// Live waits until the page's stream is connected.
func (p *Page) Live() *Page {
	p.t.Helper()
	return p.Wait("stream live, and the page's components loaded", func() bool {
		// Components few pages use load after the page (web/lib/lazy.ts); until then
		// they're :not(:defined).
		return p.JS(`() => document.querySelector("connection-status")?.dataset.state === "live" && !document.querySelector(":not(:defined)")`).Bool()
	})
}

// Settle waits for animations and pending swaps to finish.
func (p *Page) Settle() *Page {
	time.Sleep(250 * time.Millisecond)
	return p
}

// Shot saves a screenshot to $E2E_SHOTS/<test>-<name>.png, if E2E_SHOTS is set.
func (p *Page) Shot(name string) {
	dir := os.Getenv("E2E_SHOTS")
	if dir == "" {
		return
	}
	_ = os.MkdirAll(dir, 0o755)
	file := strings.NewReplacer("/", "-", " ", "_").Replace(p.t.Name()) + "-" + name + ".png"
	if b, err := p.Screenshot(false, nil); err == nil {
		_ = os.WriteFile(filepath.Join(dir, file), b, 0o644)
	}
}
