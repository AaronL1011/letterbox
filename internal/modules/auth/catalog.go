package auth

import (
	"encoding/json"
	"net/mail"
	"strings"

	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/id"
)

// Users and credentials are global, not per tenant: their events live in the system
// tenant. Every action here is internal. The sign-in and account routes run them
// after checking who's asking, and agents never see them.

// ---- Actions ----

// RegisterUser creates a user with a verified email address.
type RegisterUser struct {
	UserID id.ID  `json:"user_id"`
	Email  string `json:"email"`
	Name   string `json:"name,omitempty"`
}

func (a RegisterUser) Validate() error {
	var c catalog.Check
	c.ID("user_id", a.UserID)
	if _, err := mail.ParseAddress(a.Email); err != nil || a.Email != NormalizeEmail(a.Email) {
		c.Add("email", "must be a normalized email address")
	}
	c.MaxLen("name", a.Name, 100)
	return c.Err()
}

// RenameUser sets a user's display name ("" clears it).
type RenameUser struct {
	UserID id.ID  `json:"user_id"`
	Name   string `json:"name"`
}

func (a RenameUser) Validate() error {
	var c catalog.Check
	c.ID("user_id", a.UserID)
	c.MaxLen("name", a.Name, 100)
	return c.Err()
}

// AddPasskey stores a verified WebAuthn credential for a user.
type AddPasskey struct {
	UserID       id.ID           `json:"user_id"`
	CredentialID string          `json:"credential_id"`
	Name         string          `json:"name"`
	Credential   json.RawMessage `json:"credential"`
}

func (a AddPasskey) Validate() error {
	var c catalog.Check
	c.ID("user_id", a.UserID)
	c.Required("credential_id", a.CredentialID)
	c.Required("name", a.Name)
	if len(a.Credential) == 0 {
		c.Add("credential", "is required")
	}
	return c.Err()
}

// UsePasskey records a successful sign-in with a passkey (its updated counters).
type UsePasskey struct {
	UserID       id.ID           `json:"user_id"`
	CredentialID string          `json:"credential_id"`
	Credential   json.RawMessage `json:"credential"`
}

// RemovePasskey deletes one of a user's passkeys.
type RemovePasskey struct {
	UserID       id.ID  `json:"user_id"`
	CredentialID string `json:"credential_id"`
}

// ---- Events ----

// EmailClaimed reserves an address for a user. Its aggregate is derived from the
// address, so two concurrent sign-ups with one email can't both commit.
type EmailClaimed struct {
	Email  string `json:"email"`
	UserID id.ID  `json:"user_id"`
}

type UserRegistered struct {
	UserID id.ID  `json:"user_id"`
	Email  string `json:"email"`
	Name   string `json:"name,omitempty"`
}

type UserRenamed struct {
	UserID id.ID  `json:"user_id"`
	Name   string `json:"name"`
}

type PasskeyAdded struct {
	UserID       id.ID           `json:"user_id"`
	CredentialID string          `json:"credential_id"`
	Name         string          `json:"name"`
	Credential   json.RawMessage `json:"credential"`
}

type PasskeyUsed struct {
	UserID       id.ID           `json:"user_id"`
	CredentialID string          `json:"credential_id"`
	Credential   json.RawMessage `json:"credential"`
}

type PasskeyRemoved struct {
	UserID       id.ID  `json:"user_id"`
	CredentialID string `json:"credential_id"`
}

func register(c *catalog.Catalog, h *handlers) {
	in := catalog.Internal()
	catalog.DefineAction(c, "auth.register.v1", h.register, in, catalog.Doc("Create a user with a verified email"))
	catalog.DefineAction(c, "auth.rename.v1", h.rename, in, catalog.Doc("Set a user's display name"))
	catalog.DefineAction(c, "auth.add_passkey.v1", h.addPasskey, in, catalog.Doc("Store a verified passkey"))
	catalog.DefineAction(c, "auth.use_passkey.v1", h.usePasskey, in, catalog.Doc("Record a passkey sign-in"))
	catalog.DefineAction(c, "auth.remove_passkey.v1", h.removePasskey, in, catalog.Doc("Delete a passkey"))

	catalog.DefineEvent[EmailClaimed](c, "auth.email_claimed.v1")
	catalog.DefineEvent[UserRegistered](c, "auth.user_registered.v1")
	catalog.DefineEvent[UserRenamed](c, "auth.user_renamed.v1")
	catalog.DefineEvent[PasskeyAdded](c, "auth.passkey_added.v1")
	catalog.DefineEvent[PasskeyUsed](c, "auth.passkey_used.v1")
	catalog.DefineEvent[PasskeyRemoved](c, "auth.passkey_removed.v1")
}

// NormalizeEmail is the canonical form of an address: trimmed and lower-cased.
func NormalizeEmail(s string) string { return strings.ToLower(strings.TrimSpace(s)) }
