package action

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"

	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/httpx"
	"github.com/aaronl1011/letterbox/internal/platform/i18n"
	"github.com/aaronl1011/letterbox/internal/platform/id"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
)

// Path is the route prefix for action ingress: POST /a/{name}.
const Path = "/a/"

// MaxBody bounds action payloads.
const MaxBody = 1 << 20

// Headers the offline outbox sends with a queued action.
const (
	// HeaderAge is how long ago (ms, by the client's clock) the change was made.
	// Only the client's clock rate matters, not its setting, so a device whose clock
	// is wrong still merges fairly.
	HeaderAge = "Action-Age"
	// HeaderScope is the identity.Principal.Scope the change was made as. If the session
	// is now someone else, or another workspace, the action is refused with 412
	// rather than applied in the wrong place.
	HeaderScope = "Action-Scope"
)

// CommitTimeout bounds an action's run once received, whether or not the client
// is still waiting for the answer.
const CommitTimeout = 10 * time.Second

// MaxAge bounds HeaderAge: older changes are treated as made MaxAge ago.
const MaxAge = 30 * 24 * time.Hour

// Views renders action outcomes as HTML.
type Views struct {
	// Error renders a fragment for htmx callers (an error toast).
	Error func(e *catalog.Error) templ.Component
	// Success renders a fragment for htmx callers of actions declared with
	// catalog.Success (a toast).
	Success func(msg string) templ.Component
	// ErrorPage renders a full page for plain form posts (no JavaScript).
	ErrorPage func(e *catalog.Error, back string) templ.Component
	// SignIn, if set, returns where a signed-out visitor posting a plain form is sent
	// ("" for nowhere).
	SignIn func(r *http.Request, back string) string
}

// Handler serves POST /a/{name}. It's content-negotiated:
//
//	htmx (HX-Request)   → 200 with an empty body (or a success toast), or an error toast with 4xx
//	JSON (Accept/body)  → {"action_id","seq","duplicate"[,"message"]} or {"error":{…}}
//	plain HTML form     → 303 to _next / Referer (with a flash message), or an error page
//
// The Idempotency-Key header (or a _key form field) carries the action ID. A repeat
// returns the original result without re-running the action.
func Handler(d *Dispatcher, v Views, log *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind := negotiate(r)
		name := r.PathValue("name")
		def, ok := d.cat.LookupAction(name)
		if !ok || def.Internal {
			respondErr(w, r, kind, v, catalog.NotFound("unknown action "+name))
			return
		}

		who, _ := identity.From(r.Context()) // a visitor is the zero principal; Authorize decides
		r.Body = http.MaxBytesReader(w, r.Body, d.uploadLimit(def))
		payload, key, next, err := d.readPayload(r, def, who)
		if err != nil {
			respondErr(w, r, kind, v, err)
			return
		}
		if s := r.Header.Get(HeaderScope); s != "" && s != who.Scope() {
			respondErr(w, r, kind, v, &catalog.Error{
				Code: catalog.CodeStale, Message: "This change was made in another account or workspace.",
			})
			return
		}

		// A change, once sent, is made even if the client stops waiting (it
		// navigated away straight after): a half-cancelled commit would drop it.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), CommitTimeout)
		defer cancel()
		res, err := d.Dispatch(ctx, Request{Name: name, ID: key, Payload: payload, Who: who, At: madeAt(r)})
		if err != nil {
			if e := catalog.AsError(err); e.Code == catalog.CodeInternal {
				log.ErrorContext(r.Context(), "action failed", "action", name, "err", err)
			}
			respondErr(w, r, kind, v, err)
			return
		}

		// Read-your-writes: don't answer until this node's projections include the
		// change, so a redirect or follow-up read sees it.
		if res.Seq > 0 {
			wctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			if err := d.proj.WaitFor(wctx, res.Seq); err != nil {
				log.WarnContext(r.Context(), "projection lagging", "action", name, "seq", res.Seq)
			}
			cancel()
			if d.Committed != nil {
				d.Committed(w, res.Seq)
			}
		}

		w.Header().Set("Cache-Control", "no-store")
		success := def.Success
		if success != "" {
			success = i18n.T(r.Context(), i18n.Msg{Key: success}) // a message key, or the text itself
		}
		switch {
		case kind == kindHTMX && success != "" && v.Success != nil:
			httpx.Render(w, r, http.StatusOK, v.Success(success))
		case kind == kindHTMX:
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusOK)
		case kind == kindJSON:
			out := map[string]any{"action_id": res.ActionID, "seq": res.Seq, "duplicate": res.Duplicate}
			if success != "" {
				out["message"] = success
			}
			writeJSON(w, http.StatusOK, out)
		default:
			if success != "" {
				httpx.SetFlash(w, httpx.Flash{Kind: "success", Text: success})
			}
			http.Redirect(w, r, next, http.StatusSeeOther)
		}
	})
}

// madeAt reads HeaderAge: zero (now) without it.
func madeAt(r *http.Request) time.Time {
	ms, err := strconv.ParseInt(r.Header.Get(HeaderAge), 10, 64)
	if err != nil || ms <= 0 {
		return time.Time{}
	}
	return time.Now().Add(-min(time.Duration(ms)*time.Millisecond, MaxAge))
}

type respKind int

const (
	kindForm respKind = iota
	kindHTMX
	kindJSON
)

func negotiate(r *http.Request) respKind {
	if httpx.IsHTMX(r) {
		return kindHTMX
	}
	if strings.Contains(r.Header.Get("Accept"), "application/json") || isJSON(r) {
		return kindJSON
	}
	return kindForm
}

func isJSON(r *http.Request) bool {
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return mt == "application/json"
}

func (d *Dispatcher) readPayload(r *http.Request, def *catalog.ActionDef, who identity.Principal) (payload []byte, key id.ID, next string, err error) {
	keyStr := r.Header.Get("Idempotency-Key")
	ff, _ := fileFields(def.Type)
	switch {
	case isJSON(r):
		payload, err = io.ReadAll(r.Body)
		if err != nil {
			return nil, id.Nil, "", tooLarge(err)
		}
	case len(ff) > 0 && strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/"):
		// Files are stored as they arrive, so only those who may run the action
		// get to store any.
		if err := def.Authorize(who); err != nil {
			return nil, id.Nil, "", err
		}
		if err := identity.ValidTenant(who.Tenant); err != nil {
			return nil, id.Nil, "", catalog.Forbidden("no tenant")
		}
		form, files, err := d.readMultipart(r.Context(), r, def, who)
		if err != nil {
			return nil, id.Nil, "", err
		}
		if keyStr == "" {
			keyStr = form.Get("_key")
		}
		next = form.Get("_next")
		if payload, err = formToJSON(def.Type, form, files); err != nil {
			return nil, id.Nil, "", err
		}
	default:
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
			err = r.ParseMultipartForm(MaxBody)
		} else {
			err = r.ParseForm()
		}
		if err != nil {
			return nil, id.Nil, "", tooLarge(err)
		}
		if keyStr == "" {
			keyStr = r.PostForm.Get("_key")
		}
		next = r.PostForm.Get("_next")
		if payload, err = FormToJSON(def.Type, r.PostForm); err != nil {
			return nil, id.Nil, "", err
		}
	}
	if keyStr != "" {
		if key, err = id.Parse(keyStr); err != nil {
			return nil, id.Nil, "", catalog.Invalid("", "Idempotency-Key must be a UUID")
		}
	}
	return payload, key, safeNext(r, next), nil
}

func tooLarge(err error) error {
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		return catalog.Invalid("", "payload too large (max "+strconv.Itoa(MaxBody)+" bytes)")
	}
	return catalog.Invalid("", "unreadable body")
}

// safeNext only allows local paths, so _next can't be used as an open redirect.
func safeNext(r *http.Request, next string) string {
	if s := httpx.SafeNext(next, ""); s != "" {
		return s
	}
	if ref, err := url.Parse(r.Referer()); err == nil && ref.Host == r.Host {
		return httpx.SafeNext(ref.RequestURI(), "/")
	}
	return "/"
}

func respondErr(w http.ResponseWriter, r *http.Request, kind respKind, v Views, err error) {
	e := catalog.AsError(err)
	w.Header().Set("Cache-Control", "no-store")
	if e.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(e.RetryAfter))
	}
	switch {
	case kind == kindJSON:
		writeJSON(w, e.Status(), map[string]any{"error": e})
	case kind == kindForm && e.Code == catalog.CodeUnauthorized && v.SignIn != nil && v.SignIn(r, safeNext(r, "")) != "":
		http.Redirect(w, r, v.SignIn(r, safeNext(r, "")), http.StatusSeeOther)
	case kind == kindHTMX && v.Error != nil:
		httpx.Render(w, r, e.Status(), v.Error(e))
	case v.ErrorPage != nil:
		httpx.Render(w, r, e.Status(), v.ErrorPage(e, safeNext(r, "")))
	default:
		http.Error(w, e.Message, e.Status())
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(status)
	_, _ = w.Write(b)
}
