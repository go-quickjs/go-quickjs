//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// An instruction Go runs whole for a native callee's frame of its
// parameters alone runs on a scratch window past the stack's top
// (jitRegWhole), whose slots hold what native frames popped since left
// there: spills, and halves of values. None is left in the window
// while the instruction runs, below the stack's top, where the meter takes
// each slot for a value. fill has the stack past its top hold a value none
// of the script's, and make's for...in asks a proxy for its keys, whose
// trap calls probe, which looks for that value in make's window. The first
// runs are not looked at: a frame made at an exit from native code keeps in
// its dead registers what the stack held (jitRegOwnedDead).
func TestJITWholeWindowCleared(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const stale = 12345.678
	// A stack no larger than the frames here want: fill writes all of it that
	// is free, at each of make's calls.
	r := jitRuntimeForTest(t, Config{JIT: true, StackSize: collectingStack})
	probes, past, found := 0, 0, 0
	host := func(name string, fn func()) {
		t.Helper()
		f := r.NewFunction(name, 0, func(*Runtime, Value, []Value) (Value, error) { fn(); return Undefined, nil })
		if err := r.SetProp(Obj(r.Global()), r.Intern(name), f); err != nil {
			t.Fatal(err)
		}
	}
	host("fill", func() {
		free := r.stack[r.stackTop:]
		r.stackHigh = len(r.stack)
		for i := range free {
			free[i] = Float(stale)
		}
	})
	host("probe", func() {
		for d := range r.frameDepth {
			f := r.frameAt(d)
			if f.cl == nil || f.cl.fn.Name != "make" || f.cl.reg == nil {
				continue
			}
			probes++
			// Its scratch window, which ends at the stack's top or below.
			if win := jitRegWindowOf(f, f.cl.reg); win+f.cl.reg.rc.NumRegs <= r.stackTop {
				past++
				for _, v := range r.stack[win : win+f.cl.reg.rc.NumRegs] {
					if v.IsNumber() && v.Number() == stale {
						found++
					}
				}
			}
		}
	})
	if _, err := r.Run(compileForTest(t, `
		const from = new Proxy({}, { ownKeys() { probe(); return [] } });
		function make(n) {
			let a = n + 1, b = a * 2, c = b - n, d = c ^ a, e = d + b, f = e * c;
			for (let i = 0; i < 3; i++) { a += i; b ^= a; c += b; d -= c; e += d; f ^= e }
			for (const k in from) a = k;
			return a + b + c + d + e + f;
		}
		function drive(n) { let s = 0; for (let i = 0; i < n; i++) { fill(); s = (s + make(i)) | 0 } return s }`)); err != nil {
		t.Fatal(err)
	}
	const runs, turns = 20, 240
	calls := uint64(0)
	for i := range runs {
		if i == runs/2 {
			probes, past, found, calls = 0, 0, 0, r.jit.goCalls
		}
		if _, err := r.Run(compileForTest(t, fmt.Sprintf("drive(%d)", turns))); err != nil {
			t.Fatal(err)
		}
	}
	calls = r.jit.goCalls - calls
	t.Logf("%d enumerations, %d with the window below the stack's top, %d calls of Go", probes, past, calls)
	if probes != runs/2*turns || past != probes || calls < uint64(probes) {
		t.Errorf("%d enumerations, %d with the window below the stack's top, %d calls of Go: want each of %d run by Go from native code", probes, past, calls, runs/2*turns)
	}
	if found != 0 {
		t.Errorf("%d slots of make's window held what was left past the stack's top, want none", found)
	}
}
