//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// regSparseStoreSrc fills arrays from their ends down, as Octane's and
// Crypto's code does: the first stores, far past an empty array's end,
// go to its property table, the array sparse, until the rest reach its
// dense storage and it is dense again (densify). Go stores each from
// native code (jitStoreSparse), the site learned so (keyedWrites). The
// controls each refuse such a store or must answer for it otherwise, and
// leave native code as before, Go storing after the exit as the
// interpreter does: a setter on Array.prototype at an index the fill
// stores, an index already in the table not to be written, an array that
// may not be extended, one whose length may not grow, and a frozen one,
// sloppy and strict.
const regSparseStoreSrc = `
function fill(a, n) { for (var i = n - 1; i >= 0; i--) a[i] = i * 2; return a }
function fillStrict(a, n) { "use strict"; for (var i = n - 1; i >= 0; i--) a[i] = i * 2; return a }
function show(a) {
	var s = 0, k = 0;
	for (var i = 0; i < a.length; i++) if (i in a) { s += a[i]; k++ }
	return a.length + "/" + k + "/" + s + "/" + Object.keys(a).length + "/" + a[0] + "," + a[1500] + "," + a[a.length - 1];
}
function tryFill(f, a, n) { try { f(a, n); return show(a) } catch (e) { return e.name + ":" + show(a) } }
var setterHits = 0;
function main(control) {
	var out = [];
	out.push(show(fill([], 4096)), show(fillStrict([], 3000)));
	var b = []; b[5000] = 1; out.push(show(fill(b, 2000)));
	if (control) {
		setterHits = 0;
		Object.defineProperty(Array.prototype, 3000, { set: function (v) { setterHits++ }, configurable: true });
		out.push(tryFill(fill, [], 4096), tryFill(fillStrict, [], 4096), "hits " + setterHits);
		delete Array.prototype[3000];
		var c = []; c[4000] = 7; Object.defineProperty(c, 3500, { value: 9, writable: false, configurable: true });
		out.push(tryFill(fill, c, 4096), tryFill(fillStrict, c, 4096));
		var d = []; d[4095] = 0; Object.preventExtensions(d);
		out.push(tryFill(fill, d, 4096), tryFill(fillStrict, d, 4096));
		var e = []; e[2000] = 0; Object.defineProperty(e, "length", { writable: false });
		out.push(tryFill(fill, e, 4096), tryFill(fillStrict, e, 4096));
		var g = []; g[4095] = 1; g[3000] = 2; Object.freeze(g);
		out.push(tryFill(fill, g, 4096), tryFill(fillStrict, g, 4096));
	}
	return out.join(" ");
}
`

// TestJITRegSparseStore runs regSparseStoreSrc's main natively and in a
// runtime with no JIT and compares them, each answer exact: once warm,
// the fills store their arrays' sparse elements by Go from native code
// and leave native code at none of them; the controls, run after, answer
// as the interpreter does.
func TestJITRegSparseStore(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const want = "4096/4096/16773120/4096/0,3000,8190 3000/3000/8997000/3000/0,3000,5998 5001/2001/3998001/2001/0,3000,1"
	const wantControl = want + " 4096/4096/NaN/4095/0,3000,8190 4096/4096/NaN/4095/0,3000,8190 hits 2" +
		" 4096/4096/16766129/4095/0,3000,8190 TypeError:4096/4096/16766129/4095/0,3000,8190" +
		" 4096/1/8190/1/undefined,undefined,8190 TypeError:4096/1/8190/1/undefined,undefined,8190" +
		" 2001/2001/4002000/2001/0,3000,4000 TypeError:2001/2001/4002000/2001/0,3000,4000" +
		" 4096/2/3/2/undefined,undefined,1 TypeError:4096/2/3/2/undefined,undefined,1"
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			for _, cold := range []bool{false, true} {
				// Cold, the controls run first, by code that has learned
				// nothing of the fills' stores; else once the fills'
				// stores are Go's. A setter on Array.prototype, deleted,
				// leaves it an index Go's store asks about (noIndexKeys):
				// the fills' first stores leave native code after it.
				rts := regNativeRuntimes(t, regSparseStoreSrc)
				r := rts[0]
				r.SetJITWarmUp(1, 1)
				run := func(control bool) string {
					t.Helper()
					var got [2]string
					for i, r := range rts {
						fn, _ := r.GetProp(Obj(r.Global()), r.Intern("main"))
						v, err := r.Call(fn, Undefined, []Value{Bool(control)})
						got[i] = regNativeShow(r, v, err)
					}
					if got[0] != got[1] {
						t.Fatalf("main(%v), cold %v: with the JIT %q, without %q", control, cold, got[0], got[1])
					}
					return got[0]
				}
				if cold {
					for range 3 {
						if got := run(true); got != wantControl {
							t.Fatalf("main(true), cold: %q, want %q", got, wantControl)
						}
						if got := run(false); got != want {
							t.Fatalf("main, cold: %q, want %q", got, want)
						}
					}
					continue
				}
				for range 4 {
					if got := run(false); got != want {
						t.Fatalf("main: %q, want %q", got, want)
					}
				}
				r.jitStress = jitStressConfig{}
				for range 4 {
					run(false)
				}
				before := r.RegNativeStats().HostOps
				run(false)
				if n := r.RegNativeStats().HostOps["set_index"] - before["set_index"]; n != 0 {
					t.Errorf("%d exits at set_index once warm: %v", n, r.RegNativeStats().HostOps)
				}
				for range 2 {
					if got := run(true); got != wantControl {
						t.Errorf("main(true), warm: %q, want %q", got, wantControl)
					}
				}
			}
		})
	}
}
