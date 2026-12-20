package storage

import (
	"database/sql"
	"errors"
	"io/fs"
	"path/filepath"
	"testing"
	"testing/fstest"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/db"
)

// Start with the schema and representative rows from before the mail pipeline
// upgrade, including a self-send whose two live memberships were collapsed.
func TestDeliveryUpgrade(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	seed := func(name, file, through, sqlText string) {
		t.Helper()
		entries, err := migrationsFS.ReadDir("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		old := fstest.MapFS{}
		for _, entry := range entries {
			if entry.Name()[:4] > through {
				continue
			}
			data, err := fs.ReadFile(migrationsFS, "migrations/"+name+"/"+entry.Name())
			if err != nil {
				t.Fatal(err)
			}
			old[entry.Name()] = &fstest.MapFile{Data: data}
		}
		d, err := db.Open(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = d.Close() }()
		d.Migrations(name, old)
		if err := d.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := d.W.ExecContext(ctx, sqlText); err != nil {
			t.Fatal(err)
		}
	}
	seed("durable", "durable.db", "0005", `
		INSERT INTO drafts(id,owner_id,reply_to_msg_id,to_json,body_text,revision,updated_at)
		VALUES ('old','owner','keep','["a@example.org"]','original text',7,'');
		INSERT INTO outbound_operations(id,owner_id,account_id,from_address,rfc_message_id,mime_blob_key,status,send_after,created_at,updated_at)
		VALUES ('queued','owner','a','a@example.org','rfc','blob','queued','2020-01-01T00:00:00Z','','');
		INSERT INTO remote_mutations(id,owner_id,account_id,local_msg_id,op,created_at,updated_at) VALUES
		('1','owner','a','msg','archive','',''), ('2','owner','a','msg','mark_read','',''), ('3','owner','a','msg','unarchive','','');`)
	seed("cache", "mailcache.db", "0003", `
		INSERT INTO messages(local_msg_id, owner_id, account_id, received_at) VALUES ('merged','owner','a',''),('keep','owner','a','');
		INSERT INTO message_memberships(owner_id,account_id,mailbox_id,uidvalidity,uid,local_msg_id) VALUES
		('owner','a','inbox',10,1,'merged'),('owner','a','sent',20,1,'merged'),('owner','a','inbox',10,2,'keep');`)
	st, err := Open(ctx, dir, []byte("01234567890123456789012345678901"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	d, err := st.GetDraft(ctx, "owner", "old")
	if err != nil || d.ReplyToMsgID != "keep" || d.ToJSON != `["a@example.org"]` || d.BodyText != "original text" || d.Revision != 7 || d.Editor.Mode != "" {
		t.Fatalf("legacy draft: %+v %v", d, err)
	}
	op, err := st.GetOutbound(ctx, "owner", "queued")
	if err != nil || op.Status != "queued" || op.DraftSnapshot != "" || op.MimeBlobKey != "blob" {
		t.Fatalf("legacy queued message: %+v %v", op, err)
	}
	muts, err := st.ListPendingRemoteMutations(ctx, "a", time.Now())
	if err != nil || len(muts) != 2 || muts[0].Op != "mark_read" || muts[1].Op != "unarchive" {
		t.Fatalf("pending intents: %+v %v", muts, err)
	}
	if _, err := st.GetMessage(ctx, "owner", "merged"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("merged copy wasn't invalidated: %v", err)
	}
	if _, err := st.GetMessage(ctx, "owner", "keep"); err != nil {
		t.Fatalf("unrelated message lost: %v", err)
	}
}
