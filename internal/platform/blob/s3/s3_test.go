package s3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aaronl1011/letterbox/internal/platform/blob"
)

// The worked example from AWS's Signature Version 4 documentation (GET Object).
func TestSignMatchesAWSExample(t *testing.T) {
	req, _ := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	req.Header.Set("Range", "bytes=0-9")
	Sign(req, "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "us-east-1", emptyHash,
		time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC))
	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, " +
		"SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, " +
		"Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := req.Header.Get("Authorization"); got != want {
		t.Fatalf("Authorization =\n%s\nwant\n%s", got, want)
	}
}

// fakeS3 checks each request's signature by signing a copy itself, and stores objects.
type fakeS3 struct {
	mu   sync.Mutex
	objs map[string][]byte
	typs map[string]string
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	check, _ := http.NewRequest(r.Method, "http://"+r.Host+r.URL.RequestURI(), nil)
	for _, h := range []string{"Content-Type", "Range"} {
		if v := r.Header.Get(h); v != "" {
			check.Header.Set(h, v)
		}
	}
	at, _ := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date"))
	Sign(check, "id", "secret", "auto", r.Header.Get("X-Amz-Content-Sha256"), at)
	if check.Header.Get("Authorization") != r.Header.Get("Authorization") {
		http.Error(w, "SignatureDoesNotMatch", http.StatusForbidden)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method {
	case http.MethodPut:
		sum := sha256.Sum256(body)
		if hex.EncodeToString(sum[:]) != r.Header.Get("X-Amz-Content-Sha256") {
			http.Error(w, "XAmzContentSHA256Mismatch", http.StatusBadRequest)
			return
		}
		f.objs[r.URL.Path], f.typs[r.URL.Path] = body, r.Header.Get("Content-Type")
	case http.MethodGet, http.MethodHead:
		b, ok := f.objs[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", f.typs[r.URL.Path])
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(b)
		}
	case http.MethodDelete:
		delete(f.objs, r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}
}

func TestRoundTripThroughACompatibleService(t *testing.T) {
	fake := &fakeS3{objs: map[string][]byte{}, typs: map[string]string{}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	s, err := Parse("s3://files/app?region=auto&endpoint="+url.QueryEscape(srv.URL), "id", "secret")
	if err != nil {
		t.Fatal(err)
	}
	fs := &blob.Files{Store: s, Max: 1 << 20}
	ctx := context.Background()
	f, err := fs.Save(ctx, "t1", "hello.txt", strings.NewReader("hello, world"), blob.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := fake.objs["/files/app/t1/"+f.Hash]; !ok {
		t.Fatalf("stored at %v", fake.objs)
	}
	o, err := s.Open(ctx, blob.Key("t1", f.Hash))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(o)
	_ = o.Close()
	if string(b) != "hello, world" || o.Info().Type != "text/plain" || o.Info().Size != 12 {
		t.Fatalf("read %q %+v", b, o.Info())
	}
	if err := s.Delete(ctx, blob.Key("t1", f.Hash)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Stat(ctx, blob.Key("t1", f.Hash)); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
	// A wrong secret is refused by the service.
	bad, _ := Parse("s3://files?endpoint="+url.QueryEscape(srv.URL), "id", "wrong")
	if err := bad.Put(ctx, blob.Key("t1", f.Hash), bytes.NewReader(b), blob.Info{Size: 12}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("bad secret: %v", err)
	}
}

func TestParse(t *testing.T) {
	if _, err := Parse("s3://b", "", ""); err == nil {
		t.Error("no credentials accepted")
	}
	s, err := Parse("s3://b/p?region=eu-west-1", "k", "s")
	if err != nil || s.url("t/x").String() != "https://b.s3.eu-west-1.amazonaws.com/p/t/x" {
		t.Fatalf("aws url: %v %v", s, err)
	}
}
