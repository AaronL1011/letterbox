// Package webmail is Letterbox's webmail module: it wires storage, automatic
// server discovery, accounts, address rules, supervised IMAP IDLE syncing,
// live cache→SSE invalidations, strict-CSP pages, and sandboxed message bodies.
package webmail

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/aaronl1011/letterbox/internal/mail/accounts"
	"github.com/aaronl1011/letterbox/internal/mail/addresses"
	"github.com/aaronl1011/letterbox/internal/mail/discover"
	"github.com/aaronl1011/letterbox/internal/mail/live"
	"github.com/aaronl1011/letterbox/internal/mail/mimeparse"
	"github.com/aaronl1011/letterbox/internal/mail/sanitize"
	"github.com/aaronl1011/letterbox/internal/mail/sender"
	"github.com/aaronl1011/letterbox/internal/mail/storage"
	"github.com/aaronl1011/letterbox/internal/mail/syncer"
	"github.com/aaronl1011/letterbox/internal/platform/config"
	"github.com/aaronl1011/letterbox/internal/platform/httpx"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
	"github.com/aaronl1011/letterbox/internal/platform/kernel"
	"github.com/aaronl1011/letterbox/internal/platform/secrets"
	"github.com/aaronl1011/letterbox/internal/ui"
)

// Service holds Letterbox's initialized mail subsystems.
type Service struct {
	k         *kernel.Kernel
	store     *storage.Store
	addrs     *addresses.Store
	accts     *accounts.Store
	broker    *live.Broker
	syncMgr   *syncer.Manager
	sendMgr   *sender.Manager
	discover  *discover.Service
	tester    accounts.Tester
	backend   syncer.Backend
	transport sender.Transport
}

// Store returns the underlying two-plane storage handle.
func (s *Service) Store() *storage.Store { return s.store }

// Addresses returns the address-rules & areas store.
func (s *Service) Addresses() *addresses.Store { return s.addrs }

// Accounts returns the connected mail accounts store.
func (s *Service) Accounts() *accounts.Store { return s.accts }

// Broker returns the cache→SSE invalidation broker.
func (s *Service) Broker() *live.Broker { return s.broker }

// Syncer returns the supervised IMAP sync manager.
func (s *Service) Syncer() *syncer.Manager { return s.syncMgr }

// Sender returns the supervised outbound SMTP/Sent-APPEND manager.
func (s *Service) Sender() *sender.Manager { return s.sendMgr }

// SetTestDependencies overrides network-facing discovery, account tester, and IMAP
// backend for deterministic integration tests.
func (s *Service) SetTestDependencies(d *discover.Service, t accounts.Tester, b syncer.Backend) {
	if d != nil {
		s.discover = d
	}
	if t != nil {
		s.tester = t
	}
	if b != nil {
		s.backend = b
		if s.store != nil {
			if s.syncMgr != nil {
				s.syncMgr.StopAll()
			}
			s.syncMgr = syncer.NewManager(s.store, s.accts, s.addrs, s.broker, b, s.k.Log)
		}
	}
}

// SetTestTransport overrides SMTP submission / IMAP Sent APPEND transport and undo window for tests.
func (s *Service) SetTestTransport(tr sender.Transport, undoWindow time.Duration) {
	s.transport = tr
	if s.sendMgr != nil {
		s.sendMgr.SetTransport(tr, undoWindow)
	}
}

// Module registers Letterbox's webmail shell, setup UI, and syncer lifecycle on the kernel.
func Module(out ...**Service) kernel.Module {
	return kernel.ModuleFunc{ID: "webmail", Fn: func(k *kernel.Kernel) error {
		svc := &Service{
			k:         k,
			discover:  discover.New(),
			tester:    accounts.LiveTester{},
			backend:   syncer.IMAPBackend{},
			transport: sender.LiveTransport{},
		}
		if len(out) > 0 && out[0] != nil {
			*out[0] = svc
		}

		k.OnStart(func(ctx context.Context) error {
			key, err := secrets.KeyFromEnv(k.Config.Get, k.Config.DataDir, k.Config.Env == config.Prod)
			if err != nil {
				return fmt.Errorf("webmail: secret key: %w", err)
			}
			st, err := storage.Open(ctx, k.Config.DataDir, key)
			if err != nil {
				return fmt.Errorf("webmail: open storage: %w", err)
			}
			svc.store = st
			svc.addrs = addresses.NewStore(st)
			svc.accts = accounts.NewStore(st, svc.addrs)
			svc.broker = live.New(k.Bus.Conn)
			svc.syncMgr = syncer.NewManager(st, svc.accts, svc.addrs, svc.broker, svc.backend, k.Log)
			svc.sendMgr = sender.NewManager(st, svc.accts, svc.addrs, svc.broker, k.Log)
			svc.sendMgr.Transport = svc.transport
			svc.sendMgr.OnSent = func(_, accountID string) {
				if svc.syncMgr != nil {
					svc.syncMgr.TriggerSync(accountID)
				}
			}
			svc.sendMgr.Start(ctx)
			if err := svc.syncMgr.StartAll(ctx); err != nil {
				k.Log.Warn("webmail: start sync workers", "err", err)
			}
			return nil
		})
		k.OnStop(func(context.Context) error {
			if svc.sendMgr != nil {
				svc.sendMgr.Stop()
			}
			if svc.syncMgr != nil {
				svc.syncMgr.StopAll()
			}
			if svc.store != nil {
				return svc.store.Close()
			}
			return nil
		})

		// Main mail shell & live views.
		k.Handle("GET /{$}", k.RequireUser(http.HandlerFunc(svc.index)))
		k.Handle("GET /mail/list", k.RequireUser(http.HandlerFunc(svc.listPartial)))
		k.Handle("GET /mail/outbound/bar", k.RequireUser(http.HandlerFunc(svc.outboundBarPartial)))
		k.Handle("GET /mail/messages/{id}/body",
			k.RequireUser(httpx.WithCSP(httpx.SandboxedBodyCSP)(http.HandlerFunc(svc.messageBody))))
		k.Handle("GET /mail/messages/{id}/attachments/{attID}",
			k.RequireUser(http.HandlerFunc(svc.downloadAttachment)))
		k.Handle("GET /mail/messages/{id}/cid/{cid}",
			k.RequireUser(http.HandlerFunc(svc.serveCID)))
		k.Handle("GET /mail/stream", k.RequireUser(http.HandlerFunc(svc.stream)))

		// M2: Compose, durable drafts, undo-send queue, and remote IMAP writeback actions.
		k.AccountSettings = svc.senderSettings
		k.Handle("POST /account/sender-name", k.RequireUser(http.HandlerFunc(svc.saveSenderName)))
		k.Handle("POST /mail/sender-preview", k.RequireUser(http.HandlerFunc(svc.senderPreview)))
		k.Handle("GET /compose", k.RequireUser(http.HandlerFunc(svc.composePage)))
		k.Handle("POST /mail/recipients", k.RequireUser(http.HandlerFunc(svc.suggestions)))
		k.Handle("POST /mail/drafts/{id}/files", k.RequireUser(http.HandlerFunc(svc.uploadFile)))
		k.Handle("POST /setup/areas/{id}/from", k.RequireUser(http.HandlerFunc(svc.areaFrom)))
		k.Handle("POST /setup/accounts/{id}/reconnect", k.RequireUser(http.HandlerFunc(svc.reconnect)))
		k.Handle("POST /mail/drafts/save", k.RequireUser(http.HandlerFunc(svc.saveDraft)))
		k.Handle("POST /mail/drafts/{id}/delete", k.RequireUser(http.HandlerFunc(svc.deleteDraft)))
		k.Handle("POST /mail/send", k.RequireUser(http.HandlerFunc(svc.sendMail)))
		k.Handle("POST /mail/outbound/{id}/cancel", k.RequireUser(http.HandlerFunc(svc.cancelOutbound)))
		k.Handle("POST /mail/outbound/{id}/dismiss", k.RequireUser(http.HandlerFunc(svc.dismissOutbound)))
		k.Handle("POST /mail/messages/{id}/archive", k.RequireUser(http.HandlerFunc(svc.archiveMessage)))
		k.Handle("POST /mail/messages/{id}/unarchive", k.RequireUser(http.HandlerFunc(svc.unarchiveMessage)))
		k.Handle("POST /mail/messages/{id}/reading", k.RequireUser(http.HandlerFunc(svc.keepForReading)))
		k.Handle("POST /mail/messages/{id}/read", k.RequireUser(http.HandlerFunc(svc.markRead)))
		k.Handle("POST /mail/messages/{id}/unread", k.RequireUser(http.HandlerFunc(svc.markUnread)))

		// M3: Calm workflows — Later deferrals, New senders screening, Your addresses drawer, per-message remote images & Undo.
		k.Handle("POST /mail/messages/{id}/later", k.RequireUser(http.HandlerFunc(svc.deferMessage)))
		k.Handle("POST /mail/messages/{id}/unlater", k.RequireUser(http.HandlerFunc(svc.undeferMessage)))
		k.Handle("POST /mail/messages/{id}/remote-images", k.RequireUser(http.HandlerFunc(svc.toggleRemoteImages)))
		k.Handle("POST /mail/screening/{id}", k.RequireUser(http.HandlerFunc(svc.reviewNewSender)))
		k.Handle("POST /mail/addresses/save", k.RequireUser(http.HandlerFunc(svc.saveAddressFromDrawer)))
		k.Handle("POST /mail/addresses/mute", k.RequireUser(http.HandlerFunc(svc.muteDeliveredAddress)))
		k.Handle("POST /mail/undo", k.RequireUser(http.HandlerFunc(svc.undoAction)))

		// Account setup, auto-discovery, areas, and address rules.
		k.Handle("GET /setup", k.RequireUser(http.HandlerFunc(svc.setupPage)))
		k.Handle("POST /setup/accounts/{id}/aliases", k.RequireUser(http.HandlerFunc(svc.configureAliases)))
		k.Handle("POST /setup/discover", k.RequireUser(http.HandlerFunc(svc.discoverServer)))
		k.Handle("POST /setup/accounts", k.RequireUser(http.HandlerFunc(svc.connectAccount)))
		k.Handle("POST /setup/accounts/{id}/sync", k.RequireUser(http.HandlerFunc(svc.syncAccountNow)))
		k.Handle("POST /setup/accounts/{id}/delete", k.RequireUser(http.HandlerFunc(svc.deleteAccount)))
		k.Handle("POST /setup/areas", k.RequireUser(http.HandlerFunc(svc.createArea)))
		k.Handle("POST /setup/addresses", k.RequireUser(http.HandlerFunc(svc.saveAddressRule)))
		k.Handle("POST /setup/addresses/{id}/delete", k.RequireUser(http.HandlerFunc(svc.deleteAddressRule)))

		k.HandleFunc("/", svc.notFound)
		return nil
	}}
}

type viewItem struct {
	Key   string
	Title string
}

var navViews = []viewItem{
	{Key: "inbox", Title: "Inbox"},
	{Key: "later", Title: "Later"},
	{Key: "reading", Title: "Reading"},
	{Key: "receipts", Title: "Receipts"},
	{Key: "drafts", Title: "Drafts"},
	{Key: "sent", Title: "Sent"},
	{Key: "archive", Title: "Archive"},
}

type markState struct {
	HasMail bool
	Animate bool
}

func headerMark(r *http.Request, counts map[string]int) markState {
	// CountViews groups by folder: the Inbox row exists even when all its mail is read.
	_, hasMail := counts["inbox"]
	// Folder, search and message links all load a new document within the same shell.
	ref, _ := url.Parse(r.Referer())
	internal := ref != nil && ref.Host == r.Host && (ref.Path == "/" || ref.Path == "/compose" || ref.Path == "/setup")
	return markState{HasMail: hasMail, Animate: r.Method == http.MethodGet && !internal}
}

// Compose and setup have no active area filter or folder badges.
func (s *Service) unfilteredMark(r *http.Request) markState {
	p, _ := identity.From(r.Context())
	counts, _ := s.store.CountViews(r.Context(), p.Actor, "all")
	return headerMark(r, counts)
}

type pageData struct {
	Mark                markState
	View                string
	ViewTitle           string
	Area                string
	AreaTitle           string
	Areas               []addresses.Area
	AreaNames           map[string]string
	ViewCounts          map[string]int
	AccountCount        int
	Accounts            []accounts.Account
	AccountByID         map[string]accounts.Account
	Rules               []addresses.Rule
	Screening           []storage.CachedMessage
	Query               string
	Messages            []storage.CachedMessage
	Drafts              []storage.Draft
	OutboundOps         []storage.OutboundOp
	Selected            *storage.CachedMessage
	SelectedIndex       int
	SelectedAllowImages bool
	SourceFolder        string
	RestoreUnavailable  bool
	Attachments         []storage.AttachmentMeta
	Reply               *composeFormState
	DefaultSenderName   string
	SendOptions         []sender.SendableOption
	ShowReply           bool
	Toast               *toastState
	OpenDialog          string
	Notice              string
	ErrorMsg            string
	MobileReading       bool
	Revision            uint64
}

type setupPageData struct {
	Aliases     map[string]syncer.AliasReport
	Areas       []addresses.Area
	AreaNames   map[string]string
	Accounts    []accounts.Account
	AccountByID map[string]accounts.Account
	Rules       []addresses.Rule
	Notice      string
	ErrorMsg    string
	Form        connectFormState
}

type connectFormState struct {
	Email          string
	Name           string
	Username       string
	IMAPHost       string
	IMAPPort       int
	IMAPTLS        string
	SMTPHost       string
	SMTPPort       int
	SMTPTLS        string
	AppendSent     bool
	ArchiveMailbox string
	SentMailbox    string
	ProviderHint   string
	AreaID         string
	DiscoverNote   string
	Discovered     bool
	ShowManual     bool
}

func defaultConnectForm(areas []addresses.Area) connectFormState {
	areaID := ""
	if len(areas) > 0 {
		areaID = areas[0].ID
	}
	return connectFormState{
		IMAPPort:       993,
		IMAPTLS:        discover.TLSImplicit,
		SMTPPort:       465,
		SMTPTLS:        discover.TLSImplicit,
		AppendSent:     true,
		ArchiveMailbox: "Archive",
		SentMailbox:    "Sent",
		AreaID:         areaID,
	}
}

func normalizeView(raw string) (string, string) {
	for _, v := range navViews {
		if v.Key == raw {
			return v.Key, v.Title
		}
	}
	return "inbox", "Inbox"
}

func resolveArea(raw string, areas []addresses.Area) (string, string) {
	if raw == "" || raw == "all" {
		return "all", "Everything"
	}
	for _, a := range areas {
		if a.ID == raw || strings.EqualFold(a.Name, raw) {
			return a.ID, a.Name
		}
	}
	return "all", "Everything"
}

func (s *Service) buildPageData(r *http.Request) (pageData, error) {
	ctx := r.Context()
	p, _ := identity.From(ctx)
	ownerID := p.Actor

	// Sample before reading any part of the page. Concurrent commits can
	// cause a redundant refresh, but never stamp old content with a new ID.
	rev, err := s.store.CacheRevision(ctx, ownerID)
	if err != nil {
		return pageData{}, err
	}
	areas, err := s.addrs.EnsureDefaultAreas(ctx, ownerID)
	if err != nil {
		return pageData{}, err
	}
	areaNames := make(map[string]string, len(areas))
	for _, a := range areas {
		areaNames[a.ID] = a.Name
	}

	view, viewTitle := normalizeView(r.URL.Query().Get("view"))
	area, areaTitle := resolveArea(r.URL.Query().Get("area"), areas)
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	selectedID := strings.TrimSpace(r.URL.Query().Get("m"))

	var (
		msgs   []storage.CachedMessage
		drafts []storage.Draft
	)
	if view == "drafts" && query == "" {
		drafts, err = s.store.ListDrafts(ctx, ownerID)
		if err != nil {
			return pageData{}, err
		}
	} else {
		msgs, err = s.store.ListMessages(ctx, ownerID, view, area, query)
		if err != nil {
			return pageData{}, err
		}
	}
	counts, err := s.store.CountViews(ctx, ownerID, area)
	if err != nil {
		return pageData{}, err
	}
	counts["drafts"], err = s.store.CountDrafts(ctx, ownerID)
	if err != nil {
		return pageData{}, err
	}
	ids, err := s.sendMgr.Identities(ctx, ownerID)
	if err != nil {
		return pageData{}, err
	}
	accts, rules := ids.Accounts, ids.Rules
	acctByID := make(map[string]accounts.Account, len(accts))
	for _, a := range accts {
		acctByID[a.ID] = a
	}
	screening, err := s.store.ListScreeningMessages(ctx, ownerID, area)
	if err != nil {
		return pageData{}, err
	}
	outboundOps, err := s.store.ListActiveOutbound(ctx, ownerID)
	if err != nil {
		return pageData{}, err
	}

	var selected *storage.CachedMessage
	selectedIdx := 0
	for i := range msgs {
		if msgs[i].LocalMsgID == selectedID {
			selected = &msgs[i]
			selectedIdx = i
			break
		}
	}
	if selected == nil && len(msgs) > 0 && r.URL.Query().Get("editing") != "1" {
		selected = &msgs[0]
		selectedIdx = 0
	}

	var atts []storage.AttachmentMeta
	var replyForm *composeFormState
	var sendOpts []sender.SendableOption
	var selectedAllowImages, restoreUnavailable bool
	var sourceFolder string
	showReply := r.URL.Query().Get("reply") == "1" || r.URL.Query().Get("reply") == "all"
	if selected != nil {
		atts, _ = s.store.ListAttachments(ctx, ownerID, selected.LocalMsgID)
		if rec, err := s.store.LookupIdentityByLocalID(ctx, ownerID, selected.LocalMsgID); err == nil {
			sourceFolder = rec.MailboxName
		}
		if selected.View == "archive" {
			restoreUnavailable, err = s.syncMgr.RestoreUnavailable(ctx, ownerID, selected.AccountID, selected.LocalMsgID)
			if err != nil {
				return pageData{}, err
			}
		}
		if ov, found, oErr := s.store.GetWorkflowOverride(ctx, ownerID, selected.LocalMsgID); oErr == nil && found {
			selectedAllowImages = ov.AllowRemoteImages
		}
		if !selected.IsSent {
			rf := s.buildReplyForm(ctx, ownerID, *selected, ids)
			replyForm = &rf
			if showReply && selectedID == selected.LocalMsgID {
				if err := s.populateReply(ctx, ownerID, *selected, ids, &rf, r.URL.Query().Get("reply") == "all"); err != nil {
					return pageData{}, err
				}
				rf.Inline = true
				rf.ReturnURL = mailURL(view, area, query, selectedID)
				sendOpts = ids.Options(rf.AccountID)
			}
		}
	}

	if query != "" {
		viewTitle = "Search"
	}
	toast := parseToast(r.URL.Query())
	return pageData{
		View:                view,
		ViewTitle:           viewTitle,
		Area:                area,
		AreaTitle:           areaTitle,
		Areas:               areas,
		AreaNames:           areaNames,
		Mark:                headerMark(r, counts),
		ViewCounts:          counts,
		AccountCount:        len(accts),
		Accounts:            accts,
		AccountByID:         acctByID,
		Rules:               rules,
		Screening:           screening,
		Query:               query,
		Messages:            msgs,
		Drafts:              drafts,
		OutboundOps:         outboundOps,
		Selected:            selected,
		SelectedIndex:       selectedIdx,
		SelectedAllowImages: selectedAllowImages,
		SourceFolder:        sourceFolder, RestoreUnavailable: restoreUnavailable,
		Attachments:       atts,
		Reply:             replyForm,
		DefaultSenderName: ids.DefaultName,
		SendOptions:       sendOpts,
		ShowReply:         replyForm != nil && replyForm.Inline,
		Toast:             toast,
		OpenDialog:        strings.TrimSpace(r.URL.Query().Get("dialog")),
		Notice:            strings.TrimSpace(r.URL.Query().Get("notice")),
		ErrorMsg:          strings.TrimSpace(r.URL.Query().Get("err")),
		MobileReading:     selectedID != "" && selected != nil,
		Revision:          rev,
	}, nil
}

func (s *Service) index(w http.ResponseWriter, r *http.Request) {
	data, err := s.buildPageData(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if httpx.IsHTMX(r) && r.URL.Query().Has("reply") {
		if !data.ShowReply {
			http.Error(w, "This message is no longer in this view.", http.StatusConflict)
			return
		}
		httpx.Render(w, r, 200, editor(*data.Reply, data.SendOptions))
		return
	}
	httpx.Render(w, r, http.StatusOK, mailShell(data))
}

func (s *Service) listPartial(w http.ResponseWriter, r *http.Request) {
	data, err := s.buildPageData(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	replaceReader := r.URL.Query().Get("editing") != "1" && r.URL.Query().Get("reader") != readerStamp(data)
	httpx.Render(w, r, http.StatusOK, listRefresh(data, replaceReader))
}

func (s *Service) messageBody(w http.ResponseWriter, r *http.Request) {
	p, _ := identity.From(r.Context())
	msgID := r.PathValue("id")
	msg, err := s.store.GetMessage(r.Context(), p.Actor, msgID)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}

	fragment := msg.SanitizedHTML
	if ov, found, oErr := s.store.GetWorkflowOverride(r.Context(), p.Actor, msgID); oErr == nil && found && ov.AllowRemoteImages {
		w.Header().Set("Content-Security-Policy", httpx.SandboxedBodyAllowImagesCSP)
		if msg.RawBlobKey != "" {
			if obj, bErr := s.store.OpenBlob(r.Context(), p.Actor, msg.RawBlobKey); bErr == nil {
				raw, rErr := io.ReadAll(io.LimitReader(obj, mimeparse.MaxRawBytes))
				_ = obj.Close()
				if rErr == nil {
					if parsed, pErr := mimeparse.Parse(raw); pErr == nil && strings.TrimSpace(parsed.HTMLBody) != "" {
						res := sanitize.HTML(parsed.HTMLBody, sanitize.Options{
							AllowRemoteImages: true,
							CIDResolver: func(cid string) string {
								return fmt.Sprintf("/mail/messages/%s/cid/%s", url.PathEscape(msgID), url.PathEscape(cid))
							},
						})
						fragment = res.HTML
					}
				}
			}
		}
	}
	if fragment == "" && msg.BodyText != "" {
		fragment = sanitize.PlainTextToHTML(msg.BodyText)
	}
	var doc string
	if msg.View == "reading" {
		doc = sanitize.WrapReadingDocument(fragment)
	} else {
		doc = sanitize.WrapDocument(fragment)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(doc))
}

func (s *Service) downloadAttachment(w http.ResponseWriter, r *http.Request) {
	p, _ := identity.From(r.Context())
	msgID := r.PathValue("id")
	attID := r.PathValue("attID")
	att, err := s.store.GetAttachment(r.Context(), p.Actor, msgID, attID)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	obj, err := s.store.OpenBlob(r.Context(), p.Actor, att.BlobKey)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer func() { _ = obj.Close() }()

	w.Header().Set("Content-Type", att.ContentType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": att.Filename}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, obj)
}

func (s *Service) serveCID(w http.ResponseWriter, r *http.Request) {
	p, _ := identity.From(r.Context())
	msgID := r.PathValue("id")
	cid := r.PathValue("cid")
	att, err := s.store.GetCIDAttachment(r.Context(), p.Actor, msgID, cid)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	// Never serve inline SVG or HTML via CID to prevent script execution.
	ct := strings.ToLower(att.ContentType)
	if !strings.HasPrefix(ct, "image/") || strings.Contains(ct, "svg") {
		http.Error(w, "unsupported inline media type", http.StatusUnsupportedMediaType)
		return
	}
	obj, err := s.store.OpenBlob(r.Context(), p.Actor, att.BlobKey)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer func() { _ = obj.Close() }()

	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, obj)
}

func (s *Service) stream(w http.ResponseWriter, r *http.Request) {
	p, _ := identity.From(r.Context())
	s.broker.ServeSSE(w, r, p.Actor, s.k.Draining(), s.store.CacheRevision)
}

// --- Setup, auto-discovery, accounts, areas, and address rules ---

func (s *Service) loadSetupData(ctx context.Context, ownerID string, form *connectFormState, notice, errMsg string) (setupPageData, error) {
	areas, err := s.addrs.EnsureDefaultAreas(ctx, ownerID)
	if err != nil {
		return setupPageData{}, err
	}
	areaNames := make(map[string]string, len(areas))
	for _, a := range areas {
		areaNames[a.ID] = a.Name
	}
	accts, err := s.accts.List(ctx, ownerID)
	if err != nil {
		return setupPageData{}, err
	}
	acctByID := make(map[string]accounts.Account, len(accts))
	for _, a := range accts {
		acctByID[a.ID] = a
	}
	rules, err := s.addrs.ListRules(ctx, ownerID)
	if err != nil {
		return setupPageData{}, err
	}
	aliases := make(map[string]syncer.AliasReport, len(accts))
	for _, a := range accts {
		aliases[a.ID], err = s.syncMgr.AliasStatus(ctx, ownerID, a.ID)
		if err != nil {
			return setupPageData{}, err
		}
	}
	f := defaultConnectForm(areas)
	if form != nil {
		f = *form
	}
	return setupPageData{
		Aliases:     aliases,
		Areas:       areas,
		AreaNames:   areaNames,
		Accounts:    accts,
		AccountByID: acctByID,
		Rules:       rules,
		Notice:      notice,
		ErrorMsg:    errMsg,
		Form:        f,
	}, nil
}

func (s *Service) setupPage(w http.ResponseWriter, r *http.Request) {
	p, _ := identity.From(r.Context())
	data, err := s.loadSetupData(r.Context(), p.Actor, nil, r.URL.Query().Get("notice"), r.URL.Query().Get("err"))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.Render(w, r, http.StatusOK, setupPage(data, s.unfilteredMark(r)))
}

func (s *Service) discoverServer(w http.ResponseWriter, r *http.Request) {
	p, _ := identity.From(r.Context())
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	areas, err := s.addrs.EnsureDefaultAreas(r.Context(), p.Actor)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}

	email := strings.ToLower(strings.TrimSpace(r.FormValue("email")))
	form := defaultConnectForm(areas)
	form.Email = email
	form.AreaID = firstNonEmptyStr(r.FormValue("area_id"), form.AreaID)

	res, lookupErr := s.discover.Lookup(r.Context(), email)
	if lookupErr != nil {
		form.DiscoverNote = lookupErr.Error()
		form.ShowManual = true
	} else {
		form.Username = res.Username
		form.ProviderHint = res.Provider
		form.DiscoverNote = res.Note
		form.AppendSent = res.AppendSent
		if res.ArchiveMailbox != "" {
			form.ArchiveMailbox = res.ArchiveMailbox
		}
		if res.SentMailbox != "" {
			form.SentMailbox = res.SentMailbox
		}
		if res.IMAP.Host != "" {
			form.IMAPHost = res.IMAP.Host
			form.IMAPPort = res.IMAP.Port
			form.IMAPTLS = res.IMAP.TLS
		}
		if res.SMTP.Host != "" {
			form.SMTPHost = res.SMTP.Host
			form.SMTPPort = res.SMTP.Port
			form.SMTPTLS = res.SMTP.TLS
		}
		form.Discovered = res.Found
		form.ShowManual = !res.Found
	}

	if r.Header.Get("HX-Request") == "true" {
		httpx.Render(w, r, http.StatusOK, connectMailboxForm(form, areas, ""))
		return
	}
	data, err := s.loadSetupData(r.Context(), p.Actor, &form, "", "")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.Render(w, r, http.StatusOK, setupPage(data, s.unfilteredMark(r)))
}

func (s *Service) connectAccount(w http.ResponseWriter, r *http.Request) {
	p, _ := identity.From(r.Context())
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}

	imapPort, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("imap_port")))
	if imapPort <= 0 {
		imapPort = 993
	}
	smtpPort, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("smtp_port")))
	if smtpPort <= 0 {
		smtpPort = 465
	}

	in := accounts.CreateInput{
		Name:           strings.TrimSpace(r.FormValue("name")),
		PrimaryEmail:   strings.ToLower(strings.TrimSpace(r.FormValue("email"))),
		Username:       strings.TrimSpace(r.FormValue("username")),
		Password:       r.FormValue("password"),
		IMAPHost:       strings.ToLower(strings.TrimSpace(r.FormValue("imap_host"))),
		IMAPPort:       imapPort,
		IMAPTLS:        r.FormValue("imap_tls"),
		SMTPHost:       strings.ToLower(strings.TrimSpace(r.FormValue("smtp_host"))),
		SMTPPort:       smtpPort,
		SMTPTLS:        r.FormValue("smtp_tls"),
		AppendSent:     r.FormValue("append_sent") == "1" || r.FormValue("append_sent") == "on",
		ArchiveMailbox: strings.TrimSpace(r.FormValue("archive_mailbox")),
		SentMailbox:    strings.TrimSpace(r.FormValue("sent_mailbox")),
		ProviderHint:   strings.TrimSpace(r.FormValue("provider_hint")),
		AreaID:         strings.TrimSpace(r.FormValue("area_id")),
	}
	if in.Username == "" {
		in.Username = in.PrimaryEmail
	}

	renderErr := func(msg string) {
		form := connectFormState{
			Email:          in.PrimaryEmail,
			Name:           in.Name,
			Username:       in.Username,
			IMAPHost:       in.IMAPHost,
			IMAPPort:       in.IMAPPort,
			IMAPTLS:        in.IMAPTLS,
			SMTPHost:       in.SMTPHost,
			SMTPPort:       in.SMTPPort,
			SMTPTLS:        in.SMTPTLS,
			AppendSent:     in.AppendSent,
			ArchiveMailbox: firstNonEmptyStr(in.ArchiveMailbox, "Archive"),
			SentMailbox:    firstNonEmptyStr(in.SentMailbox, "Sent"),
			ProviderHint:   in.ProviderHint,
			AreaID:         in.AreaID,
			ShowManual:     true,
		}
		data, err := s.loadSetupData(r.Context(), p.Actor, &form, "", msg)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		httpx.Render(w, r, http.StatusUnprocessableEntity, setupPage(data, s.unfilteredMark(r)))
	}

	if in.PrimaryEmail == "" || in.IMAPHost == "" || in.SMTPHost == "" || in.Password == "" {
		renderErr("Enter your email, server hosts, and password to connect.")
		return
	}

	// Verify IMAP + SMTP connectivity and credentials before persisting.
	probeCfg := accounts.Account{
		PrimaryEmail:   in.PrimaryEmail,
		Username:       in.Username,
		IMAPHost:       in.IMAPHost,
		IMAPPort:       in.IMAPPort,
		IMAPTLS:        in.IMAPTLS,
		SMTPHost:       in.SMTPHost,
		SMTPPort:       in.SMTPPort,
		SMTPTLS:        in.SMTPTLS,
		ArchiveMailbox: in.ArchiveMailbox,
		SentMailbox:    in.SentMailbox,
	}
	probe, err := s.tester.Test(r.Context(), probeCfg, in.Password)
	if err != nil {
		renderErr(err.Error())
		return
	}

	acct, err := s.accts.Create(r.Context(), p.Actor, in, probe)
	if err != nil {
		renderErr(err.Error())
		return
	}

	// Start supervised IMAP sync + IDLE immediately.
	s.syncMgr.StartAccount(acct)

	http.Redirect(w, r, "/setup?notice="+url.QueryEscape("Connected "+acct.PrimaryEmail+" — syncing mail now."), http.StatusSeeOther)
}

func (s *Service) configureAliases(w http.ResponseWriter, r *http.Request) {
	p, _ := identity.From(r.Context())
	id := r.PathValue("id")
	if _, err := s.accts.Get(r.Context(), p.Actor, id); err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	if err := s.syncMgr.SetAliasChoice(r.Context(), p.Actor, id, r.PostForm.Get("folder"), r.PostForm.Get("choice")); err != nil {
		http.Redirect(w, r, "/setup?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/setup?notice=Alias+folder+settings+saved.+Sync+requested.#aliases-"+id, http.StatusSeeOther)
}

func (s *Service) offerAliasSync(r *http.Request, rule addresses.Rule) error {
	if r.PostForm.Get("alias_sync") == "on" && (rule.MatchKind == addresses.MatchWildcardDomain || rule.MatchKind == addresses.MatchPlusTag) {
		return s.syncMgr.SetAliasChoice(r.Context(), rule.OwnerID, rule.AccountID, "", "on")
	}
	return nil
}

func (s *Service) syncAccountNow(w http.ResponseWriter, r *http.Request) {
	p, _ := identity.From(r.Context())
	id := r.PathValue("id")
	acct, err := s.accts.Get(r.Context(), p.Actor, id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	s.syncMgr.SyncNow(acct.ID)
	http.Redirect(w, r, "/setup?notice="+url.QueryEscape("Sync requested for "+acct.PrimaryEmail+". Refresh to see the latest check."), http.StatusSeeOther)
}

func (s *Service) deleteAccount(w http.ResponseWriter, r *http.Request) {
	p, _ := identity.From(r.Context())
	id := r.PathValue("id")
	s.syncMgr.StopAccount(id)
	if _, err := s.store.DeleteAccount(r.Context(), p.Actor, id); err != nil {
		http.Redirect(w, r, "/setup?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	if rev, err := s.store.CacheRevision(r.Context(), p.Actor); err == nil {
		_ = s.broker.Publish(live.Signal{OwnerID: p.Actor, AccountID: id, Revision: rev})
	}
	http.Redirect(w, r, "/setup?notice="+url.QueryEscape("Mailbox disconnected (upstream mail untouched)."), http.StatusSeeOther)
}

func (s *Service) createArea(w http.ResponseWriter, r *http.Request) {
	p, _ := identity.From(r.Context())
	_ = r.ParseForm()
	name := strings.TrimSpace(r.FormValue("name"))
	if _, err := s.addrs.CreateArea(r.Context(), p.Actor, name); err != nil {
		http.Redirect(w, r, "/setup?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/setup?notice="+url.QueryEscape("Added area "+name+"."), http.StatusSeeOther)
}

func (s *Service) saveAddressRule(w http.ResponseWriter, r *http.Request) {
	p, _ := identity.From(r.Context())
	_ = r.ParseForm()

	rule := addresses.Rule{
		ID:                 strings.TrimSpace(r.FormValue("id")),
		OwnerID:            p.Actor,
		AccountID:          strings.TrimSpace(r.FormValue("account_id")),
		Pattern:            strings.TrimSpace(r.FormValue("pattern")),
		IsOverride:         r.FormValue("is_override") == "1",
		FriendlyName:       strings.TrimSpace(r.FormValue("friendly_name")),
		SenderName:         r.PostFormValue("sender_name"),
		AreaID:             strings.TrimSpace(r.FormValue("area_id")),
		DefaultDestination: strings.TrimSpace(r.FormValue("default_destination")),
		SuppressInbox:      r.FormValue("suppress_inbox") == "1",
		ScreenNewSenders:   r.FormValue("screen_new_senders") == "1",
		SendPolicy:         strings.TrimSpace(r.FormValue("send_policy")),
	}
	if rule.SendPolicy == addresses.SendViaIdentity {
		http.Redirect(w, r, "/setup?err="+url.QueryEscape("Dedicated SMTP requires a configured identity. Choose receive-only or send via mailbox."), http.StatusSeeOther)
		return
	}
	saved, err := s.addrs.UpsertRule(r.Context(), rule)
	if err != nil {
		http.Redirect(w, r, "/setup?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	if err := s.offerAliasSync(r, saved); err != nil {
		http.Redirect(w, r, "/setup?err=Rule+saved.+Enable+alias+folders+in+setup.", http.StatusSeeOther)
		return
	}
	// Immediately re-attribute synced messages for this account so new rules take effect right away.
	if _, err := s.syncMgr.ReattributeAccount(r.Context(), p.Actor, saved.AccountID); err != nil {
		http.Redirect(w, r, "/setup?err="+url.QueryEscape("Rule saved, but existing messages could not all be updated. Save the address again to retry."), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/setup?notice="+url.QueryEscape("Saved rule for "+saved.Pattern+"."), http.StatusSeeOther)
}

func (s *Service) deleteAddressRule(w http.ResponseWriter, r *http.Request) {
	p, _ := identity.From(r.Context())
	id := r.PathValue("id")
	rule, err := s.addrs.GetRule(r.Context(), p.Actor, id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.addrs.DeleteRule(r.Context(), p.Actor, id); err != nil {
		http.Redirect(w, r, "/setup?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	if _, err := s.syncMgr.ReattributeAccount(r.Context(), p.Actor, rule.AccountID); err != nil {
		http.Redirect(w, r, "/setup?err="+url.QueryEscape("Rule removed, but some existing messages could not be updated."), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/setup?notice="+url.QueryEscape("Removed rule "+rule.Pattern+"."), http.StatusSeeOther)
}

func (s *Service) notFound(w http.ResponseWriter, r *http.Request) {
	httpx.Render(w, r, http.StatusNotFound, ui.ActionErrorPage(nil, "/"))
}

// --- template helpers ---

func mailURL(view, area, query, msgID string) string {
	v := url.Values{}
	if view != "" && view != "inbox" {
		v.Set("view", view)
	}
	if area != "" && area != "all" {
		v.Set("area", area)
	}
	if query != "" {
		v.Set("q", query)
	}
	if msgID != "" {
		v.Set("m", msgID)
	}
	if len(v) == 0 {
		return "/"
	}
	return "/?" + v.Encode()
}

func formatListTime(rfc3339 string) string {
	t, err := time.Parse(time.RFC3339, rfc3339)
	if err != nil {
		return rfc3339
	}
	local := t.Local()
	now := time.Now().Local()
	if local.Year() == now.Year() && local.YearDay() == now.YearDay() {
		return local.Format("3:04 PM")
	}
	if local.Year() == now.Year() {
		return local.Format("Jan 2")
	}
	return local.Format("Jan 2, 2006")
}

func formatFullTime(rfc3339 string) string {
	t, err := time.Parse(time.RFC3339, rfc3339)
	if err != nil {
		return rfc3339
	}
	return t.Local().Format("Mon, Jan 2, 2006 · 3:04 PM")
}

func formatBytes(n int64) string {
	switch {
	case n >= 1024*1024:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	case n >= 1024:
		return fmt.Sprintf("%.0f KB", float64(n)/1024)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func displaySender(m storage.CachedMessage) string {
	if strings.TrimSpace(m.SenderName) != "" {
		return m.SenderName
	}
	if strings.TrimSpace(m.SenderEmail) != "" {
		return m.SenderEmail
	}
	return "(Unknown sender)"
}

func displaySubject(s string) string {
	if strings.TrimSpace(s) == "" {
		return "(No subject)"
	}
	return s
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
