//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"errors"
	"fmt"
	"testing"
)

// TestJITMeterCountsNativeValues measures the heap, as the memory limit
// does, from a call of Go at each leaf of a tree a recursion builds
// natively, each level's left subtree kept by its code while its right is
// built -- a register's value, and a captured binding's: the most it
// measures is what the interpreter's frames hold at the same leaves, the
// collector idle and marking. Native code keeps those subtrees where the
// collector sees them but no frame does, its calls' keep cells, which the
// walk skipped with the JIT's state: it measured 30,130 bytes where the
// interpreter's frames hold 154,056, and a recursion under a memory limit
// ran on to its deadline (TestJITRegNativeHonoursLimits).
func TestJITMeterCountsNativeValues(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	srcs := map[string]string{
		"registers": `
function tree(d) {
	if (d == 0) return { v: probe(), s: 1 };
	return { l: tree(d - 1), r: tree(d - 1), d: d };
}`,
		"captured": `
function tree(d) {
	if (d == 0) return { v: probe(), s: 1, g: () => d };
	let l = tree(d - 1);
	let r = tree(d - 1);
	return { g: () => l, r: r };
}`,
		// A value read from a property's cell, live across a native call
		// whose callee overwrites the cell before it measures: the caller's
		// frame state holds the array, and native code its keep cell.
		"cell": `
function mk(n) { let a = []; for (let i = 0; i < n; i++) a.push({ i: i }); return a; }
function g(h) { h.big = null; return probe(); }
function f(h) { let b = h.big; let r = g(h); return b.length + r; }
function tree(d) { return f({ big: mk(2000 * d) }); }`,
		// An array the code knows for one, which it holds without a tag
		// across the calls of a loop that reads it.
		"untagged": `
function g(n) { return probe() + n; }
function tree(d) {
	let a = [], n = 0;
	for (let i = 0; i < 1000 * d; i++) a.push({ i: i });
	for (let i = 0; i < 3; i++) { n += g(1); n += a[i].i; }
	return n + a.length;
}`,
	}
	measure := func(t *testing.T, src string, jit bool) (int64, RegNativeStats) {
		r := newTestRuntime(t, Config{JIT: jit, MemoryLimit: 1 << 30})
		t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
		var most int64
		r.objSetOwnRaw(r.global, r.atoms.intern("probe"), r.NewFunction("probe", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
			if err := r.measureMemory(0); err != nil {
				return Undefined, err
			}
			most = max(most, r.meter.live)
			return Int(1), nil
		}), propDefault)
		if jit {
			r.jitStress = jitStressConfig{}
			r.SetJITWarmUp(1, 1)
		}
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern("tree"))
		var st RegNativeStats
		for _, d := range []float64{4, 4, 4, 4, 10} {
			most = 0
			if jit {
				st = r.RegNativeStats()
			}
			if _, err := r.Call(fn, Undefined, []Value{Float(d)}); err != nil {
				t.Fatal(err)
			}
		}
		if jit {
			after := r.RegNativeStats()
			st.Entries = after.Entries - st.Entries
		}
		return most, st
	}
	for _, name := range []string{"registers", "captured", "cell", "untagged"} {
		want, _ := measure(t, srcs[name], false)
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/marking=%v", name, marking), func(t *testing.T) {
				if marking {
					jitMarkingForTest(t)
				}
				got, st := measure(t, srcs[name], true)
				if st.Entries == 0 {
					t.Fatalf("no native code ran in the last call")
				}
				if got < want*9/10 {
					t.Errorf("measured at most %d bytes with native code, %d without", got, want)
				}
			})
		}
	}
}

// TestJITMeterLimitAtPoll runs a callee that lets go of a property's array
// its native caller read and still uses, then builds another as large in a
// loop, whose polls check the memory limit: the two together pass it, as
// they do in the interpreter, the first held by its caller's code alone --
// its call's state, and the keep cell the call copied it to, since the
// callee could change the property -- while the callee runs.
func TestJITMeterLimitAtPoll(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
function mk(n) { let a = []; for (let i = 0; i < n; i++) a.push({ i: i }); return a; }
function g(h, n) { h.big = null; return mk(n).length; }
function f(h, n) { let b = h.big; let r = g(h, n); return b.length + r; }
function drive(n) { return f({ big: mk(n) }, n); }
`
	for _, jit := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			if marking && !jit {
				continue
			}
			t.Run(fmt.Sprintf("jit=%v/marking=%v", jit, marking), func(t *testing.T) {
				collectSeldom(t, 300) // of a heap near its 16 MB
				if marking {
					jitMarkingForTest(t)
				}
				r := newTestRuntime(t, Config{JIT: jit, MemoryLimit: 16 << 20})
				t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
				if jit {
					r.jitStress = jitStressConfig{}
					r.SetJITWarmUp(1, 1)
				}
				if _, err := r.Run(compileForTest(t, src)); err != nil {
					t.Fatal(err)
				}
				fn, _ := r.GetProp(Obj(r.Global()), r.Intern("drive"))
				for range 4 {
					if _, err := r.Call(fn, Undefined, []Value{Float(100)}); err != nil {
						t.Fatal(err)
					}
				}
				var before RegNativeStats
				if jit {
					before = r.RegNativeStats()
				}
				// Each array is some 10 MB of the limit's 16.
				_, err := r.Call(fn, Undefined, []Value{Float(300000)})
				r.ClearStop()
				if !errors.Is(err, ErrMemoryLimit) {
					t.Errorf("drive(300000): %v, want the memory limit's error", err)
				}
				if jit {
					if st := r.RegNativeStats(); st.Polls == before.Polls {
						t.Errorf("no native code polled: %+v", st)
					}
				}
			})
		}
	}
}
