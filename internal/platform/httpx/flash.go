package httpx

import (
	"context"
	"net/http"
	"net/url"
	"strings"
)

// Flash carries a one-time message across a redirect, for clients without
// JavaScript: an action sets it before its 303, and the next page shows it.
type Flash struct {
	Kind string // success | info | error
	Text string
}

const flashCookie = "flash"

type flashKey struct{}

// SetFlash queues a message for the next page this browser loads.
func SetFlash(w http.ResponseWriter, f Flash) {
	http.SetCookie(w, &http.Cookie{
		Name: flashCookie, Value: url.QueryEscape(f.Kind + ":" + f.Text), Path: "/",
		MaxAge: 60, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
}

// FlashFrom returns the message to show on this page, if any.
func FlashFrom(ctx context.Context) (Flash, bool) {
	f, ok := ctx.Value(flashKey{}).(Flash)
	return f, ok
}

// WithFlash moves a queued message into the context of the next document request
// and clears it. Prefetches and subresources leave it queued.
func WithFlash() Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := r.Cookie(flashCookie)
			if err != nil || r.Method != http.MethodGet || r.Header.Get("Sec-Purpose") != "" ||
				(r.Header.Get("Sec-Fetch-Dest") != "" && r.Header.Get("Sec-Fetch-Dest") != "document") {
				next.ServeHTTP(w, r)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: flashCookie, Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode})
			w.Header().Set("Cache-Control", "no-store") // shown once: not for the service worker to keep
			if v, err := url.QueryUnescape(c.Value); err == nil {
				f := Flash{Kind: "info", Text: v}
				if kind, text, ok := strings.Cut(v, ":"); ok {
					f = Flash{Kind: kind, Text: text}
				}
				r = r.WithContext(context.WithValue(r.Context(), flashKey{}, f))
			}
			next.ServeHTTP(w, r)
		})
	}
}
