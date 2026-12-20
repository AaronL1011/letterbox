// Package scaffold writes a new feature module: `make new name=projects` gives
// internal/app/projects with typed actions and events, a SQLite projection with
// sqlc queries, a live page, and tests, wired into internal/app/app.go and
// sqlc.yaml. The Makefile then generates code and runs the module's tests.
package scaffold

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"go/format"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"text/template"
	"unicode"
)

//go:embed files
var files embed.FS

// Spec names a module.
type Spec struct {
	Name   string // package, route, action prefix and stream channel: "projects"
	Item   string // one of them: "project"
	Module string // Go module path
}

// Derived names, for the templates.
func (s Spec) Type() string   { return camel(s.Item) }                        // Project
func (s Spec) Types() string  { return camel(s.Name) }                        // Projects
func (s Spec) Cap() string    { return capital(spaced(s.Item)) }              // Project
func (s Spec) Title() string  { return capital(spaced(s.Name)) }              // Projects
func (s Spec) Plural() string { return spaced(s.Name) }                       // projects
func (s Spec) Table() string  { return strings.ReplaceAll(s.Name, "-", "_") } // projects

var nameRe = regexp.MustCompile(`^[a-z][a-z0-9]{1,30}$`)
var itemRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,30}$`)

// reserved can't be module names: they'd clash with packages, routes or keywords.
var reserved = map[string]bool{
	"app": true, "ui": true, "home": true, "auth": true, "tenancy": true, "email": true, "ratelimit": true,
	"static": true, "stream": true, "search": true, "a": true, "gen": true, "store": true, "dev": true,
	"break": true, "case": true, "chan": true, "const": true, "continue": true, "default": true, "defer": true,
	"else": true, "fallthrough": true, "for": true, "func": true, "go": true, "goto": true, "if": true,
	"import": true, "interface": true, "map": true, "package": true, "range": true, "return": true,
	"select": true, "struct": true, "switch": true, "type": true, "var": true,
}

// Parse checks a name (and an optional singular, guessed when empty).
func Parse(name, item, module string) (Spec, error) {
	if !nameRe.MatchString(name) {
		return Spec{}, fmt.Errorf("name %q: use 2–31 lowercase letters and digits, starting with a letter (e.g. projects)", name)
	}
	if reserved[name] {
		return Spec{}, fmt.Errorf("name %q is taken", name)
	}
	if item == "" {
		item = singular(name)
	}
	if !itemRe.MatchString(item) || item == name {
		return Spec{}, fmt.Errorf("item %q: name one of the %s, different from the plural (item=…)", item, name)
	}
	return Spec{Name: name, Item: item, Module: module}, nil
}

// Write creates the module under root and wires it in. It refuses to overwrite.
func Write(root string, s Spec) ([]string, error) {
	dir := filepath.Join(root, "internal", "app", s.Name)
	if _, err := os.Stat(dir); err == nil {
		return nil, fmt.Errorf("%s already exists", rel(root, dir))
	}
	var wrote []string
	err := fs.WalkDir(files, "files", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		out := strings.TrimSuffix(strings.TrimPrefix(p, "files/"), ".tmpl")
		out = strings.Replace(out, "module", s.Name, 1)
		b, err := render(p, s)
		if err != nil {
			return err
		}
		if path.Ext(out) == ".go" {
			if b, err = format.Source(b); err != nil {
				return fmt.Errorf("%s: %w", out, err)
			}
		}
		dst := filepath.Join(dir, filepath.FromSlash(out))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		wrote = append(wrote, rel(root, dst))
		return os.WriteFile(dst, b, 0o644)
	})
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	if err := wireApp(root, s); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	if err := wireSQLC(root, s); err != nil {
		return nil, err
	}
	return append(wrote, "internal/app/app.go", "sqlc.yaml"), nil
}

func render(name string, s Spec) ([]byte, error) {
	src, err := files.ReadFile(name)
	if err != nil {
		return nil, err
	}
	t, err := template.New(name).Delims("[[", "]]").Option("missingkey=error").Parse(string(src))
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	err = t.Execute(&b, s)
	return b.Bytes(), err
}

// Marker is the line in internal/app/app.go that new modules go above.
const Marker = "// make new adds modules here"

func wireApp(root string, s Spec) error {
	p := filepath.Join(root, "internal", "app", "app.go")
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	src := string(b)
	at := strings.Index(src, Marker)
	if at < 0 {
		return fmt.Errorf("internal/app/app.go: no %q line to add the module above", Marker)
	}
	line := strings.LastIndex(src[:at], "\n") + 1
	indent := src[line:at]
	src = src[:line] + indent + s.Name + ".Module(),\n" + src[line:]
	imp := "import (\n"
	i := strings.Index(src, imp)
	if i < 0 {
		return errors.New("internal/app/app.go: no import block")
	}
	i += len(imp)
	src = src[:i] + "\t\"" + s.Module + "/internal/app/" + s.Name + "\"\n" + src[i:]
	out, err := format.Source([]byte(src)) // sorts the imports
	if err != nil {
		return err
	}
	return os.WriteFile(p, out, 0o644)
}

func wireSQLC(root string, s Spec) error {
	p := filepath.Join(root, "sqlc.yaml")
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	if !bytes.HasSuffix(b, []byte("\n")) {
		b = append(b, '\n')
	}
	dir := "internal/app/" + s.Name
	b = fmt.Appendf(b, `  - engine: sqlite
    schema: %[1]s/migrations
    queries: %[1]s/queries.sql
    gen:
      go:
        package: store
        out: %[1]s/store
        emit_empty_slices: true
        overrides:
          - column: %[2]s.id
            go_type: %[3]s/internal/platform/id.ID
`, dir, s.Table(), s.Module)
	return os.WriteFile(p, b, 0o644)
}

// ModulePath reads the module path from root/go.mod.
func ModulePath(root string) (string, error) {
	b, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return "", err
	}
	for l := range strings.SplitSeq(string(b), "\n") {
		if m, ok := strings.CutPrefix(strings.TrimSpace(l), "module "); ok {
			return strings.TrimSpace(m), nil
		}
	}
	return "", errors.New("go.mod: no module line")
}

// singular guesses the singular of a plural English name.
func singular(s string) string {
	switch {
	case strings.HasSuffix(s, "ies") && len(s) > 4:
		return s[:len(s)-3] + "y"
	case strings.HasSuffix(s, "sses"), strings.HasSuffix(s, "ches"), strings.HasSuffix(s, "shes"), strings.HasSuffix(s, "xes"):
		return s[:len(s)-2]
	case strings.HasSuffix(s, "ss"), strings.HasSuffix(s, "us"), strings.HasSuffix(s, "is"):
		return s + "_item"
	case strings.HasSuffix(s, "s") && len(s) > 2:
		return s[:len(s)-1]
	}
	return s + "_item"
}

func camel(s string) string {
	var b strings.Builder
	up := true
	for _, r := range s {
		if r == '_' {
			up = true
			continue
		}
		if up {
			r = unicode.ToUpper(r)
			up = false
		}
		b.WriteRune(r)
	}
	return b.String()
}

func spaced(s string) string { return strings.ReplaceAll(s, "_", " ") }

func capital(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func rel(root, p string) string {
	r, err := filepath.Rel(root, p)
	if err != nil {
		return p
	}
	return filepath.ToSlash(r)
}
