package main

import (
	"flag"

	"github.com/go-quickjs/go-quickjs/internal/compiler/regcomp"
)

// The flags this side alone has, which buildBase leaves out of the
// base's tool (files named *_here.go), since they reach what the base may
// not have.

// noRecords (-norecords) compiles this side's call windows without the
// frame records' registers below them (regcomp.WindowRecordRegs), so that
// a comparison with a base from before them shows the reservation is all
// that differs.
var noRecords bool

func init() {
	hereFlags = append(hereFlags, func(fs *flag.FlagSet) {
		fs.BoolVar(&noRecords, "norecords", false, "this side only: call windows without the frame records' registers below them")
	})
	hereApply = append(hereApply, func() (string, bool) {
		if noRecords {
			regcomp.WindowRecordRegs = 0
		}
		return "-norecords", noRecords
	})
}
