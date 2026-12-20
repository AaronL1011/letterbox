package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/aaronl1011/letterbox/internal/platform/id"
)

// Sessions live in NATS KV, shared by every node. The cookie holds
// "<user-id>.<secret>"; the KV key is "<user-id>.<sha256(secret)>", so a dump of
// the bucket can't be replayed as cookies, and a user's sessions can be listed (and
// revoked) by key prefix.

// SessionBucket is the KV bucket holding sessions.
const SessionBucket = "auth_sessions"

// session is the stored record.
type session struct {
	User    id.ID     `json:"u"`
	Created time.Time `json:"c"`
	Seen    time.Time `json:"s"`
	Agent   string    `json:"a,omitempty"`
}

type sessions struct {
	kv     jetstream.KeyValue
	ttl    time.Duration
	secure bool
}

// refresh is how stale Seen may get before a request rewrites the session, which
// also restarts its TTL (sliding expiry).
const refresh = time.Hour

func (s *sessions) open(ctx context.Context, js jetstream.JetStream) error {
	kv, err := js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket: SessionBucket, Description: "sign-in sessions", History: 1, TTL: s.ttl,
		Storage: jetstream.FileStorage,
	})
	if err != nil {
		return fmt.Errorf("auth: sessions: %w", err)
	}
	s.kv = kv
	return nil
}

func (s *sessions) cookieName() string {
	if s.secure {
		return "__Host-session" // requires Secure, Path=/ and no Domain: can't be set by a subdomain
	}
	return "session"
}

// create starts a session for user and sets the cookie. It returns the session ID.
func (s *sessions) create(ctx context.Context, w http.ResponseWriter, r *http.Request, user id.ID) (string, error) {
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	token := base64.RawURLEncoding.EncodeToString(secret)
	key := sessionKey(user, token)
	now := time.Now().UTC()
	b, _ := json.Marshal(session{User: user, Created: now, Seen: now, Agent: agentLabel(r.UserAgent())})
	if _, err := s.kv.Put(ctx, key, b); err != nil {
		return "", fmt.Errorf("auth: create session: %w", err)
	}
	http.SetCookie(w, &http.Cookie{
		Name: s.cookieName(), Value: user.String() + "." + token, Path: "/",
		MaxAge: int(s.ttl / time.Second), HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteLaxMode,
	})
	return sessionID(key), nil
}

// lookup returns the request's session, if any.
// A missing or malformed cookie, or an expired session, is not an error: the
// request is simply a visitor's.
func (s *sessions) lookup(ctx context.Context, r *http.Request) (key string, sess session, ok bool, err error) {
	user, token, found := s.cookie(r)
	if !found {
		return "", session{}, false, nil
	}
	key = sessionKey(user, token)
	e, err := s.kv.Get(ctx, key)
	switch {
	case errors.Is(err, jetstream.ErrKeyNotFound):
		return "", session{}, false, nil
	case err != nil:
		return "", session{}, false, err
	}
	if !decode(e.Value(), &sess) || sess.User != user {
		return "", session{}, false, nil
	}
	if time.Since(sess.Seen) > refresh {
		sess.Seen = time.Now().UTC()
		b, _ := json.Marshal(sess)
		_, _ = s.kv.Update(ctx, key, b, e.Revision()) // a lost race is fine: someone else refreshed
	}
	return key, sess, true, nil
}

// cookie parses the session cookie.
func (s *sessions) cookie(r *http.Request) (id.ID, string, bool) {
	c, cerr := r.Cookie(s.cookieName())
	if cerr != nil {
		return id.Nil, "", false
	}
	userStr, token, found := strings.Cut(c.Value, ".")
	user, perr := id.Parse(userStr)
	return user, token, found && perr == nil && token != ""
}

// destroy ends the request's session and clears the cookie.
func (s *sessions) destroy(ctx context.Context, w http.ResponseWriter, r *http.Request) (string, error) {
	key, _, ok, err := s.lookup(ctx, r)
	http.SetCookie(w, &http.Cookie{
		Name: s.cookieName(), Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteLaxMode,
	})
	if err != nil || !ok {
		return "", err
	}
	return sessionID(key), s.kv.Delete(ctx, key)
}

// listed is a session as shown on the account page.
type listed struct {
	ID      string
	Created time.Time
	Seen    time.Time
	Agent   string
}

// list returns a user's sessions.
func (s *sessions) list(ctx context.Context, user id.ID) ([]listed, error) {
	lister, err := s.kv.ListKeysFiltered(ctx, user.String()+".*")
	if err != nil {
		return nil, err
	}
	var out []listed
	for key := range lister.Keys() {
		e, err := s.kv.Get(ctx, key)
		if err != nil {
			continue // expired or revoked meanwhile
		}
		var sess session
		if json.Unmarshal(e.Value(), &sess) == nil {
			out = append(out, listed{ID: sessionID(key), Created: sess.Created, Seen: sess.Seen, Agent: sess.Agent})
		}
	}
	return out, nil
}

// revoke ends one of user's sessions by ID.
func (s *sessions) revoke(ctx context.Context, user id.ID, sessID string) error {
	err := s.kv.Delete(ctx, user.String()+"."+sessID)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil
	}
	return err
}

func sessionKey(user id.ID, token string) string {
	sum := sha256.Sum256([]byte(token))
	return user.String() + "." + hex.EncodeToString(sum[:20])
}

// sessionID is the public, non-secret part of a key: safe to show, log and compare.
func sessionID(key string) string {
	_, sid, _ := strings.Cut(key, ".")
	return sid
}

// agentLabel summarizes a User-Agent as "Browser on OS".
func agentLabel(ua string) string {
	pick := func(pairs ...string) string {
		for i := 0; i+1 < len(pairs); i += 2 {
			if strings.Contains(ua, pairs[i]) {
				return pairs[i+1]
			}
		}
		return ""
	}
	browser := pick("Edg/", "Edge", "Firefox/", "Firefox", "Chrome/", "Chrome", "Safari/", "Safari")
	os := pick("iPhone", "iOS", "iPad", "iPadOS", "Android", "Android", "Mac OS X", "macOS", "Windows", "Windows", "Linux", "Linux")
	switch {
	case browser != "" && os != "":
		return browser + " on " + os
	case browser != "":
		return browser
	case os != "":
		return os
	}
	if len(ua) > 40 {
		return ua[:40]
	}
	return ua
}

func decode(b []byte, sess *session) bool { return json.Unmarshal(b, sess) == nil }
