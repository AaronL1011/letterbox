package blob_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/aaronl1011/letterbox/internal/platform/blob"
)

var png = append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0}, 64)...)

func TestSaveHashesChecksAndStores(t *testing.T) {
	dir := blob.Dir{Root: t.TempDir()}
	fs := &blob.Files{Store: dir, Max: 100, Temp: t.TempDir()}
	ctx := context.Background()
	img, _ := blob.ParseLimits("image/*", "")

	f, err := fs.Save(ctx, "t1", "../../etc/Holiday \x00photo.png", bytes.NewReader(png), img)
	if err != nil {
		t.Fatal(err)
	}
	if f.Type != "image/png" || f.Size != int64(len(png)) || f.Name != "Holiday photo.png" || !blob.ValidHash(f.Hash) || !f.Image() {
		t.Fatalf("file = %+v", f)
	}
	if f.URL() != "/files/"+f.Hash+"/Holiday%20photo.png" {
		t.Errorf("url = %s", f.URL())
	}
	o, err := dir.Open(ctx, blob.Key("t1", f.Hash))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(o)
	_ = o.Close()
	if !bytes.Equal(b, png) || o.Info().Type != "image/png" {
		t.Fatal("stored bytes differ")
	}

	// Refusals are Problems, and leave nothing behind.
	var p *blob.Problem
	if _, err := fs.Save(ctx, "t1", "notes.txt", strings.NewReader("plain words"), img); !errors.As(err, &p) || !strings.Contains(p.Msg, "image/*") {
		t.Errorf("wrong type: %v", err)
	}
	if _, err := fs.Save(ctx, "t1", "big.bin", bytes.NewReader(make([]byte, 101)), blob.Limits{}); !errors.As(err, &p) || !strings.Contains(p.Msg, "too large") {
		t.Errorf("too big: %v", err)
	}
	if _, err := fs.Save(ctx, "t1", "none", strings.NewReader(""), blob.Limits{}); !errors.As(err, &p) {
		t.Errorf("empty: %v", err)
	}

	// A file named by a client must be in its tenant; its size and type come from the store.
	if got, err := fs.Check(ctx, "t1", blob.File{Hash: f.Hash, Name: "x.png", Size: 1, Type: "text/html"}); err != nil || got.Size != f.Size || got.Type != "image/png" {
		t.Errorf("check = %+v, %v", got, err)
	}
	if _, err := fs.Check(ctx, "t2", f); !errors.As(err, &p) {
		t.Errorf("another tenant's file passed: %v", err)
	}
}

func TestDetect(t *testing.T) {
	for _, c := range []struct {
		head, name, want string
	}{
		{string(png), "x.jpg", "image/png"}, // the bytes win
		{"a,b\n1,2\n", "data.csv", "text/csv"},
		{"PK\x03\x04" + strings.Repeat("\x00", 30), "report.docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document"},
		{"<html><script>", "safe.txt", "text/html"}, // never trust the name to make HTML harmless
		{"\x00\x01\x02", "blob", "application/octet-stream"},
	} {
		if got := blob.Detect([]byte(c.head), c.name); got != c.want {
			t.Errorf("Detect(%q) = %s, want %s", c.name, got, c.want)
		}
	}
}

func TestSizes(t *testing.T) {
	for in, want := range map[string]int64{"10MB": 10 << 20, "512 kb": 512 << 10, "2048": 2048} {
		if n, err := blob.ParseSize(in); err != nil || n != want {
			t.Errorf("ParseSize(%q) = %d, %v", in, n, err)
		}
	}
	if _, err := blob.ParseSize("lots"); err == nil {
		t.Error("lots parsed")
	}
	if s := blob.HumanSize(3 << 20); s != "3.0 MB" {
		t.Errorf("HumanSize = %s", s)
	}
}
