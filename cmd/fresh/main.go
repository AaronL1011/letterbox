// Command fresh proves the template works as one: it generates a new app from this
// tree the way a user would, with gonew, then runs make init and make ci in it.
//
// gonew fetches modules through the Go module proxy, so fresh serves this tree from
// a local one (GOPROXY=file://…): the working tree as git sees it (tracked and
// untracked files, not ignored ones), zipped by the same rules as the real proxy,
// which leave out nested modules. Afterwards nothing may still name the template's
// module path (outside Markdown), and make ci must leave the tree as init left it.
//
// With -drop-example, the app takes the example out of internal/app/app.go first, as
// a new app would: the platform's tests must still pass, using it as their fixture.
//
// With -out, it's also how to start a real app from a template that isn't published
// (or from unpushed commits): the app is generated in that directory and kept.
//
//	go run ./cmd/fresh [-module example.com/fresh] [-keep] [-init-only] [-drop-example] [-out dir]
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/aaronl1011/letterbox/internal/tools/rename"
	"github.com/aaronl1011/letterbox/internal/tools/scaffold"
	"golang.org/x/mod/module"
	"golang.org/x/mod/zip"
)

// version is what the local proxy calls this tree.
const version = "v0.0.0-fresh"

func main() {
	dst := flag.String("module", "example.com/fresh", "the new app's module path")
	keep := flag.Bool("keep", false, "keep the generated app (it's kept anyway when something fails)")
	initOnly := flag.Bool("init-only", false, "stop after make init (skip make ci)")
	dropExample := flag.Bool("drop-example", false, "take the example out of internal/app/app.go before make ci")
	out := flag.String("out", "", "generate the app in this new directory, and keep it (a real app from an unpublished template)")
	flag.Parse()

	work, err := os.MkdirTemp("", "fresh-*")
	if err != nil {
		fail(err)
	}
	app := filepath.Join(work, filepath.Base(*dst))
	if *out != "" {
		if _, err := os.Stat(*out); err == nil {
			fail(fmt.Errorf("-out %s: already exists (gonew needs a new directory)", *out))
		}
		if app, err = filepath.Abs(*out); err != nil {
			fail(err)
		}
		*keep = true
	}
	start := time.Now()
	if err := run(work, app, *dst, *initOnly, *dropExample); err != nil {
		fmt.Fprintf(os.Stderr, "\nfresh: %v\nfresh: the app is in %s\n", err, app)
		os.Exit(1)
	}
	steps := "gonew → make init → make ci"
	if *initOnly {
		steps = "gonew → make init"
	}
	if *dropExample && !*initOnly {
		steps = "gonew → make init → drop the example → make ci"
	}
	fmt.Printf("\nfresh: %s passed for %s in %s\n", steps, *dst, time.Since(start).Round(time.Second))
	if *out != "" {
		_ = os.RemoveAll(work) // the proxy and module cache; the app is elsewhere
	}
	if *keep {
		fmt.Printf("fresh: the app is in %s\n", app)
		return
	}
	_ = os.RemoveAll(work)
}

func run(work, app, dst string, initOnly, dropExample bool) error {
	src, err := scaffold.ModulePath(".")
	if err != nil {
		return err
	}
	step("serve %s@%s from a local module proxy", src, version)
	proxy := filepath.Join(work, "proxy")
	if err := serve(proxy, src); err != nil {
		return err
	}

	step("gonew %s %s", src, dst)
	gonew := filepath.Join(work, "gonew")
	if err := sh(".", nil, "go", "build", "-modfile=tools/tools.mod", "-o", gonew, "golang.org/x/tools/cmd/gonew"); err != nil {
		return err
	}
	// A private module cache: the shared one keeps the first copy of a version forever.
	env := []string{"GOPROXY=file://" + filepath.ToSlash(proxy), "GOSUMDB=off", "GOFLAGS=", "GOMODCACHE=" + filepath.Join(work, "modcache")}
	err = sh(work, env, gonew, src+"@"+version, dst, app)
	_ = sh(work, env, "go", "clean", "-modcache") // its files are read-only
	if err != nil {
		return err
	}

	step("make init")
	if err := sh(app, nil, "make", "init"); err != nil {
		return err
	}
	if left, err := rename.Find(app, src); err != nil || len(left) > 0 {
		return errors.Join(err, fmt.Errorf("still naming %s: %s", src, strings.Join(left, ", ")))
	}
	if initOnly {
		return nil
	}

	if dropExample {
		step("take the example out of internal/app/app.go")
		if err := drop(app, dst); err != nil {
			return err
		}
	}

	step("make ci")
	if err := sh(app, nil, "make", "ci"); err != nil {
		return err
	}
	var status bytes.Buffer
	cmd := exec.CommandContext(context.Background(), "git", "status", "--porcelain")
	cmd.Dir, cmd.Stdout = app, &status
	if err := cmd.Run(); err != nil {
		return err
	}
	// init staged everything; anything changed or added since is make ci's doing.
	var changed []string
	for l := range strings.SplitSeq(strings.TrimRight(status.String(), "\n"), "\n") {
		if len(l) > 3 && l[1] != ' ' {
			changed = append(changed, l)
		}
	}
	if len(changed) > 0 {
		return fmt.Errorf("make ci changed the tree make init left:\n%s", strings.Join(changed, "\n"))
	}
	return nil
}

// drop removes the example's line and import from the app's module list,
// regenerates the client's types (they follow the module list) and stages the
// change, as committing it would.
func drop(app, module string) error {
	p := filepath.Join(app, "internal", "app", "app.go")
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	var out []string
	for l := range strings.SplitSeq(string(b), "\n") {
		if strings.Contains(l, "example.Module()") || strings.TrimSpace(l) == `"`+module+`/internal/app/example"` {
			continue
		}
		out = append(out, l)
	}
	if len(out) != strings.Count(string(b), "\n")+1-2 {
		return errors.New("internal/app/app.go: expected one example line and one import")
	}
	if err := os.WriteFile(p, []byte(strings.Join(out, "\n")), 0o600); err != nil {
		return err
	}
	if err := sh(app, nil, "make", "gen"); err != nil {
		return err
	}
	return sh(app, nil, "git", "add", "-A")
}

// serve writes a module proxy (the GOPROXY file layout) holding this tree as
// path@version.
func serve(proxy, path string) error {
	var list bytes.Buffer
	cmd := exec.CommandContext(context.Background(), "git", "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--deduplicate")
	cmd.Stdout = &list
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git ls-files: %w", err)
	}
	var files []zip.File
	for name := range strings.SplitSeq(strings.TrimRight(list.String(), "\x00"), "\x00") {
		if _, err := os.Lstat(name); err == nil { // deleted but still tracked: skip
			files = append(files, file(name))
		}
	}
	// A file the proxy would leave out (a vendor directory, a nested module) is
	// missing from every app made with gonew.
	checked, err := zip.CheckFiles(files)
	for _, f := range checked.Omitted {
		err = errors.Join(err, fmt.Errorf("the module proxy leaves out %s (%w)", f.Path, f.Err))
	}
	if err != nil {
		return err
	}

	escaped, err := module.EscapePath(path)
	if err != nil {
		return err
	}
	dir := filepath.Join(proxy, filepath.FromSlash(escaped), "@v")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	z, err := os.Create(filepath.Join(dir, version+".zip"))
	if err != nil {
		return err
	}
	defer func() { _ = z.Close() }()
	if err := zip.Create(z, module.Version{Path: path, Version: version}, files); err != nil {
		return err
	}
	mod, err := os.ReadFile("go.mod")
	if err != nil {
		return err
	}
	info, _ := json.Marshal(map[string]any{"Version": version, "Time": time.Now().UTC()})
	for name, b := range map[string][]byte{"list": []byte(version + "\n"), version + ".mod": mod, version + ".info": info} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			return err
		}
	}
	return z.Close()
}

// file is a working-tree file, as zip.Create wants it.
type file string

func (f file) Path() string                 { return filepath.ToSlash(string(f)) }
func (f file) Lstat() (os.FileInfo, error)  { return os.Lstat(string(f)) }
func (f file) Open() (io.ReadCloser, error) { return os.Open(string(f)) }

func sh(dir string, env []string, name string, args ...string) error {
	cmd := exec.CommandContext(context.Background(), name, args...) //nolint:gosec // our own tools
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), env...)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return nil
}

func step(format string, args ...any) {
	fmt.Printf("\n\033[1m→ "+format+"\033[0m\n", args...)
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "fresh:", err)
	os.Exit(1)
}
