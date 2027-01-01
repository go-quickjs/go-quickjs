//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

func init() {
	stressModes = append(stressModes, struct {
		name string
		cfg  func(Config) Config
		made func(*Runtime)
	}{"jit", func(c Config) Config { c.JIT = true; return c }, func(r *Runtime) { r.SetJITWarmUp(1, 1) }})
	stressPrograms = append(stressPrograms, stressJITPrograms...)
}

// stressJITPrograms are stressPrograms for what native code alone keeps on
// the value stack.
var stressJITPrograms = []struct{ name, src, want string }{
	// Arrows that call their home object's super: Go finishes a call's top
	// level alone and gives the caller back the words its frame record lay
	// over (jitUnwindTopEnd), whatever those are; and the registers live
	// over a call of Go lie on the stack for its length (mir's savingCall).
	{"unwound top", `
		function method() { class A { m() { return 'A' } } class B extends A { m(x) { const g = () => super.m() + x; return g() } } return new B().m(1) }
		var kept = new (class extends (class { m() { return 'K' } }) { m() { const g = () => super.m(); return g() } })()
		function shared() { return kept.m() }
		function literal() { const p = { m() { return 'P' } }; const o = { __proto__: p, m() { const g = () => super.m(); return g() } }; return o.m() }
		function statics() { class A { static s() { return 'S' } } class B extends A { static s() { const g = () => super.s(); return g() } } return B.s() }
		function nested() { class A { m() { return 'A' } } class B extends A { m() { const g = () => () => super.m(); return g()() } } return new B().m() }
		function inner() { class A { m() { return 'A' } } class B extends A { m() { const mk = () => { const h = () => super.m(); return h() }; return mk() } } return new B().m() }
		function target() { function F() { const g = () => new.target; this.v = g() === F } return new F().v }
		function derived() { class A {} class C extends A { constructor() { super(); const g = () => new.target; this.v = g() === C } } return new C().v }
		function all() { const out = []; for (const f of [method, shared, literal, statics, nested, inner, target, derived]) { try { out.push(f()) } catch (e) { out.push(e.name) } } return out.join() }
		var out = ''
		for (var i = 0; i < 30; i++) out += all()
		out`, ""},
}

// Generators' steps an instruction of which Go makes whole for native code,
// on the frame's registers, those it writes put back as they were
// (jitRegWhole): slots native code keeps nothing in, whose words are an
// earlier frame's. Called from Go, each under stress, a collection of the
// instruction's between the two leaves none a dead object's.
func TestHeapRegistersPutBack(t *testing.T) {
	t.Parallel()
	r := regNativeRuntimes(t, regGenStepSrc)[0]
	r.heap.SetChecks(heap.Checks{Stress: heap.StressMajor, VerifyHeap: true})
	r.atoms.keepDead = true
	for _, c := range []struct {
		name string
		n    float64
		want string
	}{
		{"forOf", 500, "499000"},
		{"captured", 200, "4179000"},
	} {
		for range 12 {
			fn, _ := r.GetProp(Obj(r.Global()), r.Intern(c.name))
			v, err := r.Call(fn, Undefined, []Value{Float(c.n)})
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			s, err := r.toString(v)
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(s); got != c.want {
				t.Fatalf("%s: %s, want %s", c.name, got, c.want)
			}
		}
	}
}

// The object spreads the JIT's runtime remembers by their layouts
// (jitState's copies) go with the layouts: after a major collection of one,
// a spread of the same source is not given the dead one, whose prototype is
// gone.
func TestHeapSpreadLayoutsSwept(t *testing.T) {
	t.Parallel()
	want := stressRun(t, newTestRuntime(t, Config{}), spreadShapeSrc+"\n;run(1)")
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.heap.SetChecks(heap.Checks{Stress: heap.StressMajor})
	stressRun(t, r, spreadShapeSrc+"\n;''")
	if got := stressRun(t, r, "''+run(1)"); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// TestStressBackoffUnderSmallJITBudget verifies that StressMinor exponential
// backoff bounds minor collections even when a runtime polls every few back
// edges (for example, jitStress.budget = 3).
func TestStressBackoffUnderSmallJITBudget(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true, test: &testConfig{heapChecks: &heap.Checks{Stress: heap.StressMinor}}})
	regStressForTest(r, jitStressConfig{budget: 3})
	before := r.Heap().MemoryStats().MinorGCs
	got := stressRun(t, r, `
		function loop(n) {
			var s = 0;
			for (var i = 0; i < n; i++) s = (s + i) | 0;
			return s;
		}
		String(loop(100000));
	`)
	if got != "704982704" {
		t.Fatalf("loop(100000) = %q, want 704982704", got)
	}
	if minors := r.Heap().MemoryStats().MinorGCs - before; minors >= 6000 {
		t.Fatalf("minor GCs = %d under StressMinor backoff, want < 6000", minors)
	}
}
