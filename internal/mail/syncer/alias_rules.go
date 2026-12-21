package syncer

import (
	"context"
	"net/mail"
	"slices"
	"strings"

	"github.com/aaronl1011/letterbox/internal/mail/accounts"
	"github.com/aaronl1011/letterbox/internal/mail/addresses"
	"github.com/aaronl1011/letterbox/internal/mail/mimeparse"
)

func (m *Manager) archivedAlias(ctx context.Context, a accounts.Account, id string, report *AliasReport, rules []addresses.Rule, parsed mimeparse.Parsed, fallback addresses.Attribution) (addresses.Attribution, error) {
	name, validity, err := m.aliasReturn(ctx, a, id)
	if err != nil {
		return fallback, err
	}
	f := report.Folders[name]
	if f.active() && (f.Stamp.Validity == validity || f.Stamp.Validity == 0 && f.Completed.Validity == validity) {
		if attr, ok := f.attribute(a, rules, parsed); ok {
			return attr, nil
		}
	}
	return fallback, nil
}

// Folder labels narrow the set of recipients. They never prove delivery.
func aliasCandidates(accountID, label string, rules []addresses.Rule) []string {
	if label == "" || strings.ContainsAny(label, "@*<>\"()[]\\ \t\r\n") {
		return nil
	}
	label = strings.ToLower(label)
	var out []string
	for _, r := range rules {
		if r.AccountID != accountID || (r.MatchKind != addresses.MatchWildcardDomain && r.MatchKind != addresses.MatchPlusTag) {
			continue
		}
		candidate := strings.Replace(r.Pattern, "*", label, 1)
		if parsed, err := mail.ParseAddress(candidate); err == nil && parsed.Address == candidate && !slices.Contains(out, candidate) {
			out = append(out, candidate)
		}
	}
	slices.Sort(out)
	return out
}

func folderLabel(a accounts.Account, info FolderInfo) (string, string) {
	label := info.Name
	if info.Delimiter != 0 {
		parent, leaf, nested := strings.Cut(label, string(info.Delimiter))
		if nested {
			if !strings.EqualFold(parent, "INBOX") || strings.ContainsRune(leaf, info.Delimiter) {
				return "", "Outside alias folders"
			}
			label = leaf
		}
	}
	if strings.EqualFold(info.Name, a.SentMailbox) || strings.EqualFold(info.Name, a.ArchiveMailbox) || IsUnsafeAutoPurgeMailbox(info.Name) {
		return "", "Reserved folder"
	}
	for _, attr := range info.Attrs {
		switch strings.ToLower(string(attr)) {
		case `\haschildren`, `\hasnochildren`, `\noinferiors`, `\marked`, `\unmarked`, `\subscribed`:
		default: // Includes special-use roles, virtual, remote and non-selectable folders.
			return "", "System or unavailable folder"
		}
	}
	switch strings.ToLower(strings.TrimSpace(label)) {
	case "inbox", "sent", "sent mail", "sent items", "sent messages", "drafts", "draft", "archive", "archives", "trash", "deleted", "deleted items", "deleted messages", "bin", "junk", "junk mail", "junk e-mail", "spam", "bulk mail", "all mail", "all", "flagged", "starred", "important", "outbox", "shared", "public", "snoozed", "scheduled":
		return "", "Reserved folder"
	}
	if strings.HasPrefix(label, "#") || strings.HasPrefix(label, "[Gmail]") {
		return "", "Reserved namespace"
	}
	return label, ""
}

func planAlias(a accounts.Account, info FolderInfo, rules []addresses.Rule, choice string) AliasFolder {
	label, excluded := folderLabel(a, info)
	candidates := aliasCandidates(a.ID, label, rules)
	if excluded == "" && len(candidates) == 0 {
		excluded = "No compatible address"
	}
	if choice != "ignore" && !slices.Contains(candidates, choice) {
		choice = ""
	}
	return AliasFolder{FolderInfo: info, Candidates: candidates, Choice: choice, Excluded: excluded}
}

func (f *AliasFolder) active() bool {
	return f != nil && f.Excluded == "" && !f.Missing && f.Choice != "ignore" && len(f.Candidates) > 0
}

func (f *AliasFolder) attribute(a accounts.Account, rules []addresses.Rule, parsed mimeparse.Parsed) (addresses.Attribution, bool) {
	attr := addresses.AttributeInbound(rules, a.ID, a.PrimaryEmail, parsed)
	if !f.active() {
		return attr, false
	}
	if attr.Confidence == addresses.ConfidenceVerifiedEnvelope && !strings.EqualFold(attr.DeliveredTo, a.PrimaryEmail) {
		return attr, slices.Contains(f.Candidates, attr.DeliveredTo)
	}
	// A provider may expand the subdomain to a +tag before the last hop.
	// Accept that rewrite only as corroboration for a matching visible alias.
	local, domain, _ := strings.Cut(a.PrimaryEmail, "@")
	label, _ := folderLabel(a, f.FolderInfo)
	for _, ev := range parsed.DeliveryEvidence {
		if strings.EqualFold(ev.Email, a.PrimaryEmail) {
			continue
		}
		if attr.Confidence != addresses.ConfidenceHeaderInferred || !strings.EqualFold(ev.Email, local+"+"+label+"@"+domain) {
			return attr, false
		}
	}
	if attr.Confidence == addresses.ConfidenceHeaderInferred {
		return attr, slices.Contains(f.Candidates, attr.DeliveredTo)
	}
	if f.Choice == "" || len(parsed.To)+len(parsed.Cc) != 0 {
		return attr, false
	}
	rule, ok := addresses.ResolveRule(rules, a.ID, a.PrimaryEmail, f.Choice)
	if !ok {
		return attr, false
	}
	return addresses.Attribution{DeliveredTo: f.Choice, Rule: rule, Matched: true, Confidence: addresses.ConfidenceAmbiguous, Evidence: "Owner-selected alias folder: " + f.Name}, true
}
