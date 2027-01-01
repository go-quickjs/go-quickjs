//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// argsWriteSrc writes the elements of strict functions' arguments
// objects, unmapped, which do not alias the parameters: sw a number over
// a number, so an object over a number, sn a number over an object, wk at
// a computed index -- each called natively by nat. prep, which w and wk
// call first, changes the object as mode says, so that their stores, once
// native, meet an object changed after the code was compiled: frozen,
// sealed, its element made read-only or an accessor, deleted, its length
// written. ws is sloppy, its object mapped, whose elements alias the
// parameters. wr keeps the element it overwrites.
const argsWriteSrc = `
var mode = 0, log = "";
function prep(o) {
	switch (mode) {
	case 1: Object.freeze(o); break;
	case 2: Object.seal(o); break;
	case 3: Object.defineProperty(o, 1, {writable: false}); break;
	case 4: Object.defineProperty(o, 1, {get() { return "g" }, set(v) { log += "s" + v }}); break;
	case 5: delete o[1]; break;
	case 6: o.length = 1; break;
	case 7: o.length = 5; break;
	}
}
function sw(a) { "use strict"; var o = arguments; o[0] = a + 1; return o[0] }
function so(a) { "use strict"; var o = arguments; o[0] = {n: a}; return o[0].n }
function sn(a, b) { "use strict"; var o = arguments; o[0] = b * 2; return o[0] }
function wk(k, a) { "use strict"; prep(arguments); arguments[k] = a + 1; return arguments[k] + ":" + arguments.length }
function w(x, a) {
	"use strict";
	prep(arguments);
	try { arguments[1] = a + 1 } catch (e) { return e.constructor.name + ":" + arguments[1] + ":" + arguments.length }
	return arguments[1] + ":" + arguments.length
}
function ws(x, a) { prep(arguments); arguments[1] = a + 1; return a + ":" + arguments[1] }
function wr(a) { "use strict"; var old = arguments[0]; arguments[0] = {n: old.n + 1}; return old.n + ":" + arguments[0].n }
function nat(n) {
	var s = 0;
	for (var i = 0; i < n; i++) s += sw(i) + so(i) + sn({}, i) + w(0, i).length + wk(1, i).length;
	return s;
}
function drive(n) {
	var s = nat(n);
	for (var i = 0; i < n; i++) s += ws(0, i).length + wr({n: i}).length;
	return s;
}
`

// TestJITArgumentsElementWrites has native code store into unmapped
// arguments objects' elements, which the interpreter's set_index makes in
// place: once warm, no host exit at the stores, as V8's keyed store
// handles an arguments object's elements in bounds (src/ic/ic.cc:
// 2591-2596). Without the change each such store left native code, Go
// storing it. A store into an object changed after its code was compiled
// -- frozen, sealed, its element read-only, an accessor, deleted, an index
// past its elements -- leaves for Go, each answer the interpreter's; one
// into an object whose length alone was written is still made natively.
// A sloppy function's mapped object is never stored to natively, nor
// marked as an unmapped one's. Each with the native handlers and the Go
// table, the collector idle and marking.
func TestJITArgumentsElementWrites(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	type step struct{ src, want string }
	const (
		// none: no store's host exit in the steps; some: at least one.
		either = iota
		none
		some
	)
	cases := []struct {
		name  string
		steps []step
		hosts int
	}{
		{"native", []step{{"''+nat(200)", "81584"}, {"''+sw(5)+':'+so(5)+':'+sn({}, 5)", "6:5:10"}}, none},
		{"kept", []step{{"wr({n: 5})", "5:6"}}, either},
		{"frozen", []step{{"mode = 1; w(0, 9)", "TypeError:9:2"}, {"mode = 1; try { wk(1, 9) } catch (e) { e.constructor.name }", "TypeError"}}, some},
		{"sealed", []step{{"mode = 2; w(0, 9)", "10:2"}}, some},
		{"read-only", []step{{"mode = 3; w(0, 9)", "TypeError:9:2"}}, some},
		{"accessor", []step{{"mode = 4; log = ''; w(0, 9) + log", "g:2s10"}}, some},
		{"deleted", []step{{"mode = 5; w(0, 9)", "10:2"}}, some},
		{"length shorter", []step{{"mode = 6; w(0, 9)", "10:1"}}, none},
		{"length longer", []step{{"mode = 7; w(0, 9)", "10:5"}}, none},
		{"past the elements", []step{{"mode = 0; wk(5, 9)", "10:2"}, {"mode = 0; wk(3, 9)", "10:2"}}, some},
		{"mapped", []step{{"mode = 0; ws(0, 9)", "10:10"}}, either},
	}
	for _, native := range []bool{true, false} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			nativeForTest(t, native)
			regBothMarking(t, func(t *testing.T) {
				for _, tc := range cases {
					t.Run(tc.name, func(t *testing.T) {
						rts := regNativeRuntimes(t, argsWriteSrc)
						r := rts[0]
						for _, rt := range rts {
							for range 40 {
								if _, err := rt.Run(compileForTest(t, "drive(200)")); err != nil {
									t.Fatal(err)
								}
							}
						}
						before := argsStoreHosts(r)
						for _, s := range tc.steps {
							var got [2]string
							for i, rt := range rts {
								v, err := rt.Run(compileForTest(t, s.src))
								got[i] = regNativeShow(rt, v, err)
							}
							if got[0] != got[1] || got[0] != s.want {
								t.Fatalf("%s: with the JIT %q, without %q, want %q", s.src, got[0], got[1], s.want)
							}
						}
						if tc.name == "native" {
							// Each store's function is entered and called
							// natively, none found slow nor not to pay for
							// leaving at its store.
							for _, name := range []string{"sw", "so", "sn", "w", "wk", "nat"} {
								if _, e := regProfitEntry(t, r, name); e.life.notNative || e.life.entrySlow {
									t.Errorf("%s not native: notNative %v, judged slow %v", name, e.life.notNative, e.life.entrySlow)
								}
							}
						}
						switch n := argsStoreHosts(r) - before; {
						case tc.hosts == none && n != 0:
							t.Errorf("%d host exits at element stores once warm, want 0", n)
						case tc.hosts == some && n == 0:
							t.Errorf("no host exit at an element store Go must make")
						}
						// The sloppy function's mapped object: no access of
						// its marked as an unmapped one's.
						fv, _ := r.GetProp(Obj(r.Global()), r.Intern("ws"))
						if l := r.jit.regLearned[r.jitRegKeyOf(r.objFn(fv.Object()).closure)]; l != nil {
							for _, x := range l.typedReads {
								if x&jitArgsRead != 0 {
									t.Errorf("ws, sloppy, has an access marked as an unmapped arguments object's: %#x", x)
								}
							}
						}
					})
				}
			})
		})
	}
}

// argsStoreHosts is r's host exits at set_index and set_index_imm.
func argsStoreHosts(r *Runtime) uint64 {
	h := r.RegNativeStats().HostOps
	return h["set_index"] + h["set_index_imm"]
}
