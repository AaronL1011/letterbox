// Package secrets stores encrypted credentials (IMAP/SMTP passwords, provider
// identity tokens) in a dedicated mutable SQLite file outside both the replayable
// event log and the rebuildable mail cache.
//
// Events and database tables reference secrets only by opaque secret_ref IDs.
// Ciphertext is encrypted with AES-256-GCM using a 32-byte key supplied outside
// the database (LETTERBOX_SECRET_KEY), with owner_id and secret_ref bound as
// Additional Authenticated Data (AAD) so ciphertext cannot be transplanted across
// owners or records.
package secrets

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/db"
	"github.com/aaronl1011/letterbox/internal/platform/id"
)

// EnvKey is the environment variable carrying the 32-byte master encryption key
// (encoded as 64 hex characters or standard/raw base64).
const EnvKey = "LETTERBOX_SECRET_KEY"

var (
	// ErrNotFound is returned when a secret_ref does not exist or belongs to another owner.
	ErrNotFound = errors.New("secrets: not found")
	// ErrInvalidKey is returned when the master key is missing or not 32 bytes.
	ErrInvalidKey = errors.New("secrets: master key must be 32 bytes")
)

// Store encrypts and persists credentials in its own SQLite database.
type Store struct {
	db *db.DB

	mu   sync.RWMutex
	aead cipher.AEAD
}

// KeyFromEnv loads the 32-byte master key from LETTERBOX_SECRET_KEY.
// In production (prod == true), a missing or malformed key fails immediately.
// In dev/test, an unset key is generated once and persisted at <dataDir>/dev-secret.key (0600).
func KeyFromEnv(get func(key, def string) string, dataDir string, prod bool) ([]byte, error) {
	raw := strings.TrimSpace(get(EnvKey, ""))
	if raw != "" {
		return ParseKey(raw)
	}
	if prod {
		return nil, fmt.Errorf("%w: %s is required in production", ErrInvalidKey, EnvKey)
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("secrets: mkdir data dir: %w", err)
	}
	keyPath := filepath.Join(dataDir, "dev-secret.key")
	if b, err := os.ReadFile(keyPath); err == nil {
		return ParseKey(strings.TrimSpace(string(b)))
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("secrets: read dev key: %w", err)
	}
	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, fmt.Errorf("secrets: generate dev key: %w", err)
	}
	if err := os.WriteFile(keyPath, []byte(hex.EncodeToString(key)+"\n"), 0o600); err != nil {
		return nil, fmt.Errorf("secrets: write dev key: %w", err)
	}
	return key, nil
}

// ParseKey decodes a 32-byte key from hex (64 chars) or base64 (std or raw).
func ParseKey(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if len(s) == 64 {
		if b, err := hex.DecodeString(s); err == nil && len(b) == 32 {
			return b, nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil && len(b) == 32 {
			return b, nil
		}
	}
	return nil, ErrInvalidKey
}

// Open opens or initializes the encrypted secret store at file.
func Open(ctx context.Context, file string, key []byte) (*Store, error) {
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return nil, fmt.Errorf("secrets: mkdir: %w", err)
	}
	// Pre-create with 0600 so SQLite does not create a world-readable file.
	if f, err := os.OpenFile(file, os.O_CREATE|os.O_RDWR, 0o600); err == nil {
		_ = f.Close()
	}
	database, err := db.Open(file)
	if err != nil {
		return nil, fmt.Errorf("secrets: open db: %w", err)
	}
	if _, err := database.W.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS secrets (
		ref         TEXT PRIMARY KEY,
		owner_id    TEXT NOT NULL,
		kind        TEXT NOT NULL,
		label       TEXT NOT NULL,
		nonce       BLOB NOT NULL,
		ciphertext  BLOB NOT NULL,
		created_at  TEXT NOT NULL,
		updated_at  TEXT NOT NULL
	) STRICT;
	CREATE INDEX IF NOT EXISTS idx_secrets_owner ON secrets(owner_id);`); err != nil {
		_ = database.Close()
		return nil, fmt.Errorf("secrets: init schema: %w", err)
	}
	return &Store{db: database, aead: aead}, nil
}

// Close closes the underlying SQLite pools.
func (s *Store) Close() error { return s.db.Close() }

// BackupTo writes a consistent hot snapshot of secrets.db to dstPath using
// SQLite VACUUM INTO. Ciphertext stays encrypted under the master key; the key
// itself is never written into the backup.
func (s *Store) BackupTo(ctx context.Context, dstPath string) error {
	_ = os.Remove(dstPath)
	_, err := s.db.W.ExecContext(ctx, `VACUUM INTO ?`, dstPath)
	return err
}

// Put encrypts plaintext and stores it under a freshly generated secret_ref.
func (s *Store) Put(ctx context.Context, ownerID, kind, label string, plaintext []byte) (string, error) {
	if ownerID == "" {
		return "", errors.New("secrets: owner_id is required")
	}
	ref := "sec_" + id.New().String()
	s.mu.RLock()
	aead := s.aead
	s.mu.RUnlock()

	nonce, ct, err := seal(aead, ownerID, ref, plaintext)
	if err != nil {
		return "", err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	err = s.db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO secrets (ref, owner_id, kind, label, nonce, ciphertext, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			ref, ownerID, kind, label, nonce, ct, now, now)
		return err
	})
	if err != nil {
		return "", fmt.Errorf("secrets: put: %w", err)
	}
	return ref, nil
}

// Update replaces the encrypted payload of an existing secret_ref owned by ownerID.
func (s *Store) Update(ctx context.Context, ownerID, ref string, plaintext []byte) error {
	s.mu.RLock()
	aead := s.aead
	s.mu.RUnlock()

	nonce, ct, err := seal(aead, ownerID, ref, plaintext)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return s.db.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE secrets SET nonce = ?, ciphertext = ?, updated_at = ? WHERE ref = ? AND owner_id = ?`,
			nonce, ct, now, ref, ownerID)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// Get decrypts and returns the plaintext for ref, verifying ownerID ownership and AAD.
func (s *Store) Get(ctx context.Context, ownerID, ref string) ([]byte, error) {
	if ownerID == "" || ref == "" {
		return nil, ErrNotFound
	}
	var nonce, ct []byte
	err := s.db.Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx,
			`SELECT nonce, ciphertext FROM secrets WHERE ref = ? AND owner_id = ?`,
			ref, ownerID).Scan(&nonce, &ct)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("secrets: get: %w", err)
	}
	s.mu.RLock()
	aead := s.aead
	s.mu.RUnlock()

	pt, err := aead.Open(nil, nonce, ct, aad(ownerID, ref))
	if err != nil {
		return nil, fmt.Errorf("secrets: decrypt %s: %w", ref, err)
	}
	return pt, nil
}

// Delete removes ref for ownerID. Returns ErrNotFound if absent or owned by someone else.
func (s *Store) Delete(ctx context.Context, ownerID, ref string) error {
	return s.db.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM secrets WHERE ref = ? AND owner_id = ?`, ref, ownerID)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// RotateKey atomically re-encrypts all stored secrets under newKey.
func (s *Store) RotateKey(ctx context.Context, newKey []byte) error {
	nextAEAD, err := newAEAD(newKey)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	oldAEAD := s.aead

	now := time.Now().UTC().Format(time.RFC3339Nano)
	err = s.db.Write(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT ref, owner_id, nonce, ciphertext FROM secrets`)
		if err != nil {
			return err
		}
		type item struct {
			ref, ownerID string
			nonce, ct    []byte
		}
		var all []item
		for rows.Next() {
			var it item
			if err := rows.Scan(&it.ref, &it.ownerID, &it.nonce, &it.ct); err != nil {
				_ = rows.Close()
				return err
			}
			all = append(all, it)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, it := range all {
			pt, err := oldAEAD.Open(nil, it.nonce, it.ct, aad(it.ownerID, it.ref))
			if err != nil {
				return fmt.Errorf("decrypt %s during rotation: %w", it.ref, err)
			}
			nonce, ct, err := seal(nextAEAD, it.ownerID, it.ref, pt)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE secrets SET nonce = ?, ciphertext = ?, updated_at = ? WHERE ref = ?`,
				nonce, ct, now, it.ref); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("secrets: rotate: %w", err)
	}
	s.aead = nextAEAD
	return nil
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, ErrInvalidKey
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func seal(aead cipher.AEAD, ownerID, ref string, plaintext []byte) ([]byte, []byte, error) {
	nonce := make([]byte, aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, nil, fmt.Errorf("secrets: nonce: %w", err)
	}
	ct := aead.Seal(nil, nonce, plaintext, aad(ownerID, ref))
	return nonce, ct, nil
}

func aad(ownerID, ref string) []byte { return []byte(ownerID + "\x00" + ref) }
