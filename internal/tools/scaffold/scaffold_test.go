package scaffold_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aaronl1011/letterbox/internal/tools/scaffold"
)

func TestParse(t *testing.T) {
	for _, c := range []struct{ name, item, want string }{
		{"projects", "", "project"},
		{"categories", "", "category"},
		{"boxes", "", "box"},
		{"addresses", "", "address"},
		{"news", "", "new"}, // guesses are guesses: item= overrides
		{"news", "story", "story"},
		{"inventory", "", "inventory_item"},
		{"status", "", "status_item"},
	} {
		s, err := scaffold.Parse(c.name, c.item, "m")
		if err != nil || s.Item != c.want {
			t.Errorf("Parse(%q, %q) = %q, %v; want %q", c.name, c.item, s.Item, err, c.want)
		}
	}
	for _, bad := range []string{"", "X", "1abc", "my-things", "auth", "func", "a"} {
		if _, err := scaffold.Parse(bad, "", "m"); err == nil {
			t.Errorf("Parse(%q) should fail", bad)
		}
	}
	s, _ := scaffold.Parse("inventory", "", "m")
	if s.Type() != "InventoryItem" || s.Cap() != "Inventory item" || s.Title() != "Inventory" {
		t.Errorf("names: %s %s %s", s.Type(), s.Cap(), s.Title())
	}
}

// The exit criterion of `make new`: in a copy of this repo, a new module builds,
// is wired in, and its generated tests pass. It compiles the app, so it's slow;
// -short skips it.
func TestNewModuleBuildsAndPasses(t *testing.T) {
	if testing.Short() {
		t.Skip("slow: copies the repo and builds it")
	}
	root := repoRoot(t)
	dir := t.TempDir()
	copyRepo(t, root, dir)

	run(t, dir, "go", "run", "./cmd/new", "-name", "widgets")
	if _, err := os.Stat(filepath.Join(dir, "internal/app/widgets/widgets.go")); err != nil {
		t.Fatal(err)
	}
	run(t, dir, "go", "run", "./cmd/new", "-name", "widgets") // refuses to overwrite: must fail
	run(t, dir, "go", "tool", "templ", "generate", "-log-level", "error", "-path", "internal/app/widgets")
	run(t, dir, "go", "tool", "-modfile=tools/tools.mod", "sqlc", "generate")
	run(t, dir, "go", "vet", "./internal/app/...")
	run(t, dir, "go", "test", "-count=1", "./internal/app/widgets/", "./internal/app/")

	app, _ := os.ReadFile(filepath.Join(dir, "internal/app/app.go"))
	if !strings.Contains(string(app), "widgets.Module(),") {
		t.Fatal("not wired into app.go")
	}
}

func run(t *testing.T, dir string, name string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	refuse := len(args) > 1 && args[1] == "./cmd/new" && strings.Contains(out.String(), "already exists")
	if err != nil && !refuse {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out.String())
	}
	if err == nil && refuse {
		t.Fatal("overwrote a module")
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, _ := os.Getwd()
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above")
		}
		dir = parent
	}
}

// copyRepo copies the Go sources, configs and built web assets (not node_modules,
// data or .git).
func copyRepo(t *testing.T, from, to string) {
	t.Helper()
	skip := map[string]bool{".git": true, "node_modules": true, "bin": true, "data": true, "tmp": true, "e2e": true}
	err := filepath.WalkDir(from, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		r, _ := filepath.Rel(from, p)
		if d.IsDir() {
			if skip[r] {
				return filepath.SkipDir
			}
			return os.MkdirAll(filepath.Join(to, r), 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(to, r), b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}
