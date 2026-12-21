package syncer

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aaronl1011/letterbox/internal/mail/addresses"
	"github.com/aaronl1011/letterbox/internal/mail/mimeparse"
)

const (
	aliasFolderBudget = 12
	aliasStatusBudget = 24
	aliasFlagInterval = 10 * time.Minute
)

// Only the worker writes the catalogue. Keep the last successful inventory
// through transport errors; a failed LIST is not evidence of deletion.
func (p *syncPass) planAliases(ctx context.Context, sess Session, rules []addresses.Rule, force bool) ([]folderTarget, error) {
	m, a := p.manager, p.account
	prefs, err := m.aliasPreferences(ctx, a)
	if err != nil {
		return nil, err
	}
	r, err := m.readAliasReport(ctx, a)
	if err != nil {
		return nil, err
	}
	if prefs[""].choice != "on" || len(aliasCandidates(a.ID, "example", rules)) == 0 {
		if len(r.Folders) > 0 || r.Problem != "" {
			for name, f := range r.Folders {
				if f.Completed.Validity != 0 || f.Problem != "" {
					if err := p.retireFolder(ctx, name); err != nil {
						return nil, err
					}
				}
			}
			return nil, m.saveAliasReport(ctx, a, AliasReport{Folders: map[string]*AliasFolder{}})
		}
		return nil, nil
	}
	p.aliasReport = &r
	r.ListFailed = true
	fs, ok := sess.(FolderSession)
	if !ok {
		r.Problem = "This connection does not support folder discovery."
		return nil, nil
	}
	infos, err := fs.ListFolders(ctx)
	if err != nil {
		r.Problem = "Folder discovery failed. Retrying."
		m.log.Warn("syncer: alias discovery failed", "account", a.ID, "err", err)
		return nil, ctx.Err()
	}
	now := time.Now().Unix()
	r.Checked, r.Problem, r.Backlog, r.ListFailed = now, "", false, false
	pending := make(map[string]bool)
	err = m.store.Durable.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT i.mailbox_name,coalesce(r.name,'') FROM remote_mutations m JOIN identity_ledger i USING(owner_id,account_id,local_msg_id) LEFT JOIN alias_returns r USING(owner_id,account_id,local_msg_id) WHERE m.owner_id=? AND m.account_id=? AND m.status='pending'`, a.OwnerID, a.ID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var src, dst string
			if err := rows.Scan(&src, &dst); err != nil {
				return err
			}
			pending[src] = true
			pending[dst] = true
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	var patterns []string
	for _, rule := range rules {
		patterns = append(patterns, rule.ID+":"+rule.Pattern)
	}
	fingerprint := strings.Join(patterns, "\x00")
	seen := make(map[string]bool)
	var active []*AliasFolder
	for _, info := range infos {
		name := info.Name
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		plan := planAlias(a, info, rules, prefs[name].choice)
		f := r.Folders[name]
		if f == nil {
			f = &AliasFolder{}
			r.Folders[name] = f
		}
		f.FolderInfo, f.Choice, f.Candidates, f.Excluded, f.Missing = info, plan.Choice, plan.Candidates, plan.Excluded, false
		if !f.active() {
			if f.Completed.Validity != 0 || f.Problem != "" {
				if err := p.retireFolder(ctx, name); err != nil {
					return nil, err
				}
			}
			*f = plan
			continue
		}
		// Revision catches a quick off/on or ignore/undo between polls.
		sig := shortHash(fmt.Sprintf("%d:%d:%s\x00%s\x00%s", prefs[""].revision, prefs[name].revision, fingerprint, f.Choice, strings.Join(f.Candidates, "\x00")))
		if f.Signature != sig {
			f.Signature = sig
			f.Low, f.High, f.Unresolved, f.Checked, f.RetryAt = 0, 0, 0, 0, 0
		}
		active = append(active, f)
	}
	for name, f := range r.Folders {
		if seen[name] {
			continue
		}
		if !f.Missing {
			f.Missing = true
			continue
		}
		if pending[name] {
			continue
		}
		if f.Completed.Validity != 0 || f.Problem != "" {
			if err := p.retireFolder(ctx, name); err != nil {
				return nil, err
			}
		}
		delete(r.Folders, name)
	}
	// Oldest outstanding checks go first. Rotate STATUS on IMAP4rev1 rather
	// than opening every folder on every poll.
	slices.SortFunc(active, func(x, y *AliasFolder) int {
		return cmp.Or(cmp.Compare(x.Polled, y.Polled), cmp.Compare(x.Name, y.Name))
	})
	probes := 0
	var due []*AliasFolder
	for _, f := range active {
		if f.RetryAt > now && !force && !pending[f.Name] {
			continue
		}
		if f.Stamp.Validity == 0 && !pending[f.Name] {
			if probes >= aliasStatusBudget {
				if f.Checked == 0 || f.Remaining > 0 {
					r.Backlog = true
				}
				continue
			}
			probes++
			f.Polled = time.Now().UnixNano()
			stamp, err := fs.FolderStatus(ctx, f.Name)
			if err != nil {
				f.failed()
				continue
			}
			f.Stamp = stamp
		}
		// A complete empty STATUS has no headers or flags to check. We
		// still select previously populated folders to reconcile removals.
		if !pending[f.Name] && f.Stamp.Validity != 0 && f.Stamp.Next != 0 && f.Stamp.Count == 0 && f.Completed.Validity == 0 && f.Problem == "" {
			f.Checked, f.Completed = now, f.Stamp
			continue
		}
		flagCheck := f.Stamp.ModSeq == 0 && f.Stamp.Count != 0 && (force || now-f.Checked >= int64(aliasFlagInterval/time.Second))
		if pending[f.Name] || f.Problem != "" || f.Checked == 0 || f.Remaining > 0 || f.Stamp != f.Completed || f.Stamp.Next == 0 || flagCheck {
			due = append(due, f)
		}
	}
	priority := func(f *AliasFolder) int {
		if pending[f.Name] {
			return 0
		}
		if f.Checked == 0 || f.Stamp != f.Completed {
			return 1
		}
		return 2
	}
	slices.SortFunc(due, func(x, y *AliasFolder) int {
		return cmp.Or(cmp.Compare(priority(x), priority(y)), cmp.Compare(x.Checked, y.Checked), cmp.Compare(x.Name, y.Name))
	})
	var targets []folderTarget
	for _, f := range due {
		if len(targets) >= aliasFolderBudget && !pending[f.Name] {
			r.Backlog = true
			break
		}
		targets = append(targets, folderTarget{name: f.Name, specialUse: "alias", alias: f})
	}
	return targets, ctx.Err()
}

func (p *syncPass) finishAliases(ctx context.Context) error {
	r := p.aliasReport
	if r == nil {
		return nil
	}
	for _, f := range r.Folders {
		if f.Problem != "" && r.Problem == "" {
			r.Problem = "Some folders could not be checked. Retrying."
		}
		if f.active() && f.Remaining > 0 && f.Problem == "" {
			r.Backlog = true
		}
	}
	return p.manager.saveAliasReport(ctx, p.account, *r)
}

// Inspect newest unseen UIDs first. Advance only after the matching bodies,
// flags and mailbox checkpoint commit. A new tail never skips older backlog.
func (f *AliasFolder) inspect(ctx context.Context, p *syncPass, fs FolderSession, rules []addresses.Rule, validity uint32, missing []uint32) ([]uint32, error) {
	if f.Completed.Validity != validity {
		f.Low, f.High, f.Unresolved = 0, 0, 0
	}
	batch := make([]uint32, 0, fetchBatchSize)
	f.Remaining = 0
	for i := len(missing) - 1; i >= 0; i-- {
		uid := missing[i]
		if uid >= f.Low && uid <= f.High {
			continue
		}
		if len(batch) < fetchBatchSize {
			batch = append(batch, uid)
			continue
		}
		// A burst larger than one batch leaves a gap above the old range.
		// Reinspect that range later rather than skip any part of the gap.
		if uid > f.High {
			f.Low, f.High = 0, 0
		}
		f.Remaining++
	}
	if len(batch) == 0 {
		return nil, nil
	}
	headers, err := fs.FetchHeaders(ctx, batch)
	if err != nil {
		return nil, err
	}
	var accepted []uint32
	for _, uid := range batch {
		raw, ok := headers[uid]
		if !ok || len(raw) == 0 {
			return nil, fmt.Errorf("alias header missing for UID %d", uid)
		}
		if f.Low == 0 || uid < f.Low {
			f.Low = uid
		}
		f.High = max(f.High, uid)
		if len(raw) > maxAliasHeader {
			continue
		}
		parsed, err := mimeparse.Parse(raw)
		if err != nil {
			continue
		}
		if _, ok := f.attribute(p.account, rules, parsed); ok {
			accepted = append(accepted, uid)
		}
	}
	return accepted, nil
}

var errIncompleteAlias = errors.New("alias body missing or no longer matches its checked header")
