package httpx

import (
	"bytes"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/a-h/templ"
)

// IsHTMX reports whether the request was issued by htmx (a fragment request).
func IsHTMX(r *http.Request) bool { return r.Header.Get("HX-Request") == "true" }

// Render writes a templ component as HTML with the given status. It renders into a
// buffer first, so a template error yields a clean 500 rather than half a page.
func Render(w http.ResponseWriter, r *http.Request, status int, c templ.Component) {
	var buf bytes.Buffer
	if err := c.Render(r.Context(), &buf); err != nil {
		slog.ErrorContext(r.Context(), "render", "err", err, "req", RequestID(r.Context()))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Add("Vary", "HX-Request")
	// Ask for the colour scheme, so the manifest fetched to install the app can
	// be in it (ui.Manifest).
	h.Set("Accept-CH", "Sec-CH-Prefers-Color-Scheme")
	h.Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// Error answers an unexpected failure with a logged, generic 500.
func Error(w http.ResponseWriter, r *http.Request, err error) {
	slog.ErrorContext(r.Context(), "request failed", "err", err, "req", RequestID(r.Context()), "path", r.URL.Path)
	http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
}

// SafeNext returns next if it's a path on this site, and fallback otherwise, so a
// "return to" parameter can't become an open redirect.
func SafeNext(next, fallback string) string {
	if strings.HasPrefix(next, "/") && !strings.HasPrefix(next, "//") && !strings.HasPrefix(next, "/\\") {
		return next
	}
	return fallback
}
