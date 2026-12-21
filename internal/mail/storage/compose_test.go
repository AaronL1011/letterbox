package storage_test

import (
	"context"
	"errors"
	"testing"

	"github.com/aaronl1011/letterbox/internal/mail/storage"
)

func TestDraftRevisionsRejectStaleAndClosedSaves(t *testing.T) {
	ctx := context.Background()
	st, err := storage.Open(ctx, t.TempDir(), testKey(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	d := storage.Draft{ID: "d1", OwnerID: "o1", Subject: "Hi", Editor: storage.Editor{Mode: "new", To: "unfinished@"}}
	if err := st.SaveDraft(ctx, d); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetDraft(ctx, "o1", "d1")
	if err != nil || got.Revision != 1 || got.Editor.To != "unfinished@" {
		t.Fatalf("saved draft = %+v, %v", got, err)
	}

	// Two tabs both hold revision 1; the second write must not overwrite the first.
	d.Revision, d.BodyText = 1, "tab A"
	if err := st.SaveDraft(ctx, d); err != nil {
		t.Fatal(err)
	}
	d.BodyText = "tab B"
	if err := st.SaveDraft(ctx, d); !errors.Is(err, storage.ErrDraftConflict) {
		t.Fatalf("stale save err = %v, want conflict", err)
	}
	if got, _ := st.GetDraft(ctx, "o1", "d1"); got.BodyText != "tab A" {
		t.Fatalf("stale save overwrote body: %q", got.BodyText)
	}

	// Another owner cannot claim the same draft ID.
	other := d
	other.OwnerID, other.Revision = "o2", 0
	if err := st.SaveDraft(ctx, other); !errors.Is(err, storage.ErrDraftConflict) {
		t.Fatalf("cross-owner save err = %v", err)
	}

	stale := int64(1)
	if err := st.DiscardDraft(ctx, "o1", "d1", &stale); !errors.Is(err, storage.ErrDraftConflict) {
		t.Fatalf("stale discard err = %v", err)
	}
	current := int64(2)
	if err := st.DiscardDraft(ctx, "o1", "d1", &current); err != nil {
		t.Fatal(err)
	}
	// A late autosave from the closed editor must not resurrect the draft.
	d.Revision = 2
	if err := st.SaveDraft(ctx, d); !errors.Is(err, storage.ErrDraftConflict) {
		t.Fatalf("late save after discard err = %v", err)
	}
	if _, err := st.GetDraft(ctx, "o1", "d1"); err == nil {
		t.Fatal("discarded draft came back")
	}
}

func TestSyncedSentContactsSurviveCacheReset(t *testing.T) {
	ctx := t.Context()
	st, err := storage.Open(ctx, t.TempDir(), testKey(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	for _, msg := range []storage.CachedMessage{
		{LocalMsgID: "1", OwnerID: "a", AccountID: "one", IsSent: true, View: "sent", ToHeader: `"Santos, Inés" <Team@Example.ORG>`, CcHeader: "Lee <club@example.net>", ReceivedAt: "2026-01-01T09:00:00Z"},
		{LocalMsgID: "2", OwnerID: "a", AccountID: "one", IsSent: true, View: "sent", ToHeader: "team@example.org", ReceivedAt: "2026-02-01T09:00:00Z"},
		{LocalMsgID: "3", OwnerID: "a", AccountID: "one", View: "inbox", SenderName: "Another name", SenderEmail: "team@example.org", ToHeader: "Unauthorised <other@example.net>"},
		{LocalMsgID: "4", OwnerID: "b", AccountID: "two", IsSent: true, View: "sent", ToHeader: "Someone <foreign@example.org>"},
	} {
		if _, err := st.UpsertCachedMessage(ctx, msg); err != nil {
			t.Fatal(err)
		}
	}
	check := func(token string, want ...string) {
		t.Helper()
		matches, err := st.Suggest(ctx, "a", token)
		if err != nil || len(matches) != len(want) {
			t.Fatalf("%q: %+v, %v", token, matches, err)
		}
		for i, m := range matches {
			if m.Email != want[i] || (m.Email == "team@example.org" && m.Name != "Santos, Inés") {
				t.Fatalf("%q: %+v", token, matches)
			}
		}
	}
	check("", "team@example.org", "club@example.net")
	check("example", "team@example.org", "club@example.net")
	check("foreign")
	check("other@")
	if err := st.ResetCache(ctx); err != nil {
		t.Fatal(err)
	}
	check("INÉS", "team@example.org")
	check("Lee", "club@example.net")
}

func TestStagedFilesArePinnedByDrafts(t *testing.T) {
	ctx := context.Background()
	st, err := storage.Open(ctx, t.TempDir(), testKey(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	key, err := st.PutBlob(ctx, "o1", "application/pdf", []byte("%PDF-1.4"))
	if err != nil {
		t.Fatal(err)
	}
	f, err := st.StageFile(ctx, "o1", storage.AttachmentMeta{Filename: "a.pdf", ContentType: "application/pdf", SizeBytes: 8, BlobKey: key})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.EditorFile(ctx, "o2", f.ID); err == nil {
		t.Fatal("another owner read a staged file")
	}
	forged := f
	forged.BlobKey = "someone-else"
	if err := st.SaveDraft(ctx, storage.Draft{ID: "d1", OwnerID: "o1", Editor: storage.Editor{Files: []storage.AttachmentMeta{forged}}}); err == nil {
		t.Fatal("draft accepted a forged blob key")
	}
	if err := st.SaveDraft(ctx, storage.Draft{ID: "d1", OwnerID: "o1", Editor: storage.Editor{Files: []storage.AttachmentMeta{f}}}); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetDraft(ctx, "o1", "d1")
	if err != nil || len(got.Editor.Files) != 1 || got.Editor.Files[0].BlobKey != key {
		t.Fatalf("draft files = %+v, %v", got.Editor.Files, err)
	}
	if err := st.DiscardDraft(ctx, "o1", got.ID, &got.Revision); err != nil {
		t.Fatal(err)
	}
	if report, err := st.CollectGarbageBlobs(ctx, 0); err != nil || report.Deleted != 1 {
		t.Fatalf("discarded attachment still pinned: %+v %v", report, err)
	}
}

func TestNotNowLeavesSiblingAndFutureMailForReview(t *testing.T) {
	ctx := t.Context()
	st, err := storage.Open(ctx, t.TempDir(), testKey(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	msg := storage.CachedMessage{OwnerID: "owner", AccountID: "acct", View: "screening", DeliveredTo: "orders@me.example", SenderEmail: "lee@example.org", SenderName: "Lee"}
	for _, id := range []string{"first", "second"} {
		msg.LocalMsgID = id
		if _, err := st.UpsertCachedMessage(ctx, msg); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := st.ResolveScreeningDecision(ctx, msg.OwnerID, "first", "once"); err != nil {
		t.Fatal(err)
	}
	first, err := st.GetMessage(ctx, msg.OwnerID, "first")
	if err != nil || first.View != "archive" || first.SenderReviewState != "dismissed" {
		t.Fatalf("dismissed: %+v %v", first, err)
	}
	if _, found, err := st.GetSenderDecision(ctx, msg.OwnerID, msg.DeliveredTo, msg.SenderEmail); err != nil || found {
		t.Fatalf("saved sender rule: %v %v", found, err)
	}
	if pending, err := st.ListScreeningMessages(ctx, msg.OwnerID, "all"); err != nil || len(pending) != 1 || pending[0].LocalMsgID != "second" {
		t.Fatalf("pending siblings: %+v %v", pending, err)
	}
	if _, _, err := st.UndoScreeningDecision(ctx, msg.OwnerID, "first"); err != nil {
		t.Fatal(err)
	}
	if pending, err := st.ListScreeningMessages(ctx, msg.OwnerID, "all"); err != nil || len(pending) != 2 {
		t.Fatalf("pending after undo: %+v %v", pending, err)
	}
}
