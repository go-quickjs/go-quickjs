//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

// This file sorts after main.go, and so must any file of the package
// that imports internal/vm: the first import the linker meets in the
// package decides whether encoding/json, which internal/v8bench imports,
// is laid before or after vm, and so where every anchor of the layout
// lock lies in the builds with the JIT (docs/optimizing.md, "Files whose
// names matter").

package main

import (
	"github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// crashes is what the runs' compiles crashed with: the runtimes still
// open, asked at the end (vm.Runtime's JITCrashesAtEnd, which waits for
// the compiles a worker has begun and counts those it would let go
// uninstalled), and what the runtimes closed so far had noted.
var crashes struct {
	open  []*quickjs.Runtime
	n     int
	first []vm.JITCrash
}

// crashesWatch has the end of the process ask rt what its compiles crashed
// with (crashesAtEnd).
func crashesWatch(rt *quickjs.Runtime) { crashes.open = append(crashes.open, rt) }

// crashesClosing notes what rt's compiles crashed with as it is closed:
// the crashes it noted (JITCrashes), without waiting. A Close can be part
// of what a benchmark times (the ssr suite's FirstRender closes each
// lap's runtime): it waits for no worker, and the compiles in the
// background a worker has begun, or finished uninstalled, it lets go
// unasked, as the runtime's Close does.
func crashesClosing(rt *quickjs.Runtime) {
	for i, x := range crashes.open {
		if x == rt {
			crashes.open = append(crashes.open[:i], crashes.open[i+1:]...)
			crashesAdd(hostaccess.VM(rt).JITCrashes())
			return
		}
	}
}

func crashesAdd(n int, list []vm.JITCrash) {
	if n == 0 {
		return
	}
	crashes.n += n
	if crashes.first == nil {
		crashes.first = list
	}
}

// crashesAtEnd is what every runtime's compiles crashed with, the ones
// still open asked now: a description of them, or "" where none crashed.
// A compile that crashed is refused and made again, or run by the
// interpreter, and the run's results are right all the same: so a
// benchmark that passed, a -want check too, had passed it by.
func crashesAtEnd() string {
	for _, rt := range crashes.open {
		crashesAdd(hostaccess.VM(rt).JITCrashesAtEnd())
	}
	crashes.open = nil
	if crashes.n == 0 {
		return ""
	}
	return hostaccess.JITCrashesError(crashes.n, crashes.first)
}
