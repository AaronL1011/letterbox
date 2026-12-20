// Package assets serves the built web assets from an fs.FS (embedded in production,
// on disk in development).
//
//   - Files at the FS root are served under /static/ with content-hashed names
//     (app.css becomes /static/app.3f2a9c1b.css) and `Cache-Control: immutable`.
//   - Files under root/ are served at the site root with stable URLs (robots.txt, sw.js).
//   - Files under media/ are already content-hashed by the build (fonts and images
//     CSS refers to) and keep their names: /static/media/font-3F2A9C1B.woff2.
//   - Precompressed siblings (x.br, x.gz) are negotiated through Accept-Encoding.
//
// Hashes are computed when the server starts. For a few hundred KB of assets that takes
// well under a millisecond, so there's no build-time manifest to keep in sync.
package assets

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Prefix is the URL prefix for hashed assets.
const Prefix = "/static/"

const rootDir = "root"

// MediaDir holds files the build has already named by content hash.
const MediaDir = "media"

type entry struct {
	name   string // logical name, e.g. "app.css" or "root/robots.txt"
	url    string // public URL
	etag   string
	ctype  string
	br, gz bool
	data   []byte // only held in dev mode (re-read on each Reload)

	imports []string // a script's static imports of media chunks, as names (media/chunk-….js)
}

// Assets maps logical names to public URLs and serves them.
type Assets struct {
	fsys fs.FS
	dev  bool

	mu    sync.RWMutex
	byURL map[string]*entry
	byKey map[string]*entry
}

// New indexes fsys. In dev mode responses are not cached and Reload can be called after
// a rebuild.
func New(fsys fs.FS, dev bool) (*Assets, error) {
	a := &Assets{fsys: fsys, dev: dev}
	return a, a.Reload()
}

// Reload rescans and rehashes the filesystem.
func (a *Assets) Reload() error {
	byURL, byKey := map[string]*entry{}, map[string]*entry{}
	err := fs.WalkDir(a.fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		base := path.Base(p)
		if strings.HasPrefix(base, ".") || strings.HasSuffix(p, ".br") || strings.HasSuffix(p, ".gz") {
			return nil
		}
		b, err := fs.ReadFile(a.fsys, p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		hash := hex.EncodeToString(sum[:])[:10]

		e := &entry{name: p, etag: `"` + hash + `"`, ctype: contentType(p)}
		if rest, ok := strings.CutPrefix(p, rootDir+"/"); ok {
			e.url = "/" + rest
		} else if strings.HasPrefix(p, MediaDir+"/") {
			e.url = Prefix + p
		} else {
			ext := path.Ext(p)
			e.url = Prefix + strings.TrimSuffix(p, ext) + "." + hash + ext
		}
		if path.Ext(p) == ".js" {
			for _, m := range importRe.FindAllSubmatch(b, -1) {
				e.imports = append(e.imports, path.Join(path.Dir(p), string(m[1])))
			}
		}
		e.br = exists(a.fsys, p+".br")
		e.gz = exists(a.fsys, p+".gz")
		if a.dev {
			e.data = b
		}
		byURL[e.url] = e
		byKey[p] = e
		return nil
	})
	if err != nil {
		return fmt.Errorf("assets: index: %w", err)
	}
	a.mu.Lock()
	a.byURL, a.byKey = byURL, byKey
	a.mu.Unlock()
	return nil
}

// URL returns the public URL for a logical asset name. Unknown names return a URL that
// will 404 loudly rather than panic in a template.
func (a *Assets) URL(name string) string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if e, ok := a.byKey[name]; ok {
		return e.url
	}
	return Prefix + "missing/" + name
}

// importRe matches a module's static imports of a relative file (import"./x.js",
// from "./x.js"), not dynamic ones (import("./x.js")), which load later.
var importRe = regexp.MustCompile(`(?:\bfrom|\bimport)\s*["'](\.\.?/[^"']+\.js)["']`)

// Preloads returns the URLs of the chunks a script imports when it runs (and those
// they import), for <link rel="modulepreload">: the build splits code that a
// script shares with a lazily loaded one into a chunk (web/lib/lazy.ts), and
// without a preload the browser finds it only once the script has arrived.
func (a *Assets) Preloads(name string) []string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	var out []string
	seen := map[string]bool{name: true}
	var walk func(string)
	walk = func(n string) {
		e, ok := a.byKey[n]
		if !ok {
			return
		}
		for _, imp := range e.imports {
			if c, ok := a.byKey[imp]; ok && !seen[imp] {
				seen[imp] = true
				out = append(out, c.url)
				walk(imp)
			}
		}
	}
	walk(name)
	return out
}

// Has reports whether a logical asset exists.
func (a *Assets) Has(name string) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	_, ok := a.byKey[name]
	return ok
}

// RootFiles lists the URL paths of root files (for mounting on the router).
func (a *Assets) RootFiles() []string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	var out []string
	for u, e := range a.byURL {
		if strings.HasPrefix(e.name, rootDir+"/") {
			out = append(out, u)
		}
	}
	return out
}

// ServeHTTP serves any indexed asset by its public URL.
func (a *Assets) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.RLock()
	e, ok := a.byURL[r.URL.Path]
	a.mu.RUnlock()
	if !ok {
		http.NotFound(w, r)
		return
	}

	h := w.Header()
	h.Set("Content-Type", e.ctype)
	h.Set("ETag", e.etag)
	switch {
	case a.dev:
		h.Set("Cache-Control", "no-cache")
	case strings.HasPrefix(e.url, Prefix):
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	default:
		h.Set("Cache-Control", "public, max-age=3600, must-revalidate")
	}

	file := e.name
	if e.br || e.gz {
		h.Add("Vary", "Accept-Encoding")
		switch accept := r.Header.Get("Accept-Encoding"); {
		case e.br && acceptsEncoding(accept, "br"):
			file += ".br"
			h.Set("Content-Encoding", "br")
		case e.gz && acceptsEncoding(accept, "gzip"):
			file += ".gz"
			h.Set("Content-Encoding", "gzip")
		}
	}

	var body io.ReadSeeker
	if e.data != nil && file == e.name {
		body = bytes.NewReader(e.data)
	} else {
		b, err := fs.ReadFile(a.fsys, file)
		if err != nil {
			http.Error(w, "asset unavailable", http.StatusInternalServerError)
			return
		}
		body = bytes.NewReader(b)
	}
	http.ServeContent(w, r, "", time.Time{}, body)
}

func exists(fsys fs.FS, p string) bool {
	_, err := fs.Stat(fsys, p)
	return err == nil
}

func contentType(p string) string {
	switch {
	case path.Base(p) == "speculation.json":
		return "application/speculationrules+json"
	case strings.HasSuffix(p, ".webmanifest"):
		return "application/manifest+json"
	case strings.HasSuffix(p, ".js"):
		return "text/javascript; charset=utf-8"
	case strings.HasSuffix(p, ".woff2"):
		return "font/woff2"
	case strings.HasSuffix(p, ".woff"):
		return "font/woff"
	}
	if t := mime.TypeByExtension(path.Ext(p)); t != "" {
		return t
	}
	return "application/octet-stream"
}

// acceptsEncoding reports whether an Accept-Encoding header allows enc (q=0 rejects).
func acceptsEncoding(header, enc string) bool {
	for part := range strings.SplitSeq(header, ",") {
		name, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(name), enc) {
			continue
		}
		q := strings.ReplaceAll(params, " ", "")
		return q != "q=0" && q != "q=0.0" && q != "q=0.00" && q != "q=0.000"
	}
	return false
}

// ServiceWorkerPath is where the service worker is served: at the root, so its
// scope is the whole site.
const ServiceWorkerPath = "/sw.js"

// swName is the built service worker (web/sw/sw.ts).
const swName = "sw.js"

// notPrecached are built files the service worker doesn't keep offline.
var notPrecached = map[string]bool{swName: true, "dev.js": true, "speculation.json": true, rootDir + "/robots.txt": true}

// ServiceWorker serves the built service worker at ServiceWorkerPath, prefixed with
// what it should precache:
//
//	self.VERSION = "<hash of everything below>";
//	self.PRECACHE = ["/static/app.3f2a9c1b.css", …, ...extra];
//
// A deploy changes the asset hashes, so the worker's bytes change and browsers
// install it, replacing the old caches. extra are pages to precache (/offline).
func (a *Assets) ServiceWorker(extra ...string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.RLock()
		sw, ok := a.byKey[swName]
		urls := slices.Clone(extra)
		h := sha256.New()
		for name, e := range a.byKey {
			// Install previews aren't needed to run the app offline.
			if !notPrecached[name] && !strings.HasPrefix(name, rootDir+"/screenshots/") {
				urls = append(urls, e.url)
			}
		}
		// Root icons have stable URLs. Include their content in the worker version
		// so an artwork-only change also refreshes the offline copy.
		slices.Sort(urls)
		for _, u := range urls {
			if e := a.byURL[u]; e != nil && strings.HasPrefix(e.name, rootDir+"/") {
				h.Write([]byte(e.etag))
			}
		}
		a.mu.RUnlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		body, err := fs.ReadFile(a.fsys, sw.name)
		if err != nil {
			http.Error(w, "service worker unavailable", http.StatusInternalServerError)
			return
		}
		list, _ := json.Marshal(urls)
		h.Write(list)
		h.Write(body)
		version := hex.EncodeToString(h.Sum(nil))[:10]

		var b bytes.Buffer
		fmt.Fprintf(&b, "self.VERSION=%q;self.PRECACHE=%s;\n", version, list)
		b.Write(body)
		hd := w.Header()
		hd.Set("Content-Type", "text/javascript; charset=utf-8")
		hd.Set("Cache-Control", "no-cache")
		hd.Set("ETag", `"`+version+`"`)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b.Bytes()))
	})
}
