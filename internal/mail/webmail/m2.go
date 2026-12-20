package webmail

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/a-h/templ"

	"github.com/aaronl1011/letterbox/internal/mail/addresses"
	"github.com/aaronl1011/letterbox/internal/mail/live"
	"github.com/aaronl1011/letterbox/internal/mail/sender"
	"github.com/aaronl1011/letterbox/internal/mail/storage"
	"github.com/aaronl1011/letterbox/internal/platform/httpx"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
)

type composeFormState struct {
	DraftID           string
	AccountID         string
	FromAddress       string
	FromLabel         string
	ToRaw             string
	CcRaw             string
	BccRaw            string
	Subject           string
	BodyText          string
	ReplyToMsgID      string
	InReplyTo         string
	ReferencesHdr     string
	ReplySenderName   string
	MailboxEmail      string
	IdentityMatched   bool
	IdentityNotice    string
	NeedsConfirmation bool
	Ambiguous         bool
	Inferred          bool
	ReturnURL         string
}

type composePageData struct {
	Form        composeFormState
	SendOptions []sender.SendableOption
	Notice      string
	ErrorMsg    string
	HasAccounts bool
}

func (s *Service) senderSettings(ctx context.Context) (templ.Component, error) {
	p, _ := identity.From(ctx)
	name, err := s.addrs.DefaultSenderName(ctx, p.Actor)
	return senderNameSettings(name), err
}

func (s *Service) saveSenderName(w http.ResponseWriter, r *http.Request) {
	p, _ := identity.From(r.Context())
	if err := r.ParseForm(); err != nil || !r.PostForm.Has("sender_name") {
		http.Error(w, "missing sender name", http.StatusBadRequest)
		return
	}
	if err := s.addrs.SetDefaultSenderName(r.Context(), p.Actor, r.PostForm.Get("sender_name")); err != nil {
		if errors.Is(err, addresses.ErrSenderName) {
			http.Redirect(w, r, "/account?notice=invalid", http.StatusSeeOther)
		} else {
			httpx.Error(w, r, err)
		}
		return
	}
	http.Redirect(w, r, "/account?notice=saved", http.StatusSeeOther)
}

func (s *Service) senderPreview(w http.ResponseWriter, r *http.Request) {
	p, _ := identity.From(r.Context())
	ids, err := s.sendMgr.Identities(r.Context(), p.Actor)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	label := ids.Label(r.PostFormValue("account_id"), r.PostFormValue("from_address"))
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(label))
}

func (s *Service) buildReplyForm(ctx context.Context, ownerID string, msg storage.CachedMessage, ids sender.Identities) composeFormState {
	form := composeFormState{
		AccountID:       msg.AccountID,
		ToRaw:           msg.SenderEmail,
		ReplySenderName: displaySender(msg),
		Subject:         replySubject(msg.Subject),
		ReplyToMsgID:    msg.LocalMsgID,
		InReplyTo:       msg.RFCMessageID,
		ReferencesHdr:   strings.TrimSpace(strings.Join(filterEmpty(msg.ReferencesHdr, msg.RFCMessageID), " ")),
		Ambiguous:       msg.AttributionConfidence == addresses.ConfidenceAmbiguous,
		Inferred:        msg.AttributionConfidence == addresses.ConfidenceHeaderInferred,
	}

	for _, acct := range ids.Accounts {
		if acct.ID != msg.AccountID {
			continue
		}
		form.MailboxEmail = acct.PrimaryEmail
		var matchedRule addresses.Rule
		var rules []addresses.Rule
		for _, rule := range ids.Rules {
			if rule.AccountID == acct.ID {
				rules = append(rules, rule)
				if rule.ID == msg.MatchedRuleID {
					matchedRule = rule
				}
			}
		}
		if matchedRule.ID == "" {
			matchedRule, _ = addresses.ResolveRule(rules, acct.ID, acct.PrimaryEmail, msg.DeliveredTo)
		}
		attr := addresses.Attribution{
			DeliveredTo: msg.DeliveredTo,
			Confidence:  msg.AttributionConfidence,
			Rule:        matchedRule,
			Evidence:    msg.AttributionEvidence,
		}
		choice := addresses.ResolveReplyIdentity(rules, attr, acct.PrimaryEmail)
		form.FromAddress = choice.FromAddress
		form.IdentityNotice = choice.FallbackNotice
		form.NeedsConfirmation = choice.NeedsConfirmation
		form.IdentityMatched = choice.FallbackNotice == "" && strings.EqualFold(choice.FromAddress, msg.DeliveredTo)
		if form.FromAddress == "" {
			form.FromAddress = acct.PrimaryEmail
		}
		break
	}

	// Overlay any existing durable reply draft for this message so reloads/navigation lose nothing.
	if d, found, err := s.store.GetReplyDraft(ctx, ownerID, msg.LocalMsgID); err == nil && found {
		form.DraftID = d.ID
		if d.FromAddress != "" {
			form.FromAddress = d.FromAddress
		}
		if to := joinAddrJSON(d.ToJSON); to != "" {
			form.ToRaw = to
		}
		form.CcRaw = joinAddrJSON(d.CcJSON)
		form.BccRaw = joinAddrJSON(d.BccJSON)
		if d.Subject != "" {
			form.Subject = d.Subject
		}
		form.BodyText = d.BodyText
	}

	form.FromLabel = ids.Label(form.AccountID, form.FromAddress)
	if form.FromLabel == "" {
		form.FromLabel = form.FromAddress
	}
	return form
}

func (s *Service) composePage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := identity.From(ctx)
	ownerID := p.Actor

	ids, err := s.sendMgr.Identities(ctx, ownerID)
	if err != nil {
		http.Error(w, "load sending options", http.StatusInternalServerError)
		return
	}

	form := composeFormState{}
	if len(ids.Accounts) > 0 {
		form.FromAddress = ids.Accounts[0].PrimaryEmail
		form.AccountID = ids.Accounts[0].ID
	}

	if draftID := strings.TrimSpace(r.URL.Query().Get("draft")); draftID != "" {
		if d, dErr := s.store.GetDraft(ctx, ownerID, draftID); dErr == nil {
			form.DraftID = d.ID
			form.AccountID = d.AccountID
			if d.FromAddress != "" {
				form.FromAddress = d.FromAddress
			}
			form.ToRaw = joinAddrJSON(d.ToJSON)
			form.CcRaw = joinAddrJSON(d.CcJSON)
			form.BccRaw = joinAddrJSON(d.BccJSON)
			form.Subject = d.Subject
			form.BodyText = d.BodyText
			form.ReplyToMsgID = d.ReplyToMsgID
			form.NeedsConfirmation = s.replyNeedsConfirmation(ctx, ownerID, d.ReplyToMsgID)
			form.InReplyTo = d.InReplyTo
			form.ReferencesHdr = d.ReferencesHdr
		}
	} else if replyID := strings.TrimSpace(r.URL.Query().Get("reply")); replyID != "" {
		if msg, mErr := s.store.GetMessage(ctx, ownerID, replyID); mErr == nil {
			form = s.buildReplyForm(ctx, ownerID, msg, ids)
		}
	}

	form.FromLabel = ids.Label(form.AccountID, form.FromAddress)
	opts := ids.Options(form.AccountID)
	data := composePageData{
		Form:        form,
		SendOptions: opts,
		Notice:      strings.TrimSpace(r.URL.Query().Get("notice")),
		ErrorMsg:    strings.TrimSpace(r.URL.Query().Get("err")),
		HasAccounts: len(opts) > 0,
	}
	httpx.Render(w, r, http.StatusOK, composePageView(data, s.unfilteredMark(r)))
}

func (s *Service) saveDraft(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	p, _ := identity.From(ctx)
	ownerID := p.Actor

	draftID := strings.TrimSpace(r.FormValue("draft_id"))
	if draftID == "" {
		draftID = newDraftID()
	}

	toList, _ := sender.ParseAddressList(r.FormValue("to"))
	ccList, _ := sender.ParseAddressList(r.FormValue("cc"))
	bccList, _ := sender.ParseAddressList(r.FormValue("bcc"))

	d := storage.Draft{
		ID:            draftID,
		OwnerID:       ownerID,
		AccountID:     strings.TrimSpace(r.FormValue("account_id")),
		FromAddress:   strings.ToLower(strings.TrimSpace(r.FormValue("from_address"))),
		ToJSON:        marshalStrings(toList),
		CcJSON:        marshalStrings(ccList),
		BccJSON:       marshalStrings(bccList),
		Subject:       strings.TrimSpace(r.FormValue("subject")),
		BodyText:      r.FormValue("body_text"),
		ReplyToMsgID:  strings.TrimSpace(r.FormValue("reply_to_msg_id")),
		InReplyTo:     strings.TrimSpace(r.FormValue("in_reply_to")),
		ReferencesHdr: strings.TrimSpace(r.FormValue("references_hdr")),
	}
	if err := s.store.SaveDraft(ctx, d); err != nil {
		http.Error(w, "save draft failed", http.StatusInternalServerError)
		return
	}
	if rev, err := s.store.BumpOwnerRevision(ctx, ownerID); err == nil && s.broker != nil {
		_ = s.broker.Publish(live.Signal{OwnerID: ownerID, Revision: rev})
	}

	if ret := safeReturnPath(r.FormValue("return_url")); ret != "" {
		http.Redirect(w, r, appendQuery(ret, "notice", "Draft saved."), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/compose?draft="+url.QueryEscape(draftID)+"&notice="+url.QueryEscape("Draft saved."), http.StatusSeeOther)
}

func (s *Service) deleteDraft(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := identity.From(ctx)
	ownerID := p.Actor
	id := strings.TrimSpace(r.PathValue("id"))
	if id != "" {
		_ = s.store.DeleteDraft(ctx, ownerID, id)
		if rev, err := s.store.BumpOwnerRevision(ctx, ownerID); err == nil && s.broker != nil {
			_ = s.broker.Publish(live.Signal{OwnerID: ownerID, Revision: rev})
		}
	}
	http.Redirect(w, r, "/?view=drafts&notice="+url.QueryEscape("Draft discarded."), http.StatusSeeOther)
}

// Re-check on submission as well as in the editor: a rule can change while
// the user is replying. If the original disappeared, ask rather than guess.
func (s *Service) replyNeedsConfirmation(ctx context.Context, ownerID, parent string) bool {
	if parent == "" {
		return false
	}
	msg, err := s.store.GetMessage(ctx, ownerID, parent)
	if err != nil || msg.AttributionConfidence == addresses.ConfidenceAmbiguous {
		return true
	}
	rule, err := s.addrs.GetRule(ctx, ownerID, msg.MatchedRuleID)
	return err != nil || !rule.CanSend()
}

func (s *Service) sendMail(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	p, _ := identity.From(ctx)
	ownerID := p.Actor

	in := sender.SendInput{
		DraftID:       strings.TrimSpace(r.FormValue("draft_id")),
		AccountID:     strings.TrimSpace(r.FormValue("account_id")),
		FromAddress:   strings.TrimSpace(r.FormValue("from_address")),
		ToRaw:         r.FormValue("to"),
		CcRaw:         r.FormValue("cc"),
		BccRaw:        r.FormValue("bcc"),
		Subject:       r.FormValue("subject"),
		BodyText:      r.FormValue("body_text"),
		ReplyToMsgID:  strings.TrimSpace(r.FormValue("reply_to_msg_id")),
		InReplyTo:     strings.TrimSpace(r.FormValue("in_reply_to")),
		ReferencesHdr: strings.TrimSpace(r.FormValue("references_hdr")),
	}
	confirm := s.replyNeedsConfirmation(ctx, ownerID, in.ReplyToMsgID)
	var err error
	if confirm && r.PostFormValue("confirm_from") != "1" {
		err = errors.New("confirm the From address before sending this reply")
	} else {
		_, err = s.sendMgr.QueueSend(ctx, ownerID, in)
	}
	if err != nil {
		// Re-render compose with exact validation/authorization error so nothing typed is lost!
		ids, _ := s.sendMgr.Identities(ctx, ownerID)
		opts := ids.Options(in.AccountID)
		httpx.Render(w, r, http.StatusUnprocessableEntity, composePageView(composePageData{
			Form: composeFormState{
				NeedsConfirmation: confirm,
				DraftID:           in.DraftID,
				AccountID:         in.AccountID,
				FromAddress:       in.FromAddress,
				FromLabel:         ids.Label(in.AccountID, in.FromAddress),
				ToRaw:             in.ToRaw,
				CcRaw:             in.CcRaw,
				BccRaw:            in.BccRaw,
				Subject:           in.Subject,
				BodyText:          in.BodyText,
				ReplyToMsgID:      in.ReplyToMsgID,
				InReplyTo:         in.InReplyTo,
				ReferencesHdr:     in.ReferencesHdr,
				ReturnURL:         safeReturnPath(r.FormValue("return_url")),
			},
			SendOptions: opts,
			ErrorMsg:    err.Error(),
			HasAccounts: len(opts) > 0,
		}, s.unfilteredMark(r)))
		return
	}

	dest := safeReturnPath(r.FormValue("return_url"))
	if dest == "" {
		dest = "/"
	}
	// Strip reply=1 after queueing a reply so the reader cleanly shows the undo-send banner.
	dest = stripQueryParam(dest, "reply")
	http.Redirect(w, r, dest, http.StatusSeeOther)
}

func (s *Service) cancelOutbound(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := identity.From(ctx)
	ownerID := p.Actor
	opID := strings.TrimSpace(r.PathValue("id"))

	draft, cancelled, err := s.sendMgr.Cancel(ctx, ownerID, opID)
	if err != nil {
		http.Redirect(w, r, "/?err="+url.QueryEscape("Could not cancel send: "+err.Error()), http.StatusSeeOther)
		return
	}
	if !cancelled {
		http.Redirect(w, r, "/?notice="+url.QueryEscape("Message was already submitted."), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/compose?draft="+url.QueryEscape(draft.ID)+"&notice="+url.QueryEscape("Send undone — your draft is restored."), http.StatusSeeOther)
}

func (s *Service) dismissOutbound(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := identity.From(ctx)
	opID := strings.TrimSpace(r.PathValue("id"))
	if opID != "" {
		_ = s.store.DismissOutbound(ctx, p.Actor, opID)
		if rev, err := s.store.BumpOwnerRevision(ctx, p.Actor); err == nil && s.broker != nil {
			_ = s.broker.Publish(live.Signal{OwnerID: p.Actor, Revision: rev})
		}
	}
	dest := safeReturnPath(r.FormValue("return_url"))
	if dest == "" {
		dest = "/"
	}
	http.Redirect(w, r, dest, http.StatusSeeOther)
}

func (s *Service) outboundBarPartial(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := identity.From(ctx)
	ops, _ := s.store.ListActiveOutbound(ctx, p.Actor)
	httpx.Render(w, r, http.StatusOK, outboundBar(ops, "/"))
}

func (s *Service) archiveMessage(w http.ResponseWriter, r *http.Request) {
	s.handleMessageMutationWithToast(w, r, func(ctx context.Context, ownerID, msgID string) (toastState, error) {
		prevView := "inbox"
		if m, err := s.store.GetMessage(ctx, ownerID, msgID); err == nil {
			prevView = m.View
		}
		if err := s.syncMgr.ArchiveMessage(ctx, ownerID, msgID); err != nil {
			return toastState{}, err
		}
		return toastState{Message: "Archived", UndoAction: "unarchive", UndoID: msgID, UndoDest: prevView}, nil
	}, true)
}

func (s *Service) unarchiveMessage(w http.ResponseWriter, r *http.Request) {
	s.handleMessageMutationWithToast(w, r, func(ctx context.Context, ownerID, msgID string) (toastState, error) {
		if err := s.syncMgr.UnarchiveMessage(ctx, ownerID, msgID); err != nil {
			return toastState{}, err
		}
		return toastState{Message: "Moved to inbox", UndoAction: "archive", UndoID: msgID}, nil
	}, true)
}

func (s *Service) keepForReading(w http.ResponseWriter, r *http.Request) {
	s.handleMessageMutationWithToast(w, r, func(ctx context.Context, ownerID, msgID string) (toastState, error) {
		prevView := "inbox"
		if m, err := s.store.GetMessage(ctx, ownerID, msgID); err == nil {
			prevView = m.View
		}
		if err := s.syncMgr.KeepForReading(ctx, ownerID, msgID); err != nil {
			return toastState{}, err
		}
		return toastState{Message: "Saved in Reading", UndoAction: "move", UndoID: msgID, UndoDest: prevView}, nil
	}, true)
}

func (s *Service) handleMessageMutationWithToast(w http.ResponseWriter, r *http.Request, fn func(context.Context, string, string) (toastState, error), dropSelection bool) {
	_ = r.ParseForm()
	ctx := r.Context()
	p, _ := identity.From(ctx)
	msgID := strings.TrimSpace(r.PathValue("id"))
	dest := safeReturnPath(r.FormValue("return_url"))
	if dest == "" {
		dest = "/"
	}
	toast, err := fn(ctx, p.Actor, msgID)
	if err != nil {
		http.Redirect(w, r, appendQuery(dest, "err", err.Error()), http.StatusSeeOther)
		return
	}
	if dropSelection {
		dest = stripQueryParam(dest, "m")
		dest = stripQueryParam(dest, "reply")
	}
	if toast.Message != "" {
		dest = appendQuery(dest, "notice", toast.Message)
	}
	if toast.UndoAction != "" {
		dest = appendQuery(dest, "undo_action", toast.UndoAction)
	}
	if toast.UndoID != "" {
		dest = appendQuery(dest, "undo_id", toast.UndoID)
	}
	if toast.UndoDest != "" {
		dest = appendQuery(dest, "undo_dest", toast.UndoDest)
	}
	http.Redirect(w, r, dest, http.StatusSeeOther)
}

func (s *Service) markRead(w http.ResponseWriter, r *http.Request) {
	s.handleMessageMutation(w, r, func(ctx context.Context, ownerID, msgID string) error {
		return s.syncMgr.MarkUnread(ctx, ownerID, msgID, false)
	}, false)
}

func (s *Service) markUnread(w http.ResponseWriter, r *http.Request) {
	s.handleMessageMutation(w, r, func(ctx context.Context, ownerID, msgID string) error {
		return s.syncMgr.MarkUnread(ctx, ownerID, msgID, true)
	}, false)
}

func (s *Service) handleMessageMutation(w http.ResponseWriter, r *http.Request, fn func(context.Context, string, string) error, dropSelection bool) {
	_ = r.ParseForm()
	ctx := r.Context()
	p, _ := identity.From(ctx)
	msgID := strings.TrimSpace(r.PathValue("id"))
	dest := safeReturnPath(r.FormValue("return_url"))
	if dest == "" {
		dest = "/"
	}
	if err := fn(ctx, p.Actor, msgID); err != nil {
		http.Redirect(w, r, appendQuery(dest, "err", err.Error()), http.StatusSeeOther)
		return
	}
	if dropSelection {
		dest = stripQueryParam(dest, "m")
		dest = stripQueryParam(dest, "reply")
	}
	http.Redirect(w, r, dest, http.StatusSeeOther)
}

func replySubject(orig string) string {
	s := strings.TrimSpace(orig)
	if s == "" {
		return "Re:"
	}
	if len(s) >= 3 && strings.EqualFold(s[:3], "re:") {
		return s
	}
	return "Re: " + s
}

func joinAddrJSON(raw string) string {
	var list []string
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return ""
	}
	return strings.Join(list, ", ")
}

func marshalStrings(list []string) string {
	if len(list) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(list)
	return string(b)
}

func filterEmpty(vals ...string) []string {
	var out []string
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func newDraftID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "drf_" + hex.EncodeToString(b[:])
}

// safeReturnPath ensures redirects stay strictly on relative same-origin paths.
func safeReturnPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") {
		return ""
	}
	return raw
}

func appendQuery(path, k, v string) string {
	u, err := url.Parse(path)
	if err != nil {
		return "/"
	}
	q := u.Query()
	q.Set(k, v)
	u.RawQuery = q.Encode()
	return u.String()
}

func stripQueryParam(path, k string) string {
	u, err := url.Parse(path)
	if err != nil {
		return "/"
	}
	q := u.Query()
	q.Del(k)
	u.RawQuery = q.Encode()
	return u.String()
}

func replyURL(view, area, query, msgID string) string {
	return appendQuery(mailURL(view, area, query, msgID), "reply", "1")
}

// estimateBodyHeight calculates a calm iframe height hint (px) from the message text
// so short notes sit naturally above Reply without empty voids while longer mail has breathing room.
func estimateBodyHeight(bodyText string, isReading bool) int {
	trimmed := strings.TrimSpace(bodyText)
	if trimmed == "" {
		return 140
	}
	linePx := 27
	gapPx := 17
	if isReading {
		linePx = 31
		gapPx = 22
	}
	h := 16
	for line := range strings.SplitSeq(trimmed, "\n") {
		n := len(strings.TrimSpace(line))
		if n == 0 {
			h += gapPx
			continue
		}
		wrapped := (n / 66) + 1
		h += wrapped * linePx
	}
	if h < 96 {
		h = 96
	}
	if h > 640 {
		h = 640
	}
	return h
}

// replySelectOptions returns the clean dropdown options for the inline reply From selector,
// always ensuring the resolved/draft From address (e.g. travel@mail.example.com) is included.
func replySelectOptions(opts []sender.SendableOption, selected, label string) []sender.SendableOption {
	var out []sender.SendableOption
	hasSelected := false
	sel := strings.ToLower(strings.TrimSpace(selected))
	for _, o := range opts {
		if o.IsWildcard {
			continue
		}
		if strings.EqualFold(o.Address, sel) {
			hasSelected = true
		}
		out = append(out, o)
	}
	if sel != "" && !hasSelected {
		if label == "" {
			label = sel
		}
		out = append([]sender.SendableOption{{
			Address: sel,
			Label:   label,
		}}, out...)
	}
	return out
}
