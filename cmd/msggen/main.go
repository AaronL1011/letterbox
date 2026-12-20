// Command msggen generates typed messages from messages/*.json. `make gen` runs it.
package main

import (
	"fmt"
	"os"

	"github.com/aaronl1011/letterbox/internal/tools/msggen"
)

func main() {
	root := "."
	if len(os.Args) > 1 {
		root = os.Args[1]
	}
	if err := msggen.Generate(root, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
