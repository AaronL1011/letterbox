package httpx

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFlashShowsOnceOnADocument(t *testing.T) {
	set := httptest.NewRecorder()
	SetFlash(set, Flash{Kind: "success", Text: "Saved"})
	cookie := set.Result().Cookies()[0]

	var got Flash
	h := WithFlash()(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got, _ = FlashFrom(r.Context()) }))
	get := func(headers ...string) *httptest.ResponseRecorder {
		got = Flash{}
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.AddCookie(cookie)
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	for _, hd := range [][]string{
		{"Sec-Purpose", "prefetch", "Sec-Fetch-Dest", "document"},
		{"Sec-Fetch-Dest", "empty"}, // fetch(): htmx, or the service worker saving a page
	} {
		if rec := get(hd...); got.Text != "" || len(rec.Result().Cookies()) != 0 {
			t.Fatalf("%v took the flash", hd)
		}
	}
	rec := get("Sec-Fetch-Dest", "document")
	if got != (Flash{Kind: "success", Text: "Saved"}) {
		t.Fatalf("flash = %+v", got)
	}
	// Shown once: cleared, and not kept by the service worker for offline use.
	if c := rec.Result().Cookies(); len(c) != 1 || c[0].MaxAge >= 0 {
		t.Fatalf("flash cookie not cleared: %v", c)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q", cc)
	}
}
