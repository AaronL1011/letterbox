// Package addresses manages user-defined Areas, mailbox-bound address rules
// (exact, wildcard_domain, plus_tag, sparse overrides), mailbox-scoped delivery
// attribution, and reply-identity resolution.
package addresses

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aaronl1011/letterbox/internal/mail/mimeparse"
	"github.com/aaronl1011/letterbox/internal/mail/storage"
)

const (
	MatchExact          = "exact"
	MatchWildcardDomain = "wildcard_domain"
	MatchPlusTag        = "plus_tag"

	DestInbox    = "inbox"
	DestReading  = "reading"
	DestReceipts = "receipts"

	SendDisabled    = "disabled"
	SendViaMailbox  = "via_mailbox"
	SendViaIdentity = "via_identity"

	ConfidenceVerifiedEnvelope = "verified_envelope"
	ConfidenceHeaderInferred   = "header_inferred"
	ConfidenceAmbiguous        = "ambiguous"
)

// Area is a user-defined grouping of addresses across accounts and domains.
type Area struct {
	ID                   string
	OwnerID              string
	Name                 string
	SortOrder            int
	DefaultSendAddressID string
}

// Rule is a mailbox-bound address rule (exact alias, wildcard subdomain, or sparse override).
type Rule struct {
	ID                    string
	OwnerID               string
	AccountID             string
	MatchKind             string // exact | wildcard_domain | plus_tag
	Pattern               string // normalized lowercase, e.g. dev@example.com or *@mail.example.com
	IsOverride            bool
	FriendlyName          string // private label
	SenderName            string // public From name; empty inherits the owner's default
	AreaID                string
	DefaultDestination    string // inbox | reading | receipts
	SuppressInbox         bool
	ScreenNewSenders      bool
	SendPolicy            string // disabled | via_mailbox | via_identity
	SendSecretRef         string
	FallbackSendAddressID string
	Signature             string
}

// CanSend distinguishes a configured identity from a legacy rule that only
// selected the identity policy without provisioning the credential.
func (r Rule) CanSend() bool {
	return r.SendPolicy == SendViaMailbox || (r.SendPolicy == SendViaIdentity && r.SendSecretRef != "")
}

// Attribution is the deterministic result of attributing a message within a receiving account.
type Attribution struct {
	DeliveredTo string
	Rule        Rule
	Confidence  string // verified_envelope | header_inferred | ambiguous
	Evidence    string
	Matched     bool
}

// ReplyChoice describes the resolved From address when replying to a message.
type ReplyChoice struct {
	FromAddress       string
	SendPolicy        string
	AccountID         string
	SendSecretRef     string
	FallbackNotice    string
	NeedsConfirmation bool
}

// Store reads and writes areas and address rules in durable.db.
type Store struct {
	db *storage.Store
}

func NewStore(db *storage.Store) *Store {
	return &Store{db: db}
}

// EnsureDefaultAreas seeds Personal and Work areas on first access for an owner.
func (s *Store) EnsureDefaultAreas(ctx context.Context, ownerID string) ([]Area, error) {
	areas, err := s.ListAreas(ctx, ownerID)
	if err != nil {
		return nil, err
	}
	if len(areas) > 0 {
		return areas, nil
	}
	now := time.Now().UTC().Format(time.RFC3339)
	defaults := []struct {
		name string
		sort int
	}{
		{name: "Personal", sort: 10},
		{name: "Work", sort: 20},
	}
	err = s.db.Durable.Write(ctx, func(tx *sql.Tx) error {
		for _, d := range defaults {
			id := newID("area")
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO areas(id, owner_id, name, sort_order, default_send_address_id, created_at, updated_at)
				 VALUES (?, ?, ?, ?, '', ?, ?)`,
				id, ownerID, d.name, d.sort, now, now,
			); err != nil {
				return fmt.Errorf("seed area %s: %w", d.name, err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.ListAreas(ctx, ownerID)
}

func (s *Store) ListAreas(ctx context.Context, ownerID string) ([]Area, error) {
	var out []Area
	err := s.db.Durable.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT id, owner_id, name, sort_order, default_send_address_id
			 FROM areas WHERE owner_id = ? ORDER BY sort_order ASC, name ASC`,
			ownerID,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var a Area
			if err := rows.Scan(&a.ID, &a.OwnerID, &a.Name, &a.SortOrder, &a.DefaultSendAddressID); err != nil {
				return err
			}
			out = append(out, a)
		}
		return rows.Err()
	})
	return out, err
}

func (s *Store) CreateArea(ctx context.Context, ownerID, name string) (Area, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return Area{}, errors.New("area name is required")
	}
	now := time.Now().UTC().Format(time.RFC3339)
	a := Area{
		ID:      newID("area"),
		OwnerID: ownerID,
		Name:    name,
	}
	err := s.db.Durable.Write(ctx, func(tx *sql.Tx) error {
		var maxSort int
		_ = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(sort_order), 0) FROM areas WHERE owner_id = ?`, ownerID).Scan(&maxSort)
		a.SortOrder = maxSort + 10
		_, err := tx.ExecContext(ctx,
			`INSERT INTO areas(id, owner_id, name, sort_order, default_send_address_id, created_at, updated_at)
			 VALUES (?, ?, ?, ?, '', ?, ?)`,
			a.ID, a.OwnerID, a.Name, a.SortOrder, now, now,
		)
		return err
	})
	return a, err
}

var ErrSenderName = errors.New("sender name must be a single line of 100 characters or fewer")

func senderName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if !utf8.ValidString(raw) || strings.IndexFunc(raw, unicode.IsControl) >= 0 || utf8.RuneCountInString(name) > 100 {
		return "", ErrSenderName
	}
	return name, nil
}

func (s *Store) DefaultSenderName(ctx context.Context, ownerID string) (string, error) {
	var name string
	err := s.db.Durable.Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT default_name FROM sender_settings WHERE owner_id = ?`, ownerID).Scan(&name)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return name, err
}

func (s *Store) SetDefaultSenderName(ctx context.Context, ownerID, raw string) error {
	name, err := senderName(raw)
	if err != nil {
		return err
	}
	return s.db.Durable.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO sender_settings (owner_id, default_name) VALUES (?, ?)
			ON CONFLICT(owner_id) DO UPDATE SET default_name = excluded.default_name`, ownerID, name)
		return err
	})
}

const ruleColumns = `id, owner_id, account_id, match_kind, pattern, is_override, friendly_name, sender_name,
	area_id, default_destination, suppress_inbox, screen_new_senders,
	send_policy, send_secret_ref, fallback_send_address_id, signature`

func (s *Store) ListRules(ctx context.Context, ownerID string) ([]Rule, error) {
	var out []Rule
	err := s.db.Durable.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT `+ruleColumns+` FROM address_rules WHERE owner_id = ?
			 ORDER BY is_override ASC, match_kind ASC, pattern ASC`,
			ownerID,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			r, err := scanRule(rows)
			if err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

func (s *Store) ListRulesByAccount(ctx context.Context, ownerID, accountID string) ([]Rule, error) {
	var out []Rule
	err := s.db.Durable.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT `+ruleColumns+` FROM address_rules WHERE owner_id = ? AND account_id = ?
			 ORDER BY is_override ASC, match_kind ASC, pattern ASC`,
			ownerID, accountID,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			r, err := scanRule(rows)
			if err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

func (s *Store) GetRule(ctx context.Context, ownerID, ruleID string) (Rule, error) {
	var r Rule
	err := s.db.Durable.Read(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx,
			`SELECT `+ruleColumns+` FROM address_rules WHERE owner_id = ? AND id = ?`,
			ownerID, ruleID,
		)
		var scanErr error
		r, scanErr = scanRule(row)
		return scanErr
	})
	return r, err
}

func (s *Store) UpsertRule(ctx context.Context, r Rule) (Rule, error) {
	pattern, kind, err := NormalizePattern(r.Pattern)
	if err != nil {
		return Rule{}, err
	}
	if r.OwnerID == "" || r.AccountID == "" {
		return Rule{}, errors.New("owner_id and account_id are required")
	}
	r.SenderName, err = senderName(r.SenderName)
	if err != nil {
		return Rule{}, err
	}
	r.Pattern = pattern
	if r.MatchKind == "" {
		r.MatchKind = kind
	}
	if r.FriendlyName == "" {
		r.FriendlyName = pattern
	}
	r.DefaultDestination = sanitizeDest(r.DefaultDestination)
	r.SendPolicy = sanitizeSendPolicy(r.SendPolicy)

	now := time.Now().UTC().Format(time.RFC3339)
	err = s.db.Durable.Write(ctx, func(tx *sql.Tx) error {
		if r.ID == "" {
			var existingID string
			scanErr := tx.QueryRowContext(ctx,
				`SELECT id FROM address_rules WHERE owner_id = ? AND account_id = ? AND match_kind = ? AND pattern = ?`,
				r.OwnerID, r.AccountID, r.MatchKind, r.Pattern,
			).Scan(&existingID)
			if scanErr == nil && existingID != "" {
				r.ID = existingID
			} else {
				r.ID = newID("addr")
			}
		}
		result, execErr := tx.ExecContext(ctx,
			`INSERT INTO address_rules(`+ruleColumns+`, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				account_id = excluded.account_id,
				match_kind = excluded.match_kind,
				pattern = excluded.pattern,
				is_override = excluded.is_override,
				friendly_name = excluded.friendly_name,
				sender_name = excluded.sender_name,
				area_id = excluded.area_id,
				default_destination = excluded.default_destination,
				suppress_inbox = excluded.suppress_inbox,
				screen_new_senders = excluded.screen_new_senders,
				send_policy = excluded.send_policy,
				send_secret_ref = excluded.send_secret_ref,
				fallback_send_address_id = excluded.fallback_send_address_id,
				signature = excluded.signature,
				updated_at = excluded.updated_at
			WHERE address_rules.owner_id = excluded.owner_id`,
			r.ID, r.OwnerID, r.AccountID, r.MatchKind, r.Pattern, boolInt(r.IsOverride), r.FriendlyName, r.SenderName,
			r.AreaID, r.DefaultDestination, boolInt(r.SuppressInbox), boolInt(r.ScreenNewSenders),
			r.SendPolicy, r.SendSecretRef, r.FallbackSendAddressID, r.Signature,
			now, now,
		)
		if execErr != nil {
			return execErr
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return sql.ErrNoRows
		}
		return nil
	})
	return r, err
}

func (s *Store) DeleteRule(ctx context.Context, ownerID, ruleID string) error {
	return s.db.Durable.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`DELETE FROM address_rules WHERE owner_id = ? AND id = ?`,
			ownerID, ruleID,
		)
		return err
	})
}

// --- Pure resolution & delivery attribution logic ---

// NormalizePattern validates and classifies an address pattern:
//   - "*@mail.example.com" -> wildcard_domain
//   - "mail+*@example.com" -> plus_tag
//   - "dev@example.com"    -> exact
func NormalizePattern(raw string) (pattern, kind string, err error) {
	p := strings.ToLower(strings.TrimSpace(raw))
	at := strings.LastIndexByte(p, '@')
	if at <= 0 || at >= len(p)-1 || strings.ContainsAny(p, " \t\r\n<>\"'") {
		return "", "", fmt.Errorf("invalid address pattern %q", raw)
	}
	local, domain := p[:at], p[at+1:]
	if !strings.Contains(domain, ".") {
		return "", "", fmt.Errorf("invalid domain in pattern %q", raw)
	}
	if local == "*" {
		return "*@" + domain, MatchWildcardDomain, nil
	}
	if strings.HasSuffix(local, "+*") && len(local) > 2 {
		return local + "@" + domain, MatchPlusTag, nil
	}
	if strings.Contains(local, "*") {
		return "", "", fmt.Errorf("unsupported wildcard syntax %q (use *@domain or local+*@domain)", raw)
	}
	return local + "@" + domain, MatchExact, nil
}

// ResolveRule deterministically resolves addr within a single receiving account:
// exact (incl. sparse overrides) -> plus_tag -> wildcard_domain -> account primary fallback.
func ResolveRule(rules []Rule, accountID, primaryEmail, addr string) (Rule, bool) {
	addr = strings.ToLower(strings.TrimSpace(addr))
	primaryEmail = strings.ToLower(strings.TrimSpace(primaryEmail))
	local, domain, ok := splitEmail(addr)
	if !ok {
		return primaryFallback(rules, accountID, primaryEmail)
	}
	baseLocal := local
	if plus := strings.IndexByte(local, '+'); plus > 0 {
		baseLocal = local[:plus]
	}

	var exactMatch, plusMatch, wildcardMatch *Rule
	for i := range rules {
		r := &rules[i]
		if r.AccountID != accountID {
			continue
		}
		switch r.MatchKind {
		case MatchExact:
			if r.Pattern == addr {
				if exactMatch == nil || r.IsOverride {
					exactMatch = r
				}
			}
		case MatchPlusTag:
			// pattern is "<base>+*@<domain>"
			if r.Pattern == baseLocal+"+*@"+domain && strings.Contains(local, "+") {
				if plusMatch == nil {
					plusMatch = r
				}
			}
		case MatchWildcardDomain:
			if r.Pattern == "*@"+domain {
				if wildcardMatch == nil {
					wildcardMatch = r
				}
			}
		}
	}

	if exactMatch != nil {
		return *exactMatch, true
	}
	if plusMatch != nil {
		return *plusMatch, true
	}
	if wildcardMatch != nil {
		return *wildcardMatch, true
	}
	return Rule{}, false
}

// AttributeInbound attributes an incoming message strictly within its receiving account.
func AttributeInbound(rules []Rule, accountID, primaryEmail string, parsed mimeparse.Parsed) Attribution {
	primaryEmail = strings.ToLower(strings.TrimSpace(primaryEmail))

	// Providers can stamp Delivered-To with the final mailbox after expanding
	// an alias. Keep that match in reserve while looking for the original recipient.
	var primaryEnvelope Attribution
	for _, ev := range parsed.DeliveryEvidence {
		if r, matched := ResolveRule(rules, accountID, primaryEmail, ev.Email); matched {
			attr := Attribution{
				DeliveredTo: ev.Email,
				Rule:        r,
				Confidence:  ConfidenceVerifiedEnvelope,
				Evidence:    ev.Header + ": " + ev.Email,
				Matched:     true,
			}
			if !strings.EqualFold(ev.Email, primaryEmail) {
				return attr
			}
			if !primaryEnvelope.Matched {
				primaryEnvelope = attr
			}
		}
	}

	// To / Cc headers filtered strictly to rules bound to this receiving account.
	type cand struct {
		email string
		rule  Rule
		hdr   string
	}
	var matches []cand
	seen := make(map[string]struct{})
	checkList := func(hdr string, addrs []mimeparse.Address) {
		for _, a := range addrs {
			if _, dup := seen[a.Email]; dup {
				continue
			}
			if r, matched := ResolveRule(rules, accountID, primaryEmail, a.Email); matched {
				seen[a.Email] = struct{}{}
				matches = append(matches, cand{email: a.Email, rule: r, hdr: hdr})
			}
		}
	}
	checkList("To", parsed.To)
	checkList("Cc", parsed.Cc)

	// Only infer an alias over a known mailbox delivery when it is the sole
	// matching recipient. Don't guess between aliases or downgrade direct mail.
	if primaryEnvelope.Matched && (len(matches) != 1 || strings.EqualFold(matches[0].email, primaryEmail)) {
		return primaryEnvelope
	}
	if len(matches) == 1 {
		return Attribution{
			DeliveredTo: matches[0].email,
			Rule:        matches[0].rule,
			Confidence:  ConfidenceHeaderInferred,
			Evidence:    matches[0].hdr + ": " + matches[0].email,
			Matched:     true,
		}
	}
	if len(matches) > 1 {
		best := matches[0]
		for _, m := range matches[1:] {
			if specificity(m.rule) > specificity(best.rule) {
				best = m
			}
		}
		return Attribution{
			DeliveredTo: best.email,
			Rule:        best.rule,
			Confidence:  ConfidenceAmbiguous,
			Evidence:    "multiple recipients matched (" + best.hdr + ": " + best.email + ")",
			Matched:     true,
		}
	}

	// Fallback to mailbox primary rule (e.g. Bcc without envelope header).
	if fb, ok := primaryFallback(rules, accountID, primaryEmail); ok {
		return Attribution{
			DeliveredTo: primaryEmail,
			Rule:        fb,
			Confidence:  ConfidenceAmbiguous,
			Evidence:    "mailbox primary fallback",
			Matched:     true,
		}
	}
	return Attribution{
		DeliveredTo: primaryEmail,
		Confidence:  ConfidenceAmbiguous,
		Evidence:    "mailbox primary fallback",
		Matched:     false,
	}
}

// AttributeSent attributes a message in the Sent folder off its From: header, constrained to accountID.
func AttributeSent(rules []Rule, accountID, primaryEmail string, parsed mimeparse.Parsed) Attribution {
	primaryEmail = strings.ToLower(strings.TrimSpace(primaryEmail))
	if parsed.From.Email != "" {
		if r, matched := ResolveRule(rules, accountID, primaryEmail, parsed.From.Email); matched {
			return Attribution{
				DeliveredTo: parsed.From.Email,
				Rule:        r,
				Confidence:  ConfidenceVerifiedEnvelope,
				Evidence:    "From: " + parsed.From.Email,
				Matched:     true,
			}
		}
	}
	if fb, ok := primaryFallback(rules, accountID, primaryEmail); ok {
		return Attribution{
			DeliveredTo: primaryEmail,
			Rule:        fb,
			Confidence:  ConfidenceHeaderInferred,
			Evidence:    "sent mailbox fallback",
			Matched:     true,
		}
	}
	return Attribution{
		DeliveredTo: primaryEmail,
		Confidence:  ConfidenceHeaderInferred,
		Evidence:    "sent mailbox fallback",
	}
}

// ResolveReplyIdentity chooses the authorised From address for replying to an attributed message.
// Never silently upgrades a receive-only address to sendable.
func ResolveReplyIdentity(rules []Rule, attr Attribution, primaryEmail string) ReplyChoice {
	primaryEmail = strings.ToLower(strings.TrimSpace(primaryEmail))
	r := attr.Rule

	if r.CanSend() && attr.DeliveredTo != "" {
		return ReplyChoice{
			FromAddress:       attr.DeliveredTo,
			SendPolicy:        r.SendPolicy,
			AccountID:         r.AccountID,
			SendSecretRef:     r.SendSecretRef,
			NeedsConfirmation: attr.Confidence == ConfidenceAmbiguous,
		}
	}

	// Receive-only rule: pick explicit fallback_send_address_id or account primary.
	fallbackEmail := primaryEmail
	fallbackPolicy := SendViaMailbox
	fallbackSecret := ""
	if r.FallbackSendAddressID != "" {
		for _, cand := range rules {
			if cand.ID == r.FallbackSendAddressID && cand.CanSend() && cand.MatchKind == MatchExact {
				fallbackEmail = cand.Pattern
				fallbackPolicy = cand.SendPolicy
				fallbackSecret = cand.SendSecretRef
				break
			}
		}
	}
	return ReplyChoice{
		FromAddress:       fallbackEmail,
		SendPolicy:        fallbackPolicy,
		AccountID:         r.AccountID,
		SendSecretRef:     fallbackSecret,
		FallbackNotice:    fmt.Sprintf("%s is receive-only — replying from %s instead.", attr.DeliveredTo, fallbackEmail),
		NeedsConfirmation: true,
	}
}

func primaryFallback(rules []Rule, accountID, primaryEmail string) (Rule, bool) {
	var first *Rule
	for i := range rules {
		r := &rules[i]
		if r.AccountID != accountID {
			continue
		}
		if r.MatchKind == MatchExact && r.Pattern == primaryEmail {
			return *r, true
		}
		if first == nil && r.MatchKind == MatchExact {
			first = r
		}
	}
	if first != nil {
		return *first, true
	}
	return Rule{}, false
}

func specificity(r Rule) int {
	switch r.MatchKind {
	case MatchExact:
		if r.IsOverride {
			return 4
		}
		return 3
	case MatchPlusTag:
		return 2
	case MatchWildcardDomain:
		return 1
	default:
		return 0
	}
}

func splitEmail(s string) (local, domain string, ok bool) {
	at := strings.LastIndexByte(s, '@')
	if at <= 0 || at >= len(s)-1 {
		return "", "", false
	}
	return s[:at], s[at+1:], true
}

func sanitizeDest(d string) string {
	switch strings.ToLower(strings.TrimSpace(d)) {
	case DestReading:
		return DestReading
	case DestReceipts:
		return DestReceipts
	default:
		return DestInbox
	}
}

func sanitizeSendPolicy(p string) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case SendViaMailbox:
		return SendViaMailbox
	case SendViaIdentity:
		return SendViaIdentity
	default:
		return SendDisabled
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

type scanner interface {
	Scan(dest ...any) error
}

func scanRule(s scanner) (Rule, error) {
	var r Rule
	var isOverride, suppress, screen int
	err := s.Scan(
		&r.ID, &r.OwnerID, &r.AccountID, &r.MatchKind, &r.Pattern, &isOverride, &r.FriendlyName, &r.SenderName,
		&r.AreaID, &r.DefaultDestination, &suppress, &screen,
		&r.SendPolicy, &r.SendSecretRef, &r.FallbackSendAddressID, &r.Signature,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Rule{}, sql.ErrNoRows
		}
		return Rule{}, err
	}
	r.IsOverride = isOverride != 0
	r.SuppressInbox = suppress != 0
	r.ScreenNewSenders = screen != 0
	return r, nil
}

func newID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}
