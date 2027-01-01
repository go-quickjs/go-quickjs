// Package lanetest is what a test program says of itself as it ends: of what
// it is built, and which of the checks a run of tests turns on ran in it.
package lanetest

import (
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit"
)

// Commit is the commit the program is built of, which go test does not stamp:
// whoever builds one for a lane sets it, with -ldflags "-X
// github.com/go-quickjs/go-quickjs/internal/lanetest.Commit=...".
var Commit string

// Report prints two lines where QJS_TEST_CHECKRUNS is 1: the build's, and how
// often each check ran (heap.Ran, more, which is the package's own as "name
// count", and how many pieces of native code were placed). A lane that has a
// check to run reads it there, and fails where the check ran in none of its
// tests. A package's TestMain calls it last, and exits with what it returns:
// rc, or lostCode where the heaps' looks at what is remembered found a store
// that no barrier told of (heap.Lost), whatever the tests made of the panic. Of
// that it says so in a line of its own, that there was none too, wherever such
// a look was made; and where QJS_TEST_VERDICTS names a file, adds the line to
// it, whether one was made or not. A lane reads that file: it has the lines of
// the programs a test starts as well, and a program that has no line in it
// ended before this and judges nothing. rc is 1 at the least where heaps were to fence
// what they free and left more than a tenth of it readable (heap.CheckRuns.FencesQuiet).
func Report(rc int, more ...string) int {
	name := os.Getenv("QJS_TEST_VERDICTS")
	if looks := heap.Ran.Remembered.Load(); looks != 0 || name != "" {
		n, first := heap.Lost()
		line := fmt.Sprintf("remembered: %d looks, %d stores lost", looks, n)
		if n != 0 {
			rc = lostCode
			line += ": " + first
		}
		fmt.Println(line)
		if name != "" {
			f, err := os.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o666)
			if err == nil {
				_, err = fmt.Fprintln(f, line)
				f.Close()
			}
			if err != nil {
				fmt.Println(err)
				rc = max(rc, 1)
			}
		}
	}
	if quiet := heap.Ran.FencesQuiet(); quiet != "" {
		rc = max(rc, 1)
		fmt.Println(quiet)
	}
	if os.Getenv("QJS_TEST_CHECKRUNS") != "1" {
		return rc
	}
	fmt.Printf("test program: %s\n", build())
	ran := append([]string{heap.Ran.String(), fmt.Sprintf("native-code %d", jit.PlacedCodes())}, more...)
	fmt.Printf("checks ran: %s\n", strings.Join(ran, ", "))
	return rc
}

// lostCode is no code that go test or a test program ends with.
const lostCode = 66

// build is the program's commit, Go, platform and build settings, whether the
// JIT is built in, and whether the heap scans the goroutine's stack.
func build() string {
	commit, settings := Commit, ""
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				if commit == "" {
					commit = s.Value
				}
			case "-tags", "-gcflags", "-race", "-msan", "-asan":
				settings += " " + s.Key + "=" + s.Value
			}
		}
	}
	if commit == "" {
		commit = "unknown"
	}
	native, scan := "not built in", "on"
	if jit.Supported() {
		native = "built in"
	}
	if err := heap.CheckGo(); err != nil {
		scan = err.Error()
	}
	return fmt.Sprintf("commit %s, %s %s/%s,%s JIT %s, stack scan %s", commit, runtime.Version(), runtime.GOOS, runtime.GOARCH, settings, native, scan)
}
