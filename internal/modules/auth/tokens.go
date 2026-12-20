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
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// Tokens are short-lived, single-use secrets: magic links and WebAuthn ceremonies.
// Only a hash is stored, so the bucket can't be mined for working links. Taking a
// token deletes it with a revision check, so exactly one caller can use it, on any
// node.

// TokenBucket is the KV bucket holding pending tokens.
const TokenBucket = "auth_tokens"

// TokenTTL bounds every token's life.
const TokenTTL = 15 * time.Minute

// errTokenInvalid means a token is unknown, expired or already used.
var errTokenInvalid = errors.New("auth: token invalid or expired")

type tokens struct{ kv jetstream.KeyValue }

func (t *tokens) open(ctx context.Context, js jetstream.JetStream) error {
	kv, err := js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket: TokenBucket, Description: "magic links and passkey ceremonies", History: 1, TTL: TokenTTL,
		Storage: jetstream.FileStorage,
	})
	if err != nil {
		return fmt.Errorf("auth: tokens: %w", err)
	}
	t.kv = kv
	return nil
}

// put stores v under a fresh token of kind and returns the token.
func (t *tokens) put(ctx context.Context, kind string, v any) (string, error) {
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	token := base64.RawURLEncoding.EncodeToString(secret)
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	if _, err := t.kv.Create(ctx, tokenKey(kind, token), b); err != nil {
		return "", fmt.Errorf("auth: store token: %w", err)
	}
	return token, nil
}

// peek reads a token without using it.
func (t *tokens) peek(ctx context.Context, kind, token string, v any) error {
	_, err := t.get(ctx, kind, token, v)
	return err
}

// take reads and consumes a token. Of concurrent takers, only one succeeds.
func (t *tokens) take(ctx context.Context, kind, token string, v any) error {
	rev, err := t.get(ctx, kind, token, v)
	if err != nil {
		return err
	}
	if err := t.kv.Delete(ctx, tokenKey(kind, token), jetstream.LastRevision(rev)); err != nil {
		return errTokenInvalid // someone else took it first
	}
	return nil
}

func (t *tokens) get(ctx context.Context, kind, token string, v any) (uint64, error) {
	if token == "" || len(token) > 100 {
		return 0, errTokenInvalid
	}
	e, err := t.kv.Get(ctx, tokenKey(kind, token))
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return 0, errTokenInvalid
	}
	if err != nil {
		return 0, err
	}
	if err := json.Unmarshal(e.Value(), v); err != nil {
		return 0, errTokenInvalid
	}
	return e.Revision(), nil
}

func tokenKey(kind, token string) string {
	sum := sha256.Sum256([]byte(token))
	return kind + "." + hex.EncodeToString(sum[:])
}
