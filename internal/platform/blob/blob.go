// Package blob stores uploaded files: content-addressed (by SHA-256), kept per
// tenant, behind a small Store interface with adapters for the NATS object store
// (the default: it's already there, on one node or a cluster), a directory and
// S3-compatible services (blob/s3).
//
// An action takes a file as a File field. A form posts it as multipart, the
// action ingress streams it into the store, enforcing the field's limits, and the
// handler gets the File (hash, name, type, size) to record in an event:
//
//	type Attach struct {
//	    NoteID id.ID     `json:"note_id"`
//	    File   blob.File `json:"file" accept:"image/*,application/pdf" max:"10MB"`
//	}
//
// The same File can come from a JSON action, if it names a file already
// uploaded to the tenant (POST /files); it's checked against the store and
// its size and type are taken from there. Files are served at File.URL() to
// members of their tenant.
package blob

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// File is an uploaded file as actions and events carry it.
type File struct {
	Hash string `json:"hash" doc:"The file's SHA-256, as hex"`
	Name string `json:"name" doc:"Its file name"`
	Type string `json:"type,omitempty" doc:"Its media type, as detected"`
	Size int64  `json:"size,omitempty" doc:"Its size in bytes"`
}

// IsZero reports whether no file was given.
func (f File) IsZero() bool { return f.Hash == "" }

// FilesPath is where files are served from.
const FilesPath = "/files/"

// URL is where members of the file's tenant can download it.
func (f File) URL() string {
	return FilesPath + f.Hash + "/" + urlName(f.Name)
}

func urlName(n string) string {
	if n == "" {
		return "file"
	}
	return escapePath(n)
}

func escapePath(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("-._~", r)):
			b.WriteRune(r)
		default:
			for _, c := range []byte(string(r)) {
				fmt.Fprintf(&b, "%%%02X", c)
			}
		}
	}
	return b.String()
}

// Image reports whether the file is a raster image browsers show inline.
func (f File) Image() bool {
	switch f.Type {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "image/avif":
		return true
	}
	return false
}

var hashRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ValidHash reports whether h is a hex SHA-256.
func ValidHash(h string) bool { return hashRe.MatchString(h) }

// Info is what a store knows about an object.
type Info struct {
	Size int64
	Type string
}

// Object is an open stored file.
type Object interface {
	io.ReadCloser
	Info() Info
}

// Store keeps bytes by key. Keys are "<tenant>/<sha256 hex>", so a Put of a key
// that exists may be skipped: the content is the same.
type Store interface {
	Put(ctx context.Context, key string, r io.Reader, info Info) error
	Open(ctx context.Context, key string) (Object, error)
	Stat(ctx context.Context, key string) (Info, error)
	Delete(ctx context.Context, key string) error
}

// ErrNotFound is returned for keys that aren't stored.
var ErrNotFound = errors.New("blob: not found")

// Key is the store key for a tenant's file.
func Key(tenant, hash string) string { return tenant + "/" + hash }

// Limits constrain one upload.
type Limits struct {
	Max    int64    // bytes; 0 = the Files default
	Accept []string // media types ("image/png") or families ("image/*"); empty = any
}

// ParseLimits reads a field's accept and max tags.
func ParseLimits(accept, max string) (Limits, error) {
	var l Limits
	for a := range strings.SplitSeq(accept, ",") {
		if a = strings.TrimSpace(strings.ToLower(a)); a != "" {
			l.Accept = append(l.Accept, a)
		}
	}
	if max != "" {
		n, err := ParseSize(max)
		if err != nil {
			return l, err
		}
		l.Max = n
	}
	return l, nil
}

// ParseSize reads sizes like "10MB", "512KB" or "1048576".
func ParseSize(s string) (int64, error) {
	s = strings.TrimSpace(strings.ToUpper(s))
	mult := int64(1)
	for _, u := range []struct {
		suffix string
		n      int64
	}{{"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10}, {"B", 1}} {
		if strings.HasSuffix(s, u.suffix) {
			s, mult = strings.TrimSpace(strings.TrimSuffix(s, u.suffix)), u.n
			break
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("blob: bad size %q", s)
	}
	return n * mult, nil
}

// Allow checks a stored file against the limits.
func (l Limits) Allow(f File) error {
	if l.Max > 0 && f.Size > l.Max {
		return &Problem{"is too large (the limit is " + HumanSize(l.Max) + ")"}
	}
	if !l.accepts(f.Type) {
		return &Problem{"must be " + strings.Join(l.Accept, " or ") + " (this is " + f.Type + ")"}
	}
	return nil
}

func (l Limits) accepts(typ string) bool {
	if len(l.Accept) == 0 {
		return true
	}
	family, _, _ := strings.Cut(typ, "/")
	for _, a := range l.Accept {
		if a == typ || a == family+"/*" || a == "*/*" {
			return true
		}
	}
	return false
}

// Files is the upload service: limits, hashing and type detection over a Store.
type Files struct {
	Store Store
	Max   int64  // default per-file limit
	Temp  string // where uploads are spooled while they're hashed ("" = os.TempDir)
}

// Problem is an upload refused for its content (too big, wrong type): the
// caller's mistake, not a failure.
type Problem struct{ Msg string }

func (p *Problem) Error() string { return p.Msg }

// Save stores one upload for tenant and describes it. The content is spooled to a
// temporary file while it's hashed and measured, so nothing reaches the store
// unless it's within limits.
func (fs *Files) Save(ctx context.Context, tenant, name string, r io.Reader, l Limits) (File, error) {
	max := l.Max
	if max <= 0 || (fs.Max > 0 && max > fs.Max) {
		max = fs.Max
	}
	tmp, err := os.CreateTemp(fs.Temp, "upload-*")
	if err != nil {
		return File{}, err
	}
	defer func() { _ = tmp.Close(); _ = os.Remove(tmp.Name()) }()

	h := sha256.New()
	var head [512]byte
	n, err := io.ReadFull(r, head[:])
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return File{}, err
	}
	if n == 0 {
		return File{}, &Problem{"is empty"}
	}
	_, _ = h.Write(head[:n])
	if _, err := tmp.Write(head[:n]); err != nil {
		return File{}, err
	}
	rest, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(r, max-int64(n)+1))
	if err != nil {
		return File{}, err
	}
	size := int64(n) + rest
	if size > max {
		return File{}, &Problem{"is too large (the limit is " + HumanSize(max) + ")"}
	}
	f := File{Hash: hex.EncodeToString(h.Sum(nil)), Name: CleanName(name), Type: Detect(head[:n], name), Size: size}
	if err := l.Allow(f); err != nil {
		return File{}, err
	}
	key := Key(tenant, f.Hash)
	if _, err := fs.Store.Stat(ctx, key); err == nil {
		return f, nil // already stored: same content
	} else if !errors.Is(err, ErrNotFound) {
		return File{}, err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return File{}, err
	}
	if err := fs.Store.Put(ctx, key, tmp, Info{Size: size, Type: f.Type}); err != nil {
		return File{}, fmt.Errorf("blob: store: %w", err)
	}
	return f, nil
}

// Check confirms a File named by a client is stored in tenant, and returns it with
// the stored size and type.
func (fs *Files) Check(ctx context.Context, tenant string, f File) (File, error) {
	if !ValidHash(f.Hash) {
		return f, &Problem{"isn't a file"}
	}
	info, err := fs.Store.Stat(ctx, Key(tenant, f.Hash))
	if errors.Is(err, ErrNotFound) {
		return f, &Problem{"isn't an uploaded file"}
	}
	if err != nil {
		return f, err
	}
	f.Size, f.Type, f.Name = info.Size, info.Type, CleanName(f.Name)
	return f, nil
}

// Detect names a file's media type from its first bytes, using its extension only
// to refine a generic answer (a .docx is a zip; a .csv is text).
func Detect(head []byte, name string) string {
	sniffed, _, _ := strings.Cut(http.DetectContentType(head), ";")
	byExt, _, _ := strings.Cut(mime.TypeByExtension(strings.ToLower(filepath.Ext(name))), ";")
	switch {
	case byExt == "":
		return sniffed
	case sniffed == "application/octet-stream":
		return byExt
	case sniffed == "application/zip" && (strings.HasPrefix(byExt, "application/vnd.") || byExt == "application/epub+zip"):
		return byExt
	case sniffed == "text/plain" && strings.HasPrefix(byExt, "text/") && byExt != "text/html":
		return byExt
	case sniffed == "text/xml" && byExt == "image/svg+xml":
		return byExt
	}
	return sniffed
}

// CleanName keeps a file name displayable and harmless: no path, no control
// characters, at most 200 bytes.
func CleanName(n string) string {
	n = path.Base(strings.ReplaceAll(n, "\\", "/"))
	n = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '"' {
			return -1
		}
		return r
	}, n)
	n = strings.TrimSpace(n)
	if n == "." || n == "/" || n == "" {
		return "file"
	}
	for len(n) > 200 {
		_, size := utf8.DecodeLastRuneInString(n)
		n = n[:len(n)-size]
	}
	return n
}

// HumanSize formats bytes for people ("1.5 MB").
func HumanSize(n int64) string {
	switch {
	case n >= 1<<30:
		return strconv.FormatFloat(float64(n)/(1<<30), 'f', -1, 64) + " GB"
	case n >= 1<<20:
		return strconv.FormatFloat(float64(n)/(1<<20), 'f', 1, 64) + " MB"
	case n >= 1<<10:
		return strconv.FormatFloat(float64(n)/(1<<10), 'f', 0, 64) + " KB"
	}
	return strconv.FormatInt(n, 10) + " bytes"
}

// Inline reports whether a type is safe to show in the browser rather than download.
func Inline(typ string) bool {
	switch {
	case typ == "image/png", typ == "image/jpeg", typ == "image/gif", typ == "image/webp", typ == "image/avif",
		typ == "application/pdf", typ == "text/plain",
		strings.HasPrefix(typ, "audio/"), strings.HasPrefix(typ, "video/"):
		return true
	}
	return false
}

// Dir is a Store in a local directory: fine for one node.
type Dir struct{ Root string }

func (d Dir) path(key string) (string, error) {
	tenant, hash, ok := strings.Cut(key, "/")
	if !ok || !ValidHash(hash) || tenant == "" || strings.ContainsAny(tenant, `/\.`) {
		return "", fmt.Errorf("blob: bad key %q", key)
	}
	return filepath.Join(d.Root, tenant, hash[:2], hash), nil
}

func (d Dir) Put(_ context.Context, key string, r io.Reader, info Info) error {
	p, err := d.path(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".put-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := io.Copy(tmp, r); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.WriteFile(p+".type", []byte(info.Type), 0o640); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), p)
}

type dirObject struct {
	*os.File
	info Info
}

func (o dirObject) Info() Info { return o.info }

func (d Dir) Open(ctx context.Context, key string) (Object, error) {
	info, err := d.Stat(ctx, key)
	if err != nil {
		return nil, err
	}
	p, _ := d.path(key)
	f, err := os.Open(p) //nolint:gosec // the path is built from a validated key
	if err != nil {
		return nil, err
	}
	return dirObject{f, info}, nil
}

func (d Dir) Stat(_ context.Context, key string) (Info, error) {
	p, err := d.path(key)
	if err != nil {
		return Info{}, err
	}
	st, err := os.Stat(p)
	if errors.Is(err, os.ErrNotExist) {
		return Info{}, ErrNotFound
	}
	if err != nil {
		return Info{}, err
	}
	typ, _ := os.ReadFile(p + ".type") //nolint:gosec // as above
	return Info{Size: st.Size(), Type: string(typ)}, nil
}

func (d Dir) Delete(_ context.Context, key string) error {
	p, err := d.path(key)
	if err != nil {
		return err
	}
	_ = os.Remove(p + ".type")
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
