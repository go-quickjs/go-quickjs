//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// argsMadeSrc reads strict functions' arguments objects after a store
// into them has made them: arguments[k] and arguments.length of the made
// object (args_index, args_len). rb is called natively by nat; the others
// change the object before they read it -- an element deleted, the length
// written or deleted, an element stored past the others -- each called by
// its own loop. fz, sl, nw and ac freeze it, seal it, make its element
// read-only or an accessor, which hands the object to a call and so reads
// it as any object's (get_index, get_length). mp is sloppy, its object
// mapped.
const argsMadeSrc = `
function rb(a) { "use strict"; arguments[0] = a + 1; return arguments[0] + arguments.length }
function nat(n) { var s = 0; for (var i = 0; i < n; i++) s += rb(i); return s }
function dl(a, b) { "use strict"; arguments[0] = a + 1; delete arguments[1]; return arguments[0] + ":" + arguments[1] + ":" + arguments.length }
function ln(a, b) { "use strict"; arguments[0] = a + 1; arguments.length = b; return arguments[0] + ":" + arguments.length + ":" + arguments[3] }
function dln(a) { "use strict"; arguments[0] = a + 1; delete arguments.length; return arguments[0] + ":" + arguments.length }
function ps(a) { "use strict"; arguments[3] = a + 1; return arguments[3] + ":" + arguments.length }
function fz(a) { "use strict"; Object.freeze(arguments); try { arguments[0] = a + 1 } catch (e) {} return arguments[0] + ":" + arguments.length }
function sl(a) { "use strict"; Object.seal(arguments); arguments[0] = a + 1; return arguments[0] + ":" + arguments.length }
function nw(a) { "use strict"; Object.defineProperty(arguments, 0, {writable: false}); try { arguments[0] = a + 1 } catch (e) {} return arguments[0] + ":" + arguments.length }
function ac(a) { "use strict"; Object.defineProperty(arguments, 0, {get() { return "g" + a }}); return arguments[0] + ":" + arguments.length }
function mp(a) { arguments[0] = a + 1; return arguments[0] + ":" + a }
function loop(f, n) { var s = ""; for (var i = 0; i < n; i++) s = f(i, 2); return s }
function drive(n) {
	return nat(n) + loop(dl, n) + loop(ln, n) + loop(dln, n) + loop(ps, n) + loop(fz, n) + loop(sl, n) + loop(nw, n) + loop(ac, n) + loop(mp, n);
}
`

// TestJITArgumentsMadeReads has native code read a made arguments object
// by arguments[k] and arguments.length, which Go answers from native code
// (jitArgumentMade) where the interpreter's read runs nothing: an unmapped
// object's dense element, its own length a data property. Once warm, nat's
// calls of rb, which reads the object its store made, run with no host
// exit at args_index or args_len, and nat calls rb natively; without the
// change each read of the made object left native code, and rb was found
// not to pay as a native callee (notNative). The other functions' answers,
// every one the interpreter's and Node's, are of objects changed before
// their reads. With the native handlers and the Go table, the collector
// idle and marking.
func TestJITArgumentsMadeReads(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	type step struct{ src, want string }
	steps := []step{
		{"''+nat(200)", "20300"}, {"''+rb(5)", "7"},
		{"ln(5, 7)", "6:7:undefined"}, {"ln(5, 'x')", "6:x:undefined"},
		{"dl(5, 6)", "6:undefined:2"}, {"dln(5)", "6:undefined"}, {"ps(5)", "6:1"},
		{"fz(5)", "5:1"}, {"sl(5)", "6:1"}, {"nw(5)", "5:1"}, {"ac(5)", "g5:1"}, {"mp(5)", "6:6"},
	}
	for _, native := range []bool{true, false} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			nativeForTest(t, native)
			regBothMarking(t, func(t *testing.T) {
				rts := regNativeRuntimes(t, argsMadeSrc)
				r := rts[0]
				for _, rt := range rts {
					for range 40 {
						if _, err := rt.Run(compileForTest(t, "drive(200)")); err != nil {
							t.Fatal(err)
						}
					}
				}
				h := r.RegNativeStats().HostOps
				before := h["args_index"] + h["args_len"]
				if _, err := r.Run(compileForTest(t, "nat(200)")); err != nil {
					t.Fatal(err)
				}
				h = r.RegNativeStats().HostOps
				if n := h["args_index"] + h["args_len"] - before; n != 0 {
					t.Errorf("%d host exits at nat's reads of made objects once warm, want 0", n)
				}
				if _, e := regProfitEntry(t, r, "rb"); e.life.notNative {
					t.Errorf("rb not called natively (notNative)")
				}
				if _, e := regProfitEntry(t, r, "nat"); e.life.notNative || e.life.entrySlow {
					t.Errorf("nat not native: notNative %v, judged slow %v", e.life.notNative, e.life.entrySlow)
				}
				for _, s := range steps {
					var got [2]string
					for i, rt := range rts {
						v, err := rt.Run(compileForTest(t, s.src))
						got[i] = regNativeShow(rt, v, err)
					}
					if got[0] != got[1] || got[0] != s.want {
						t.Fatalf("%s: with the JIT %q, without %q, want %q", s.src, got[0], got[1], s.want)
					}
				}
			})
		})
	}
}

// TestJITArgumentMadeAnswers asks jitArgumentMade, Go's answer of a read
// of a made arguments object from native code, of objects in each state a
// program can leave one in, and checks that it answers what the
// interpreter's read does (getIndexed) or refuses: an accessor's element
// or length, which would run code, a hole, an index past the elements, a
// length deleted, and a mapped object's elements, which alias its
// parameters, it must refuse; a frozen, sealed or read-only element,
// whose attributes put it in the object's table, it refuses too.
func TestJITArgumentMadeAnswers(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	cases := []struct {
		name, src string
		// key is the index read, or -1 for the length; answered, whether
		// Go answers it.
		key      int
		answered bool
	}{
		{"element", `(function (a, b) { "use strict"; arguments[0] = 7; return arguments })(1, 2)`, 0, true},
		{"object element", `(function (a, b) { "use strict"; arguments[1] = {}; return arguments })(1, 2)`, 1, true},
		{"length", `(function (a, b) { "use strict"; return arguments })(1, 2)`, -1, true},
		{"length written", `(function (a, b) { "use strict"; arguments.length = "x"; return arguments })(1, 2)`, -1, true},
		{"frozen", `(function (a, b) { "use strict"; return Object.freeze(arguments) })(1, 2)`, 0, false},
		{"frozen length", `(function (a, b) { "use strict"; return Object.freeze(arguments) })(1, 2)`, -1, true},
		{"sealed", `(function (a, b) { "use strict"; return Object.seal(arguments) })(1, 2)`, 0, false},
		{"read-only", `(function (a, b) { "use strict"; return Object.defineProperty(arguments, 0, {writable: false}) })(1, 2)`, 0, false},
		{"accessor", `(function (a, b) { "use strict"; return Object.defineProperty(arguments, 0, {get() { return 3 }}) })(1, 2)`, 0, false},
		{"length accessor", `(function (a, b) { "use strict"; return Object.defineProperty(arguments, "length", {get() { return 3 }}) })(1, 2)`, -1, false},
		{"deleted", `(function (a, b) { "use strict"; delete arguments[0]; return arguments })(1, 2)`, 0, false},
		{"length deleted", `(function (a, b) { "use strict"; delete arguments.length; return arguments })(1, 2)`, -1, false},
		{"past", `(function (a, b) { "use strict"; arguments[5] = 1; return arguments })(1, 2)`, 5, false},
		{"mapped", `(function (a, b) { a = 9; return arguments })(1, 2)`, 0, false},
		{"not arguments", `[1, 2]`, 0, false},
	}
	for _, tc := range cases {
		o, err := r.Run(compileForTest(t, tc.src))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		k := Int(tc.key)
		got, ok := r.jitArgumentMade(o, k, tc.key < 0)
		if ok != tc.answered {
			t.Errorf("%s: answered %v, want %v", tc.name, ok, tc.answered)
			continue
		}
		if !ok {
			continue
		}
		var want Value
		if tc.key < 0 {
			want, err = r.GetProp(o, r.Intern("length"))
		} else {
			want, err = r.getIndexed(o, k)
		}
		if err != nil || !got.SameValue(want) {
			t.Errorf("%s: answered %v, the interpreter reads %v (%v)", tc.name, got, want, err)
		}
	}
}
