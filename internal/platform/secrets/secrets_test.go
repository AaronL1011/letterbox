package secrets_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"path/filepath"
	"testing"

	"github.com/aaronl1011/letterbox/internal/platform/secrets"
)

func randKey(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	return k
}

func TestPutGetUpdateDeleteAndOwnerIsolation(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "secrets.db")
	st, err := secrets.Open(ctx, path, randKey(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	ref, err := st.Put(ctx, "owner-a", "imap", "migadu-personal", []byte("super-secret-pass"))
	if err != nil {
		t.Fatal(err)
	}

	got, err := st.Get(ctx, "owner-a", ref)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, []byte("super-secret-pass")) {
		t.Fatalf("got %q, want super-secret-pass", got)
	}

	// Owner B cannot read, update, or delete Owner A's secret.
	if _, err := st.Get(ctx, "owner-b", ref); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatalf("cross-owner Get = %v, want ErrNotFound", err)
	}
	if err := st.Update(ctx, "owner-b", ref, []byte("pwn")); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatalf("cross-owner Update = %v, want ErrNotFound", err)
	}
	if err := st.Delete(ctx, "owner-b", ref); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatalf("cross-owner Delete = %v, want ErrNotFound", err)
	}

	// Owner A can update and delete.
	if err := st.Update(ctx, "owner-a", ref, []byte("rotated-pass")); err != nil {
		t.Fatal(err)
	}
	got, err = st.Get(ctx, "owner-a", ref)
	if err != nil || !bytes.Equal(got, []byte("rotated-pass")) {
		t.Fatalf("after update: got %q, err %v", got, err)
	}
	if err := st.Delete(ctx, "owner-a", ref); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Get(ctx, "owner-a", ref); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatalf("after delete: err = %v, want ErrNotFound", err)
	}
}

func TestRotateKeyAndWrongKeyFails(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "secrets.db")
	k1 := randKey(t)
	k2 := randKey(t)

	st, err := secrets.Open(ctx, path, k1)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := st.Put(ctx, "owner-a", "smtp", "migadu-work", []byte("work-secret"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RotateKey(ctx, k2); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	// Reopening with old key must fail decryption.
	stOld, err := secrets.Open(ctx, path, k1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stOld.Get(ctx, "owner-a", ref); err == nil {
		t.Fatal("expected decryption failure with old key")
	}
	_ = stOld.Close()

	// Reopening with new key succeeds.
	stNew, err := secrets.Open(ctx, path, k2)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stNew.Close() }()
	got, err := stNew.Get(ctx, "owner-a", ref)
	if err != nil || string(got) != "work-secret" {
		t.Fatalf("reopened with k2: got %q, err %v", got, err)
	}
}

func TestKeyFromEnv(t *testing.T) {
	dir := t.TempDir()
	empty := func(string, string) string { return "" }

	if _, err := secrets.KeyFromEnv(empty, dir, true); !errors.Is(err, secrets.ErrInvalidKey) {
		t.Fatalf("prod without key: err = %v, want ErrInvalidKey", err)
	}

	devK1, err := secrets.KeyFromEnv(empty, dir, false)
	if err != nil || len(devK1) != 32 {
		t.Fatalf("dev key gen: len=%d err=%v", len(devK1), err)
	}
	devK2, err := secrets.KeyFromEnv(empty, dir, false)
	if err != nil || !bytes.Equal(devK1, devK2) {
		t.Fatalf("dev key should persist across restarts")
	}

	raw := randKey(t)
	if k, err := secrets.ParseKey(hex.EncodeToString(raw)); err != nil || !bytes.Equal(k, raw) {
		t.Fatalf("hex parse failed: %v", err)
	}
	if k, err := secrets.ParseKey(base64.StdEncoding.EncodeToString(raw)); err != nil || !bytes.Equal(k, raw) {
		t.Fatalf("base64 parse failed: %v", err)
	}
}
