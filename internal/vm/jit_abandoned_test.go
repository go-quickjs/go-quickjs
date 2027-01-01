//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/jit"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// A runtime the JIT placed code in is collected once its host drops it,
// without Close or ReleaseClosed, as one the JIT never ran in is, and its
// code's executable memory is released with it: its arena maps nothing
// once the cleanups have run (internal/jit's releaseAbandoned). Of a
// function's code (jit.SSACode), a finalizer had released it, but the
// code reaches its function and closure, and through them the runtime and
// the cache that holds the code, and a finalizer's object in such a cycle
// is never collected: every runtime that compiled code stayed in memory,
// its stack (8 MB at the default size) and its heap, for the life of the
// process -- in this package's tests, whose runtimes are dropped so, the
// live heap grew to 450 MB under the native lane's tests, and a test that
// collects at every call of Go ran twenty times as long as alone. A
// regular expression's code (jit.RawCode) was released by Close alone, so
// that once such a runtime was collected its code's pages stayed mapped.
func TestJITAbandonedRuntimeIsCollected(t *testing.T) {
	// Serial: forces collections (runtime.GC), each a cycle over the
	// whole process's heap, which beside the parallel tests scans
	// theirs too and stalls them.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct {
		name, src string
		native    bool
		regexp    bool
	}{
		// fill's code holds the array it appends to and what its appends
		// take, which reach the runtime.
		{"code", `var u = []; function fill(n) { for (var i = 0; i < n; i++) u.push(i % 7) } fill(20000)`, true, false},
		{"code/Go table", `var u = []; function fill(n) { for (var i = 0; i < n; i++) u.push(i % 7) } fill(20000)`, false, false},
		{"regexp", `var re = /a+b(c|d)/, n = 0; for (var i = 0; i < 50; i++) if (re.test("xaaabd")) n++; n`, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var arena *jit.Arena
			ref := func() weak.Pointer[Runtime] {
				// Not jitRuntimeForTest's, whose cleanup holds the runtime
				// to the test's end.
				r := newTestRuntime(t, Config{JIT: true}.withNative(c.native))
				r.jitCallThreshold, r.jitICThreshold = 1, 1
				r.jitStress = jitStressConfig{threshold: c.regexp}
				if _, err := r.Run(compileForTest(t, c.src)); err != nil {
					t.Fatal(err)
				}
				r.jitDrain()
				if c.regexp {
					if h := r.jit.regexpHost; h == nil || h.Placed() == 0 {
						t.Fatal("the pattern has no native code")
					}
				} else if jitRegEntryNamedForTest(r, "fill") == nil {
					t.Fatal("fill has no code")
				}
				arena = r.jit.arena
				if mapped, _ := arena.Mapped(); mapped == 0 {
					t.Fatal("the runtime's arena maps no code")
				}
				return weak.Make(r)
			}()
			mapped := -1
			for i := 0; i < 10 && (ref.Value() != nil || mapped != 0); i++ {
				runtime.GC()
				time.Sleep(time.Millisecond << i)
				mapped, _ = arena.Mapped()
			}
			if ref.Value() != nil {
				t.Error("a dropped runtime with native code is alive after 10 collections")
			}
			if mapped != 0 {
				t.Errorf("the dropped runtime's arena maps %d bytes after 10 collections, want none", mapped)
			}
		})
	}
}
