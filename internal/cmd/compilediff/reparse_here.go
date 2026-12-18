package main

import (
	"flag"

	"github.com/go-quickjs/go-quickjs/internal/compiler/regcomp"
)

// reparse (-reparse) compiles this side's register code from each
// function's text parsed again wherever its AST may be let go of
// (regcomp.ReparseAlways), so that a comparison with the same commit
// shows the parse made again compiles to the same code.
var reparse bool

func init() {
	hereFlags = append(hereFlags, func(fs *flag.FlagSet) {
		fs.BoolVar(&reparse, "reparse", false, "this side only: compile from every droppable function's text parsed again")
	})
	hereApply = append(hereApply, func() (string, bool) {
		if reparse {
			regcomp.ReparseAlways = true
		}
		return "-reparse", reparse
	})
}
