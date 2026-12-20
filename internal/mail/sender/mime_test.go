package sender_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/aaronl1011/letterbox/internal/mail/mimeparse"
	"github.com/aaronl1011/letterbox/internal/mail/sender"
	"github.com/aaronl1011/letterbox/internal/mail/storage"
)

func TestBuildMIMEAttachmentsRoundTripWithoutBcc(t *testing.T) {
	pdf := bytes.Repeat([]byte("%PDF-1.4 line\n"), 200)
	raw, err := sender.BuildMIME(sender.OutgoingMessage{
		From:     "travel@example.com",
		Bcc:      []string{"hidden@example.org"},
		Subject:  "Fwd: Estimate",
		BodyText: "See attached.\nThanks",
		Files:    []sender.File{{Name: "estimate.pdf", Type: "application/pdf", Data: pdf}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("hidden@example.org")) {
		t.Fatal("Bcc recipient leaked into MIME")
	}
	for _, line := range strings.Split(string(raw), "\r\n") {
		if len(line) > 998 {
			t.Fatalf("line too long: %d", len(line))
		}
	}
	p, err := mimeparse.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p.TextBody, "See attached.") || len(p.Attachments) != 1 {
		t.Fatalf("round trip: body=%q attachments=%d", p.TextBody, len(p.Attachments))
	}
	a := p.Attachments[0]
	if a.Filename != "estimate.pdf" || a.ContentType != "application/pdf" || !bytes.Equal(a.Data, pdf) || a.IsInline {
		t.Fatalf("attachment = %s %s inline=%v equal=%v", a.Filename, a.ContentType, a.IsInline, bytes.Equal(a.Data, pdf))
	}
}

func TestForwardSurvivesGCUndoAndResend(t *testing.T) {
	ctx := t.Context()
	st, _, _, mgr, tr, owner, acct := setupSenderHarness(t)
	mgr.SetTransport(tr, 0)
	pdf := []byte("%PDF-1.4 original file")
	key, err := st.PutBlob(ctx, owner, "application/pdf", pdf)
	if err != nil {
		t.Fatal(err)
	}
	file, err := st.StageFile(ctx, owner, storage.AttachmentMeta{Filename: "résumé.pdf", ContentType: "application/pdf", BlobKey: key, SizeBytes: int64(len(pdf))})
	if err != nil {
		t.Fatal(err)
	}
	d := storage.Draft{ID: "forward", OwnerID: owner, Editor: storage.Editor{Mode: "forward", Source: "original", Files: []storage.AttachmentMeta{file}, Bcc: "someone@example.org", Signature: "Regards", Quote: "Forwarded message"}}
	if err := st.SaveDraft(ctx, d); err != nil {
		t.Fatal(err)
	}
	if err := st.ResetCache(ctx); err != nil {
		t.Fatal(err)
	}
	in := sender.SendInput{FromAddress: acct.PrimaryEmail, DraftID: d.ID, BodyText: "latest edits", Editor: d.Editor, BccRaw: d.Editor.Bcc, ExpectedRevision: &d.Revision}
	if _, err := mgr.QueueSend(ctx, owner, in); !errors.Is(err, storage.ErrDraftConflict) {
		t.Fatalf("stale send: %v", err)
	}
	d.Revision = 1
	op, err := mgr.QueueSend(ctx, owner, in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.QueueSend(ctx, owner, in); !errors.Is(err, storage.ErrDraftConflict) {
		t.Fatalf("duplicate send: %v", err)
	}
	if err := st.SaveDraft(ctx, d); !errors.Is(err, storage.ErrDraftConflict) {
		t.Fatalf("late save: %v", err)
	}
	if _, err := st.CollectGarbageBlobs(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := mgr.Cancel(ctx, owner, op.ID); err != nil || !ok {
		t.Fatalf("cancel: %v", err)
	}
	restored, err := st.GetDraft(ctx, owner, d.ID)
	if err != nil || restored.Revision <= 1 || restored.BodyText != in.BodyText || len(restored.Editor.Files) != 1 || restored.Editor.Files[0].BlobKey != key {
		t.Fatalf("restored: %+v %v", restored, err)
	}
	in.Editor = restored.Editor
	in.ExpectedRevision = &restored.Revision
	if _, err := mgr.QueueSend(ctx, owner, in); err != nil {
		t.Fatal(err)
	}
	if sent, err := mgr.ProcessDueOnce(ctx); err != nil || !sent {
		t.Fatalf("resend: %v", err)
	}
	if len(tr.sentRaw) != 1 || len(tr.appended) != 1 || !bytes.Equal(tr.sentRaw[0], tr.appended[0]) || len(tr.sentRcpt[0]) != 1 || tr.sentRcpt[0][0] != d.Editor.Bcc {
		t.Fatal("wrong envelope, duplicate delivery or different Sent copy")
	}
	parsed, err := mimeparse.Parse(tr.sentRaw[0])
	if err != nil || parsed.InReplyTo != "" || len(parsed.References) != 0 || !strings.Contains(parsed.TextBody, "Forwarded message") || !strings.Contains(parsed.TextBody, "Regards") || len(parsed.Attachments) != 1 || parsed.Attachments[0].Filename != file.Filename || !bytes.Equal(parsed.Attachments[0].Data, pdf) {
		t.Fatalf("forward did not round-trip: %+v %v", parsed, err)
	}
	results, err := st.Suggest(ctx, owner, "some")
	if err != nil || len(results) != 1 || results[0].Email != d.Editor.Bcc {
		t.Fatalf("prior recipient suggestion: %+v %v", results, err)
	}
}

func TestBuildMIMERejectsOversizedAndRecipientless(t *testing.T) {
	if _, err := sender.BuildMIME(sender.OutgoingMessage{From: "a@example.com", BodyText: "x"}); err == nil {
		t.Fatal("accepted a message without recipients")
	}
	big := make([]byte, 20<<20)
	if _, err := sender.BuildMIME(sender.OutgoingMessage{From: "a@example.com", To: []string{"b@example.org"}, Files: []sender.File{{Name: "big.bin", Data: big}}}); err == nil {
		t.Fatal("accepted a payload over 25 MiB after encoding")
	}
}
