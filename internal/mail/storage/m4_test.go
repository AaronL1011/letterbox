package storage_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/aaronl1011/letterbox/internal/mail/storage"
)

func TestM4BackupWipeRestoreAndBlobGC(t *testing.T) {
	ctx := context.Background()
	key := testKey(t)
	dataDir := t.TempDir()
	backupDir := filepath.Join(t.TempDir(), "backup-snap")

	st, err := storage.Open(ctx, dataDir, key)
	if err != nil {
		t.Fatal(err)
	}

	const owner = "owner-1"
	now := time.Now().UTC().Format(time.RFC3339)

	// Seed 2 accounts + secrets + rules + sender decision + workflow override + draft + outbound op + blobs.
	sec1, err := st.Secrets.Put(ctx, owner, "account", "mail@", []byte("migadu-secret-1"))
	if err != nil {
		t.Fatal(err)
	}
	sec2, err := st.Secrets.Put(ctx, owner, "account", "work@", []byte("migadu-secret-2"))
	if err != nil {
		t.Fatal(err)
	}

	if err := st.Durable.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO areas (id, owner_id, name, sort_order, created_at, updated_at) VALUES
				('a-pers', ?, 'Personal', 0, ?, ?),
				('a-work', ?, 'Work', 1, ?, ?)`, owner, now, now, owner, now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO accounts (id, owner_id, name, primary_email, username, imap_host, imap_port, imap_tls, smtp_host, smtp_port, smtp_tls, secret_ref, status, created_at, updated_at) VALUES
				('acc-1', ?, 'Personal', 'mail@aaronlewis.online', 'mail@aaronlewis.online', 'imap.migadu.com', 993, 'tls', 'smtp.migadu.com', 465, 'tls', ?, 'active', ?, ?),
				('acc-2', ?, 'Work', 'work@aaronlewis.online', 'work@aaronlewis.online', 'imap.migadu.com', 993, 'tls', 'smtp.migadu.com', 465, 'tls', ?, 'active', ?, ?)`,
			owner, sec1, now, now, owner, sec2, now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO address_rules (id, owner_id, account_id, match_kind, pattern, is_override, friendly_name, area_id, default_destination, suppress_inbox, screen_new_senders, send_policy, created_at, updated_at) VALUES
				('r-1', ?, 'acc-1', 'exact', 'mail@aaronlewis.online', 0, 'Personal', 'a-pers', 'inbox', 0, 1, 'via_mailbox', ?, ?),
				('r-2', ?, 'acc-1', 'exact', 'noisy@mail.aaronlewis.online', 1, 'Noisy', 'a-pers', 'archive', 1, 0, 'disabled', ?, ?)`,
			owner, now, now, owner, now, now); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Sender decision, Later deferral, Draft, Outbound op + live & orphaned blobs.
	if err := st.UpsertSenderDecision(ctx, owner, "mail@aaronlewis.online", "nina@example.org", "inbox"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetLaterOverride(ctx, owner, "msg-later", time.Now().UTC().Add(2*time.Hour).Format(time.RFC3339), "Tomorrow morning"); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveDraft(ctx, storage.Draft{
		ID: "dr-1", OwnerID: owner, AccountID: "acc-1", FromAddress: "mail@aaronlewis.online",
		ToJSON: `["nina@example.org"]`, Subject: "Weekend plans", BodyText: "Bring coffee!",
	}); err != nil {
		t.Fatal(err)
	}

	liveRawHash, err := st.PutBlob(ctx, owner, "message/rfc822", []byte("Subject: Live raw mail\r\n\r\nHello"))
	if err != nil {
		t.Fatal(err)
	}
	liveAttHash, err := st.PutBlob(ctx, owner, "application/pdf", []byte("%PDF-1.7 live attachment"))
	if err != nil {
		t.Fatal(err)
	}
	liveOutHash, err := st.PutBlob(ctx, owner, "message/rfc822", []byte("Subject: Frozen outbound\r\n\r\nSending"))
	if err != nil {
		t.Fatal(err)
	}
	orphanHash, err := st.PutBlob(ctx, owner, "application/octet-stream", []byte("orphaned unreferenced bytes"))
	if err != nil {
		t.Fatal(err)
	}

	if err := st.EnqueueOutbound(ctx, storage.OutboundOp{
		ID: "out-1", OwnerID: owner, AccountID: "acc-1", FromAddress: "mail@aaronlewis.online",
		RcptJSON: `["nina@example.org"]`, ToDisplay: "nina@example.org", Subject: "Frozen outbound",
		MimeBlobKey: liveOutHash, SendAfter: time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339), Status: "queued", SentAppendState: "pending",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertCachedMessage(ctx, storage.CachedMessage{
		LocalMsgID: "msg-1", OwnerID: owner, AccountID: "acc-1", ConversationID: "c1",
		SenderName: "Nina", SenderEmail: "nina@example.org", DeliveredTo: "mail@aaronlewis.online",
		AreaID: "a-pers", View: "inbox", Subject: "Live raw mail", BodyText: "Hello",
		RawBlobKey: liveRawHash, ReceivedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Cache().Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO message_attachments (id, owner_id, local_msg_id, filename, content_type, size_bytes, content_id, is_inline, blob_key)
			VALUES ('att-1', ?, 'msg-1', 'doc.pdf', 'application/pdf', 24, '', 0, ?)`, owner, liveAttHash)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Blob GC with minAge = 15m skips freshly created orphan.
	repSkip, err := st.CollectGarbageBlobs(ctx, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if repSkip.Deleted != 0 || repSkip.SkippedRecent != 1 || repSkip.Referenced != 3 {
		t.Fatalf("unexpected minAge GC report: %+v", repSkip)
	}

	// 2. Blob GC with minAge = 0 deletes ONLY the orphan and keeps all 3 live blobs!
	repNow, err := st.CollectGarbageBlobs(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if repNow.Deleted != 1 || repNow.ReclaimedBytes != int64(len("orphaned unreferenced bytes")) {
		t.Fatalf("unexpected immediate GC report: %+v", repNow)
	}
	if _, err := st.OpenBlob(ctx, owner, orphanHash); err == nil {
		t.Fatal("expected orphan blob to be deleted")
	}
	for _, h := range []string{liveRawHash, liveAttHash, liveOutHash} {
		obj, err := st.OpenBlob(ctx, owner, h)
		if err != nil {
			t.Fatalf("expected live blob %s to survive GC: %v", h, err)
		}
		_ = obj.Close()
	}

	// 3. Hot backup -> manifest excludes mailcache.db & dev-secret.key.
	manifest, err := st.BackupTo(ctx, backupDir)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.BlobCount != 3 || manifest.Files["durable.db"] == "" || manifest.Files["secrets.db"] == "" {
		t.Fatalf("unexpected manifest: %+v", manifest)
	}
	if _, hasCache := manifest.Files["mailcache.db"]; hasCache {
		t.Fatal("mailcache.db must not be included in backup")
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// 4. Tampered backup must be rejected BEFORE touching destination dir.
	badBackup := filepath.Join(t.TempDir(), "bad")
	if err := os.MkdirAll(badBackup, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badBackup, "manifest.json"),
		[]byte(`{"version":1,"files":{"durable.db":"0000","secrets.db":"0000"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badBackup, "durable.db"), []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badBackup, "secrets.db"), []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := storage.RestoreFrom(badBackup, dataDir); err == nil {
		t.Fatal("expected RestoreFrom to reject checksum mismatch")
	}

	// 5. Wipe dataDir completely, restore from backupDir, reopen with same key -> zero lost state!
	if err := os.RemoveAll(dataDir); err != nil {
		t.Fatal(err)
	}
	if err := storage.RestoreFrom(backupDir, dataDir); err != nil {
		t.Fatal(err)
	}
	restored, err := storage.Open(ctx, dataDir, key)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restored.Close() }()

	if pt, err := restored.Secrets.Get(ctx, owner, sec1); err != nil || string(pt) != "migadu-secret-1" {
		t.Fatalf("restored sec1 mismatch: %q err=%v", string(pt), err)
	}
	if pt, err := restored.Secrets.Get(ctx, owner, sec2); err != nil || string(pt) != "migadu-secret-2" {
		t.Fatalf("restored sec2 mismatch: %q err=%v", string(pt), err)
	}
	dr, err := restored.GetDraft(ctx, owner, "dr-1")
	if err != nil || dr.Subject != "Weekend plans" || dr.BodyText != "Bring coffee!" {
		t.Fatalf("restored draft mismatch: %+v err=%v", dr, err)
	}
	wo, ok, err := restored.GetWorkflowOverride(ctx, owner, "msg-later")
	if err != nil || !ok || wo.DeferLabel != "Tomorrow morning" {
		t.Fatalf("restored workflow override mismatch: %+v ok=%v err=%v", wo, ok, err)
	}
	sd, ok, err := restored.GetSenderDecision(ctx, owner, "mail@aaronlewis.online", "nina@example.org")
	if err != nil || !ok || sd.Destination != "inbox" {
		t.Fatalf("restored sender decision mismatch: %+v ok=%v err=%v", sd, ok, err)
	}
	outOp, err := restored.GetOutbound(ctx, owner, "out-1")
	if err != nil || outOp.MimeBlobKey != liveOutHash {
		t.Fatalf("restored outbound mismatch: %+v err=%v", outOp, err)
	}
	if obj, err := restored.OpenBlob(ctx, owner, liveOutHash); err != nil {
		t.Fatalf("restored blob missing: %v", err)
	} else {
		_ = obj.Close()
	}

	// 6. DeleteAccount cleans account durable rows, secrets, cache, and reclaims blobs!
	if _, err := restored.DeleteAccount(ctx, owner, "acc-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := restored.Secrets.Get(ctx, owner, sec1); err == nil {
		t.Fatal("expected sec1 to be deleted with acc-1")
	}
	if _, err := restored.Secrets.Get(ctx, owner, sec2); err != nil {
		t.Fatalf("expected sec2 for acc-2 to remain intact: %v", err)
	}
	if _, err := restored.OpenBlob(ctx, owner, liveOutHash); err == nil {
		t.Fatal("expected acc-1 outbound blob to be reclaimed after DeleteAccount")
	}
}

func TestM4SQLiteAndMemoryFootprint(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := storage.Open(ctx, dataDir, testKey(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	const owner = "owner-prof"
	const totalMsgs = 2000
	base := time.Date(2026, 4, 18, 12, 0, 0, 0, time.UTC)

	seedStart := time.Now()
	if err := st.Cache().Write(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO messages (
				local_msg_id, owner_id, account_id, conversation_id, rfc_message_id,
				sender_name, sender_email, delivered_to, attribution_confidence,
				area_id, view, subject, preview, body_text, sanitized_html,
				unread, is_sent, received_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'verified_envelope', ?, ?, ?, ?, ?, ?, ?, 0, ?)`)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		for i := range totalMsgs {
			acct := "acc-1"
			area := "personal"
			view := "inbox"
			if i%2 == 1 {
				acct = "acc-2"
				area = "work"
			}
			if i%5 == 0 {
				view = "reading"
			} else if i%7 == 0 {
				view = "receipts"
			} else if i%3 == 0 {
				view = "archive"
			}
			subj := fmt.Sprintf("Project update #%04d — quarterly architecture notes", i)
			if i == 1337 {
				subj = "Katoomba cabin lockbox confirmation"
			}
			body := fmt.Sprintf("Hello Aaron, here are the detailed notes for item %d across our mailboxes.", i)
			if _, err := stmt.ExecContext(ctx,
				fmt.Sprintf("msg-%04d", i), owner, acct, fmt.Sprintf("conv-%04d", i),
				fmt.Sprintf("<m%d@example.org>", i), "Sender Person", "sender@example.org",
				"mail@aaronlewis.online", area, view, subj, body[:50], body, "<p>"+body+"</p>",
				i%4 == 0, base.Add(-time.Duration(i)*time.Minute).Format(time.RFC3339),
			); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	seedDur := time.Since(seedStart)

	listStart := time.Now()
	inboxMsgs, err := st.ListMessages(ctx, owner, "inbox", "all", "")
	listDur := time.Since(listStart)
	if err != nil || len(inboxMsgs) == 0 {
		t.Fatalf("list failed: len=%d err=%v", len(inboxMsgs), err)
	}

	searchStart := time.Now()
	hits, err := st.ListMessages(ctx, owner, "inbox", "all", "Katoomba lockbox")
	searchDur := time.Since(searchStart)
	if err != nil || len(hits) != 1 || hits[0].LocalMsgID != "msg-1337" {
		t.Fatalf("FTS5 search failed: hits=%d err=%v", len(hits), err)
	}

	_, _ = st.Cache().W.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	cacheInfo, _ := os.Stat(filepath.Join(dataDir, "mailcache.db"))
	durableInfo, _ := os.Stat(filepath.Join(dataDir, "durable.db"))

	t.Logf("PROFILE (2,000 msgs across 2 accounts): seed=%v list_inbox=%v fts5_search=%v mailcache=%dKB durable=%dKB heap_alloc=%.2fMB",
		seedDur.Round(time.Millisecond),
		listDur.Round(time.Microsecond),
		searchDur.Round(time.Microsecond),
		cacheInfo.Size()/1024,
		durableInfo.Size()/1024,
		float64(ms.HeapAlloc)/(1024*1024),
	)
	if searchDur > 250*time.Millisecond {
		t.Fatalf("FTS5 search too slow: %v", searchDur)
	}
}
