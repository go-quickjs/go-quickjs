//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitHeaderReads counts, across the process, the header words Go read of
// expanded levels, from the copy their expansion kept (jitHeaderIn).
var jitHeaderReads atomic.Int64

// The package's tests check that every frame Go expands (jitRegExpanded)
// had its header kept first, of the level it expands -- its window, and its
// code marked as kept (abi.CodeKept) -- so that its readers, which read the
// copy while it is kept (jitExpanded), read what the code left.
func init() {
	testDefaults = append(testDefaults, func(c *testConfig) { c.jit.layoutStrict = true })
	jitHeaderReadHook = func(c *abi.Context, f *abi.ExitFrame, w abi.LevelWord, kept bool) {
		if kept {
			jitHeaderReads.Add(1)
		}
	}
	jitExpandHook = func(c *abi.Context) {
		if c.ExitKind != abi.ExitReturn && !jitExpanded(c, nil) {
			panic(fmt.Sprintf("vm: a frame expanded at exit kind %d, its header not kept: the interpreter's frame lies over it", c.ExitKind))
		}
	}
}

// TestJITExpandedHeaderReadsCopy runs code whose native callees' frames are
// entered with their parameters alone and are expanded -- at an exit, an
// unwind, a lazy exit and a generator's resumption -- with cells, open
// closures and a built-in's loop in their headers, and requires Go to
// have read headers of expanded levels from the copies their expansions
// kept (jitHeaderIn), the package's check finding none read from the frame;
// the answers the interpreter's, idle and while the collector marks.
func TestJITExpandedHeaderReadsCopy(t *testing.T) {
	// Serial: counts the process's reads of expanded levels' headers
	// (jitHeaderReads), which other tests' runtimes add to.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
var o = {v: 1};
function cb(x) { return x + o.v }
function cells(n) { var a = n, b = n + 1; var f = function () { return a + b }; if (n % 97 === 0) o.v; return f() + [1, 2, 3].map(cb)[2] }
function thr(n) { var a = n; var f = function () { return a }; if (n === 7) throw new Error('x' + f()); return f() }
function catcher(n) { try { return thr(n) } catch (e) { return -1 } }
function* g(n) { var acc = 0; for (var i = 0; i < n; i++) { acc += cells(i); yield acc } }
function run() {
  var s = 0
  for (var i = 0; i < 300; i++) s += cells(i) + catcher(i % 9)
  for (var v of g(20)) s += v
  return s
}`
	regBothMarking(t, func(t *testing.T) {
		before := jitHeaderReads.Load()
		jitAgreesForTest(t, src, "run()", "run()", "(o = {w: 1, v: 2}, run())", "(o = {u: 1, w: 1, v: 'x'}, run())")
		if n := jitHeaderReads.Load() - before; n == 0 {
			t.Error("no header read of an expanded level: the runs expanded none")
		} else {
			t.Logf("%d header words read from expansions' copies", n)
		}
	})
}

// TestJITKeptHeaderEndsAtNativeEntry keeps a level's header as an exit's
// expansion does (jit.KeepHeader) and requires the copy to answer for the
// level (jitExpanded) only until native code enters the context again,
// which stores its code's id unmarked (abi.CodeKept), or Go has the level
// go on (jitHeaderBack), which puts the copy back in the frame. A level Go
// finished or unwound after an exit had expanded its frame had left its
// copy to answer for the frame of the next native call made at the same
// window to code of the same id: the closure Go read for that call was
// the earlier one's, another function's once the id had been given to
// another function's code, and Go took the call for a breach of the ids'
// lifetime.
func TestJITKeptHeaderEndsAtNativeEntry(t *testing.T) {
	t.Parallel()
	f := &abi.ExitFrame{Enc: &jitEncoding}
	for w := range f.Header {
		f.Header[w] = -1
	}
	f.Header[abi.LevelClosure], f.Header[abi.LevelLoop] = 1, 1
	// A frame in a runtime's VM stack, the only place Go reads a header
	// from (jitStackWord), its context's Host the runtime.
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	frame := r.stack[100:104]
	// Written past the stack's top, its high water raised, as the
	// runtime's own writes there raise it: the stack ReleaseClosed gives
	// back is cleared to it.
	r.stackHigh = max(r.stackHigh, 104)
	ctx := &abi.Context{Code: 7, Locals: unsafe.Pointer(&frame[0]), Stack: unsafe.Pointer(&frame[1]), Host: unsafe.Pointer(r)}
	ctxIn := onHeap(abi.InWords{})
	ctx.SetIns(ctxIn)
	defer runtime.KeepAlive(ctxIn)
	closureAt := func() **closure { return (**closure)(unsafe.Pointer(ctx.HeaderAt(f, abi.LevelClosure))) }
	first, next := &closure{}, &closure{}
	*closureAt() = first
	jit.KeepHeader(ctx, ctx.Stack, f)
	if !jitExpanded(ctx, f) || ctx.CodeID() != 7 {
		t.Fatalf("kept: expanded %v, code %d; want the copy the level's header, its code 7", jitExpanded(ctx, f), ctx.CodeID())
	}
	// The frame laid over, as an exit's expansion lays it; then native
	// code enters the context anew at the same window, a call of the code
	// of the same id, whose entry stores the id and its header.
	*closureAt() = nil
	ctx.Code = 7
	*closureAt() = next
	if jitExpanded(ctx, f) {
		t.Fatal("the copy kept of the level before answers for the next native call's at its window")
	}
	if p := jitHeaderIn(ctx, f, abi.LevelClosure); p == nil || *(**closure)(unsafe.Pointer(p)) != next {
		t.Fatal("the next native call's closure is not the one in its frame")
	}
	// Kept again, and the level goes on in its code: its header back in
	// its frame from the copy, which goes.
	jit.KeepHeader(ctx, ctx.Stack, f)
	*closureAt() = nil
	jitHeaderBack(ctx, f)
	if *closureAt() != next || ctx.Code != 7 || ctx.Ins().Kept.Valid != 0 || jitExpanded(ctx, f) {
		t.Fatalf("gone on: closure back %v, code %#x, copy valid %d; want the copy's closure in the frame, code 7, no copy",
			*closureAt() == next, ctx.Code, ctx.Ins().Kept.Valid)
	}
}

// TestJITKeptHeaderGoesWithItsLevel requires the copy of a level's header
// its expansion kept (abi.HeaderKept) to go when Go ends the level, as it
// unwinds a throw through native callees or finishes them -- before any
// native entry in the context, whose id unmarked would end its claim too
// (abi.CodeKept): a call of Go made right after looks at every context no
// level runs in, and finds no copy that still answers for its window and
// code (jitExpanded).
func TestJITKeptHeaderGoesWithItsLevel(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
var o = {v: 1};
function thr(n) { var a = n; var f = function () { return a }; if (n % 7 === 6) throw new Error('x' + f()); return f() + o.v }
function mid(n) { var b = n; var g = function () { return b }; return thr(n) + g() }
function catcher(n) { try { return mid(n) } catch (e) { return -1 } }
function run(m) {
  var s = 0
  for (var i = 0; i < m; i++) { s += catcher(i); s += probe() }
  return s
}`
	regBothMarking(t, func(t *testing.T) {
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		defer r.Close()
		jitDefaultsForTest(r)
		var stale, probes int
		probe := r.NewFunction("probe", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
			probes++
			s := rt.jit
			for i := s.ctxTop; i < len(s.ssaCtxs); i++ {
				if c := s.ssaCtxs[i]; c.Live == 0 && jitExpanded(c, nil) {
					stale++
				}
			}
			return Int(0), nil
		})
		if err := r.SetProp(Obj(r.Global()), r.Intern("probe"), probe); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			if _, err := r.Run(compileForTest(t, "run(400); o = {w: 2, v: 3}; run(400)")); err != nil {
				t.Fatal(err)
			}
		}
		if probes == 0 {
			t.Fatal("no probe ran")
		}
		if stale != 0 {
			t.Fatalf("%d of %d probes found a context no level runs in whose kept header still answers for it", stale, probes)
		}
	})
}

// onHeap is a pointer to a copy of v on the heap, for a block a context
// names by its address, a uintptr: its In words, a call's state. The
// address neither makes the block escape nor follows a goroutine's stack as
// it moves, so that one of a test's own frame was left behind with the old
// stack, however long it was kept alive. A value returned by a function
// that is not inlined is always on the heap.
//
//go:noinline
func onHeap[T any](v T) *T { return &v }
