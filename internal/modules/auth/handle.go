package auth

import (
	"context"
	"database/sql"
	"errors"

	"github.com/aaronl1011/letterbox/internal/modules/auth/store"
	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/id"
)

type reader interface {
	GetUser(ctx context.Context, id id.ID) (store.GetUserRow, error)
	GetUserByEmail(ctx context.Context, email string) (store.GetUserByEmailRow, error)
	GetPasskey(ctx context.Context, id string) (store.AuthPasskey, error)
}

type handlers struct{ q reader }

// ErrEmailTaken means another user registered the address first.
var ErrEmailTaken = catalog.Conflict("that email address already has an account")

func (h *handlers) register(ctx context.Context, c *catalog.Cmd, a RegisterUser) error {
	if _, err := h.q.GetUserByEmail(ctx, a.Email); err == nil {
		return ErrEmailTaken
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	claim := id.Derive("auth.email", a.Email)
	c.ExpectNew(claim) // a concurrent sign-up with this email conflicts here
	c.Emit(claim, EmailClaimed{Email: a.Email, UserID: a.UserID})
	c.ExpectNew(a.UserID)
	c.Emit(a.UserID, UserRegistered(a))
	return nil
}

func (h *handlers) rename(ctx context.Context, c *catalog.Cmd, a RenameUser) error {
	u, err := h.user(ctx, a.UserID)
	if err != nil {
		return err
	}
	if u.Name != a.Name {
		c.Emit(u.ID, UserRenamed(a))
	}
	return nil
}

func (h *handlers) addPasskey(ctx context.Context, c *catalog.Cmd, a AddPasskey) error {
	if _, err := h.user(ctx, a.UserID); err != nil {
		return err
	}
	if _, err := h.q.GetPasskey(ctx, a.CredentialID); err == nil {
		return catalog.Conflict("that passkey is already registered")
	}
	c.Emit(a.UserID, PasskeyAdded(a))
	return nil
}

func (h *handlers) usePasskey(ctx context.Context, c *catalog.Cmd, a UsePasskey) error {
	if _, err := h.passkey(ctx, a.UserID, a.CredentialID); err != nil {
		return err
	}
	c.Emit(a.UserID, PasskeyUsed(a))
	return nil
}

func (h *handlers) removePasskey(ctx context.Context, c *catalog.Cmd, a RemovePasskey) error {
	if _, err := h.passkey(ctx, a.UserID, a.CredentialID); err != nil {
		return err
	}
	c.Emit(a.UserID, PasskeyRemoved(a))
	return nil
}

func (h *handlers) user(ctx context.Context, userID id.ID) (store.GetUserRow, error) {
	u, err := h.q.GetUser(ctx, userID)
	if errors.Is(err, sql.ErrNoRows) {
		return u, catalog.NotFound("unknown user")
	}
	return u, err
}

func (h *handlers) passkey(ctx context.Context, userID id.ID, credID string) (store.AuthPasskey, error) {
	p, err := h.q.GetPasskey(ctx, credID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && p.UserID != userID) {
		return p, catalog.NotFound("unknown passkey")
	}
	return p, err
}
