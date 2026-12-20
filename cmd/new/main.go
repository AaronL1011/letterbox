// Command new scaffolds a feature module: go run ./cmd/new -name projects [-item project].
// Use `make new name=projects`, which also generates code and runs its tests.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/aaronl1011/letterbox/internal/tools/scaffold"
)

func main() {
	name := flag.String("name", "", "module name, plural: projects")
	item := flag.String("item", "", "one of them (guessed from the name): project")
	flag.Parse()
	if err := run(*name, *item); err != nil {
		fmt.Fprintln(os.Stderr, "new:", err)
		os.Exit(1)
	}
}

func run(name, item string) error {
	mod, err := scaffold.ModulePath(".")
	if err != nil {
		return err
	}
	s, err := scaffold.Parse(name, item, mod)
	if err != nil {
		return err
	}
	wrote, err := scaffold.Write(".", s)
	if err != nil {
		return err
	}
	for _, f := range wrote {
		fmt.Println("  ", f)
	}
	return nil
}
