// Package rename moves a source tree from one Go module path to another.
//
// gonew rewrites the import paths in Go files and the module line in go.mod. The
// module path also appears where gonew doesn't look: templ files, sqlc.yaml,
// tools/tools.mod and string constants. Rename rewrites every text file, apart from
// Markdown (docs that name the template keep naming it).
package rename

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Current is the module path this tree last had. Rename rewrites this line too, so
// it always names the path to rename from: gonew leaves it alone, because it only
// rewrites imports.
const Current = "github.com/aaronl1011/letterbox"

// skipped are directories that hold build output, data or third-party code.
var skipped = map[string]bool{".git": true, "node_modules": true, "bin": true, "data": true, "tmp": true, "dist": true}

// Tree rewrites from to to in every text file under root and returns the files it
// changed, relative to root.
func Tree(root, from, to string) ([]string, error) {
	if from == to {
		return nil, nil
	}
	return walk(root, from, to, true)
}

// Find returns the files under root that Tree would change: the ones still naming
// the module path from.
func Find(root, from string) ([]string, error) {
	return walk(root, from, "", false)
}

func walk(root, from, to string, write bool) ([]string, error) {
	var changed []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && skipped[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || strings.HasSuffix(path, ".md") {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.IndexByte(b[:min(len(b), 8000)], 0) >= 0 {
			return nil // binary
		}
		out, n := Replace(b, from, to)
		if n == 0 {
			return nil
		}
		if write {
			info, err := d.Info()
			if err != nil {
				return err
			}
			if err := os.WriteFile(path, out, info.Mode().Perm()); err != nil {
				return err
			}
		}
		rel, _ := filepath.Rel(root, path)
		changed = append(changed, rel)
		return nil
	})
	return changed, err
}

// Replace rewrites each whole occurrence of the module path from: one not inside a
// longer path, so github.com/a/app doesn't match in github.com/a/app2 or
// x.github.com/a/app. A package path under it (from + "/…") matches.
func Replace(b []byte, from, to string) ([]byte, int) {
	var out []byte
	n, last := 0, 0
	for i := 0; ; {
		j := bytes.Index(b[i:], []byte(from))
		if j < 0 {
			break
		}
		at, end := i+j, i+j+len(from)
		i = at + 1
		if at > 0 && (pathByte(b[at-1]) || b[at-1] == '/') || end < len(b) && pathByte(b[end]) {
			continue
		}
		out = append(append(out, b[last:at]...), to...)
		last, n = end, n+1
	}
	if n == 0 {
		return b, 0
	}
	return append(out, b[last:]...), n
}

func pathByte(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '.' || c == '-' || c == '_' || c == '~'
}
