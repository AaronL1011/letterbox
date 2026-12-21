package webmail

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/aaronl1011/letterbox/internal/mail/accounts"
	"github.com/aaronl1011/letterbox/internal/mail/addresses"
	"github.com/aaronl1011/letterbox/internal/mail/storage"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
)

type toastState struct {
	Message    string
	UndoAction string
	UndoID     string
	UndoDest   string
}

type addressButtonMeta struct {
	RuleID     string
	AccountID  string
	Name       string
	Signature  string
	SenderName string
	Email      string
	MatchKind  string
	AreaID     string
	Dest       string
	CanSend    bool
	Screen     bool
	Suppress   bool
	IsOverride bool
	Caption    string
	Hint       string
}

func parseToast(q url.Values) *toastState {
	msg := strings.TrimSpace(q.Get("notice"))
	if msg == "" {
		return nil
	}
	return &toastState{
		Message:    msg,
		UndoAction: strings.TrimSpace(q.Get("undo_action")),
		UndoID:     strings.TrimSpace(q.Get("undo_id")),
		UndoDest:   strings.TrimSpace(q.Get("undo_dest")),
	}
}

func redirectBack(w http.ResponseWriter, r *http.Request, view, area, selectedID, notice, errMsg string) {
	u := url.Values{}
	if view != "" && view != "inbox" {
		u.Set("view", view)
	}
	if area != "" && area != "all" {
		u.Set("area", area)
	}
	if selectedID != "" {
		u.Set("m", selectedID)
	}
	if notice != "" {
		u.Set("notice", notice)
	}
	if errMsg != "" {
		u.Set("err", errMsg)
	}
	target := "/"
	if enc := u.Encode(); enc != "" {
		target = "/?" + enc
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func redirectWithToast(w http.ResponseWriter, r *http.Request, view, area, selectedID string, t toastState, extra ...string) {
	u := url.Values{}
	if view != "" && view != "inbox" {
		u.Set("view", view)
	}
	if area != "" && area != "all" {
		u.Set("area", area)
	}
	if selectedID != "" {
		u.Set("m", selectedID)
	}
	if t.Message != "" {
		u.Set("notice", t.Message)
	}
	if t.UndoAction != "" {
		u.Set("undo_action", t.UndoAction)
	}
	if t.UndoID != "" {
		u.Set("undo_id", t.UndoID)
	}
	if t.UndoDest != "" {
		u.Set("undo_dest", t.UndoDest)
	}
	for i := 0; i+1 < len(extra); i += 2 {
		if extra[i+1] != "" {
			u.Set(extra[i], extra[i+1])
		}
	}
	target := "/"
	if enc := u.Encode(); enc != "" {
		target = "/?" + enc
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (s *Service) deferMessage(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	p, _ := identity.From(r.Context())
	msgID := r.PathValue("id")
	preset := strings.TrimSpace(r.FormValue("preset"))
	view := r.FormValue("return_view")
	area := r.FormValue("return_area")

	prevView, _, err := s.syncMgr.DeferMessage(r.Context(), p.Actor, msgID, preset, time.Now())
	if err != nil {
		redirectBack(w, r, view, area, msgID, "", err.Error())
		return
	}
	redirectWithToast(w, r, view, area, "", toastState{
		Message:    "Moved to Later.",
		UndoAction: "unlater",
		UndoID:     msgID,
		UndoDest:   prevView,
	})
}

func (s *Service) undeferMessage(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	p, _ := identity.From(r.Context())
	msgID := r.PathValue("id")
	view := r.FormValue("return_view")
	area := r.FormValue("return_area")

	if err := s.syncMgr.UndeferMessage(r.Context(), p.Actor, msgID, "inbox"); err != nil {
		redirectBack(w, r, view, area, msgID, "", err.Error())
		return
	}
	redirectWithToast(w, r, view, area, "", toastState{
		Message:    "Moved back to inbox.",
		UndoAction: "later",
		UndoID:     msgID,
	})
}

func (s *Service) toggleRemoteImages(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	p, _ := identity.From(r.Context())
	msgID := r.PathValue("id")
	allow := r.FormValue("allow") == "1"
	view := r.FormValue("return_view")
	area := r.FormValue("return_area")

	if err := s.syncMgr.SetMessageRemoteImages(r.Context(), p.Actor, msgID, allow); err != nil {
		redirectBack(w, r, view, area, msgID, "", err.Error())
		return
	}
	notice := "Outside images kept off for this message."
	if allow {
		notice = "Outside images shown for this message."
	}
	redirectWithToast(w, r, view, area, msgID, toastState{Message: notice})
}

func (s *Service) reviewNewSender(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	p, _ := identity.From(r.Context())
	msgID := r.PathValue("id")
	dest := strings.TrimSpace(r.FormValue("dest"))
	view := r.FormValue("return_view")
	area := r.FormValue("return_area")

	if _, err := s.syncMgr.ReviewNewSender(r.Context(), p.Actor, msgID, dest); err != nil {
		redirectBack(w, r, view, area, "", "", err.Error())
		return
	}
	label := "Moved to Inbox."
	switch dest {
	case "reading":
		label = "Moved to Reading."
	case "receipts":
		label = "Moved to Receipts."
	case "once":
		label = "Archived this message only."
	case "archive":
		label = "Kept in Archive."
	}
	remaining, _ := s.store.ListScreeningMessages(r.Context(), p.Actor, area)
	extra := []string{}
	if len(remaining) > 0 {
		extra = append(extra, "dialog", "requests")
	}
	redirectWithToast(w, r, view, area, "", toastState{
		Message:    label,
		UndoAction: "undo_screen",
		UndoID:     msgID,
	}, extra...)
}

func (s *Service) muteDeliveredAddress(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	p, _ := identity.From(r.Context())
	accountID := strings.TrimSpace(r.FormValue("account_id"))
	addr := strings.TrimSpace(r.FormValue("email"))
	view := r.FormValue("return_view")
	area := r.FormValue("return_area")

	rule, _, err := s.syncMgr.MuteDeliveredAddress(r.Context(), p.Actor, accountID, addr)
	if err != nil {
		redirectBack(w, r, view, area, "", "", err.Error())
		return
	}
	redirectWithToast(w, r, view, area, "", toastState{
		Message:    fmt.Sprintf("Kept %s out of your inbox.", rule.Pattern),
		UndoAction: "unmute",
		UndoID:     rule.ID,
	})
}

func (s *Service) saveAddressFromDrawer(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	p, _ := identity.From(r.Context())
	view := r.FormValue("return_view")
	area := r.FormValue("return_area")
	selectedID := r.FormValue("return_m")

	ruleID := strings.TrimSpace(r.FormValue("rule_id"))
	accountID := strings.TrimSpace(r.FormValue("account_id"))
	pattern := strings.TrimSpace(r.FormValue("pattern"))
	if accountID == "" {
		accts, _ := s.accts.List(r.Context(), p.Actor)
		if len(accts) > 0 {
			accountID = accts[0].ID
		}
	}
	if accountID == "" {
		redirectBack(w, r, view, area, selectedID, "", "Connect a mail account in setup before saving an address.")
		return
	}

	sendPolicy := addresses.SendDisabled
	if r.FormValue("can_send") == "1" {
		sendPolicy = addresses.SendViaMailbox
	}
	rule := addresses.Rule{
		ID:                 ruleID,
		OwnerID:            p.Actor,
		AccountID:          accountID,
		Pattern:            pattern,
		FriendlyName:       strings.TrimSpace(r.FormValue("friendly_name")),
		SenderName:         r.PostFormValue("sender_name"),
		AreaID:             strings.TrimSpace(r.FormValue("area_id")),
		DefaultDestination: strings.TrimSpace(r.FormValue("default_destination")),
		SuppressInbox:      r.FormValue("suppress_inbox") == "1",
		ScreenNewSenders:   r.FormValue("screen_new_senders") == "1",
		SendPolicy:         sendPolicy,
		IsOverride:         r.FormValue("is_override") == "1",
	}
	// Preserve send_secret_ref / via_identity policy if editing an existing rule.
	if ruleID != "" {
		if existing, err := s.addrs.GetRule(r.Context(), p.Actor, ruleID); err == nil {
			rule.AccountID = existing.AccountID
			rule.IsOverride = existing.IsOverride
			rule.SendSecretRef = existing.SendSecretRef
			rule.FallbackSendAddressID = existing.FallbackSendAddressID
			rule.Signature = existing.Signature
			if !r.PostForm.Has("sender_name") {
				rule.SenderName = existing.SenderName
			}
			if r.FormValue("can_send") == "1" && existing.SendPolicy == addresses.SendViaIdentity && existing.CanSend() {
				rule.SendPolicy = addresses.SendViaIdentity
			}
		}
	}
	if r.PostForm.Has("signature") {
		rule.Signature = r.PostForm.Get("signature")
	}
	saved, err := s.addrs.UpsertRule(r.Context(), rule)
	if err != nil {
		redirectBack(w, r, view, area, selectedID, "", err.Error())
		return
	}
	if err := s.offerAliasSync(r, saved); err != nil {
		redirectBack(w, r, view, area, selectedID, "", "Rule saved. Enable alias folders in setup.")
		return
	}
	if _, err := s.syncMgr.ReattributeAccount(r.Context(), p.Actor, saved.AccountID); err != nil {
		redirectBack(w, r, view, area, selectedID, "", "Address saved, but existing messages could not all be updated. Save it again to retry.")
		return
	}
	msg := "Address preferences saved."
	if ruleID == "" {
		msg = fmt.Sprintf("Saved rule for %s.", saved.Pattern)
	}
	redirectWithToast(w, r, view, area, selectedID, toastState{Message: msg})
}

func (s *Service) undoAction(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	p, _ := identity.From(r.Context())
	action := strings.TrimSpace(r.FormValue("undo_action"))
	targetID := strings.TrimSpace(r.FormValue("undo_id"))
	dest := strings.TrimSpace(r.FormValue("undo_dest"))
	view := r.FormValue("return_view")
	area := r.FormValue("return_area")

	var err error
	notice := "Undone."
	focusID := targetID
	focusView := view
	switch action {
	case "unarchive":
		err = s.syncMgr.UnarchiveMessage(r.Context(), p.Actor, targetID)
		if dest != "" {
			focusView = dest
		}
		notice = "Moved back."
	case "archive":
		err = s.syncMgr.ArchiveMessage(r.Context(), p.Actor, targetID)
		focusView = "archive"
		notice = "Moved back to Archive."
	case "unlater":
		if dest == "" {
			dest = "inbox"
		}
		err = s.syncMgr.UndeferMessage(r.Context(), p.Actor, targetID, dest)
		focusView = dest
		notice = "Moved back."
	case "later":
		_, _, err = s.syncMgr.DeferMessage(r.Context(), p.Actor, targetID, "none", time.Now())
		focusView = "later"
		notice = "Returned to Later."
	case "move":
		if dest == "" {
			dest = "inbox"
		}
		_, err = s.syncMgr.MoveMessageView(r.Context(), p.Actor, targetID, dest)
		focusView = dest
		notice = "Moved back."
	case "undo_screen":
		_, err = s.syncMgr.UndoReviewNewSender(r.Context(), p.Actor, targetID)
		focusID = ""
		notice = "Returned to New senders."
	case "unmute":
		if rule, gErr := s.addrs.GetRule(r.Context(), p.Actor, targetID); gErr == nil {
			if rule.IsOverride {
				err = s.addrs.DeleteRule(r.Context(), p.Actor, rule.ID)
			} else {
				rule.SuppressInbox = false
				_, err = s.addrs.UpsertRule(r.Context(), rule)
			}
			if err == nil {
				_, err = s.syncMgr.ReattributeAccount(r.Context(), p.Actor, rule.AccountID)
			}
		}
		focusID = ""
		notice = "Address restored to inbox."
	}
	if err != nil {
		redirectBack(w, r, view, area, "", "", err.Error())
		return
	}
	redirectWithToast(w, r, focusView, area, focusID, toastState{Message: notice})
}

func buildAddressMetaForMessage(msg storage.CachedMessage, rules []addresses.Rule, acctByID map[string]accounts.Account) addressButtonMeta {
	acct := acctByID[msg.AccountID]
	email := strings.ToLower(strings.TrimSpace(msg.DeliveredTo))
	if email == "" {
		email = acct.PrimaryEmail
	}
	matched, ok := addresses.ResolveRule(rules, msg.AccountID, acct.PrimaryEmail, email)
	localPart, _, _ := strings.Cut(email, "@")
	title := email
	if localPart != "" {
		title = strings.ToUpper(localPart[:1]) + localPart[1:]
	}

	// Exact rule already exists -> edit it directly.
	if ok && matched.MatchKind == addresses.MatchExact && strings.EqualFold(matched.Pattern, email) {
		return buildAddressMetaForRule(matched, acctByID)
	}
	// Wildcard or plus-tag match -> prepare a sparse one-off override!
	caption := fmt.Sprintf("Delivered to %s.", acct.PrimaryEmail)
	if ok && matched.Pattern != "" {
		caption = fmt.Sprintf("Matched by %s · delivered to %s.", matched.Pattern, acct.PrimaryEmail)
	}
	return addressButtonMeta{
		AccountID:  msg.AccountID,
		Name:       title,
		SenderName: matched.SenderName, Signature: matched.Signature,
		Email:      email,
		MatchKind:  addresses.MatchExact,
		AreaID:     matched.AreaID,
		Dest:       matched.DefaultDestination,
		CanSend:    matched.CanSend(),
		Screen:     matched.ScreenNewSenders,
		Suppress:   matched.SuppressInbox,
		IsOverride: true,
		Caption:    caption,
		Hint:       "Saving creates a rule just for this one-off address.",
	}
}

func buildAddressMetaForRule(r addresses.Rule, acctByID map[string]accounts.Account) addressButtonMeta {
	acct := acctByID[r.AccountID]
	caption := fmt.Sprintf("Alias → %s", acct.PrimaryEmail)
	hint := "Your existing address stays the same."
	switch {
	case strings.EqualFold(r.Pattern, acct.PrimaryEmail):
		caption = "Primary mailbox"
	case r.MatchKind == addresses.MatchWildcardDomain:
		caption = fmt.Sprintf("Subdomain wildcard → %s", acct.PrimaryEmail)
		hint = fmt.Sprintf("Matches any address sent to %s.", strings.TrimPrefix(r.Pattern, "*"))
	case r.IsOverride:
		caption = fmt.Sprintf("One-off override → %s", acct.PrimaryEmail)
	}
	dest := r.DefaultDestination
	if dest == "" {
		dest = addresses.DestInbox
	}
	return addressButtonMeta{
		RuleID:     r.ID,
		AccountID:  r.AccountID,
		Name:       r.FriendlyName,
		SenderName: r.SenderName, Signature: r.Signature,
		Email:      r.Pattern,
		MatchKind:  r.MatchKind,
		AreaID:     r.AreaID,
		Dest:       dest,
		CanSend:    r.CanSend(),
		Screen:     r.ScreenNewSenders,
		Suppress:   r.SuppressInbox,
		IsOverride: r.IsOverride,
		Caption:    caption,
		Hint:       hint,
	}
}

func ruleStateLine(r addresses.Rule) (primary, secondary string) {
	if r.SuppressInbox {
		primary = "Kept out of inbox"
	} else {
		switch r.DefaultDestination {
		case addresses.DestReading:
			primary = "Reading"
		case addresses.DestReceipts:
			primary = "Receipts"
		default:
			primary = "Inbox"
		}
	}
	var notes []string
	if !r.CanSend() {
		notes = append(notes, "Receive only")
	}
	if r.ScreenNewSenders && !r.SuppressInbox && (r.DefaultDestination == "" || r.DefaultDestination == addresses.DestInbox) {
		notes = append(notes, "Screens new senders")
	}
	secondary = strings.Join(notes, " · ")
	return primary, secondary
}

func filterRulesByArea(rules []addresses.Rule, areaID string, overridesOnly bool) []addresses.Rule {
	var out []addresses.Rule
	for _, r := range rules {
		if overridesOnly {
			if r.IsOverride {
				out = append(out, r)
			}
			continue
		}
		if !r.IsOverride && r.AreaID == areaID {
			out = append(out, r)
		}
	}
	return out
}

func boolAttr(b bool) string {
	if b {
		return "1"
	}
	return "0"
}
