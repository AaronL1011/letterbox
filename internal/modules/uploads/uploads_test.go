package uploads_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/aaronl1011/letterbox/internal/modules/uploads"
	"github.com/aaronl1011/letterbox/internal/platform/blob"
	"github.com/aaronl1011/letterbox/internal/platform/catalog"
	"github.com/aaronl1011/letterbox/internal/platform/config"
	"github.com/aaronl1011/letterbox/internal/platform/id"
	"github.com/aaronl1011/letterbox/internal/platform/kernel"
	"github.com/aaronl1011/letterbox/internal/platform/kerneltest"
)

type avatar struct {
	Caption string    `json:"caption"`
	Image   blob.File `json:"image" accept:"image/*" max:"1KB"`
}

type gallery struct {
	Images []blob.File `json:"images" accept:"image/*"`
}

type avatarSet struct {
	Image blob.File `json:"image"`
}

// got records what handlers were given.
type got struct {
	mu    sync.Mutex
	files []blob.File
}

func (g *got) add(fs ...blob.File) {
	g.mu.Lock()
	g.files = append(g.files, fs...)
	g.mu.Unlock()
}

func module(g *got) kernel.Module {
	return kernel.ModuleFunc{ID: "pics", Fn: func(k *kernel.Kernel) error {
		catalog.DefineAction(k.Catalog, "test.avatar.v1", func(_ context.Context, c *catalog.Cmd, a avatar) error {
			g.add(a.Image)
			c.Emit(id.New(), avatarSet{a.Image})
			return nil
		})
		catalog.DefineAction(k.Catalog, "test.gallery.v1", func(_ context.Context, c *catalog.Cmd, a gallery) error {
			g.add(a.Images...)
			return nil
		})
		catalog.DefineEvent[avatarSet](k.Catalog, "test.avatar_set.v1")
		return nil
	}}
}

var png = append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{7}, 100)...)

func TestUploadInAnActionForm(t *testing.T) {
	for _, store := range []string{"nats", "file"} {
		t.Run(store, func(t *testing.T) {
			g := &got{}
			h := kerneltest.StartWith(t, kerneltest.Options{Env: map[string]string{"APP_BLOB_URL": store}}, uploads.Module(), module(g))
			c := h.Client()

			resp := c.Upload(t, "/a/test.avatar.v1", url.Values{"caption": {"me"}}, []kerneltest.Part{{Field: "image", Name: "me.png", Body: png}}, "Accept", "application/json")
			if resp.StatusCode != http.StatusOK {
				b, _ := io.ReadAll(resp.Body)
				t.Fatalf("upload: %d %s", resp.StatusCode, b)
			}
			f := g.files[0]
			if f.Type != "image/png" || f.Size != int64(len(png)) || f.Name != "me.png" {
				t.Fatalf("handler got %+v", f)
			}

			// Served to the workspace: immutable, typed, sandboxed.
			resp = c.Get(t, f.URL())
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK || !bytes.Equal(body, png) || resp.Header.Get("Content-Type") != "image/png" ||
				!strings.Contains(resp.Header.Get("Content-Security-Policy"), "sandbox") || !strings.Contains(resp.Header.Get("Cache-Control"), "immutable") {
				t.Fatalf("serve: %d %v", resp.StatusCode, resp.Header)
			}
			if r := c.Get(t, f.URL(), "Range", "bytes=0-3"); store == "file" && (r.StatusCode != http.StatusPartialContent || r.ContentLength != 4) {
				t.Errorf("range: %d %d", r.StatusCode, r.ContentLength)
			}
			if r := c.Get(t, f.URL(), "If-None-Match", `"`+f.Hash+`"`); r.StatusCode != http.StatusNotModified {
				t.Errorf("revalidate: %d", r.StatusCode)
			}
			// Who may see it is in internal/app/uploads_test.go (it needs workspaces).
		})
	}
}

func TestUploadLimitsAreTheFieldsTags(t *testing.T) {
	g := &got{}
	h := kerneltest.Start(t, uploads.Module(), module(g))
	c := h.Client()
	for name, part := range map[string]kerneltest.Part{
		"wrong type": {Field: "image", Name: "notes.txt", Body: []byte("just words")},
		"too big":    {Field: "image", Name: "big.png", Body: append(png, make([]byte, 1024)...)},
		"not a file": {Field: "caption", Name: "x.png", Body: png},
	} {
		resp := c.Upload(t, "/a/test.avatar.v1", nil, []kerneltest.Part{part}, "Accept", "application/json")
		var e struct {
			Error catalog.Error `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&e)
		if resp.StatusCode != http.StatusUnprocessableEntity || e.Error.Code != catalog.CodeInvalid {
			t.Errorf("%s: %d %+v", name, resp.StatusCode, e.Error)
		}
	}
	// A JSON action can't claim a file that wasn't uploaded, nor change its type.
	if r := h.Do(t, "test.avatar.v1", map[string]any{"image": blob.File{Hash: strings.Repeat("a", 64), Name: "x.png"}}); r.Status != 422 {
		t.Errorf("unknown hash: %d %s", r.Status, r.Error)
	}
	if len(g.files) != 0 {
		t.Fatalf("handler ran with %+v", g.files)
	}
}

func TestUploadThenAttachByJSON(t *testing.T) {
	g := &got{}
	h := kerneltest.Start(t, uploads.Module(), module(g))
	c := h.Client()
	resp := c.Upload(t, "/files", nil, []kerneltest.Part{{Field: "file", Name: "a.png", Body: png}, {Field: "file", Name: "b.txt", Body: []byte("hello")}})
	var files []blob.File
	if err := json.NewDecoder(resp.Body).Decode(&files); err != nil || resp.StatusCode != http.StatusOK || len(files) != 2 {
		t.Fatalf("POST /files: %d %v %v", resp.StatusCode, files, err)
	}
	// The client lies about size and type; the stored ones win, and the field's
	// accept still applies.
	lie := files[0]
	lie.Size, lie.Type = 1, "text/html"
	h.MustDo(t, "test.gallery.v1", map[string]any{"images": []blob.File{lie}})
	if f := g.files[0]; f.Type != "image/png" || f.Size != int64(len(png)) {
		t.Fatalf("handler got %+v", f)
	}
	if r := h.Do(t, "test.gallery.v1", map[string]any{"images": files}); r.Status != 422 {
		t.Fatalf("a text file passed accept=image/*: %d", r.Status)
	}
}

func TestBadSettingsFailAtBoot(t *testing.T) {
	for _, env := range []map[string]string{
		{"APP_BLOB_URL": "ftp://x"},
		{"APP_BLOB_URL": "s3://bucket"}, // no credentials
		{"APP_UPLOAD_MAX": "lots"},
	} {
		dir := t.TempDir()
		cfg, _ := config.LoadFrom(func(k string) string {
			if v, ok := env[k]; ok {
				return v
			}
			return map[string]string{"APP_ENV": "test", "APP_DATA_DIR": dir}[k]
		})
		k, err := kernel.New(cfg, uploads.Module())
		if k != nil {
			_ = k.Stop(t.Context())
		}
		if err == nil {
			t.Errorf("%v booted", env)
		}
	}
}
