package assets

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

func testFS() fstest.MapFS {
	return fstest.MapFS{
		"app.css":          {Data: []byte("body{}")},
		"app.css.br":       {Data: []byte("BR")},
		"app.css.gz":       {Data: []byte("GZ")},
		"app.js":           {Data: []byte("export{}")},
		"speculation.json": {Data: []byte("{}")},
		"root/robots.txt":  {Data: []byte("User-agent: *")},
		".keep":            {Data: nil},
	}
}

func get(t *testing.T, a *Assets, url, accept string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, url, nil)
	if accept != "" {
		req.Header.Set("Accept-Encoding", accept)
	}
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)
	return rec
}

func TestHashedURLsAndImmutableCaching(t *testing.T) {
	a, err := New(testFS(), false)
	if err != nil {
		t.Fatal(err)
	}
	u := a.URL("app.css")
	if !regexp.MustCompile(`^/static/app\.[0-9a-f]{10}\.css$`).MatchString(u) {
		t.Fatalf("unexpected URL %q", u)
	}
	rec := get(t, a, u, "")
	if rec.Code != 200 || rec.Body.String() != "body{}" {
		t.Fatalf("got %d %q", rec.Code, rec.Body)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=31536000, immutable" {
		t.Fatalf("cache-control %q", cc)
	}
	if a.Has(".keep") {
		t.Fatal("dotfiles must not be indexed")
	}
}

func TestEncodingNegotiation(t *testing.T) {
	a, _ := New(testFS(), false)
	u := a.URL("app.css")
	cases := []struct{ accept, enc, body string }{
		{"br, gzip", "br", "BR"},
		{"gzip", "gzip", "GZ"},
		{"br;q=0, gzip", "gzip", "GZ"},
		{"identity", "", "body{}"},
	}
	for _, c := range cases {
		rec := get(t, a, u, c.accept)
		if got := rec.Header().Get("Content-Encoding"); got != c.enc || rec.Body.String() != c.body {
			t.Errorf("Accept-Encoding %q: got enc=%q body=%q", c.accept, got, rec.Body)
		}
	}
}

func TestRootFilesAndContentTypes(t *testing.T) {
	a, _ := New(testFS(), false)
	if u := a.URL("root/robots.txt"); u != "/robots.txt" {
		t.Fatalf("root file URL %q", u)
	}
	rec := get(t, a, "/robots.txt", "")
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "public, max-age=3600, must-revalidate" {
		t.Fatalf("root file: %d %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	if ct := get(t, a, a.URL("speculation.json"), "").Header().Get("Content-Type"); ct != "application/speculationrules+json" {
		t.Fatalf("speculation content-type %q", ct)
	}
	if ct := get(t, a, a.URL("app.js"), "").Header().Get("Content-Type"); ct != "text/javascript; charset=utf-8" {
		t.Fatalf("js content-type %q", ct)
	}
}

func TestUnknownAndConditional(t *testing.T) {
	a, _ := New(testFS(), false)
	if rec := get(t, a, "/static/app.0000000000.css", ""); rec.Code != 404 {
		t.Fatalf("stale hash should 404, got %d", rec.Code)
	}
	u := a.URL("app.js")
	req := httptest.NewRequest(http.MethodGet, u, nil)
	req.Header.Set("If-None-Match", get(t, a, u, "").Header().Get("ETag"))
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("want 304, got %d", rec.Code)
	}
}

func TestDevModeReload(t *testing.T) {
	fsys := testFS()
	a, _ := New(fsys, true)
	before := a.URL("app.css")
	fsys["app.css"] = &fstest.MapFile{Data: []byte("body{color:red}")}
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	if a.URL("app.css") == before {
		t.Fatal("hash should change after reload")
	}
	if cc := get(t, a, a.URL("app.css"), "").Header().Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("dev cache-control %q", cc)
	}
}

func TestServiceWorker(t *testing.T) {
	fsys := testFS()
	fsys["sw.js"] = &fstest.MapFile{Data: []byte("/*sw*/")}
	fsys["root/icon.svg"] = &fstest.MapFile{Data: []byte("<svg/>")}
	fsys["root/screenshots/inbox.png"] = &fstest.MapFile{}
	a, _ := New(fsys, false)
	h := a.ServiceWorker("/offline")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ServiceWorkerPath, nil))
	body := rec.Body.String()
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-cache" || !strings.HasSuffix(body, "/*sw*/") {
		t.Fatalf("got %d %q: %s", rec.Code, rec.Header().Get("Cache-Control"), body)
	}
	m := regexp.MustCompile(`^self\.VERSION="([0-9a-f]{10})";self\.PRECACHE=(\[.*?\]);`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no preamble: %s", body)
	}
	var urls []string
	if err := json.Unmarshal([]byte(m[2]), &urls); err != nil {
		t.Fatal(err)
	}
	want := []string{"/offline", "/icon.svg", a.URL("app.css"), a.URL("app.js")}
	slices.Sort(want)
	if !slices.Equal(urls, want) { // not the worker itself, speculation rules or robots.txt
		t.Fatalf("precache = %v, want %v", urls, want)
	}

	// A new icon at the same URL needs a new worker too.
	fsys["root/icon.svg"].Data = []byte("<svg><rect/></svg>")
	updated, _ := New(fsys, false)
	iconRec := httptest.NewRecorder()
	updated.ServiceWorker("/offline").ServeHTTP(iconRec, httptest.NewRequest(http.MethodGet, ServiceWorkerPath, nil))
	if iconRec.Header().Get("ETag") == rec.Header().Get("ETag") {
		t.Fatal("same version after replacing the root icon")
	}

	// A deploy (new asset hashes) is a new worker.
	fsys["app.css"] = &fstest.MapFile{Data: []byte("body{color:red}")}
	b, _ := New(fsys, false)
	rec2 := httptest.NewRecorder()
	b.ServiceWorker("/offline").ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, ServiceWorkerPath, nil))
	if rec2.Header().Get("ETag") == iconRec.Header().Get("ETag") {
		t.Fatal("same version after the assets changed")
	}

	// No built worker (web not built): not found.
	c, _ := New(testFS(), false)
	rec3 := httptest.NewRecorder()
	c.ServiceWorker().ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, ServiceWorkerPath, nil))
	if rec3.Code != http.StatusNotFound {
		t.Fatalf("without sw.js: %d", rec3.Code)
	}
}

// Fonts and images the build hashed itself (media/) keep their names, so the
// URLs CSS refers to work, and are cached for good.
func TestMediaKeepTheirHashedNames(t *testing.T) {
	fsys := testFS()
	fsys["media/display-3F2A9C1B.woff2"] = &fstest.MapFile{Data: []byte("wOF2")}
	a, err := New(fsys, false)
	if err != nil {
		t.Fatal(err)
	}
	const url = "/static/media/display-3F2A9C1B.woff2"
	if got := a.URL("media/display-3F2A9C1B.woff2"); got != url {
		t.Fatalf("URL = %s", got)
	}
	rec := get(t, a, url, "")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "font/woff2" ||
		!strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("%d %s %s", rec.Code, rec.Header().Get("Content-Type"), rec.Header().Get("Cache-Control"))
	}
}

// A script's statically imported chunks are preloaded, transitively; what it
// imports dynamically (a lazy component) isn't.
func TestPreloadsFollowStaticImports(t *testing.T) {
	fsys := testFS()
	fsys["app.js"] = &fstest.MapFile{Data: []byte(`import{a}from"./media/chunk-A.js";import "./media/chunk-B.js";x=()=>import("./media/lazy-C.js")`)}
	fsys["media/chunk-A.js"] = &fstest.MapFile{Data: []byte(`import{d}from"./chunk-D.js";export const a=1`)}
	fsys["media/chunk-B.js"] = &fstest.MapFile{Data: []byte(`export{}`)}
	fsys["media/chunk-D.js"] = &fstest.MapFile{Data: []byte(`import{a}from"./chunk-A.js";export const d=1`)}
	fsys["media/lazy-C.js"] = &fstest.MapFile{Data: []byte(`import{a}from"./chunk-A.js"`)}
	a, err := New(fsys, false)
	if err != nil {
		t.Fatal(err)
	}
	got := a.Preloads("app.js")
	want := []string{"/static/media/chunk-A.js", "/static/media/chunk-D.js", "/static/media/chunk-B.js"}
	if !slices.Equal(got, want) {
		t.Fatalf("Preloads = %v, want %v", got, want)
	}
	if got := a.Preloads("missing.js"); got != nil {
		t.Fatalf("a missing script preloads %v", got)
	}
}
