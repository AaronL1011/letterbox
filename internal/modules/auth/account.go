package auth

import (
	"net/http"
	"slices"
	"strings"

	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/httpx"
	"github.com/aaronl1011/letterbox/internal/platform/id"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
	"github.com/aaronl1011/letterbox/internal/platform/stream"
)

// The account page: name, passkeys and sessions. Plain forms that redirect back,
// so it all works without JavaScript (adding a passkey needs it, by nature).

func (a *Auth) me(r *http.Request) (identity.Principal, id.ID) {
	p, _ := identity.From(r.Context())
	uid, _ := id.Parse(p.Actor)
	return p, uid
}

func (a *Auth) accountPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, uid := a.me(r)
	u, err := a.q.GetUser(ctx, uid)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	keys, err := a.q.ListPasskeys(ctx, uid)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	sess, err := a.sessions.list(ctx, uid)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	slices.SortFunc(sess, func(x, y listed) int { return y.Seen.Compare(x.Seen) })
	data := account{
		Email: u.Email, Name: u.Name, Passkeys: viewPasskeys(keys), PasskeysOn: a.wa != nil, Sessions: sess, Current: p.Session,
		Notice: r.URL.Query().Get("notice"),
	}
	if a.k.AccountSettings != nil {
		data.Settings, err = a.k.AccountSettings(ctx)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
	}
	httpx.Render(w, r, http.StatusOK, accountPage(data))
}

func (a *Auth) rename(w http.ResponseWriter, r *http.Request) {
	_, uid := a.me(r)
	name := strings.TrimSpace(r.PostFormValue("name"))
	if _, err := a.k.Actions.Do(r.Context(), system, RenameUser{UserID: uid, Name: name}); err != nil {
		a.back(w, r, err)
		return
	}
	http.Redirect(w, r, "/account?notice=saved", http.StatusSeeOther)
}

func (a *Auth) removePasskey(w http.ResponseWriter, r *http.Request) {
	_, uid := a.me(r)
	if _, err := a.k.Actions.Do(r.Context(), system, RemovePasskey{UserID: uid, CredentialID: r.PostFormValue("id")}); err != nil {
		a.back(w, r, err)
		return
	}
	http.Redirect(w, r, "/account?notice=removed", http.StatusSeeOther)
}

// revokeSession signs out one session, or with id=others every session but this one.
func (a *Auth) revokeSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, uid := a.me(r)
	target := r.PostFormValue("id")
	var ids []string
	if target == "others" {
		all, err := a.sessions.list(ctx, uid)
		if err != nil {
			a.back(w, r, err)
			return
		}
		for _, s := range all {
			if s.ID != p.Session {
				ids = append(ids, s.ID)
			}
		}
	} else if target != "" && target != p.Session {
		ids = []string{target}
	}
	for _, sid := range ids {
		if err := a.sessions.revoke(ctx, uid, sid); err != nil {
			a.back(w, r, err)
			return
		}
		a.k.Stream.Reset(stream.Selector{Session: sid})
	}
	http.Redirect(w, r, "/account?notice=signed-out", http.StatusSeeOther)
}

func (a *Auth) back(w http.ResponseWriter, r *http.Request, err error) {
	e := catalog.AsError(err)
	if e.Code == catalog.CodeInternal {
		a.k.Log.ErrorContext(r.Context(), "account", "err", err)
	}
	http.Redirect(w, r, "/account?notice="+string(e.Code), http.StatusSeeOther)
}
