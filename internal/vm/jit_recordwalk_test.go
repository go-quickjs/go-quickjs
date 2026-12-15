//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math"
	"runtime"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
)

// recordWalkSrc recurses through native calls whose frames held objects in
// their last slots, where each call's frame record lies, and walks the
// VM's stack from Go at the bottom (walk).
const recordWalkSrc = `
function obj(n) { return { n: n } }
function rec(n, a, b) {
	if (n == 0) return walk();
	var x = obj(n), y = obj(n + 1);
	return rec(n - 1, x, y) + (a.n | 0) + (b.n | 0);
}
function run(k) { var s = 0; for (var i = 0; i < k; i++) s += rec(40, obj(0), obj(1)); return s }`

// recordCallsSrc makes native calls that write records of their own: a
// derived class's construction, whose super() call's state holds a
// number in a register nothing saves across it; walks the stack from
// below it, and throws from below it, which Go finishes the call's frame
// for from its records (jit.ExpandCall).
const recordCallsSrc = `
class Base { constructor(n) { this.n = n; if (n % 7 == 0) walk(); if (n % 50 == 48) throw n } get v() { return this.n + 1 } }
class Twice extends Base { constructor(n) { super(n * 2); this.m = obj(n) } get v() { return this.n + 2 } }
class Once extends Base { constructor(n) { super(n) } }
function make(k) { return k % 3 == 0 ? new Base(k) : k % 3 == 1 ? new Twice(k) : new Once(k) }
function calls(k) { var s = 0; for (var i = 0; i < k; i++) { var o; try { o = make(i) } catch (e) { s -= e; continue } s += o.v + o.n } return s }`

// TestJITRecordSlotsReadAsValues walks the VM's stack while native calls
// are under way: the memory meter's walk, which reads every slot below the
// stack's top as a Value, and a check of every slot that says it holds a
// reference that its pointer word is one or nil, not an address in the
// stack. Every slot a native frame writes reads as a valid Value -- a spill
// slot as its raw word, which may have any tag, beside a nil pointer word
// (mir's spillRefDisp), which the meter, the one reader of every slot, reads
// as no reference; a frame
// record an optimized call writes puts its continuation in its first
// slot's number word, which leaves the pointer word as it was, and the
// call and the caller's window in the second's words, a number with a
// pointer into the stack, the window stored through the barrier while the
// collector marks (mir's frameRecord). The meter had read a record's
// window, written in a slot's pointer word beside a stale object tag, as
// an object. Idle, marking, and marking with the barrier's routine
// clobbering what it may: a recursion's calls from one depth find their
// window in place and store nothing.
func TestJITRecordSlotsReadAsValues(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	run := func(t *testing.T) {
		// Every compile's allocation checked, its records' slots with it:
		// a ref record's slot never a save's or a number-only record's,
		// so that no slot a spill writes the number word of holds a
		// record's pointer word (mir's checkRecordSlots).
		var refRecs, numRecs atomic.Int64
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.checkAllocations = switchOn
			jc.codeHook = func(_ JITFunction, _ []byte, mc *mir.Code) {
				for _, st := range mc.Calls {
					for _, rec := range st.Records {
						switch {
						case rec.At < 0:
						case rec.Ref:
							refRecs.Add(1)
						default:
							numRecs.Add(1)
						}
					}
				}
			}
		})
		r := newTestRuntime(t, Config{JIT: true, MemoryLimit: 1 << 30}.withNative(true))
		t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
		r.SetJITWarmUp(1, 1)
		r.SetJITBackground(false)
		walks, bad := 0, ""
		lo := uintptr(unsafe.Pointer(&r.stack[0]))
		hi := lo + uintptr(len(r.stack))*unsafe.Sizeof(Value{})
		walk := r.NewFunction("walk", 0, func(r *Runtime, this Value, args []Value) (Value, error) {
			walks++
			for i, v := range r.stack[:r.stackTop] {
				if v.IsObject() || v.IsString() || v.IsSymbol() || v.IsBigInt() {
					if p := uintptr(v.ref); p >= lo && p < hi && bad == "" {
						bad = fmt.Sprintf("slot %d: a reference's tag beside pointer word %#x", i, p)
					}
				}
			}
			if err := r.measureMemory(0); err != nil {
				return Undefined, err
			}
			return Int(1), nil
		})
		if err := r.SetProp(Obj(r.Global()), r.Intern("walk"), walk); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Run(compileForTest(t, recordWalkSrc+recordCallsSrc)); err != nil {
			t.Fatal(err)
		}
		before := r.RegNativeStats()
		v, err := r.Run(compileForTest(t, "run(200)"))
		if err != nil {
			t.Fatal(err)
		}
		if bad != "" {
			t.Error(bad)
		}
		// rec(n, a, b) is 1 at 0, and rec(n-1, n, n+1) + a + b past it.
		one, a, b := 1, 0, 1
		for n := 40; n > 0; n-- {
			one += a + b
			a, b = n, n+1
		}
		if want := float64(200 * one); !v.IsNumber() || v.Number() != want || walks != 200 {
			t.Errorf("run(200) = %v after %d walks, want %v after 200", v, walks, want)
		}
		if st := r.RegNativeStats(); st.Entries == before.Entries {
			t.Error("no native code ran")
		}
		bad, walks = "", 0
		v, err = r.Run(compileForTest(t, "calls(300)"))
		if err != nil {
			t.Fatal(err)
		}
		if bad != "" {
			t.Error(bad)
		}
		// make(i).v + make(i).n: Base's n+1+n, Twice's 2i+2+2i, Once's i+1+i;
		// less the n Base threw where n%50 is 48, Twice's n 2i.
		want := 0
		for i := 0; i < 300; i++ {
			n, v := i, 2*i+1
			if i%3 == 1 {
				n, v = 2*i, 4*i+2
			}
			if n%50 == 48 {
				v = -n
			}
			want += v
		}
		if !v.IsNumber() || v.Number() != float64(want) {
			t.Errorf("calls(300) = %v, want %d", v, want)
		}
		if numRecs.Load() == 0 {
			t.Errorf("records of the calls' own: %d of a pointer word, %d of a number word, want some", refRecs.Load(), numRecs.Load())
		}
		t.Logf("records of the calls' own: %d of a pointer word, %d of a number word", refRecs.Load(), numRecs.Load())
	}
	regBothMarking(t, run)
	// The window's stores through the barrier's routine, which clobbers
	// every register it may.
	t.Run("clobber", func(t *testing.T) {
		t.Parallel()
		jitMarkingForTest(t)
		jitClobberStoresForTest(t)
		run(t)
	})
}

// rawWordsSrc keeps values live across calls in frames of many registers,
// whose code spills them, and calls Go (walk) from a callee its caller's
// code inlined, from a generator and across a throw's stack trace and an
// exit inside an inlined callee: each a reader of the slots past a frame's
// registers, which Go makes frames of or reads as values.
const rawWordsSrc = `
function obj(n) { return { n: n } }
function peek(o, k) { if (k % 5 == 0) walk(); return o.n }
function trace(k) { return k % 40 == 0 ? new Error('t').stack.length : 0 }
function cell(o, k) { var x = peek(o, k) + trace(k); if (k == 333) o = 'x'; return x + (o.n | 0) }
function* gen(n) { for (let i = 0; i < n; i++) { walk(); yield cell(obj(i), i) } }
function big(n, k) {
	var a = n * 3, b = n + 7, c = n ^ 5, d = n - 2, e = n * n, f = n % 11, g = n >> 1, h = n | 9, i = n & 6
	var s = cell(obj(n), k)
	return s + a + b + c + d + e + f + g + h + i
}
function run(k) {
	var s = 0
	for (var i = 0; i < k; i++) s += big(i, i)
	var g = 0
	for (var v of gen(20)) g += v
	return s + ':' + g
}`

// TestJITRawWordsReadAsValues fills the VM's stack past its top, at every
// call of walk, slot by slot with a raw word whose tag is an object's
// beside a nil pointer word -- what a spill slot of a frame before leaves
// there (mir's spillRefDisp) -- and with a string, a reference a frame
// before left, so that every slot a later frame does not write holds one,
// and runs code that has Go read the slots past a frame's registers: the
// memory meter's walk and the collector, a stack trace, a call of Go made
// from an inlined callee's frame, an exit inside one, a generator's
// yields. Each reads the raw word as no reference, and a spill slot, whose
// word may be an object's tag, never pairs it with the string a frame
// before left (mir's clearSpillRefs): the run's answer is the
// interpreter's, no slot holds another reference's tag beside the string,
// which the meter would read as that reference, and none a reference's
// tag beside an address in the stack. Idle and while the collector marks.
func TestJITRawWordsReadAsValues(t *testing.T) {
	// Serial: forces collections (runtime.GC, at every 64th walk), each a
	// cycle over the whole process's heap.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	want := newTestRuntime(t, Config{})
	t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
	nop := want.NewFunction("walk", 0, func(r *Runtime, this Value, args []Value) (Value, error) { return Int(1), nil })
	if err := want.SetProp(Obj(want.Global()), want.Intern("walk"), nop); err != nil {
		t.Fatal(err)
	}
	if _, err := want.Run(compileForTest(t, rawWordsSrc)); err != nil {
		t.Fatal(err)
	}
	wv, err := want.Run(compileForTest(t, "run(600)"))
	if err != nil {
		t.Fatal(err)
	}
	run := func(t *testing.T) {
		r := newTestRuntime(t, Config{JIT: true, MemoryLimit: 1 << 30}.withNative(true))
		t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
		r.SetJITWarmUp(1, 1)
		r.SetJITBackground(false)
		raw := Obj(r.Global())
		raw.ref = nil
		stale, err := r.Run(compileForTest(t, "'stale ' + 'string'"))
		if err != nil || !stale.IsString() {
			t.Fatalf("a string: %v %v", stale, err)
		}
		walks, bad := 0, ""
		lo := uintptr(unsafe.Pointer(&r.stack[0]))
		hi := lo + uintptr(len(r.stack))*unsafe.Sizeof(Value{})
		walk := r.NewFunction("walk", 0, func(r *Runtime, this Value, args []Value) (Value, error) {
			walks++
			for i, v := range r.stack[:r.stackTop] {
				if v.IsObject() || v.IsString() || v.IsSymbol() || v.IsBigInt() {
					if p := uintptr(v.ref); p >= lo && p < hi && bad == "" {
						bad = fmt.Sprintf("slot %d: a reference's tag beside pointer word %#x", i, p)
					}
				}
				if (v.IsObject() || v.IsSymbol() || v.IsBigInt()) && v.ref == stale.ref && bad == "" {
					bad = fmt.Sprintf("slot %d: word %#x, another reference's tag, beside a string a frame before left", i, math.Float64bits(v.num))
				}
			}
			if bad != "" {
				// The meter would read the string as what the word's tag says.
				return Int(1), nil
			}
			if err := r.measureMemory(0); err != nil {
				return Undefined, err
			}
			if walks%64 == 0 {
				runtime.GC()
			}
			for i := r.stackTop; i < min(len(r.stack), r.stackTop+1<<12); i++ {
				r.stack[i] = raw
				if i&1 != 0 {
					r.stack[i] = stale
				}
			}
			r.stackHigh = max(r.stackHigh, min(len(r.stack), r.stackTop+1<<12))
			return Int(1), nil
		})
		if err := r.SetProp(Obj(r.Global()), r.Intern("walk"), walk); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Run(compileForTest(t, rawWordsSrc)); err != nil {
			t.Fatal(err)
		}
		before := r.RegNativeStats()
		v, err := r.Run(compileForTest(t, "run(600)"))
		if err != nil {
			t.Fatal(err)
		}
		if bad != "" {
			t.Error(bad)
		}
		if got, want := v.String().Go(), wv.String().Go(); got != want {
			t.Errorf("run(600) = %s, the interpreter's %s", got, want)
		}
		if st := r.RegNativeStats(); st.Entries == before.Entries {
			t.Error("no native code ran")
		}
	}
	regBothMarking(t, run)
}
