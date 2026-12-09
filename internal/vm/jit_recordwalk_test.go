//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
	"unsafe"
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

// TestJITRecordSlotsReadAsValues walks the VM's stack while native calls
// are under way: the memory meter's walk, which reads every slot below the
// stack's top as a Value, and a check of every slot that says it holds a
// reference that its pointer word is one, not nil nor an address in the
// stack. Every slot a native frame writes reads as a valid Value; a frame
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
		r := newTestRuntime(t, Config{JIT: true, MemoryLimit: 1 << 30}.withNative(true))
		t.Cleanup(r.Close)
		r.SetJITWarmUp(1, 1)
		r.SetJITBackground(false)
		walks, bad := 0, ""
		lo := uintptr(unsafe.Pointer(&r.stack[0]))
		hi := lo + uintptr(len(r.stack))*unsafe.Sizeof(Value{})
		walk := r.NewFunction("walk", 0, func(r *Runtime, this Value, args []Value) (Value, error) {
			walks++
			for i, v := range r.stack[:r.stackTop] {
				if v.IsObject() || v.IsString() || v.IsSymbol() || v.IsBigInt() {
					if p := uintptr(v.ref); (p == 0 || p >= lo && p < hi) && bad == "" {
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
		if _, err := r.Run(compileForTest(t, recordWalkSrc)); err != nil {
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
