// Command webtooling builds the Web Tooling Benchmark's cli.js, which
// v8bench -bench webtooling runs, into a directory: Node 10's npm installs
// the suite's lockfile at its pinned commit and webpack bundles it, the
// bundle checked against its pinned SHA-256 (v8bench.BuildWebtooling). It
// needs git, tar and the network.
//
//	go run ./internal/cmd/v8bench/webtooling -dir /tmp/webtooling
//
// It is a command of its own so that v8bench, whose layout the layout
// lock measures, links nothing of the build: the archives' unpacking, the
// programs it runs.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/go-quickjs/go-quickjs/internal/v8bench"
)

func main() {
	dir := flag.String("dir", "", "the directory to build cli.js into")
	flag.Parse()
	if *dir == "" || flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: webtooling -dir DIR")
		os.Exit(2)
	}
	if err := v8bench.BuildWebtooling(*dir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
