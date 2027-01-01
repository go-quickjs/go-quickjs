//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"math"
	"testing"
)

// A literal's fields are planned along the transitions its objects took
// before, those a sweep of the shape tree made weak among them
// (takenTransition). After a sweep an interpreted site goes on making its
// objects with the layout it kept, taking no transition again, so code
// compiled after the sweep had found none of its literal's fields, and left
// native code at each object it made until Go, defining a field there, had
// taken the field's transition again and the code was compiled anew: here
// 162 exits, in a run of Web Tooling's prepack 894. mk's and mk2's literals
// share their first key; each object of theirs is made natively from their
// functions' first compiles, after the sweep. Each answer is the
// interpreter's.
func TestJITLiteralFieldsAfterSweep(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `function mk(x){return {a:x,b:x+1,c:x+2}}
		function mk2(x){return {a:x,d:x*2}}
		function run(n){let s=0;for(let i=0;i<n;i++){const o=mk(i),p=mk2(i);s=(s+o.a+o.b+o.c+p.a+p.d)|0}return s}
		var kept=[mk(1),mk(2),mk2(1),mk2(2)]`
	want := newTestRuntime(t, Config{})
	r := jitRuntimeForTest(t, Config{JIT: true})
	// The literals' sites made their objects in the interpreter, before
	// the sweep; their functions are compiled after it, at their first
	// call.
	r.jitCallThreshold, r.jitICThreshold = math.MaxUint16, math.MaxUint16
	for _, rt := range []*Runtime{want, r} {
		if _, err := rt.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
	}
	sweepShapes[struct{}](r.shapes)
	r.jitCallThreshold, r.jitICThreshold = 1, 1
	hosts := func() uint64 { return r.RegNativeStats().HostOps["new_object_lit"] }
	for i := range 6 {
		const src = `String(run(300))`
		wv, err := want.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		gv, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		if got, want := r.strGo(gv.String()), want.strGo(wv.String()); got != want {
			t.Fatalf("round %d: got %s, interpreter %s", i, got, want)
		}
	}
	for _, name := range []string{"mk", "mk2", "run"} {
		cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern(name)).value().Object()).closure
		if jitPortLife(r, cl) == nil {
			t.Fatalf("%s never compiled", name)
		}
	}
	if n := hosts(); n != 0 {
		t.Errorf("native code left at a literal %d times, want 0", n)
	}
}
