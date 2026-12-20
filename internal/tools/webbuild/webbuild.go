// Package webbuild builds the front-end into web/dist using esbuild's Go API, so there's
// no Node involved.
//
//	web/lib/app.ts      → dist/app.js     (ES module, the web components)
//	  lazy imports      → dist/media/*-<hash>.js (loaded when their element appears)
//	web/sw/sw.ts        → dist/sw.js      (classic script, served at /sw.js)
//	web/styles/app.css  → dist/app.css    (bundled @import layers, minified)
//	web/third_party/htmx/*   → dist/vendor.js  (checksum-verified, concatenated)
//	web/dev/reload.ts   → dist/dev.js     (dev only)
//	web/static/**       → dist/**         (copied; root/ is served at /)
//
// Production builds also write .br and .gz siblings, which the asset server negotiates.
package webbuild

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/andybalholm/brotli"

	"github.com/aaronl1011/letterbox/internal/platform/assets"
	"github.com/evanw/esbuild/pkg/api"
)

// Options controls a build.
type Options struct {
	Root     string // repository root
	Dev      bool   // inline sourcemaps, no minification, include dev.js
	Compress bool   // write .br/.gz siblings
}

func (o Options) web(p ...string) string {
	return filepath.Join(append([]string{o.Root, "web"}, p...)...)
}
func (o Options) dist(p ...string) string { return o.web(append([]string{"dist"}, p...)...) }

// Build performs a clean, complete build.
func Build(o Options) error {
	if err := clean(o.dist()); err != nil {
		return err
	}
	for _, opts := range []api.BuildOptions{esbuildOptions(o), swOptions(o)} {
		if r := api.Build(opts); len(r.Errors) > 0 {
			return messagesErr(r.Errors)
		}
	}
	if err := Vendor(o); err != nil {
		return err
	}
	if err := CopyStatic(o); err != nil {
		return err
	}
	if o.Compress {
		return compressAll(o.dist())
	}
	return nil
}

// Watch rebuilds incrementally until ctx is cancelled (call Build first). esbuild
// watches the TS/CSS graph. Static and vendor files are polled.
func Watch(ctx context.Context, o Options, logf func(string, ...any)) error {
	for _, opts := range []api.BuildOptions{esbuildOptions(o), swOptions(o)} {
		opts.Plugins = append(opts.Plugins, api.Plugin{Name: "report", Setup: func(b api.PluginBuild) {
			b.OnEnd(func(r *api.BuildResult) (api.OnEndResult, error) {
				if len(r.Errors) > 0 {
					logf("web: %v", messagesErr(r.Errors))
				} else {
					logf("web: rebuilt")
				}
				return api.OnEndResult{}, nil
			})
		}})
		bctx, cerr := api.Context(opts)
		if cerr != nil {
			return messagesErr(cerr.Errors)
		}
		defer bctx.Dispose()
		if err := bctx.Watch(api.WatchOptions{}); err != nil {
			return err
		}
	}

	last := stamp(o.web("static"), o.web("third_party"))
	t := time.NewTicker(300 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			if s := stamp(o.web("static"), o.web("third_party")); s != last {
				last = s
				if err := errors.Join(Vendor(o), CopyStatic(o)); err != nil {
					logf("web: %v", err)
				} else {
					logf("web: static updated")
				}
			}
		}
	}
}

func esbuildOptions(o Options) api.BuildOptions {
	entries := []api.EntryPoint{
		{InputPath: o.web("lib", "app.ts"), OutputPath: "app"},
		{InputPath: o.web("styles", "app.css"), OutputPath: "app"},
	}
	if o.Dev {
		entries = append(entries, api.EntryPoint{InputPath: o.web("dev", "reload.ts"), OutputPath: "dev"})
	}
	opts := api.BuildOptions{
		EntryPointsAdvanced: entries,
		Outdir:              o.dist(),
		Bundle:              true,
		Write:               true,
		Format:              api.FormatESModule,
		Platform:            api.PlatformBrowser,
		// Baseline: evergreen browsers with native nesting, light-dark(), :has().
		Engines: []api.Engine{
			{Name: api.EngineChrome, Version: "123"},
			{Name: api.EngineEdge, Version: "123"},
			{Name: api.EngineFirefox, Version: "120"},
			{Name: api.EngineSafari, Version: "17.5"},
		},
		Charset:  api.CharsetUTF8,
		LogLevel: api.LogLevelWarning,
		// Fonts and images referenced from CSS (web/theme) are copied under media/
		// with content-hashed names, which assets serves as they are.
		Loader:     mediaLoaders,
		AssetNames: assets.MediaDir + "/[name]-[hash]",
		// A dynamic import (web/lib/lazy.ts) becomes its own file, and code it shares
		// with app.js a chunk of its own, named by content hash like media.
		Splitting:  true,
		ChunkNames: assets.MediaDir + "/[name]-[hash]",
	}
	if o.Dev {
		opts.Sourcemap = api.SourceMapInline
	} else {
		opts.MinifyWhitespace, opts.MinifyIdentifiers, opts.MinifySyntax = true, true, true
		opts.LegalComments = api.LegalCommentsNone
	}
	return opts
}

var mediaLoaders = map[string]api.Loader{
	".woff2": api.LoaderFile, ".woff": api.LoaderFile, ".png": api.LoaderFile, ".jpg": api.LoaderFile,
	".webp": api.LoaderFile, ".avif": api.LoaderFile, ".svg": api.LoaderFile,
}

// swOptions builds the service worker: a classic script (module workers aren't
// universal yet), sharing the outbox code with the page.
func swOptions(o Options) api.BuildOptions {
	opts := esbuildOptions(o)
	opts.EntryPointsAdvanced = []api.EntryPoint{{InputPath: o.web("sw", "sw.ts"), OutputPath: "sw"}}
	opts.Format = api.FormatIIFE
	opts.Splitting = false // a classic script is one file
	return opts
}

// Vendor verifies vendored files against SHA256SUMS and writes dist/vendor.js.
func Vendor(o Options) error {
	dir := o.web("third_party", "htmx")
	sums, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS"))
	if err != nil {
		return err
	}
	want := map[string]string{}
	for line := range strings.Lines(string(sums)) {
		if f := strings.Fields(line); len(f) == 2 {
			want[f[1]] = f[0]
		}
	}
	var out bytes.Buffer
	for _, name := range []string{"htmx.min.js", "hx-sse.min.js"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		if got := hex.EncodeToString(sum[:]); got != want[name] {
			return fmt.Errorf("vendor: %s checksum mismatch (got %s, want %s)", name, got, want[name])
		}
		out.Write(bytes.TrimSpace(b))
		out.WriteString(";\n")
	}
	return os.WriteFile(o.dist("vendor.js"), out.Bytes(), 0o644)
}

// CopyStatic mirrors web/static into dist.
func CopyStatic(o Options) error {
	src := o.web("static")
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		dst := o.dist(rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		return os.WriteFile(dst, b, 0o644)
	})
}

var compressExt = map[string]bool{".js": true, ".css": true, ".svg": true, ".json": true, ".webmanifest": true, ".txt": true}

func compressAll(dir string) error {
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !compressExt[filepath.Ext(p)] {
			return err
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		var br, gz bytes.Buffer
		bw := brotli.NewWriterLevel(&br, brotli.BestCompression)
		gw, _ := gzip.NewWriterLevel(&gz, gzip.BestCompression)
		_, _ = bw.Write(raw)
		_, _ = gw.Write(raw)
		if err := errors.Join(bw.Close(), gw.Close()); err != nil {
			return err
		}
		for ext, b := range map[string][]byte{".br": br.Bytes(), ".gz": gz.Bytes()} {
			if len(b) < len(raw) {
				if err := os.WriteFile(p+ext, b, 0o644); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// clean empties dir but keeps dotfiles (web/dist/.keep keeps go:embed happy on clones).
func clean(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range ents {
		if !strings.HasPrefix(e.Name(), ".") {
			if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func stamp(dirs ...string) string {
	var b strings.Builder
	for _, dir := range dirs {
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				if info, err := d.Info(); err == nil {
					fmt.Fprintf(&b, "%s:%d:%d;", p, info.ModTime().UnixNano(), info.Size())
				}
			}
			return nil
		})
	}
	return b.String()
}

func messagesErr(msgs []api.Message) error {
	var errs []error
	for _, m := range msgs {
		if m.Location != nil {
			errs = append(errs, fmt.Errorf("%s:%d:%d: %s", m.Location.File, m.Location.Line, m.Location.Column, m.Text))
		} else {
			errs = append(errs, errors.New(m.Text))
		}
	}
	return errors.Join(errs...)
}
