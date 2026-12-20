package example_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aaronl1011/letterbox/internal/app/example"
	"github.com/aaronl1011/letterbox/internal/modules/uploads"
	"github.com/aaronl1011/letterbox/internal/platform/eventlog"
	"github.com/aaronl1011/letterbox/internal/platform/hlc"
	"github.com/aaronl1011/letterbox/internal/platform/id"
	"github.com/aaronl1011/letterbox/internal/platform/kerneltest"
	"github.com/aaronl1011/letterbox/internal/platform/stream"
)

func TestCreateStreamsToOtherTabs(t *testing.T) {
	h := kerneltest.Start(t, example.Module())
	tabA := h.Stream(t, "", "", example.Channel)
	tabB := h.Stream(t, "", "json=1", example.Channel)

	res := h.MustDo(t, "example.create.v1", map[string]any{"title": "Buy milk"})

	for _, tab := range []*kerneltest.Stream{tabA, tabB} {
		m := tab.Next(t)
		if m.ID != fmt.Sprint(res.Seq) || !strings.Contains(m.Data, `hx-target="#notes"`) || !strings.Contains(m.Data, "Buy milk") {
			t.Fatalf("html message = %+v", m)
		}
	}
	m := tabB.Next(t) // JSON for components
	var env struct {
		Name string `json:"name"`
		Seq  uint64 `json:"seq"`
		Data struct {
			Title string `json:"title"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(m.Data), &env); err != nil || m.Event != "example.created.v1" || env.Data.Title != "Buy milk" || env.Seq != res.Seq {
		t.Fatalf("json message = %+v (%v)", m, err)
	}
	tabA.Quiet(t, 50*time.Millisecond)
}

func TestPageSnapshotAndResume(t *testing.T) {
	h := kerneltest.Start(t, example.Module())
	h.MustDo(t, "example.create.v1", map[string]any{"title": "first"})
	second := h.MustDo(t, "example.create.v1", map[string]any{"title": "second"})

	status, body := h.Page(t, "/example")
	if status != 200 || !strings.Contains(body, "first") || !strings.Contains(body, "second") {
		t.Fatalf("page: %d", status)
	}
	if !strings.Contains(body, fmt.Sprintf("after=%d", second.Seq)) {
		t.Fatal("page must carry its snapshot cursor")
	}

	// Reconnect after missing an event: Last-Event-ID resumes exactly after it.
	third := h.MustDo(t, "example.create.v1", map[string]any{"title": "third"})
	s := h.Stream(t, fmt.Sprint(second.Seq), "", example.Channel)
	if m := s.Next(t); m.ID != fmt.Sprint(third.Seq) || !strings.Contains(m.Data, "third") {
		t.Fatalf("resume = %+v", m)
	}
	s.Quiet(t, 50*time.Millisecond)
}

func TestResumeAcrossRestartReplaysFromLog(t *testing.T) {
	h := kerneltest.Start(t, example.Module())
	a := h.MustDo(t, "example.create.v1", map[string]any{"title": "before"})
	b := h.MustDo(t, "example.create.v1", map[string]any{"title": "missed"})
	h.Stop(t)

	h2 := kerneltest.StartIn(t, h.Dir, example.Module()) // empty ring, projections intact
	s := h2.Stream(t, fmt.Sprint(a.Seq), "", example.Channel)
	if m := s.Next(t); m.ID != fmt.Sprint(b.Seq) || !strings.Contains(m.Data, "missed") {
		t.Fatalf("replay = %+v", m)
	}
	c := h2.MustDo(t, "example.create.v1", map[string]any{"title": "after"})
	if m := s.Next(t); m.ID != fmt.Sprint(c.Seq) {
		t.Fatalf("live after replay = %+v", m)
	}
}

func TestFutureCursorResets(t *testing.T) {
	stream.AheadTimeout = 100 * time.Millisecond
	h := kerneltest.Start(t, example.Module())
	s := h.Stream(t, "999", "", example.Channel)
	m := s.NextEvent(t)
	if m.Event != "stream.reset" {
		t.Fatalf("want reset, got %+v", m)
	}
}

func TestIdempotentRetry(t *testing.T) {
	h := kerneltest.Start(t, example.Module())
	key := id.New().String()
	first := h.Do(t, "example.create.v1", map[string]any{"title": "once"}, key)
	again := h.Do(t, "example.create.v1", map[string]any{"title": "once"}, key)
	if first.Status != 200 || again.Status != 200 || !again.Duplicate || again.Seq != first.Seq {
		t.Fatalf("first=%+v again=%+v", first, again)
	}
	if _, body := h.Page(t, "/example"); rows(body) != 1 {
		t.Fatal("want exactly one note")
	}
}

func TestConcurrentWritersConverge(t *testing.T) {
	h := kerneltest.Start(t, example.Module())
	n := id.New()
	h.MustDo(t, "example.create.v1", map[string]any{"note_id": n, "title": "v0"})

	// Many writers race on one aggregate: optimistic concurrency detects every
	// conflict, the dispatcher retries on fresh state, and none is lost or doubled.
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			r := h.Do(t, "example.rename.v1", map[string]any{"note_id": n, "title": fmt.Sprintf("v%d", i+1)})
			if r.Status != 200 {
				t.Errorf("rename %d: %d %s", i, r.Status, r.Error)
			}
		})
	}
	wg.Wait()
	_, body := h.Page(t, "/example")
	if rows(body) != 1 {
		t.Fatal("want one note")
	}
}

func TestClearDoneIsOneAtomicBatch(t *testing.T) {
	h := kerneltest.Start(t, example.Module())
	ids := []id.ID{id.New(), id.New(), id.New()}
	for i, n := range ids {
		h.MustDo(t, "example.create.v1", map[string]any{"note_id": n, "title": fmt.Sprint("n", i)})
	}
	h.MustDo(t, "example.set_done.v1", map[string]any{"note_id": ids[0], "done": true})
	before := h.MustDo(t, "example.set_done.v1", map[string]any{"note_id": ids[2], "done": true})

	s := h.Stream(t, "", "", example.Channel)
	res := h.MustDo(t, "example.clear_done.v1", map[string]any{})
	if res.Seq != before.Seq+2 {
		t.Fatalf("want two contiguous events, seq %d after %d", res.Seq, before.Seq)
	}
	for _, want := range []id.ID{ids[0], ids[2]} {
		if m := s.Next(t); !strings.Contains(m.Data, `hx-swap="delete"`) || !strings.Contains(m.Data, want.String()) {
			t.Fatalf("delete partial = %+v", m)
		}
	}
	_, body := h.Page(t, "/example")
	if strings.Contains(body, ids[0].String()) || !strings.Contains(body, ids[1].String()) || strings.Contains(body, ids[2].String()) {
		t.Fatal("wrong notes remain")
	}
}

func TestPlainFormPostRedirects(t *testing.T) {
	h := kerneltest.Start(t, example.Module())
	resp := h.Form(t, "example.create.v1", url.Values{"title": {"no js"}, "_next": {"/example"}})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/example" {
		t.Fatalf("got %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	// Read-your-writes: the page we're redirected to already shows the note.
	if _, body := h.Page(t, "/example"); !strings.Contains(body, "no js") {
		t.Fatal("redirected page is missing the write")
	}
	// Open redirects are refused.
	resp = h.Form(t, "example.create.v1", url.Values{"title": {"x"}, "_next": {"//evil.example"}})
	if loc := resp.Header.Get("Location"); loc != "/" {
		t.Fatalf("open redirect: %s", loc)
	}
}

func TestHTMXErrorsAreFragments(t *testing.T) {
	h := kerneltest.Start(t, example.Module())
	resp := h.Form(t, "example.create.v1", url.Values{"title": {""}}, "HX-Request", "true")
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("got %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	resp = h.Form(t, "example.create.v1", url.Values{"title": {"ok"}}, "HX-Request", "true")
	if resp.StatusCode != http.StatusOK || resp.ContentLength != 0 {
		t.Fatalf("htmx success should be an empty 200, got %d/%d", resp.StatusCode, resp.ContentLength)
	}
	resp = h.Form(t, "example.create.v1", url.Values{"title": {"x"}, "bogus": {"1"}}, "HX-Request", "true")
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("unknown form field: %d", resp.StatusCode)
	}
}

func TestUnknownActionAndChannel(t *testing.T) {
	h := kerneltest.Start(t, example.Module())
	if r := h.Do(t, "nope.do.v1", map[string]any{}); r.Status != 404 {
		t.Fatalf("unknown action: %d", r.Status)
	}
	if status, _ := h.Page(t, "/stream?ch=nope"); status != 400 {
		t.Fatalf("unknown channel: %d", status)
	}
}

func TestErrorAndSuccessToasts(t *testing.T) {
	h := kerneltest.Start(t, example.Module())
	resp := h.Form(t, "example.create.v1", url.Values{"title": {""}}, "HX-Request", "true")
	body := readAll(t, resp)
	if !strings.Contains(body, `hx-target="#toasts"`) || !strings.Contains(body, `data-field="title"`) {
		t.Fatalf("error toast = %s", body)
	}
	// catalog.Success: htmx gets a toast, a plain form a flash on the next page.
	resp = h.Form(t, "example.clear_done.v1", url.Values{}, "HX-Request", "true")
	if body := readAll(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(body, "Cleared done notes") {
		t.Fatalf("success toast: %d %s", resp.StatusCode, body)
	}
	c := h.NewClient()
	resp = c.Form(t, "example.clear_done.v1", url.Values{"_next": {"/example"}})
	_ = resp.Body.Close()
	if _, page := c.Page(t, "/example"); !strings.Contains(page, `class="toast" data-kind="success"`) {
		t.Fatal("no flash after the redirect")
	}
	if _, page := c.Page(t, "/example"); strings.Contains(page, "Cleared done notes") {
		t.Fatal("flash shown twice")
	}
}

func TestMoveReordersEveryTab(t *testing.T) {
	h := kerneltest.Start(t, example.Module())
	var ids []id.ID
	for _, title := range []string{"one", "two", "three"} {
		n := id.New()
		h.MustDo(t, "example.create.v1", map[string]any{"note_id": n, "title": title})
		ids = append(ids, n)
	}
	s := h.Stream(t, "", "", example.Channel)
	h.MustDo(t, "example.move.v1", map[string]any{"note_id": ids[2]}) // three first
	h.MustDo(t, "example.move.v1", map[string]any{"note_id": ids[0], "after": ids[1]})
	m := s.Next(t)
	if !strings.Contains(m.Data, `hx-swap="innerMorph"`) {
		t.Fatalf("move partial = %s", m.Data)
	}
	s.Next(t)
	_, body := h.Page(t, "/example")
	i3, i2, i1 := strings.Index(body, `value="three"`), strings.Index(body, `value="two"`), strings.Index(body, `value="one"`)
	if i3 < 0 || i3 > i2 || i2 > i1 { // three, two, one
		t.Fatalf("order wrong: three@%d two@%d one@%d", i3, i2, i1)
	}
}

func TestSearchAndHistory(t *testing.T) {
	h := kerneltest.Start(t, example.Module())
	n := id.New()
	h.MustDo(t, "example.create.v1", map[string]any{"note_id": n, "title": "Quarterly plan"})
	h.MustDo(t, "example.rename.v1", map[string]any{"note_id": n, "title": "Quarterly plan v2"})

	if _, body := h.Page(t, "/_search?q=quart"); !strings.Contains(body, "Quarterly plan v2") || !strings.Contains(body, "#note-"+n.String()) {
		t.Fatalf("search = %s", body)
	}
	if _, body := h.Page(t, "/_search?q=zz"); strings.Contains(body, "<li") {
		t.Fatalf("search matched nothing, got %s", body)
	}

	resp := h.Client().Get(t, "/example/notes/"+n.String()+"/history", "HX-Request", "true")
	body := readAll(t, resp)
	if !strings.Contains(body, "<dialog") || !strings.Contains(body, "data-open") ||
		!strings.Contains(body, "renamed it to “Quarterly plan v2”") || !strings.Contains(body, "created it") {
		t.Fatalf("history dialog = %s", body)
	}
	if strings.Contains(body, "<html") {
		t.Fatal("htmx gets the dialog only")
	}
	if code, page := h.Page(t, "/example/notes/"+n.String()+"/history"); code != 200 || !strings.Contains(page, "<html") {
		t.Fatalf("no-JS history page: %d", code)
	}
	if code, _ := h.Page(t, "/example/notes/"+id.New().String()+"/history"); code != 404 {
		t.Fatalf("unknown note: %d", code)
	}
}

func readAll(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// rows counts the notes on a page (not the prototype new ones are cloned from).
func rows(body string) int {
	list, _, _ := strings.Cut(body, "<template data-prototype")
	return strings.Count(list, `class="note card`)
}

// An offline client sends how long ago each change was made (Action-Age), and the
// account and workspace it was made in (Action-Scope). The age becomes the
// change's clock, so a late arrival made earlier loses to what's there; the scope
// keeps a change from landing in a session it wasn't made in.
func TestOfflineHeaders(t *testing.T) {
	h := kerneltest.Start(t, example.Module())
	note := id.New()
	h.MustDo(t, "example.create.v1", map[string]any{"note_id": note, "title": "v1"})
	_, page := h.Page(t, "/example")
	scope := regexp.MustCompile(`data-scope="([^"]+)"`).FindStringSubmatch(page)
	if scope == nil {
		t.Fatal("no data-scope on the page")
	}
	post := func(title string, headers ...string) (int, string) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"note_id": note, "title": title})
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, h.URL+"/a/example.rename.v1", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", id.New().String())
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		resp, err := h.Client().HTTP.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	titleNow := func() string {
		_, body := h.Page(t, "/example")
		return regexp.MustCompile(`data-title="([^"]*)"`).FindStringSubmatch(body)[1]
	}

	if code, body := post("v2", "Action-Scope", "someone/else"); code != http.StatusPreconditionFailed || !strings.Contains(body, `"stale"`) {
		t.Fatalf("foreign scope: %d %s", code, body)
	}
	time.Sleep(300 * time.Millisecond)
	// Made 200ms ago, after the note was created.
	if code, body := post("v2", "Action-Scope", html.UnescapeString(scope[1]), "Action-Age", "200"); code != 200 {
		t.Fatalf("own scope: %d %s", code, body)
	}
	if got := titleNow(); got != "v2" {
		t.Fatalf("title = %q, want v2", got)
	}
	// Made a minute ago, before v2: it loses.
	if code, body := post("stale", "Action-Age", "60000"); code != 200 {
		t.Fatalf("old change: %d %s", code, body)
	}
	if got := titleNow(); got != "v2" {
		t.Fatalf("an older change overwrote a newer one: title = %q", got)
	}

	// The clock is in the log: when the change was made, not when it arrived.
	envs, err := h.K.Events.Read(t.Context(), eventlog.AggregateFilter(scopeTenant(scope[1]), note), 1, h.K.Projector.Seq())
	if err != nil || len(envs) != 2 {
		t.Fatalf("events: %d, %v", len(envs), err)
	}
	if ago := time.Since(hlc.Wall(envs[1].Clock)); ago < 200*time.Millisecond || ago > 10*time.Second {
		t.Fatalf("v2's clock says %v ago, want about 200ms", ago)
	}
}

func scopeTenant(scope string) string {
	_, tenant, _ := strings.Cut(html.UnescapeString(scope), "/")
	return tenant
}

// A change is made even when its sender has stopped waiting: a page that posts and
// then navigates away at once (the browser cancels the request) mustn't lose it.
func TestActionCommitsWhenTheClientLeaves(t *testing.T) {
	h := kerneltest.Start(t, example.Module())
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // gone before the server even starts
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/a/example.create.v1", strings.NewReader(`{"title":"left in a hurry"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", id.New().String())
	h.K.Handler().ServeHTTP(httptest.NewRecorder(), req)
	wctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	_ = h.K.Projector.WaitFor(wctx, 1) // nobody waited for the projection
	if _, body := h.Page(t, "/example"); !strings.Contains(body, "left in a hurry") {
		t.Fatal("the change was dropped with the request")
	}
}

// A file attached from the history dialog (a multipart action form) streams the
// row's 📎 link and the dialog's attachment section to every tab.
func TestAttachAFile(t *testing.T) {
	h := kerneltest.Start(t, uploads.Module(), example.Module())
	n := h.MustDo(t, "example.create.v1", map[string]any{"title": "receipt"})
	tab := h.Stream(t, "", "", example.Channel)

	png := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 32)...)
	resp := h.Client().Upload(t, "/a/example.attach.v1", url.Values{"note_id": {n.ActionID}, "_key": {id.New().String()}},
		[]kerneltest.Part{{Field: "file", Name: "receipt.png", Body: png}}, "HX-Request", "true")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("attach: %d", resp.StatusCode)
	}
	m := tab.Next(t)
	for _, want := range []string{`hx-target="#note-` + n.ActionID, `aria-label="Attachment: receipt.png"`, `hx-target="#attachment-` + n.ActionID, `<img class="attachment-preview"`, "Replace"} {
		if !strings.Contains(m.Data, want) {
			t.Fatalf("stream lacks %s:\n%s", want, m.Data)
		}
	}
	if _, body := h.Page(t, "/example/notes/"+n.ActionID+"/history"); !strings.Contains(body, "attached “receipt.png”") {
		t.Fatal("history doesn't show the attachment")
	}
	// Without uploads, a form with a file is refused (the field takes a file).
	plain := kerneltest.Start(t, example.Module())
	n2 := plain.MustDo(t, "example.create.v1", map[string]any{"title": "x"})
	r := plain.Client().Upload(t, "/a/example.attach.v1", url.Values{"note_id": {n2.ActionID}}, []kerneltest.Part{{Field: "file", Name: "a.png", Body: png}}, "Accept", "application/json")
	if r.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("no uploads battery: %d", r.StatusCode)
	}
}

// Each tab gets live changes in its own language: the hub renders an event once
// per locale in use, and on demand for a reconnect in another.
func TestStreamsInEachTabsLanguage(t *testing.T) {
	h := kerneltest.Start(t, example.Module())
	german := h.NewClient()
	if r := german.Post(t, "/locale", url.Values{"lang": {"de"}, "next": {"/example"}}); r.StatusCode != http.StatusSeeOther {
		t.Fatalf("set locale: %d", r.StatusCode)
	}
	if _, page := german.Page(t, "/example"); !strings.Contains(page, `<html lang="de"`) || !strings.Contains(page, "Noch keine Notizen.") ||
		!strings.Contains(page, `id="messages"`) || !strings.Contains(page, "Verbinde…") {
		t.Fatal("the page isn't in German")
	}
	en, de := h.Stream(t, "", "", example.Channel), german.Stream(t, "", "", example.Channel)

	res := h.MustDo(t, "example.create.v1", map[string]any{"title": "Milch"})
	if m := en.Next(t); !strings.Contains(m.Data, `aria-label="Delete"`) {
		t.Fatalf("english tab: %s", m.Data)
	}
	if m := de.Next(t); !strings.Contains(m.Data, `aria-label="Löschen"`) {
		t.Fatalf("german tab: %s", m.Data)
	}
	// With no German tab open, a change renders in English only; a German tab
	// reconnecting gets it rendered in German then.
	de.Close()
	waitFor(t, func() bool { return h.K.Stream.Conns() == 1 })
	res = h.MustDo(t, "example.rename.v1", map[string]any{"note_id": res.ActionID, "title": "Hafermilch"})
	en.Next(t)
	de2 := german.Stream(t, fmt.Sprint(res.Seq-1), "", example.Channel)
	if m := de2.Next(t); !strings.Contains(m.Data, `aria-label="Löschen"`) || !strings.Contains(m.Data, "Hafermilch") {
		t.Fatalf("german reconnect: %s", m.Data)
	}
	// Pages vary by language; static assets don't, or a service worker's cache
	// (which honours Vary) misses them offline.
	if v := german.Get(t, "/example").Header.Values("Vary"); !slices.Contains(v, "Accept-Language") {
		t.Errorf("page Vary = %v", v)
	}
	if h.K.Assets.Has("app.css") { // built by make web
		if v := german.Get(t, h.K.Assets.URL("app.css")).Header.Values("Vary"); slices.Contains(v, "Accept-Language") {
			t.Errorf("asset Vary = %v", v)
		}
	}
	// Success toasts are translated too.
	resp := german.Form(t, "example.clear_done.v1", url.Values{}, "HX-Request", "true")
	if b, _ := io.ReadAll(resp.Body); !strings.Contains(string(b), "Erledigte Notizen gelöscht") {
		t.Fatalf("toast: %s", b)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
	}
}
