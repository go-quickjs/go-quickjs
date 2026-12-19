//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// emptyPopSrc pops lists past their last element, as a walker pops a
// path's contexts twice: drop, a method inlined in drive, and drive's own
// pop of an empty list; popOf pops whatever it is given.
const emptyPopSrc = `
function P() { this.list = []; }
P.prototype.drop = function () { return this.list.pop(); };
function drive(i) {
	var p = new P();
	p.list.push(i);
	var a = p.drop(), b = p.drop();
	var e = [];
	var c = e.pop();
	return [a, b, p.list.length, c, e.length].map(String).join(",");
}
function popOf(a) { return a.pop(); }
function check(o) {
	var s = "";
	for (var i = 0; i < 200; i++) s = String(popOf([i, i + 1])) + String(popOf([]));
	try {
		popOf(o);
		return s + ",no throw," + o.length;
	} catch (e) {
		return s + "," + e.constructor.name + "," + o.length;
	}
}
`

// emptyPopRuntimes are the interpreter's runtime and one whose JIT
// compiles at the first call, each having run emptyPopSrc.
func emptyPopRuntimes(t *testing.T) (want, r *Runtime) {
	t.Helper()
	want, r = newTestRuntime(t, Config{}), jitRuntimeForTest(t, Config{JIT: true})
	for _, rt := range []*Runtime{want, r} {
		if _, err := rt.Run(compileForTest(t, emptyPopSrc)); err != nil {
			t.Fatal(err)
		}
	}
	return want, r
}

// TestJITEmptyPopAnsweredInPlace holds that native code's pop of an empty
// array -- in its own code or a callee inlined in it -- is undefined, the
// length 0 as it was, with no exit to Go: a walker's pop of a path's
// contexts once they were empty, inlined in its caller, had finished the
// callee in the interpreter at each.
func TestJITEmptyPopAnsweredInPlace(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			want, r := emptyPopRuntimes(t)
			const calls = 300
			for i := range calls {
				w := fmt.Sprintf("%d,undefined,0,undefined,0", i)
				for k, rt := range []*Runtime{want, r} {
					fn, err := rt.GetProp(Obj(rt.Global()), rt.Intern("drive"))
					if err != nil {
						t.Fatal(err)
					}
					v, err := rt.Call(fn, Undefined, []Value{Float(float64(i))})
					if got := regNativeShow(rt, v, err); got != w {
						t.Fatalf("runtime %d, call %d: %s, want %s", k, i, got, w)
					}
				}
			}
			st := r.RegNativeStats()
			if st.Entries == 0 {
				t.Fatal("drive never ran natively")
			}
			if n := st.HostOps["call_method_w"]; n != 0 {
				t.Errorf("%d host exits at call_method_w in %d calls, want none: %v", n, calls, st.HostOps)
			}
		})
	}
}

// TestJITEmptyPopLengthNotWritable holds that a pop of an array whose
// length is not writable throws a TypeError, empty or not, from code
// compiled for arrays whose length is: setting the length, even to the 0
// it is, is a write it refuses. Native code's checks send such an array
// to Go.
func TestJITEmptyPopLengthNotWritable(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	cases := []struct{ name, setup string }{
		{"empty", `var o = []; Object.defineProperty(o, "length", {writable: false})`},
		{"frozen", `var o = Object.freeze([])`},
		{"frozen one", `var o = Object.freeze([1])`},
	}
	for _, marking := range []bool{false, true} {
		for _, c := range cases {
			t.Run(fmt.Sprintf("marking=%v/%s", marking, c.name), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				want, r := emptyPopRuntimes(t)
				w := "200undefined,TypeError,0"
				if c.name == "frozen one" {
					w = "200undefined,TypeError,1"
				}
				for k, rt := range []*Runtime{want, r} {
					// check's code pops writable arrays, empty and not,
					// before it meets o.
					if _, err := rt.Run(compileForTest(t, c.setup)); err != nil {
						t.Fatal(err)
					}
					v, err := rt.Run(compileForTest(t, `check(o)`))
					if got := regNativeShow(rt, v, err); got != w {
						t.Errorf("runtime %d: %s, want %s", k, got, w)
					}
				}
				if r.RegNativeStats().Entries == 0 {
					t.Fatal("check never ran natively")
				}
			})
		}
	}
}
