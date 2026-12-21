package syncer

import (
	"context"
	"errors"
	"strings"

	"github.com/emersion/go-imap/v2"
)

// FolderSession is optional. An account that hasn't opted in never invokes it.
type FolderSession interface {
	ListFolders(context.Context) ([]FolderInfo, error)
	FolderStatus(context.Context, string) (FolderStamp, error)
	FetchHeaders(context.Context, []uint32) (map[uint32][]byte, error)
}

type FolderStamp struct {
	Validity, Next, Count uint32
	ModSeq                uint64
}

type FolderInfo struct {
	Name      string
	Delimiter rune
	Attrs     []imap.MailboxAttr
	Stamp     FolderStamp
}

func folderStamp(data *imap.StatusData) FolderStamp {
	if data == nil || data.NumMessages == nil {
		return FolderStamp{}
	}
	return FolderStamp{data.UIDValidity, uint32(data.UIDNext), *data.NumMessages, data.HighestModSeq}
}

func (s *imapSession) statusOptions() *imap.StatusOptions {
	return &imap.StatusOptions{NumMessages: true, UIDValidity: true, UIDNext: true, HighestModSeq: s.client.Caps().Has(imap.CapCondStore)}
}

func personalNamespace(ns *imap.NamespaceData, name string) bool {
	if ns == nil {
		return true
	}
	for _, group := range [][]imap.NamespaceDescriptor{ns.Shared, ns.Other} {
		for _, n := range group {
			if strings.HasPrefix(name, n.Prefix) {
				return false
			}
		}
	}
	for _, n := range ns.Personal {
		if strings.HasPrefix(name, n.Prefix) {
			return true
		}
	}
	return false
}

func (s *imapSession) ListFolders(ctx context.Context) ([]FolderInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	caps := s.client.Caps()
	if caps.Has(imap.CapNamespace) && s.namespaces == nil {
		ns, err := s.client.Namespace().Wait()
		if err != nil {
			return nil, err
		}
		s.namespaces = ns
	}
	opts := &imap.ListOptions{ReturnSpecialUse: caps.Has(imap.CapSpecialUse)}
	if caps.Has(imap.CapListStatus) && !s.plainList {
		opts.ReturnStatus = s.statusOptions()
	}
	boxes, err := s.client.List("", "*", opts).Collect()
	if err != nil && opts.ReturnStatus != nil && ctx.Err() == nil {
		// Some servers advertise LIST-STATUS but reject the combination.
		opts.ReturnStatus = nil
		boxes, err = s.client.List("", "*", opts).Collect()
		s.plainList = err == nil
	}
	if err != nil {
		return nil, err
	}
	var out []FolderInfo
	for _, box := range boxes {
		if personalNamespace(s.namespaces, box.Mailbox) {
			out = append(out, FolderInfo{box.Mailbox, box.Delim, box.Attrs, folderStamp(box.Status)})
		}
	}
	return out, nil
}

func (s *imapSession) FolderStatus(ctx context.Context, name string) (FolderStamp, error) {
	if err := ctx.Err(); err != nil {
		return FolderStamp{}, err
	}
	data, err := s.client.Status(name, s.statusOptions()).Wait()
	return folderStamp(data), err
}

const maxAliasHeader = 64 << 10

func (s *imapSession) FetchHeaders(ctx context.Context, uids []uint32) (map[uint32][]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(uids) == 0 {
		return nil, nil
	}
	var set imap.UIDSet
	for _, uid := range uids {
		set.AddNum(imap.UID(uid))
	}
	section := &imap.FetchItemBodySection{Peek: true, Specifier: imap.PartSpecifierHeader,
		HeaderFields: []string{"Delivered-To", "X-Original-To", "Envelope-To", "Received", "To", "Cc"},
		Partial:      &imap.SectionPartial{Size: maxAliasHeader + 1}}
	bufs, err := s.client.Fetch(set, &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}}).Collect()
	if err != nil {
		return nil, err
	}
	out := make(map[uint32][]byte, len(bufs))
	for _, b := range bufs {
		raw := b.FindBodySection(section)
		if raw == nil {
			return nil, errors.New("missing alias header section")
		}
		out[uint32(b.UID)] = raw
	}
	return out, nil
}
