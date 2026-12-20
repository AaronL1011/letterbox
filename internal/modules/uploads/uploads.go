// Package uploads is the file upload battery. It gives actions files (blob.File
// fields, see internal/platform/blob), stores them, and serves them to members
// of the workspace they were uploaded to.
//
//	APP_BLOB_URL     where files live:
//	                   nats (default)  the JetStream object store: nothing to run, replicated with a cluster
//	                   file:///path    a directory (one node only); "file" alone is <data dir>/blobs
//	                   s3://bucket/prefix?endpoint=…&region=…  S3, R2, MinIO, B2… (blob/s3)
//	APP_UPLOAD_MAX   the largest file accepted (default 25MB); fields can set less with a max tag
//	AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY (or APP_BLOB_KEY_ID, APP_BLOB_SECRET)   for s3
//
// Routes:
//
//	GET  /files/{hash}/{name}   the file, to members of its workspace (immutable, Range-able)
//	POST /files                 upload (multipart "file", one or more) → JSON [blob.File], for
//	                            scripts and components that attach files to JSON actions
package uploads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/action"
	"github.com/aaronl1011/letterbox/internal/platform/blob"
	"github.com/aaronl1011/letterbox/internal/platform/blob/s3"
	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/identity"
	"github.com/aaronl1011/letterbox/internal/platform/kernel"
)

// Module returns the battery, configured from the environment.
func Module() kernel.Module { return kernel.ModuleFunc{ID: "uploads", Fn: register} }

func register(k *kernel.Kernel) error {
	get := k.Config.Get
	max, err := blob.ParseSize(get("APP_UPLOAD_MAX", "25MB"))
	if err != nil {
		return fmt.Errorf("APP_UPLOAD_MAX: %w", err)
	}
	store, err := open(k, get("APP_BLOB_URL", "nats"))
	if err != nil {
		return err
	}
	tmp := filepath.Join(k.Config.DataDir, "tmp")
	k.Files = &blob.Files{Store: store, Max: max, Temp: tmp}
	k.OnStart(func(context.Context) error { return os.MkdirAll(tmp, 0o750) })

	k.HandleFunc("GET "+blob.FilesPath+"{hash}/{name}", func(w http.ResponseWriter, r *http.Request) { serve(k, w, r) })
	k.HandleFunc("POST "+strings.TrimSuffix(blob.FilesPath, "/"), func(w http.ResponseWriter, r *http.Request) { upload(k, w, r) })
	return nil
}

func open(k *kernel.Kernel, raw string) (blob.Store, error) {
	get := k.Config.Get
	switch {
	case raw == "nats":
		n := &blob.NATS{}
		k.OnStart(func(ctx context.Context) error { return n.Bind(ctx, k.Bus.JS) })
		return n, nil
	case raw == "file":
		return blob.Dir{Root: filepath.Join(k.Config.DataDir, "blobs")}, nil
	case strings.HasPrefix(raw, "file://"):
		u, err := url.Parse(raw)
		if err != nil || u.Path == "" {
			return nil, fmt.Errorf("APP_BLOB_URL: want file:///absolute/path, got %q", raw)
		}
		return blob.Dir{Root: u.Path}, nil
	case strings.HasPrefix(raw, "s3://"):
		st, err := s3.Parse(raw, get("APP_BLOB_KEY_ID", get("AWS_ACCESS_KEY_ID", "")), get("APP_BLOB_SECRET", get("AWS_SECRET_ACCESS_KEY", "")))
		if err != nil {
			return nil, fmt.Errorf("APP_BLOB_URL: %w", err)
		}
		return st, nil
	}
	return nil, fmt.Errorf("APP_BLOB_URL: want nats, file, file:///path or s3://bucket…, got %q", raw)
}

// serve answers GET /files/{hash}/{name}. Files are only visible inside their
// workspace; to anyone else they don't exist.
func serve(k *kernel.Kernel, w http.ResponseWriter, r *http.Request) {
	who, _ := identity.From(r.Context())
	hash := r.PathValue("hash")
	if !who.InTenant() || !blob.ValidHash(hash) {
		http.NotFound(w, r)
		return
	}
	etag := `"` + hash + `"`
	h := w.Header()
	h.Set("Cache-Control", "private, max-age=31536000, immutable")
	h.Set("ETag", etag)
	h.Set("Vary", "Cookie")
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	obj, err := k.Files.Store.Open(r.Context(), blob.Key(who.Tenant, hash))
	if errors.Is(err, blob.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		k.Log.ErrorContext(r.Context(), "file", "hash", hash, "err", err)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	defer func() { _ = obj.Close() }()
	info := obj.Info()
	typ := info.Type
	if typ == "" {
		typ = "application/octet-stream"
	}
	h.Set("Content-Type", typ)
	h.Set("X-Content-Type-Options", "nosniff")
	// Uploaded content never runs as this site: no scripts, its own origin.
	csp := "default-src 'none'; img-src 'self' data:; media-src 'self'; style-src 'unsafe-inline'"
	if typ != "application/pdf" { // browsers' PDF viewers don't run sandboxed
		csp += "; sandbox"
	}
	h.Set("Content-Security-Policy", csp)
	disposition := "attachment"
	if blob.Inline(typ) && r.URL.Query().Get("download") == "" {
		disposition = "inline"
	}
	h.Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": blob.CleanName(r.PathValue("name"))}))
	if rs, ok := obj.(io.ReadSeeker); ok {
		http.ServeContent(w, r, "", time.Time{}, rs) // Range requests (media seeking, resumable downloads)
		return
	}
	if info.Size > 0 {
		h.Set("Content-Length", fmt.Sprint(info.Size))
	}
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, obj)
	}
}

// upload answers POST /files: it stores each "file" part and describes them.
// It's for writers in a workspace, as most actions are.
func upload(k *kernel.Kernel, w http.ResponseWriter, r *http.Request) {
	who, _ := identity.From(r.Context())
	fail := func(status int, e *catalog.Error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": e})
	}
	switch {
	case !who.Authenticated():
		fail(http.StatusUnauthorized, &catalog.Error{Code: catalog.CodeUnauthorized, Message: "sign in to continue"})
		return
	case !who.InTenant() || !slices.Contains(identity.Writers, who.Role):
		fail(http.StatusForbidden, catalog.Forbidden("you can't upload here"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, action.MaxFiles*k.Files.Max+(1<<20))
	mr, err := r.MultipartReader()
	if err != nil {
		fail(http.StatusBadRequest, catalog.Invalid("", "send multipart/form-data with file parts"))
		return
	}
	var out []blob.File
	for {
		p, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			fail(http.StatusRequestEntityTooLarge, catalog.Invalid("file", "too large"))
			return
		}
		if p.FormName() != "file" || p.FileName() == "" {
			continue
		}
		if len(out) == action.MaxFiles {
			fail(http.StatusBadRequest, catalog.Invalid("file", fmt.Sprintf("at most %d files", action.MaxFiles)))
			return
		}
		f, err := k.Files.Save(r.Context(), who.Tenant, p.FileName(), p, blob.Limits{})
		if prob := (*blob.Problem)(nil); errors.As(err, &prob) {
			fail(http.StatusUnprocessableEntity, catalog.Invalid("file", prob.Msg))
			return
		}
		if err != nil {
			k.Log.ErrorContext(r.Context(), "upload", "err", err)
			fail(http.StatusServiceUnavailable, &catalog.Error{Code: catalog.CodeInternal, Message: "couldn't store the file"})
			return
		}
		out = append(out, f)
	}
	if len(out) == 0 {
		fail(http.StatusBadRequest, catalog.Invalid("file", "no file"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(out)
}
