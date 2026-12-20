// Command webbuild builds web/dist. `make web` runs it.
package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/aaronl1011/letterbox/internal/tools/webbuild"
)

func main() {
	dev := flag.Bool("dev", false, "development build (sourcemaps, no minify, dev client)")
	flag.Parse()

	start := time.Now()
	if err := webbuild.Build(webbuild.Options{Root: ".", Dev: *dev, Compress: !*dev}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("web: built in %s\n", time.Since(start).Round(time.Millisecond))
}
