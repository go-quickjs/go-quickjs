//go:build !quickjs_jit || android || ios || !((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package main

import (
	"fmt"
	"os"

	"github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// reportStart refuses -jitreport, -jitcode, -jittier and -jitcompile: a
// build without the JIT has nothing to report.
func reportStart(runtimeOf) {
	if *jitReportFlag || *jitPadFlag || *jitCodeFlag != "" || *jitTierFlag != "" || *jitTimeFlag != 0 || *blFlag || *blOnlyFlag || *blTierFlag || *blCountFlag || *noOptFlag || *blCodeFlag != "" {
		fmt.Fprintln(os.Stderr, "v8bench: -jitreport, -jitpadjcc, -jitcode, -jittier, -jitcompile and -jitbaseline* require a supported build with -tags quickjs_jit")
		os.Exit(1)
	}
}

// Report prints, after each benchmark, the register tier's crossings where
// QJS_REGREPORT asks for them (docs/register-interpreter.md).
func (runtimeOf) Report(string) { vm.RegReport() }

// baselineSwitches sets nothing: no JIT, no baseline tier.
func baselineSwitches() {}

// crashesWatch, crashesClosing and crashesAtEnd watch nothing: no JIT, no
// compile to crash.
func crashesWatch(*quickjs.Runtime)   {}
func crashesClosing(*quickjs.Runtime) {}
func crashesAtEnd() string            { return "" }
