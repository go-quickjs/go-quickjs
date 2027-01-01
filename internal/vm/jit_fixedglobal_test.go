//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// fixedGlobalSrc reads, in hot loops, globals that are neither writable nor
// configurable, of the value undefined: U and N, which it defines where its
// realm has no U yet, and undefined itself from code a direct eval
// compiled, where it is a read of the global. Each read's code has the
// value as a constant once the site has its binding (ssa's GlobalSite's
// Fixed).
const fixedGlobalSrc = `
if (!('U' in globalThis)) {
	Object.defineProperty(globalThis, 'U', {value: undefined});
	Object.defineProperty(globalThis, 'N', {value: undefined});
}
var other = 1;
function f(n) { var s = 0; for (var i = 0; i < n; i++) s += (U === void 0 ? 1 : 100) + (typeof N === 'undefined' ? 2 : 200); return s }
var h = eval("(function h(n) { var s = 0; for (var i = 0; i < n; i++) s += undefined === void 0 ? 3 : 300; return s })");
function g(n) { return f(n) + h(n) }
''`

// fixedGlobalChanges are what may move or shadow a global after a site that
// reads it has failed once: deletes and redefinitions of other bindings, a
// redefinition of the binding itself, its delete, script-level let, const
// and class declarations of its name and of others, and the global object
// frozen. Each is a script of its own; what it gives, an error's name
// included, is part of the answer.
var fixedGlobalChanges = []string{
	"globalThis.t = 1; delete globalThis.t; ''",
	"Object.defineProperty(globalThis, 'other', {enumerable: false}); ''",
	"Object.defineProperty(globalThis, 'o_' + (globalThis.oc = (globalThis.oc | 0) + 1), {value: 1, configurable: true, enumerable: true}); ''",
	"Object.defineProperty(globalThis, 'U', {value: undefined}); ''",
	"try { Object.defineProperty(globalThis, 'U', {value: 5}); 'redefined' } catch (e) { e.name }",
	"'' + delete globalThis.U + delete globalThis.undefined",
	"let U = 1; ''",
	"const N = 2; ''",
	"class U {}; ''",
	"let undefined = 1; ''",
	"let lex_K = 1; ''",
	"var appended_K = 1; ''",
	"for (var k in globalThis) if (k.startsWith('o_')) delete globalThis[k]; ''",
	"Object.freeze(globalThis); ''",
}

// TestJITFixedGlobalsAfterFailure has a fixed global's site fail once, at a
// delete of another global, and then meets every change of
// fixedGlobalChanges, each a number of times, running the reads between --
// and the same code in a second realm whose U is a writable binding of its
// own: each answer the interpreter's, in every tier, on the spot and in the
// background. A second deoptimization at a global's read is a panic of the
// package's tests (jitRegSiteDeopted), and so is a deoptimizing guard at a
// site built generic but the fixed global's check (ssa's fixedRefails).
func TestJITFixedGlobalsAfterFailure(t *testing.T) {
	t.Parallel()
	modes := []struct {
		name string
		cfg  Config
		set  func(r *Runtime)
	}{
		{"table", Config{}.withNative(false), nil},
		{"native", Config{}.withNative(true), nil},
		{"optimizing", Config{JIT: true, JITNoBaseline: true}.withNative(true), nil},
		{"tiers", Config{JIT: true}.withNative(true), nil},
		{"background", Config{JIT: true}.withNative(true), func(r *Runtime) { r.SetJITBackground(true) }},
		{"baseline first", Config{JIT: true}.withNative(true), func(r *Runtime) { r.SetJITBaselineFirst(true) }},
		{"go table", Config{JIT: true}.withNative(false), nil},
	}
	var want []string
	for _, m := range modes {
		r := newTestRuntime(t, m.cfg)
		if m.cfg.JIT {
			jitDefaultsForTest(r)
		}
		if m.set != nil {
			m.set(r)
		}
		r.SetEvaluator(captureEvaluator)
		var got []string
		run := func(re *Realm, code string) {
			t.Helper()
			fn := compileForTest(t, code)
			var v Value
			var err error
			if re == nil {
				v, err = r.Run(fn)
			} else {
				v, err = r.RunIn(re, fn)
			}
			switch {
			case err != nil:
				got = append(got, strings.SplitN(err.Error(), ":", 2)[0])
			case v.IsString():
				got = append(got, r.strGo(v.String()))
			default:
				got = append(got, fmt.Sprint(v))
			}
		}
		other := keepRealm(t, r)
		otherRoot := r.NewRealmRoot(other)
		defer r.heap.ReleaseHostRoot(otherRoot)
		run(other, "Object.defineProperty(globalThis, 'U', {value: 7, writable: true}); Object.defineProperty(globalThis, 'N', {value: 7, writable: true}); ''")
		run(nil, fixedGlobalSrc)
		run(other, fixedGlobalSrc)
		reads := func(n int) {
			for range n {
				run(nil, "'' + g(40)")
			}
			run(other, "'' + g(40)")
		}
		reads(300)
		run(nil, "globalThis.first = 1; delete globalThis.first; ''")
		reads(100)
		for _, c := range fixedGlobalChanges {
			for range 20 {
				run(nil, c)
				reads(10)
			}
		}
		if want == nil {
			want = got
		} else if len(got) != len(want) {
			t.Errorf("%s: %d answers, the interpreter %d", m.name, len(got), len(want))
		} else {
			for i := range got {
				if got[i] != want[i] {
					t.Errorf("%s: answer %d %q, the interpreter's %q", m.name, i, got[i], want[i])
					break
				}
			}
		}
		if m.cfg.JIT && m.set == nil {
			// The optimizing tier's code ran, and f's sites failed once and
			// were built generic: fixed checks marked (ssa's FixedChecked).
			// Baseline code, which the other modes run first, reads the
			// globals as the interpreter does.
			native := map[string]uint64{}
			for _, fn := range r.JITReport() {
				native[fn.Name] += fn.Native
			}
			if native["f [reg]"] == 0 || native["h [reg]"] == 0 {
				t.Errorf("%s: f and h ran natively %d and %d times, want both", m.name, native["f [reg]"], native["h [reg]"])
			}
			fv, _ := r.GetProp(Obj(r.Global()), r.Intern("f"))
			cl := r.objFn(fv.Object()).closure
			l := r.jit.regLearned[r.jitRegKeyOf(cl)]
			failed := 0
			for rpc, w := range cl.reg.rc.Code {
				if _, write, check, ok := jitGlobalAt(w); ok && !write && !check && l != nil && jitHintHas(l.failed, int32(rpc), &l.hintSteps) {
					failed++
				}
			}
			if failed != 2 {
				t.Errorf("%s: %d of f's two fixed globals' sites failed, want both", m.name, failed)
			}
		}
		r.Close()
	}
}

// TestJITFixedGlobalFailsOnce holds the package's tests to a fixed global's
// one failure: its site failed at a delete of another global and built
// generic, the realm is made a context of an object that has the name,
// unmarked as a test's (contextify, not contextifyAfterRunning), and the
// check of the binding's place fails again at the context's scope, which
// is the panic jitRegSiteDeopted makes of a second deoptimization at a
// global's read.
func TestJITFixedGlobalFailsOnce(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true, JITNoBaseline: true}.withNative(true))
	defer r.Close()
	jitDefaultsForTest(r)
	r.SetEvaluator(captureEvaluator)
	run := func(code string) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, code)); err != nil {
			t.Fatalf("%s: %v", code, err)
		}
	}
	run(fixedGlobalSrc)
	for range 300 {
		run("'' + g(40)")
	}
	run("globalThis.first = 1; delete globalThis.first; ''")
	for range 300 {
		run("'' + g(40)")
	}
	box, err := r.Run(compileForTest(t, "({U: 5})"))
	if err != nil {
		t.Fatal(err)
	}
	r.contextify(r.Realm, box.Object())
	msg := func() (msg string) {
		defer func() { msg = fmt.Sprint(recover()) }()
		r.Run(compileForTest(t, "'' + g(40)"))
		return ""
	}()
	if !strings.Contains(msg, "deoptimizes again") {
		t.Errorf("the fixed global's check failing again: %q, want the panic", msg)
	}
}
