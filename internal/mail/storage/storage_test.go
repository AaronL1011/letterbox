package storage_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"io"
	"testing"

	"github.com/aaronl1011/letterbox/internal/mail/storage"
)

func testKey(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	return k
}

func TestCacheResetPreservesDurableIntentSecretsAndBlobs(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	key := testKey(t)

	st, err := storage.Open(ctx, dir, key)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Write durable state: secret, blob, identity ledger, draft.
	secRef, err := st.Secrets.Put(ctx, "owner-1", "imap", "migadu-personal", []byte("pw-123"))
	if err != nil {
		t.Fatal(err)
	}
	blobHash, err := st.PutBlob(ctx, "owner-1", "message/rfc822", []byte("Raw EML payload"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordIdentity(ctx, "msg-1", "owner-1", "acc-personal", "<abc@example.org>", "INBOX", 42, 1001); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveDraft(ctx, storage.Draft{
		ID:          "draft-1",
		OwnerID:     "owner-1",
		AccountID:   "acc-personal",
		FromAddress: "airbnb@mail.aaronlewis.online",
		ToJSON:      `["host@example.org"]`,
		Subject:     "Re: Check-in details",
		BodyText:    "Thanks Claire, see you Friday!",
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Write rebuildable mail cache + verify FTS5 search + monotonic revision.
	rev, err := st.UpsertCachedMessage(ctx, storage.CachedMessage{
		LocalMsgID:            "msg-1",
		OwnerID:               "owner-1",
		AccountID:             "acc-personal",
		SenderName:            "Katoomba Cabin",
		SenderEmail:           "host@example.org",
		DeliveredTo:           "airbnb@mail.aaronlewis.online",
		AttributionConfidence: "verified_envelope",
		AreaID:                "personal",
		View:                  "inbox",
		Subject:               "Check-in details for Friday",
		Preview:               "The lockbox code is 4819",
		BodyText:              "Check-in is any time after 3 pm and the lockbox code is 4819.",
		SanitizedHTML:         "<p>Check-in is any time after 3 pm.</p>",
		RawBlobKey:            blobHash,
		Unread:                true,
		ReceivedAt:            "2026-04-18T10:00:00Z",
	})
	if err != nil || rev != 1 {
		t.Fatalf("UpsertCachedMessage rev=%d err=%v", rev, err)
	}

	found, err := st.ListMessages(ctx, "owner-1", "inbox", "all", "lockbox")
	if err != nil || len(found) != 1 || found[0].LocalMsgID != "msg-1" {
		t.Fatalf("FTS5 search failed: len=%d err=%v", len(found), err)
	}

	// Owner-2 sees nothing.
	other, err := st.ListMessages(ctx, "owner-2", "inbox", "all", "lockbox")
	if err != nil || len(other) != 0 {
		t.Fatalf("owner isolation violated: len=%d err=%v", len(other), err)
	}

	// 3. Wipe and rebuild mailcache.db.
	if err := st.ResetCache(ctx); err != nil {
		t.Fatal(err)
	}

	// Cache is empty and revision reset to 0.
	afterWipe, err := st.ListMessages(ctx, "owner-1", "inbox", "all", "")
	if err != nil || len(afterWipe) != 0 {
		t.Fatalf("expected empty cache after reset, got %d err=%v", len(afterWipe), err)
	}
	if curRev, err := st.CacheRevision(ctx, "owner-1"); err != nil || curRev != 0 {
		t.Fatalf("expected revision 0 after reset, got %d err=%v", curRev, err)
	}

	// 4. Close and reopen (simulating restart) and verify durable state survived 100%.
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := storage.Open(ctx, dir, key)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()

	draft, err := reopened.GetDraft(ctx, "owner-1", "draft-1")
	if err != nil || draft.FromAddress != "airbnb@mail.aaronlewis.online" {
		t.Fatalf("draft did not survive cache reset + restart: %+v err=%v", draft, err)
	}
	if _, err := reopened.GetDraft(ctx, "owner-2", "draft-1"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("cross-owner draft access = %v, want sql.ErrNoRows", err)
	}

	localID, err := reopened.LookupIdentity(ctx, "owner-1", "acc-personal", "INBOX", 42, 1001)
	if err != nil || localID != "msg-1" {
		t.Fatalf("identity ledger lost: localID=%q err=%v", localID, err)
	}

	pw, err := reopened.Secrets.Get(ctx, "owner-1", secRef)
	if err != nil || string(pw) != "pw-123" {
		t.Fatalf("secret lost: pw=%q err=%v", pw, err)
	}

	obj, err := reopened.OpenBlob(ctx, "owner-1", blobHash)
	if err != nil {
		t.Fatalf("blob lost: %v", err)
	}
	raw, _ := io.ReadAll(obj)
	_ = obj.Close()
	if string(raw) != "Raw EML payload" {
		t.Fatalf("blob content = %q, want Raw EML payload", raw)
	}
	if _, err := reopened.OpenBlob(ctx, "owner-2", blobHash); err == nil {
		t.Fatalf("expected cross-owner OpenBlob to fail")
	}
}
