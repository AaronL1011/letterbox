// Package s3 is a blob.Store for S3-compatible object storage: AWS S3,
// Cloudflare R2, MinIO, Backblaze B2, Tigris, Garage… It speaks the REST API
// with Signature Version 4 over plain net/http, no SDK.
//
//	APP_BLOB_URL=s3://bucket/optional/prefix?endpoint=https://<account>.r2.cloudflarestorage.com&region=auto
//	AWS_ACCESS_KEY_ID=…  AWS_SECRET_ACCESS_KEY=…
//
// Without an endpoint it's AWS (https://s3.<region>.amazonaws.com, virtual-hosted
// bucket names); with one, requests are path-style (endpoint/bucket/key), which
// every compatible service accepts.
package s3

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/blob"
)

// Store is an S3 bucket (optionally under a key prefix).
type Store struct {
	Endpoint  *url.URL // service URL; nil = AWS in Region
	Bucket    string
	Prefix    string
	Region    string // "auto" for R2
	KeyID     string
	Secret    string
	PathStyle bool
	Client    *http.Client
	now       func() time.Time
}

// Parse reads an s3://bucket/prefix?endpoint=…&region=… URL. Credentials come
// separately (keyID, secret).
func Parse(raw, keyID, secret string) (*Store, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "s3" || u.Host == "" {
		return nil, fmt.Errorf("s3: want s3://bucket[/prefix]?endpoint=…&region=…, got %q", raw)
	}
	s := &Store{Bucket: u.Host, Prefix: strings.Trim(u.Path, "/"), Region: u.Query().Get("region"), KeyID: keyID, Secret: secret}
	if s.Region == "" {
		s.Region = "us-east-1"
	}
	if ep := u.Query().Get("endpoint"); ep != "" {
		e, err := url.Parse(ep)
		if err != nil || (e.Scheme != "https" && e.Scheme != "http") || e.Host == "" {
			return nil, fmt.Errorf("s3: endpoint %q: want an http(s) URL", ep)
		}
		s.Endpoint, s.PathStyle = e, true
	}
	if keyID == "" || secret == "" {
		return nil, errors.New("s3: set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY (or APP_BLOB_KEY_ID and APP_BLOB_SECRET)")
	}
	return s, nil
}

func (s *Store) client() *http.Client {
	if s.Client != nil {
		return s.Client
	}
	return http.DefaultClient
}

func (s *Store) url(key string) *url.URL {
	obj := key
	if s.Prefix != "" {
		obj = s.Prefix + "/" + key
	}
	if s.Endpoint != nil {
		u := *s.Endpoint
		if s.PathStyle {
			u.Path = strings.TrimRight(u.Path, "/") + "/" + s.Bucket + "/" + obj
		} else {
			u.Host = s.Bucket + "." + u.Host
			u.Path = "/" + obj
		}
		return &u
	}
	return &url.URL{Scheme: "https", Host: s.Bucket + ".s3." + s.Region + ".amazonaws.com", Path: "/" + obj}
}

func (s *Store) do(ctx context.Context, method, key string, body io.Reader, size int64, payloadHash string, h http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, s.url(key).String(), body)
	if err != nil {
		return nil, err
	}
	for k, v := range h {
		req.Header[k] = v
	}
	if body != nil {
		req.ContentLength = size
	}
	now := time.Now
	if s.now != nil {
		now = s.now
	}
	Sign(req, s.KeyID, s.Secret, s.Region, payloadHash, now())
	return s.client().Do(req)
}

// emptyHash is the SHA-256 of no bytes.
const emptyHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func (s *Store) Put(ctx context.Context, key string, r io.Reader, info blob.Info) error {
	// The key ends in the content's SHA-256, which is what S3 wants signed: it
	// checks the upload against it, too.
	_, hash, _ := strings.Cut(key, "/")
	if !blob.ValidHash(hash) {
		return fmt.Errorf("s3: bad key %q", key)
	}
	h := http.Header{}
	if info.Type != "" {
		h.Set("Content-Type", info.Type)
	}
	resp, err := s.do(ctx, http.MethodPut, key, r, info.Size, hash, h)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	return check(resp)
}

type object struct {
	io.ReadCloser
	info blob.Info
}

func (o object) Info() blob.Info { return o.info }

func (s *Store) Open(ctx context.Context, key string) (blob.Object, error) {
	resp, err := s.do(ctx, http.MethodGet, key, nil, 0, emptyHash, nil)
	if err != nil {
		return nil, err
	}
	if err := check(resp); err != nil {
		_ = resp.Body.Close()
		return nil, err
	}
	return object{resp.Body, infoOf(resp)}, nil
}

func (s *Store) Stat(ctx context.Context, key string) (blob.Info, error) {
	resp, err := s.do(ctx, http.MethodHead, key, nil, 0, emptyHash, nil)
	if err != nil {
		return blob.Info{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := check(resp); err != nil {
		return blob.Info{}, err
	}
	return infoOf(resp), nil
}

func (s *Store) Delete(ctx context.Context, key string) error {
	resp, err := s.do(ctx, http.MethodDelete, key, nil, 0, emptyHash, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := check(resp); err != nil && !errors.Is(err, blob.ErrNotFound) {
		return err
	}
	return nil
}

func infoOf(resp *http.Response) blob.Info {
	n, _ := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
	return blob.Info{Size: n, Type: resp.Header.Get("Content-Type")}
}

func check(resp *http.Response) error {
	switch {
	case resp.StatusCode/100 == 2:
		return nil
	case resp.StatusCode == http.StatusNotFound:
		return blob.ErrNotFound
	}
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return fmt.Errorf("s3: %s %s: %s %s", resp.Request.Method, resp.Request.URL.Path, resp.Status, strings.TrimSpace(string(msg)))
}

// Sign adds AWS Signature Version 4 headers to req for service s3.
func Sign(req *http.Request, keyID, secret, region, payloadHash string, now time.Time) {
	now = now.UTC()
	amzDate := now.Format("20060102T150405Z")
	day := now.Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)

	// Canonical headers: host plus every x-amz-*, content-type, content-md5 and range.
	headers := map[string]string{"host": req.URL.Host}
	for k, v := range req.Header {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-amz-") || lk == "content-type" || lk == "content-md5" || lk == "range" {
			headers[lk] = strings.Join(trimAll(v), ",")
		}
	}
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	sort.Strings(names)
	var canonHeaders strings.Builder
	for _, k := range names {
		canonHeaders.WriteString(k + ":" + headers[k] + "\n")
	}
	signed := strings.Join(names, ";")

	canonical := strings.Join([]string{
		req.Method,
		uriEncode(req.URL.EscapedPath()),
		canonicalQuery(req.URL.Query()),
		canonHeaders.String(),
		signed,
		payloadHash,
	}, "\n")
	scope := day + "/" + region + "/s3/aws4_request"
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hexSHA(canonical)
	key := hmacSHA([]byte("AWS4"+secret), day)
	key = hmacSHA(key, region)
	key = hmacSHA(key, "s3")
	key = hmacSHA(key, "aws4_request")
	sig := hex.EncodeToString(hmacSHA(key, toSign))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+keyID+"/"+scope+", SignedHeaders="+signed+", Signature="+sig)
}

// uriEncode re-encodes an escaped path the way SigV4 wants: every byte but
// unreserved characters and '/' percent-encoded, in upper case.
func uriEncode(escaped string) string {
	raw, err := url.PathUnescape(escaped)
	if err != nil {
		raw = escaped
	}
	var b strings.Builder
	for i := range len(raw) {
		c := raw[i]
		if ('A' <= c && c <= 'Z') || ('a' <= c && c <= 'z') || ('0' <= c && c <= '9') || strings.IndexByte("-._~/", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	if b.Len() == 0 {
		return "/"
	}
	return b.String()
}

func canonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vs := append([]string(nil), q[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			parts = append(parts, strings.ReplaceAll(url.QueryEscape(k), "+", "%20")+"="+strings.ReplaceAll(url.QueryEscape(v), "+", "%20"))
		}
	}
	return strings.Join(parts, "&")
}

func trimAll(vs []string) []string {
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = strings.Join(strings.Fields(v), " ")
	}
	return out
}

func hexSHA(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func hmacSHA(key []byte, s string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(s))
	return m.Sum(nil)
}
