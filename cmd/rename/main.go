// Command rename moves this tree to another Go module path: go.mod, Go imports,
// templ files, sqlc.yaml, tools/tools.mod and every other text file but Markdown.
//
//	go run ./cmd/rename example.com/acme   rename the module
//	go run ./cmd/rename                    after gonew: finish what it started (make init runs this)
//
// It renames from rename.Current, the path this tree last had, which it also rewrites;
// so it can be run again, and does nothing when there's nothing to do.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/aaronl1011/letterbox/internal/tools/rename"
	"github.com/aaronl1011/letterbox/internal/tools/scaffold"
	"golang.org/x/mod/module"
)

func main() {
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: go run ./cmd/rename [new/module/path]")
		flag.PrintDefaults()
	}
	flag.Parse()
	to := flag.Arg(0)
	if to == "" {
		var err error
		if to, err = scaffold.ModulePath("."); err != nil {
			fail(err)
		}
	}
	if err := module.CheckPath(to); err != nil {
		fail(err)
	}
	changed, err := rename.Tree(".", rename.Current, to)
	if err != nil {
		fail(err)
	}
	if len(changed) == 0 {
		fmt.Printf("rename: already %s\n", to)
		return
	}
	fmt.Printf("rename: %s → %s in %d files\n", rename.Current, to, len(changed))
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "rename:", err)
	os.Exit(1)
}
