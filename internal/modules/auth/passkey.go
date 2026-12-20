package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/aaronl1011/letterbox/internal/modules/auth/store"
	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/httpx"
	"github.com/aaronl1011/letterbox/internal/platform/id"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
	"github.com/aaronl1011/letterbox/internal/platform/limit"
)

// Passkeys (WebAuthn). Both ceremonies are two JSON round trips: begin returns
// options and a ceremony token, the browser asks the authenticator, and finish
// verifies the response. Sign-in uses discoverable credentials, so the user doesn't
// type anything. A passkey is added from the account page once the email address
// has been verified by a magic link.

var passkeyPerIP = limit.Per(30, 10*time.Minute)

type ceremony struct {
	User id.ID                `json:"user,omitzero"`
	Data webauthn.SessionData `json:"data"`
}

// begun is what the browser receives from a begin endpoint.
type begun struct {
	Ceremony  string `json:"ceremony"`
	PublicKey any    `json:"publicKey"`
}

// waUser adapts a user and their passkeys to the WebAuthn library.
type waUser struct {
	id          id.ID
	email, name string
	creds       []webauthn.Credential
}

func (u *waUser) WebAuthnID() []byte   { return u.id[:] }
func (u *waUser) WebAuthnName() string { return u.email }
func (u *waUser) WebAuthnDisplayName() string {
	if u.name != "" {
		return u.name
	}
	return u.email
}
func (u *waUser) WebAuthnCredentials() []webauthn.Credential { return u.creds }

func (a *Auth) loadWAUser(ctx context.Context, uid id.ID) (*waUser, error) {
	u, err := a.q.GetUser(ctx, uid)
	if err != nil {
		return nil, err
	}
	keys, err := a.q.ListPasskeys(ctx, uid)
	if err != nil {
		return nil, err
	}
	wu := &waUser{id: u.ID, email: u.Email, name: u.Name}
	for _, k := range keys {
		var c webauthn.Credential
		if json.Unmarshal([]byte(k.Credential), &c) == nil {
			wu.creds = append(wu.creds, c)
		}
	}
	return wu, nil
}

func (a *Auth) beginPasskeyLogin(w http.ResponseWriter, r *http.Request) {
	if !a.allowPasskey(w, r) {
		return
	}
	assertion, data, err := a.wa.BeginDiscoverableLogin()
	if err != nil {
		jsonErr(w, err)
		return
	}
	a.begin(w, r, ceremony{Data: *data}, assertion.Response)
}

func (a *Auth) finishPasskeyLogin(w http.ResponseWriter, r *http.Request) {
	if !a.allowPasskey(w, r) {
		return
	}
	ctx := r.Context()
	var c ceremony
	if err := a.tokens.take(ctx, "passkey", r.URL.Query().Get("c"), &c); err != nil {
		jsonErr(w, catalog.Invalid("", "this sign-in attempt expired, try again"))
		return
	}
	parsed, err := protocol.ParseCredentialRequestResponseBody(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		jsonErr(w, catalog.Invalid("", "unreadable passkey response"))
		return
	}
	var who *waUser
	_, cred, err := a.wa.ValidatePasskeyLogin(func(_, userHandle []byte) (webauthn.User, error) {
		if len(userHandle) != len(id.ID{}) {
			return nil, errors.New("unknown user handle")
		}
		var uid id.ID
		copy(uid[:], userHandle)
		u, err := a.loadWAUser(ctx, uid)
		who = u
		return u, err
	}, c.Data, parsed)
	if err != nil || who == nil {
		a.k.Log.InfoContext(ctx, "passkey sign-in rejected", "err", err)
		jsonErr(w, &catalog.Error{Code: catalog.CodeUnauthorized, Message: "that passkey isn't registered here"})
		return
	}
	record, _ := json.Marshal(cred)
	if _, err := a.k.Actions.Do(ctx, system, UsePasskey{UserID: who.id, CredentialID: credentialID(cred.ID), Credential: record}); err != nil {
		jsonErr(w, err)
		return
	}
	if err := a.signIn(w, r, who.id); err != nil {
		jsonErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"redirect": httpx.SafeNext(r.URL.Query().Get("next"), "/")})
}

func (a *Auth) beginPasskeyRegister(w http.ResponseWriter, r *http.Request) {
	p, _ := identity.From(r.Context())
	uid, _ := id.Parse(p.Actor)
	u, err := a.loadWAUser(r.Context(), uid)
	if err != nil {
		jsonErr(w, err)
		return
	}
	creation, data, err := a.wa.BeginRegistration(u,
		webauthn.WithResidentKeyRequirement(protocol.ResidentKeyRequirementRequired),
		webauthn.WithExclusions(webauthn.Credentials(u.creds).CredentialDescriptors()),
		webauthn.WithExtensions(webauthn.WithExtensionCredProps()),
	)
	if err != nil {
		jsonErr(w, err)
		return
	}
	a.begin(w, r, ceremony{User: uid, Data: *data}, creation.Response)
}

func (a *Auth) finishPasskeyRegister(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := identity.From(ctx)
	var c ceremony
	if err := a.tokens.take(ctx, "passkey", r.URL.Query().Get("c"), &c); err != nil || c.User.String() != p.Actor {
		jsonErr(w, catalog.Invalid("", "this attempt expired, try again"))
		return
	}
	u, err := a.loadWAUser(ctx, c.User)
	if err != nil {
		jsonErr(w, err)
		return
	}
	parsed, err := protocol.ParseCredentialCreationResponseBody(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		jsonErr(w, catalog.Invalid("", "unreadable passkey response"))
		return
	}
	cred, err := a.wa.CreateCredential(u, c.Data, parsed)
	if err != nil {
		a.k.Log.InfoContext(ctx, "passkey registration rejected", "err", err)
		jsonErr(w, catalog.Invalid("", "the passkey couldn't be verified"))
		return
	}
	record, _ := json.Marshal(cred)
	name := "Passkey"
	if l := agentLabel(r.UserAgent()); l != "" {
		name = l
	}
	if _, err := a.k.Actions.Do(ctx, system, AddPasskey{UserID: c.User, CredentialID: credentialID(cred.ID), Name: name, Credential: record}); err != nil {
		jsonErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"redirect": "/account"})
}

func (a *Auth) begin(w http.ResponseWriter, r *http.Request, c ceremony, options any) {
	token, err := a.tokens.put(r.Context(), "passkey", c)
	if err != nil {
		jsonErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, begun{Ceremony: token, PublicKey: options})
}

func (a *Auth) allowPasskey(w http.ResponseWriter, r *http.Request) bool {
	ok, retry, err := a.k.Limiter.Allow(r.Context(), "passkey:ip:"+limit.ClientIP(r, a.k.Config.Get("APP_CLIENT_IP_HEADER", "")), passkeyPerIP)
	if err == nil && !ok {
		jsonErr(w, catalog.TooMany(retry))
		return false
	}
	return true
}

func credentialID(raw []byte) string { return base64.RawURLEncoding.EncodeToString(raw) }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func jsonErr(w http.ResponseWriter, err error) {
	e := catalog.AsError(err)
	writeJSON(w, e.Status(), map[string]any{"error": e})
}

// passkeyView is a passkey as listed on the account page.
type passkeyView struct {
	ID, Name, Created, LastUsed string
}

func viewPasskeys(keys []store.AuthPasskey) []passkeyView {
	out := make([]passkeyView, 0, len(keys))
	day := func(s string) string {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t.Format("2 Jan 2006")
		}
		return strings.SplitN(s, "T", 2)[0]
	}
	for _, k := range keys {
		v := passkeyView{ID: k.ID, Name: k.Name, Created: day(k.CreatedAt)}
		if k.LastUsedAt.Valid {
			v.LastUsed = day(k.LastUsedAt.String)
		}
		out = append(out, v)
	}
	return out
}
