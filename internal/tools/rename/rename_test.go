package rename_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/aaronl1011/letterbox/internal/tools/rename"
)

func TestReplaceWholePaths(t *testing.T) {
	const from, to = "github.com/a/app", "example.com/b"
	for in, want := range map[string]string{
		`import "github.com/a/app/internal/x"`: `import "example.com/b/internal/x"`,
		"module github.com/a/app\n":            "module example.com/b\n",
		"go_type: github.com/a/app/id.ID":      "go_type: example.com/b/id.ID",
		`"github.com/a/app"`:                   `"example.com/b"`,
		"github.com/a/app2/x":                  "github.com/a/app2/x",
		"x.github.com/a/app":                   "x.github.com/a/app",
		"vendor/github.com/a/app":              "vendor/github.com/a/app",
		"github.com/a/app github.com/a/app":    "example.com/b example.com/b",
	} {
		if got, _ := rename.Replace([]byte(in), from, to); string(got) != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func TestTreeSkipsDocsBinariesAndOutput(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":                     "module github.com/a/app\n",
		"internal/ui/views.templ":    `import "github.com/a/app/internal/x"`,
		"tools/tools.mod":            "module github.com/a/app/tools\n",
		"README.md":                  "gonew github.com/a/app",
		"node_modules/x/index.js":    "github.com/a/app",
		"bin/app":                    "\x00github.com/a/app",
		"internal/ui/logo.png":       "\x89PNG\x00github.com/a/app",
		"internal/x/untouched.go":    "package x",
		"internal/x/script.sh":       "#!/bin/sh\necho github.com/a/app\n",
		"internal/x/stays_same.yaml": "a: b",
	}
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(dir, "internal/x/script.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	changed, err := rename.Tree(dir, "github.com/a/app", "example.com/b")
	if err != nil {
		t.Fatal(err)
	}
	if len(changed) != 4 {
		t.Errorf("changed %v, want go.mod, views.templ, tools.mod, script.sh", changed)
	}
	for name, want := range map[string]string{
		"go.mod":                  "module example.com/b\n",
		"internal/ui/views.templ": `import "example.com/b/internal/x"`,
		"tools/tools.mod":         "module example.com/b/tools\n",
		"README.md":               "gonew github.com/a/app",
		"node_modules/x/index.js": "github.com/a/app",
		"bin/app":                 "\x00github.com/a/app",
	} {
		if b, _ := os.ReadFile(filepath.Join(dir, name)); string(b) != want {
			t.Errorf("%s: %q, want %q", name, b, want)
		}
	}
	if info, _ := os.Stat(filepath.Join(dir, "internal/x/script.sh")); info.Mode().Perm() != 0o755 {
		t.Errorf("script.sh lost its mode: %v", info.Mode())
	}
}
