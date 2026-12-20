package auth

import (
	"context"
	"errors"
	"net/http"
	"net/mail"
	"net/url"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/httpx"
	"github.com/aaronl1011/letterbox/internal/platform/i18n"
	"github.com/aaronl1011/letterbox/internal/platform/id"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
	"github.com/aaronl1011/letterbox/internal/platform/limit"
	appmail "github.com/aaronl1011/letterbox/internal/platform/mail"
)

// Magic links: the fallback sign-in, and how an email address is verified. The link
// opens a confirmation page whose button signs in. Mail scanners follow links, and
// a GET must not consume the token.

var (
	magicPerIP    = limit.Per(10, 10*time.Minute)
	magicPerEmail = limit.Per(5, time.Hour)
)

type magicToken struct {
	Email string `json:"email"`
	Next  string `json:"next,omitempty"`
}

func (a *Auth) loginPage(w http.ResponseWriter, r *http.Request) {
	next := httpx.SafeNext(r.URL.Query().Get("next"), "/")
	if p, _ := identity.From(r.Context()); p.Authenticated() {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	httpx.Render(w, r, http.StatusOK, loginPage(a.wa != nil, next, "", ""))
}

func (a *Auth) sendMagicLink(w http.ResponseWriter, r *http.Request) {
	next := httpx.SafeNext(r.PostFormValue("next"), "/")
	raw := r.PostFormValue("email")
	addr, err := mail.ParseAddress(raw)
	if err != nil {
		httpx.Render(w, r, http.StatusUnprocessableEntity, loginPage(a.wa != nil, next, raw, i18n.T(r.Context(), msg.LoginBadEmail())))
		return
	}
	email := NormalizeEmail(addr.Address)
	ctx := r.Context()
	for _, check := range []struct {
		key  string
		rate limit.Rate
	}{{"magic:ip:" + limit.ClientIP(r, a.k.Config.Get("APP_CLIENT_IP_HEADER", "")), magicPerIP}, {"magic:email:" + email, magicPerEmail}} {
		ok, retry, err := a.k.Limiter.Allow(ctx, check.key, check.rate)
		if err == nil && !ok {
			e := catalog.TooMany(retry)
			httpx.Render(w, r, e.Status(), loginPage(a.wa != nil, next, email, i18n.T(r.Context(), msg.LoginTooMany())))
			return
		}
	}

	if a.ownerEmail != "" && email != a.ownerEmail {
		// Same answer as an accepted address: do not enumerate the owner email.
		httpx.Render(w, r, http.StatusOK, checkEmailPage(email, a.k.Config.Dev()))
		return
	}
	token, err := a.tokens.put(ctx, "magic", magicToken{Email: email, Next: next})
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	link := a.k.Config.PublicURL.JoinPath("/auth/magic").String() + "?" + url.Values{"t": {token}}.Encode()
	if err := a.mailLink(ctx, email, link); err != nil {
		a.k.Log.ErrorContext(ctx, "magic link not sent", "err", err)
		httpx.Render(w, r, http.StatusServiceUnavailable, loginPage(a.wa != nil, next, email, i18n.T(r.Context(), msg.LoginSendFailed())))
		return
	}
	// The same answer whether or not the address has an account: no enumeration.
	httpx.Render(w, r, http.StatusOK, checkEmailPage(email, a.k.Config.Dev()))
}

func (a *Auth) mailLink(ctx context.Context, email, link string) error {
	html, err := appmail.Render(ctx, magicEmailHTML(a.k.Brand, a.appName, link))
	if err != nil {
		return err
	}
	text, err := appmail.Render(ctx, magicEmailText(a.appName, link))
	if err != nil {
		return err
	}
	return a.k.Mailer.Send(ctx, appmail.Message{
		To: email, Subject: i18n.T(ctx, msg.EmailSubject(a.appName)), Text: text, HTML: html, Tag: "auth.magic_link",
	})
}

func (a *Auth) confirmMagicLink(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("t")
	var mt magicToken
	if err := a.tokens.peek(r.Context(), "magic", token, &mt); err != nil {
		httpx.Render(w, r, http.StatusGone, expiredPage())
		return
	}
	w.Header().Set("Referrer-Policy", "no-referrer") // the URL carries the token
	w.Header().Set("Cache-Control", "no-store")      // nor kept offline by the service worker
	httpx.Render(w, r, http.StatusOK, confirmPage(mt.Email, token))
}

func (a *Auth) useMagicLink(w http.ResponseWriter, r *http.Request) {
	var mt magicToken
	if err := a.tokens.take(r.Context(), "magic", r.PostFormValue("t"), &mt); err != nil {
		httpx.Render(w, r, http.StatusGone, expiredPage())
		return
	}
	if a.ownerEmail != "" && NormalizeEmail(mt.Email) != a.ownerEmail {
		httpx.Render(w, r, http.StatusForbidden, expiredPage())
		return
	}
	user, err := a.userForEmail(r.Context(), mt.Email)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := a.signIn(w, r, user); err != nil {
		httpx.Error(w, r, err)
		return
	}
	http.Redirect(w, r, httpx.SafeNext(mt.Next, "/"), http.StatusSeeOther)
}

// userForEmail returns the user with a (now verified) address, registering one if
// needed. Concurrent first sign-ins for one address converge on one user.
func (a *Auth) userForEmail(ctx context.Context, email string) (id.ID, error) {
	for range 3 {
		if u, err := a.q.GetUserByEmail(ctx, email); err == nil {
			return u.ID, nil
		}
		uid := id.New()
		_, err := a.k.Actions.Do(ctx, system, RegisterUser{UserID: uid, Email: email})
		if err == nil {
			return uid, nil
		}
		var ce *catalog.Error
		if !errors.As(err, &ce) || ce.Code != catalog.CodeConflict {
			return id.Nil, err
		}
		// Someone registered this address first. The dispatcher caught this node up
		// before saying so, so the next lookup finds them.
	}
	return id.Nil, catalog.Conflict("couldn't sign in, try again")
}
