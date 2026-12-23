package main

import (
	"flag"

	"github.com/go-quickjs/go-quickjs/internal/compiler/regcomp"
)

// freeze (-freeze) freezes this side's functions (regcomp.FreezeNow) before
// the register code of any is compiled, so that a comparison with the same
// commit shows that a function's bytes give back all it was. With -reparse
// each is compiled from its text too, as a frozen function always is.
var freeze bool

func init() {
	hereFlags = append(hereFlags, func(fs *flag.FlagSet) {
		fs.BoolVar(&freeze, "freeze", false, "this side only: freeze every function that can be before any is compiled")
	})
	hereApply = append(hereApply, func() (string, bool) {
		if freeze {
			beforeReg = regcomp.FreezeNow
		}
		return "-freeze", freeze
	})
}
