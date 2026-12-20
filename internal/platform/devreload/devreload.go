// Package devreload pushes live-reload signals to the browser in development.
//
// On connect the browser receives the server's boot ID. When the server restarts after
// a Go or templ change, the reconnect sees a new ID and reloads the page. When built
// assets change on disk, CSS is hot-swapped in place and anything else triggers a reload.
package devreload

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/assets"
)

// Path is the SSE endpoint the dev client connects to.
const Path = "/_dev/reload"

type msg struct {
	event string
	data  string
}

// Reloader watches a directory and fans out change notifications.
type Reloader struct {
	dir    string
	bootID string
	assets *assets.Assets
	log    *slog.Logger
	done   <-chan struct{}

	mu   sync.Mutex
	subs map[chan msg]struct{}
}

// New creates a reloader for the built-assets directory. Streams end when done closes.
func New(dir, bootID string, a *assets.Assets, log *slog.Logger, done <-chan struct{}) *Reloader {
	return &Reloader{dir: dir, bootID: bootID, assets: a, log: log, done: done, subs: map[chan msg]struct{}{}}
}

// Watch polls the directory until ctx ends. Polling at 150ms is simple, portable and
// cheap for a few dozen files.
func (r *Reloader) Watch(ctx context.Context) {
	prev := r.snapshot()
	t := time.NewTicker(150 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		cur := r.snapshot()
		changed := diff(prev, cur)
		prev = cur
		if len(changed) == 0 {
			continue
		}
		if err := r.assets.Reload(); err != nil {
			r.log.Warn("devreload: reload assets", "err", err)
			continue
		}
		onlyCSS := true
		for _, f := range changed {
			if path.Ext(f) != ".css" {
				onlyCSS = false
			}
		}
		if onlyCSS {
			b, _ := json.Marshal(map[string]string{"href": r.assets.URL("app.css")})
			r.broadcast(msg{"css", string(b)})
		} else {
			r.broadcast(msg{"reload", strings.Join(changed, ",")})
		}
	}
}

// ServeHTTP streams reload events.
func (r *Reloader) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")

	ch := make(chan msg, 4)
	r.mu.Lock()
	r.subs[ch] = struct{}{}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.subs, ch)
		r.mu.Unlock()
	}()

	write := func(m msg) bool {
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", m.event, m.data); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	if _, err := fmt.Fprint(w, "retry: 250\n"); err != nil || !write(msg{"boot", r.bootID}) {
		return
	}
	for {
		select {
		case <-req.Context().Done():
			return
		case <-r.done:
			return
		case m := <-ch:
			if !write(m) {
				return
			}
		}
	}
}

func (r *Reloader) broadcast(m msg) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for ch := range r.subs {
		select {
		case ch <- m:
		default: // slow client: it'll catch up on the next reconnect
		}
	}
}

func (r *Reloader) snapshot() map[string]time.Time {
	out := map[string]time.Time{}
	_ = fs.WalkDir(os.DirFS(r.dir), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil //nolint:nilerr // best effort while files are being rewritten
		}
		if info, err := d.Info(); err == nil {
			out[p] = info.ModTime()
		}
		return nil
	})
	return out
}

func diff(a, b map[string]time.Time) []string {
	var out []string
	for k, t := range b {
		if !a[k].Equal(t) {
			out = append(out, k)
		}
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			out = append(out, k)
		}
	}
	return out
}
