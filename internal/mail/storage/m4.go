package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/blob"
	"github.com/aaronl1011/letterbox/internal/platform/db"
)

// GCReport summarizes a blob garbage-collection pass.
type GCReport struct {
	Scanned        int
	Referenced     int
	Deleted        int
	SkippedRecent  int
	ReclaimedBytes int64
}

// CollectGarbageBlobs removes unreferenced blobs in <dataDir>/blobs that are
// older than minAge. Live references are gathered from both mailcache.db
// (messages.raw_blob_key, attachments.blob_key) and durable.db
// (outbound_operations.mime_blob_key).
func (s *Store) CollectGarbageBlobs(ctx context.Context, minAge time.Duration) (GCReport, error) {
	var rep GCReport
	if err := s.reapFiles(ctx); err != nil {
		return rep, err
	}
	refs, err := s.referencedBlobKeys(ctx)
	if err != nil {
		return rep, err
	}
	rep.Referenced = len(refs)

	root := filepath.Join(s.dataDir, "blobs")
	if _, err := os.Stat(root); errors.Is(err, os.ErrNotExist) {
		return rep, nil
	}
	cutoff := time.Now().Add(-minAge)

	owners, err := os.ReadDir(root)
	if err != nil {
		return rep, fmt.Errorf("storage: gc read blobs root: %w", err)
	}
	for _, ownerEntry := range owners {
		if !ownerEntry.IsDir() {
			continue
		}
		ownerID := ownerEntry.Name()
		ownerDir := filepath.Join(root, ownerID)
		prefixes, err := os.ReadDir(ownerDir)
		if err != nil {
			continue
		}
		for _, prefEntry := range prefixes {
			if !prefEntry.IsDir() {
				continue
			}
			prefDir := filepath.Join(ownerDir, prefEntry.Name())
			files, err := os.ReadDir(prefDir)
			if err != nil {
				continue
			}
			for _, f := range files {
				if f.IsDir() {
					continue
				}
				name := f.Name()
				if strings.HasSuffix(name, ".type") || strings.HasPrefix(name, ".put-") {
					continue
				}
				if !blob.ValidHash(name) {
					continue
				}
				rep.Scanned++
				key := blob.Key(ownerID, name)
				if refs[key] {
					continue
				}
				info, err := f.Info()
				if err != nil {
					continue
				}
				if minAge > 0 && info.ModTime().After(cutoff) {
					rep.SkippedRecent++
					continue
				}
				if err := s.Blobs.Delete(ctx, key); err != nil {
					return rep, fmt.Errorf("storage: gc delete %s: %w", key, err)
				}
				rep.Deleted++
				rep.ReclaimedBytes += info.Size()
			}
			// Clean up empty prefix directories.
			if left, err := os.ReadDir(prefDir); err == nil && len(left) == 0 {
				_ = os.Remove(prefDir)
			}
		}
		if left, err := os.ReadDir(ownerDir); err == nil && len(left) == 0 {
			_ = os.Remove(ownerDir)
		}
	}
	return rep, nil
}

func (s *Store) referencedBlobKeys(ctx context.Context) (map[string]bool, error) {
	refs := map[string]bool{}
	add := func(ownerID, hash string) {
		hash = strings.TrimSpace(hash)
		if ownerID != "" && blob.ValidHash(hash) {
			refs[blob.Key(ownerID, hash)] = true
		}
	}

	// 1. Durable references (frozen outbound MIME waiting to send or append).
	if err := s.Durable.Read(ctx, func(q *sql.Tx) error {
		rows, err := q.QueryContext(ctx,
			`SELECT owner_id, mime_blob_key FROM outbound_operations WHERE mime_blob_key != '' UNION ALL SELECT owner_id,blob_key FROM editor_files`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var ownerID, hash string
			if err := rows.Scan(&ownerID, &hash); err != nil {
				return err
			}
			add(ownerID, hash)
		}
		return rows.Err()
	}); err != nil {
		return nil, fmt.Errorf("storage: gc scan durable refs: %w", err)
	}

	// 2. Cache references (raw .eml bodies + parsed attachments/CID images).
	cache := s.Cache()
	if cache != nil {
		if err := cache.Read(ctx, func(q *sql.Tx) error {
			rows, err := q.QueryContext(ctx,
				`SELECT owner_id, raw_blob_key FROM messages WHERE raw_blob_key != ''`)
			if err != nil {
				return err
			}
			for rows.Next() {
				var ownerID, hash string
				if err := rows.Scan(&ownerID, &hash); err != nil {
					_ = rows.Close()
					return err
				}
				add(ownerID, hash)
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if err := rows.Err(); err != nil {
				return err
			}

			attRows, err := q.QueryContext(ctx,
				`SELECT owner_id, blob_key FROM message_attachments WHERE blob_key != ''`)
			if err != nil {
				return err
			}
			defer func() { _ = attRows.Close() }()
			for attRows.Next() {
				var ownerID, hash string
				if err := attRows.Scan(&ownerID, &hash); err != nil {
					return err
				}
				add(ownerID, hash)
			}
			return attRows.Err()
		}); err != nil {
			return nil, fmt.Errorf("storage: gc scan cache refs: %w", err)
		}
	}
	return refs, nil
}

// PurgeAccountCache removes all synced mail cache rows belonging to accountID
// and advances the owner's cache revision.
func (s *Store) PurgeAccountCache(ctx context.Context, ownerID, accountID string) (uint64, error) {
	var rev uint64
	err := s.Cache().Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM message_attachments WHERE owner_id = ? AND local_msg_id IN (
				SELECT local_msg_id FROM messages WHERE owner_id = ? AND account_id = ?
			)`, ownerID, ownerID, accountID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM message_memberships WHERE owner_id = ? AND account_id = ?`,
			ownerID, accountID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM messages WHERE owner_id = ? AND account_id = ?`,
			ownerID, accountID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM alias_scans WHERE owner_id = ? AND account_id = ?`,
			ownerID, accountID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM mailboxes WHERE owner_id = ? AND account_id = ?`,
			ownerID, accountID); err != nil {
			return err
		}
		var err error
		rev, err = s.BumpCacheRevisionTx(ctx, tx, ownerID)
		return err
	})
	return rev, err
}

// DeleteAccount removes an account's durable rows, encrypted credential, cached
// mail, and immediately reclaims any unreferenced blobs. It never deletes mail
// on the upstream IMAP server.
func (s *Store) DeleteAccount(ctx context.Context, ownerID, accountID string) (GCReport, error) {
	var secretRef string
	if err := s.Durable.Read(ctx, func(q *sql.Tx) error {
		err := q.QueryRowContext(ctx,
			`SELECT secret_ref FROM accounts WHERE id = ? AND owner_id = ?`,
			accountID, ownerID).Scan(&secretRef)
		if errors.Is(err, sql.ErrNoRows) {
			return sql.ErrNoRows
		}
		return err
	}); err != nil {
		return GCReport{}, err
	}

	if err := s.Durable.Write(ctx, func(tx *sql.Tx) error {
		for _, stmt := range []string{
			`DELETE FROM recipient_history WHERE owner_id = ? AND account_id = ?`,
			`DELETE FROM alias_preferences WHERE owner_id = ? AND account_id = ?`,
			`DELETE FROM alias_returns WHERE owner_id = ? AND account_id = ?`,
			`DELETE FROM remote_mutations WHERE owner_id = ? AND account_id = ?`,
			`DELETE FROM outbound_operations WHERE owner_id = ? AND account_id = ?`,
			`DELETE FROM drafts WHERE owner_id = ? AND account_id = ?`,
			`DELETE FROM identity_ledger WHERE owner_id = ? AND account_id = ?`,
			`DELETE FROM address_rules WHERE owner_id = ? AND account_id = ?`,
			`DELETE FROM accounts WHERE owner_id = ? AND id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, stmt, ownerID, accountID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return GCReport{}, fmt.Errorf("storage: delete account durable rows: %w", err)
	}

	if secretRef != "" {
		_ = s.Secrets.Delete(ctx, ownerID, secretRef)
	}
	if _, err := s.PurgeAccountCache(ctx, ownerID, accountID); err != nil {
		return GCReport{}, fmt.Errorf("storage: purge account cache: %w", err)
	}
	return s.CollectGarbageBlobs(ctx, 0)
}

// BackupManifest records the files and SHA-256 digests in a Letterbox backup directory.
// Notice LETTERBOX_SECRET_KEY is intentionally NEVER included in backups.
type BackupManifest struct {
	Version   int               `json:"version"`
	CreatedAt string            `json:"created_at"`
	Files     map[string]string `json:"files"` // relative path -> sha256 hex
	BlobCount int               `json:"blob_count"`
	Note      string            `json:"note"`
}

// BackupTo creates a consistent hot backup of Letterbox's durable state inside
// destDir: durable.db, secrets.db, optional state.db (via SQLite VACUUM INTO),
// and blobs/. Rebuildable mailcache.db and dev-secret.key are intentionally
// excluded.
func (s *Store) BackupTo(ctx context.Context, destDir string) (BackupManifest, error) {
	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return BackupManifest{}, fmt.Errorf("backup: mkdir %s: %w", destDir, err)
	}
	manifest := BackupManifest{
		Version:   1,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
		Files:     map[string]string{},
		Note:      "mailcache.db is intentionally excluded (rebuildable). Keep LETTERBOX_SECRET_KEY backed up separately.",
	}

	// 1. Hot SQLite VACUUM INTO durable.db.
	durableDst := filepath.Join(destDir, "durable.db")
	_ = os.Remove(durableDst)
	if _, err := s.Durable.W.ExecContext(ctx, `VACUUM INTO ?`, durableDst); err != nil {
		return BackupManifest{}, fmt.Errorf("backup: vacuum durable.db: %w", err)
	}
	if sum, err := sha256File(durableDst); err != nil {
		return BackupManifest{}, err
	} else {
		manifest.Files["durable.db"] = sum
	}

	// 2. Hot SQLite VACUUM INTO secrets.db (ciphertext remains encrypted at rest).
	secretsDst := filepath.Join(destDir, "secrets.db")
	if err := s.Secrets.BackupTo(ctx, secretsDst); err != nil {
		return BackupManifest{}, fmt.Errorf("backup: vacuum secrets.db: %w", err)
	}
	if sum, err := sha256File(secretsDst); err != nil {
		return BackupManifest{}, err
	} else {
		manifest.Files["secrets.db"] = sum
	}

	// 3. Hot SQLite VACUUM INTO state.db (auth users/passkeys/sessions) if present.
	stateSrc := filepath.Join(s.dataDir, "state.db")
	if _, err := os.Stat(stateSrc); err == nil {
		stateDB, err := db.Open(stateSrc)
		if err != nil {
			return BackupManifest{}, fmt.Errorf("backup: open state.db: %w", err)
		}
		stateDst := filepath.Join(destDir, "state.db")
		_ = os.Remove(stateDst)
		_, vErr := stateDB.W.ExecContext(ctx, `VACUUM INTO ?`, stateDst)
		_ = stateDB.Close()
		if vErr != nil {
			return BackupManifest{}, fmt.Errorf("backup: vacuum state.db: %w", vErr)
		}
		if sum, err := sha256File(stateDst); err != nil {
			return BackupManifest{}, err
		} else {
			manifest.Files["state.db"] = sum
		}
	}

	// 4. Copy content-addressed blobs/.
	blobsSrc := filepath.Join(s.dataDir, "blobs")
	if _, err := os.Stat(blobsSrc); err == nil {
		err = filepath.WalkDir(blobsSrc, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				return nil
			}
			if strings.HasPrefix(d.Name(), ".put-") {
				return nil
			}
			rel, err := filepath.Rel(s.dataDir, p)
			if err != nil {
				return err
			}
			relSlash := filepath.ToSlash(rel)
			dst := filepath.Join(destDir, rel)
			if err := copyFile(p, dst, 0o600); err != nil {
				return err
			}
			sum, err := sha256File(dst)
			if err != nil {
				return err
			}
			manifest.Files[relSlash] = sum
			if !strings.HasSuffix(d.Name(), ".type") {
				manifest.BlobCount++
			}
			return nil
		})
		if err != nil {
			return BackupManifest{}, fmt.Errorf("backup: copy blobs: %w", err)
		}
	}

	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return BackupManifest{}, err
	}
	if err := os.WriteFile(filepath.Join(destDir, "manifest.json"), raw, 0o600); err != nil {
		return BackupManifest{}, fmt.Errorf("backup: write manifest: %w", err)
	}
	return manifest, nil
}

// RestoreFrom validates a backup directory's manifest + SHA-256 digests and
// restores durable.db, secrets.db, optional state.db, and blobs/ into dataDir.
// Any existing mailcache.db* in dataDir is cleared so the next startup rebuilds
// the cache cleanly without stale pointers.
func RestoreFrom(backupDir, dataDir string) error {
	raw, err := os.ReadFile(filepath.Join(backupDir, "manifest.json"))
	if err != nil {
		return fmt.Errorf("restore: read manifest: %w", err)
	}
	var m BackupManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("restore: parse manifest: %w", err)
	}
	if m.Version != 1 {
		return fmt.Errorf("restore: unsupported backup version %d", m.Version)
	}
	for _, req := range []string{"durable.db", "secrets.db"} {
		if m.Files[req] == "" {
			return fmt.Errorf("restore: manifest missing required file %s", req)
		}
	}

	// Verify every file checksum BEFORE modifying dataDir.
	for rel, wantSum := range m.Files {
		clean := filepath.Clean(filepath.FromSlash(rel))
		if strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
			return fmt.Errorf("restore: unsafe path %q in manifest", rel)
		}
		gotSum, err := sha256File(filepath.Join(backupDir, clean))
		if err != nil {
			return fmt.Errorf("restore: check %s: %w", rel, err)
		}
		if gotSum != wantSum {
			return fmt.Errorf("restore: checksum mismatch for %s (got %s, want %s)", rel, gotSum, wantSum)
		}
	}

	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return fmt.Errorf("restore: mkdir %s: %w", dataDir, err)
	}
	// Clear WAL/SHM sidecars and rebuildable mailcache.db.
	for _, base := range []string{"durable.db", "secrets.db", "state.db", "mailcache.db"} {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			_ = os.Remove(filepath.Join(dataDir, base+suffix))
		}
	}
	_ = os.RemoveAll(filepath.Join(dataDir, "blobs"))

	for rel := range m.Files {
		clean := filepath.Clean(filepath.FromSlash(rel))
		if err := copyFile(filepath.Join(backupDir, clean), filepath.Join(dataDir, clean), 0o600); err != nil {
			return fmt.Errorf("restore: copy %s: %w", rel, err)
		}
	}
	return nil
}

func sha256File(p string) (string, error) {
	f, err := os.Open(p) //nolint:gosec // controlled internal backup paths
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyFile(src, dst string, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	in, err := os.Open(src) //nolint:gosec // controlled internal backup paths
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm) //nolint:gosec
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
