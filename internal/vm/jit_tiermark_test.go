//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// tierMarkProgram is a program a host keeps and runs again: each run makes
// P anew, whose instances' shape is new each run, and calls get -- past
// what a call inlines -- loops times ten from loop's code, natively once
// loop is compiled, and by the handlers (jitIn) while get has no code.
// get's code, compiled from one run's shapes, is invalidated at a run's
// new ones.
func tierMarkProgram(loops int) string {
	var b strings.Builder
	b.WriteString("function P(v) { this.v = v }\n")
	b.WriteString("function get(o) {\n\tvar t = o.v\n")
	for i := range 60 {
		fmt.Fprintf(&b, "\tt = (t * 7 + %d) %% 1000003\n", i)
	}
	b.WriteString("\treturn t\n}\n")
	b.WriteString(`function loop(a) { var s = 0; for (var i = 0; i < a.length; i++) s = (s + get(a[i])) % 1000003; return s }
var a = []
for (var i = 0; i < 10; i++) a.push(new P(i))
var s = 0
`)
	fmt.Fprintf(&b, "for (var k = 0; k < %d; k++) s = (s + loop(a)) %% 1000003\nString(s)\n", loops)
	return b.String()
}

// A kept program's run again gives its functions new templates, whose
// caches fill anew: no change of what they learned. get, invalidated by a
// run's new shapes and called 500 times a run by loop's code through the
// handlers, its fresh budget counted by its returns and checked once
// spent, is compiled again by the program's steady state. Its caches'
// mark compared across templates, each check found it changed and raised
// the budget again past the run's end, and get ran by the handlers for
// good (the fresh suite's ProgramBundle, React DOM's renderer).
func TestJITKeptProgramCalleeCompiledAgain(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regBothMarking(t, func(t *testing.T) {
		// jitIn's calls are the native handlers', whatever the process's
		// default (QJS_NONATIVE).
		r := jitRuntimeForTest(t, Config{JIT: true}.withNative(true))
		jitDefaultsForTest(r)
		fn := compileForTest(t, tierMarkProgram(50))
		want := ""
		run := func() {
			t.Helper()
			v, err := r.Run(fn)
			if err != nil {
				t.Fatal(err)
			}
			got := regNativeShow(r, v, err)
			if want == "" {
				want = got
			} else if got != want {
				t.Fatalf("run gave %s, want %s", got, want)
			}
		}
		for range 60 {
			run()
		}
		ins, _, _, _ := r.JITInCounts()
		if ins == 0 {
			countFatalf(t, "loop's code made no call of get by the handlers")
		}
		life := r.jitRegLifeIfAny(jitRunTemplateForTest(t, r, "get"))
		if life == nil || life.deopts == 0 {
			countSkipf(t, "get never invalidated: %+v", life)
		}
		// By the steady state, get runs its code in every run.
		for k := range 20 {
			before := jitNativeRunsForTest(r, "get")
			run()
			if e := regEntryNamedForTest(r, "get"); e == nil || jitNativeRunsForTest(r, "get") == before {
				countFatalf(t, "run %d of the steady state: get ran no code, deoptimized %d times", 60+k, life.deopts)
			}
		}
	})
}

// jitNativeRunsForTest is how many runs of the function named name its
// code has made, as the JIT's report counts them.
func jitNativeRunsForTest(r *Runtime, name string) uint64 {
	for _, f := range r.JITReport() {
		if f.Name == name+" [reg]" {
			return f.Native
		}
	}
	return 0
}

// jitRunTemplateForTest is the closure of the function named name the last
// run of a program made, found in the cache's states by its name.
func jitRunTemplateForTest(t *testing.T, r *Runtime, name string) *closure {
	t.Helper()
	v, err := r.GetProp(Obj(r.Global()), r.Intern(name))
	if err != nil || !v.IsObject() || r.objFn(v.Object()) == nil || r.objFn(v.Object()).closure == nil {
		t.Fatalf("no function %s: %v", name, err)
	}
	return r.objFn(v.Object()).closure
}
