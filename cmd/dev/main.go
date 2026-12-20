// Command dev is the development loop behind `make dev`:
//
//   - web: esbuild watches TS/CSS. The app hot-swaps CSS and reloads the page for JS.
//   - templ: regenerates when a .templ file changes; messages, when a messages/*.json does.
//   - go: rebuilds and restarts the server when Go, templ or SQL changes. A failed build
//     keeps the old server running.
//
// It loads .env (without overriding the real environment) and defaults APP_ENV=dev.
package main

import (
	"bufio"
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/aaronl1011/letterbox/internal/tools/msggen"
	"github.com/aaronl1011/letterbox/internal/tools/webbuild"
)

const bin = "tmp/app"

func main() {
	loadDotEnv(".env")
	if os.Getenv("APP_ENV") == "" {
		_ = os.Setenv("APP_ENV", "dev")
	}
	if os.Getenv("APP_LOG_LEVEL") == "" {
		_ = os.Setenv("APP_LOG_LEVEL", "debug")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	opts := webbuild.Options{Root: ".", Dev: true}
	if err := webbuild.Build(opts); err != nil {
		logf("web: %v", err)
	}
	go func() {
		if err := webbuild.Watch(ctx, opts, logf); err != nil {
			logf("web watch: %v", err)
		}
	}()

	var app *exec.Cmd
	rebuild := func(templChanged, msgsChanged bool) {
		start := time.Now()
		if msgsChanged {
			if err := msggen.Generate(".", os.Stderr); err != nil {
				logf("messages: %v", err)
				return
			}
		}
		if templChanged {
			if err := run("go", "tool", "templ", "generate", "-log-level", "error"); err != nil {
				logf("templ: %v", err)
				return
			}
		}
		if err := run("go", "build", "-o", bin, "./cmd/app"); err != nil {
			logf("go build failed, keeping the previous server running")
			return
		}
		app = restart(app)
		logf("rebuilt in %s", time.Since(start).Round(time.Millisecond))
	}

	rebuild(true, true)
	prev := snapshot()
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			terminate(app)
			return
		case <-t.C:
		}
		cur := snapshot()
		var goChanged, templChanged, msgsChanged bool
		for p, m := range cur {
			if prev[p] != m {
				goChanged = true
				templChanged = templChanged || strings.HasSuffix(p, ".templ")
				msgsChanged = msgsChanged || isMessages(p)
			}
		}
		for p := range prev {
			if _, ok := cur[p]; !ok {
				goChanged = true
			}
		}
		prev = cur
		if goChanged {
			rebuild(templChanged, msgsChanged)
			prev = snapshot() // ignore files written by the generator
		}
	}
}

func restart(old *exec.Cmd) *exec.Cmd {
	terminate(old)
	cmd := exec.Command(bin)
	cmd.Stdout, cmd.Stderr, cmd.Env = os.Stdout, os.Stderr, os.Environ()
	if err := cmd.Start(); err != nil {
		logf("start: %v", err)
		return nil
	}
	return cmd
}

func terminate(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		<-done
	}
}

// snapshot maps watched source files to "mtime:size".
func snapshot() map[string]string {
	out := map[string]string{}
	_ = filepath.WalkDir(".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // files may vanish mid-walk
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "tmp", "bin", "data", "dist", "web":
				if p != "." {
					return filepath.SkipDir
				}
			}
			return nil
		}
		switch ext := filepath.Ext(p); {
		case strings.HasSuffix(p, "_templ.go"):
		case ext == ".go", ext == ".templ", ext == ".sql", p == "go.mod", isMessages(p):
			if info, err := d.Info(); err == nil {
				out[p] = fmt.Sprintf("%d:%d", info.ModTime().UnixNano(), info.Size())
			}
		}
		return nil
	})
	// web/embed.go is the one Go package under web/, with the browser's messages.
	msgs, _ := filepath.Glob("web/messages/*.json")
	for _, p := range append(msgs, "web/embed.go") {
		if info, err := os.Stat(p); err == nil {
			out[p] = fmt.Sprintf("%d:%d", info.ModTime().UnixNano(), info.Size())
		}
	}
	return out
}

func run(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

func loadDotEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.Trim(strings.TrimSpace(v), `"'`)
		if _, set := os.LookupEnv(k); !set {
			_ = os.Setenv(k, v)
		}
	}
}

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "\033[2mdev %s\033[0m "+format+"\n", append([]any{time.Now().Format("15:04:05")}, args...)...)
}

// isMessages reports whether p is a messages/<locale>.json file.
func isMessages(p string) bool {
	return filepath.Ext(p) == ".json" && filepath.Base(filepath.Dir(p)) == "messages"
}
