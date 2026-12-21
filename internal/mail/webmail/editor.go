package webmail

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/aaronl1011/letterbox/internal/mail/addresses"
	"github.com/aaronl1011/letterbox/internal/mail/mimeparse"
	"github.com/aaronl1011/letterbox/internal/mail/sender"
	"github.com/aaronl1011/letterbox/internal/mail/storage"
	"github.com/aaronl1011/letterbox/internal/platform/httpx"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
)

func (s *Service) reconnect(w http.ResponseWriter, r *http.Request) {
	p, _ := identity.From(r.Context())
	a, err := s.accts.Reconnect(r.Context(), p.Actor, r.PathValue("id"), r.PostFormValue("password"), s.tester)
	if err != nil {
		http.Redirect(w, r, "/setup?err="+url.QueryEscape("Could not reconnect. Check your credentials. The previous settings were kept."), http.StatusSeeOther)
		return
	}
	s.syncMgr.StartAccount(a)
	s.publishEdit(r.Context(), p.Actor)
	http.Redirect(w, r, "/setup?notice=Reconnected", http.StatusSeeOther)
}
func (s *Service) areaFrom(w http.ResponseWriter, r *http.Request) {
	p, _ := identity.From(r.Context())
	id := r.PostFormValue("rule_id")
	if id != "" {
		rule, err := s.addrs.GetRule(r.Context(), p.Actor, id)
		if err != nil || !rule.CanSend() || rule.MatchKind != addresses.MatchExact {
			http.Error(w, "Choose a sendable address", http.StatusUnprocessableEntity)
			return
		}
	}
	if err := s.store.SetAreaFrom(r.Context(), p.Actor, r.PathValue("id"), id); err != nil {
		httpx.Error(w, r, err)
		return
	}
	http.Redirect(w, r, "/setup?notice=Saved", http.StatusSeeOther)
}

func signature(ids sender.Identities, account, from string) string {
	_, rule, _ := ids.AuthorizeSender(account, from)
	return rule.Signature
}

func replyRecipients(msg storage.CachedMessage, ids sender.Identities, all bool) (string, string, bool) {
	targets, err := sender.ParseAddressList(msg.ReplyToHeader)
	if err != nil || len(targets) == 0 {
		targets = []string{strings.ToLower(msg.SenderEmail)}
	}
	seen := map[string]bool{strings.ToLower(msg.DeliveredTo): true, "": true}
	for _, a := range ids.Accounts {
		seen[strings.ToLower(a.PrimaryEmail)] = true
	}
	for _, r := range ids.Rules {
		if r.MatchKind == addresses.MatchExact {
			seen[strings.ToLower(r.Pattern)] = true
		}
	}
	var to, cc []string
	add := func(group *[]string, list []string) {
		for _, a := range list {
			if !seen[a] {
				*group = append(*group, a)
				seen[a] = true
			}
		}
	}
	add(&to, targets)
	base := strings.Join(to, ", ")
	// A wildcard only identifies the concrete delivered address. Other recipients
	// at the same domain may be different people.
	for _, g := range []struct {
		raw string
		out *[]string
	}{{msg.ToHeader, &to}, {msg.CcHeader, &cc}} {
		list, _ := sender.ParseAddressList(g.raw)
		add(g.out, list)
	}
	expanded := strings.Join(to, ", ")
	more := expanded != base || len(cc) > 0
	if !all {
		return strings.Join(targets, ", "), "", more
	}
	return expanded, strings.Join(cc, ", "), more
}

func (s *Service) original(ctx context.Context, msg *storage.CachedMessage) (text, omitted string, err error) {
	if msg.RawBlobKey == "" {
		return msg.BodyText, "", nil
	}
	obj, err := s.store.OpenBlob(ctx, msg.OwnerID, msg.RawBlobKey)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = obj.Close() }()
	raw, err := io.ReadAll(io.LimitReader(obj, mimeparse.MaxRawBytes))
	if err != nil {
		return "", "", err
	}
	parsed, err := mimeparse.Parse(raw)
	if err != nil {
		return "", "", err
	}
	msg.ReplyToHeader = mimeparse.FormatAddresses(parsed.ReplyTo)
	return parsed.QuoteText(), strings.Join(parsed.OversizedFiles, ", "), nil
}

func (f *composeFormState) restore(d storage.Draft) {
	f.DraftID = d.ID
	f.Revision = d.Revision
	f.AccountID = d.AccountID
	f.FromAddress = d.FromAddress
	f.Subject = d.Subject
	f.BodyText = d.BodyText
	f.ReplyToMsgID = d.ReplyToMsgID
	f.InReplyTo = d.InReplyTo
	f.ReferencesHdr = d.ReferencesHdr
	f.Editor = d.Editor
	if f.Editor.Mode == "" {
		f.Editor.Mode = "new"
		if d.ReplyToMsgID != "" {
			f.Editor.Mode = "reply"
		}
		f.Editor.To = joinAddrJSON(d.ToJSON)
		f.Editor.Cc = joinAddrJSON(d.CcJSON)
		f.Editor.Bcc = joinAddrJSON(d.BccJSON)
	}
	f.ToRaw = f.Editor.To
	f.CcRaw = f.Editor.Cc
	f.BccRaw = f.Editor.Bcc
}

func (s *Service) populateReply(ctx context.Context, owner string, msg storage.CachedMessage, ids sender.Identities, f *composeFormState, all bool) error {
	d, found, err := s.store.GetReplyDraft(ctx, owner, msg.LocalMsgID)
	if err != nil {
		return err
	}
	if found {
		f.restore(d)
		f.FromLabel = ids.Label(f.AccountID, f.FromAddress)
		return nil
	}
	text, _, err := s.original(ctx, &msg)
	if err != nil {
		return err
	}
	f.ToRaw, f.CcRaw, f.CanReplyAll = replyRecipients(msg, ids, all)
	if all {
		f.Editor.Mode = "all"
	}
	f.Editor.Quote = fmt.Sprintf("On %s, %s wrote:\n> %s", formatFullTime(msg.ReceivedAt), msg.SenderEmail, strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\n", "\n> "))
	return nil
}

func (s *Service) openEditor(ctx context.Context, owner string, q url.Values, ids sender.Identities) (composeFormState, error) {
	f := composeFormState{DraftID: newDraftID(), Editor: storage.Editor{Mode: "new"}}
	f.ReturnURL = cmp.Or(safeReturnPath(q.Get("return_url")), "/")
	if id := q.Get("draft"); id != "" {
		d, err := s.store.GetDraft(ctx, owner, id)
		if err != nil {
			return f, err
		}
		f.restore(d)
		f.NeedsConfirmation = s.replyNeedsConfirmation(ctx, owner, d.ReplyToMsgID)
		return f, nil
	}
	if id := q.Get("reply"); id != "" {
		m, err := s.store.GetMessage(ctx, owner, id)
		if err != nil {
			return f, err
		}
		ret := f.ReturnURL
		f = s.buildReplyForm(ctx, owner, m, ids)
		f.ReturnURL = ret
		err = s.populateReply(ctx, owner, m, ids, &f, q.Get("all") == "1")
		return f, err
	}
	if len(ids.Accounts) == 1 {
		f.AccountID = ids.Accounts[0].ID
		f.FromAddress = ids.Accounts[0].PrimaryEmail
	}
	if area := q.Get("area"); area != "" && area != "all" {
		areas, err := s.addrs.ListAreas(ctx, owner)
		if err != nil {
			return f, err
		}
		for _, a := range areas {
			if a.ID != area || a.DefaultSendAddressID == "" {
				continue
			}
			for _, rule := range ids.Rules {
				if rule.ID == a.DefaultSendAddressID && rule.CanSend() && rule.MatchKind == addresses.MatchExact {
					f.AccountID = rule.AccountID
					f.FromAddress = rule.Pattern
				}
			}
		}
	}
	if id := cmp.Or(q.Get("from_message"), q.Get("forward")); id != "" {
		m, err := s.store.GetMessage(ctx, owner, id)
		if err != nil {
			return f, err
		}
		if q.Get("from_message") != "" {
			if _, _, err := ids.AuthorizeSender(m.AccountID, m.DeliveredTo); err != nil {
				return f, err
			}
			f.FromAddress = m.DeliveredTo
			f.AccountID = m.AccountID
		} else {
			text, omitted, err := s.original(ctx, &m)
			if err != nil {
				return f, err
			}
			f.Editor.Mode = "forward"
			f.Editor.Omitted = omitted
			f.Editor.Source = id
			f.Subject = "Fwd: " + m.Subject
			f.Editor.Quote = fmt.Sprintf("---------- Forwarded message ----------\nFrom: %s\nDate: %s\nSubject: %s\nTo: %s", m.SenderEmail, formatFullTime(m.ReceivedAt), m.Subject, m.ToHeader)
			if m.CcHeader != "" {
				f.Editor.Quote += "\nCc: " + m.CcHeader
			}
			f.Editor.Quote += "\n\n" + text
			f.Editor.Files, err = s.store.ListAttachments(ctx, owner, id)
			if err != nil {
				return f, err
			}
		}
	}
	f.Editor.Signature = signature(ids, f.AccountID, f.FromAddress)
	return f, nil
}

func postedDraft(r *http.Request, id string) storage.Draft {
	v := r.PostForm
	rev, _ := strconv.ParseInt(v.Get("revision"), 10, 64)
	return storage.Draft{
		ID: id, Revision: rev, AccountID: v.Get("account_id"), FromAddress: v.Get("from_address"),
		Subject: v.Get("subject"), BodyText: v.Get("body_text"), ReplyToMsgID: v.Get("reply_to_msg_id"),
		InReplyTo: v.Get("in_reply_to"), ReferencesHdr: v.Get("references_hdr"),
		Editor: storage.Editor{
			Mode: cmp.Or(v.Get("mode"), "new"), Source: v.Get("source"),
			To: v.Get("to"), Cc: v.Get("cc"), Bcc: v.Get("bcc"),
			Signature: v.Get("signature"), SignatureEdited: v.Get("signature_edited") == "1",
			Quote: v.Get("quote"), Omitted: v.Get("omitted"),
		},
	}
}

func (s *Service) parseEditor(w http.ResponseWriter, r *http.Request, owner string) (storage.Editor, *int64, error) {
	r.Body = http.MaxBytesReader(w, r.Body, mimeparse.MaxRawBytes+(8<<20))
	err := r.ParseMultipartForm(1 << 20)
	if err != nil && !errors.Is(err, http.ErrNotMultipart) {
		return storage.Editor{}, nil, errors.New("could not read the form; check the message size")
	}
	v := r.PostForm
	d := postedDraft(r, v.Get("draft_id"))
	e := d.Editor
	// A form without a revision can start new work, never consume a saved draft.
	rev := new(int64)
	if v.Has("revision") {
		n, err := strconv.ParseInt(v.Get("revision"), 10, 64)
		if err != nil || n < 0 || d.ID == "" {
			return e, nil, storage.ErrDraftConflict
		}
		rev = &n
	}
	if strings.HasSuffix(r.URL.Path, "/delete") {
		if d.ID != "" && d.ID != r.PathValue("id") {
			return e, nil, storage.ErrDraftConflict
		}
		return e, rev, nil
	}
	if v.Has("remove_quote") {
		e.Quote = ""
	}
	var keys []string
	for key := range v {
		if strings.HasPrefix(key, "file_") && !v.Has("remove_"+v.Get(key)) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	if len(keys) >= mimeparse.MaxParts {
		return e, rev, errors.New("too many files")
	}
	for _, key := range keys {
		id := v.Get(key)
		file, err := s.store.EditorFile(r.Context(), owner, id)
		if err != nil && e.Mode == "forward" {
			file, err = s.store.GetAttachment(r.Context(), owner, e.Source, id)
			if err == nil && !file.IsInline {
				file, err = s.store.StageFile(r.Context(), owner, file)
			}
		}
		if err != nil || file.IsInline {
			return e, rev, errors.New("an attachment is unavailable; remove it and attach it again")
		}
		e.Files = append(e.Files, file)
	}
	if r.MultipartForm != nil {
		for _, part := range r.MultipartForm.File["uploads"] {
			f, err := s.stageUpload(r.Context(), owner, part)
			if err != nil {
				return e, rev, err
			}
			e.Files = append(e.Files, f)
		}
	}
	if len(e.Files) >= mimeparse.MaxParts {
		return e, rev, errors.New("too many files")
	}
	return e, rev, nil
}

func (s *Service) stageUpload(ctx context.Context, owner string, part *multipart.FileHeader) (storage.AttachmentMeta, error) {
	var f storage.AttachmentMeta
	if part.Size > mimeparse.MaxAttachmentBytes {
		return f, fmt.Errorf("%s exceeds 15 MiB", part.Filename)
	}
	src, err := part.Open()
	if err != nil {
		return f, err
	}
	defer func() { _ = src.Close() }()
	b, err := io.ReadAll(io.LimitReader(src, mimeparse.MaxAttachmentBytes+1))
	if err != nil {
		return f, err
	}
	f.Filename = filepath.Base(strings.ReplaceAll(part.Filename, "\\", "/"))
	f.SizeBytes = int64(len(b))
	f.ContentType = http.DetectContentType(b)
	f.BlobKey, err = s.store.PutBlob(ctx, owner, f.ContentType, b)
	if err != nil {
		return f, err
	}
	return s.store.StageFile(ctx, owner, f)
}
func (s *Service) uploadFile(w http.ResponseWriter, r *http.Request) {
	p, _ := identity.From(r.Context())
	r.Body = http.MaxBytesReader(w, r.Body, mimeparse.MaxAttachmentBytes+(1<<16))
	if err := r.ParseMultipartForm(1 << 20); err != nil || len(r.MultipartForm.File["uploads"]) != 1 {
		http.Error(w, "Choose one file up to 15 MiB.", http.StatusRequestEntityTooLarge)
		return
	}
	f, err := s.stageUpload(r.Context(), p.Actor, r.MultipartForm.File["uploads"][0])
	if err != nil {
		http.Error(w, "Upload failed. Try again.", http.StatusUnprocessableEntity)
		return
	}
	httpx.Render(w, r, 200, editorFile(f))
}
func (s *Service) suggestions(w http.ResponseWriter, r *http.Request) {
	p, _ := identity.From(r.Context())
	token := strings.ToLower(strings.TrimSpace(r.PostFormValue("token")))
	w.Header().Set("Cache-Control", "private, no-store")
	if !r.PostForm.Has("token") || len(token) > 320 {
		return
	}
	matches, err := s.store.Suggest(r.Context(), p.Actor, token)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.Render(w, r, 200, recipientOptions(matches))
}
func (s *Service) editorError(w http.ResponseWriter, r *http.Request, d storage.Draft, err error) {
	status := 422
	conflict := errors.Is(err, storage.ErrDraftConflict)
	if conflict {
		status = 409
	}
	p, _ := identity.From(r.Context())
	confirm := s.replyNeedsConfirmation(r.Context(), p.Actor, d.ReplyToMsgID)
	ret := cmp.Or(safeReturnPath(r.PostForm.Get("return_url")), "/")
	var newer string
	if conflict {
		// A closed draft has no server copy to load. Never send the user to a
		// missing page after asking them to abandon their working copy.
		if _, getErr := s.store.GetDraft(r.Context(), p.Actor, d.ID); getErr == nil {
			newer = "/compose?" + url.Values{"draft": {d.ID}, "return_url": {ret}}.Encode()
		}
	}
	if httpx.IsHTMX(r) {
		httpx.Render(w, r, status, editorProblem(err.Error(), conflict, confirm, newer))
		return
	}
	ids, _ := s.sendMgr.Identities(r.Context(), p.Actor)
	var f composeFormState
	f.restore(d)
	f.Conflict = conflict
	f.NewerDraftURL = newer
	f.NeedsConfirmation = confirm
	f.FromLabel = ids.Label(d.AccountID, d.FromAddress)
	f.ReturnURL = ret
	if f.DraftID == "" {
		f.DraftID = newDraftID()
	}
	httpx.Render(w, r, status, composePageView(composePageData{Form: f, SendOptions: ids.Options(d.AccountID), ErrorMsg: err.Error(), HasAccounts: true}, s.unfilteredMark(r)))
}
func (s *Service) finishEditor(w http.ResponseWriter, r *http.Request, owner string) {
	dest := stripQueryParam(cmp.Or(safeReturnPath(r.PostForm.Get("return_url")), "/"), "reply")
	if !httpx.IsHTMX(r) {
		http.Redirect(w, r, dest, http.StatusSeeOther)
		return
	}
	ops, _ := s.store.ListActiveOutbound(r.Context(), owner)
	httpx.Render(w, r, 200, editorDone(ops, dest, r.PostForm.Get("inline") == "1"))
}
