//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// privateMemberScript's reads and writes, in code the JIT compiles round
// after round, its members' sites the interpreter's where the JIT leaves
// them to Go, answer what Node's do.
func TestJITPrivateMembersAgreeWithNode(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitAgreesForTest(t, "function run() { return "+privateMemberScript+"; }", "run()", "run()", "run()", "run()")
	for i := range 2 {
		v, err := r.Run(compileForTest(t, "run()"))
		if err != nil {
			t.Fatal(err)
		}
		if got := r.strGo(v.String()); got != privateMemberWant {
			diffLinesForTest(t, i, got, privateMemberWant)
		}
	}
}

// A private member's site, shared by the closures of every evaluation of
// its class, learns the shapes of each one's objects; the code compiled
// for one evaluation's key reads only the cases whose shape holds that key
// where the case says, so that another evaluation's object meets the
// brand check: a TypeError, as in the interpreter. Each evaluation's
// closure is called once on its own object, then on the other's, as
// test262's private-method-brand-check-multiple-evaluations-of-class
// does: a function with a call in tail position, compiled with both
// cases, had read c2's #m through c1's code.
func TestJITPrivateCasesOfOneKey(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `
		function g() { return "g"; }
		var mk = function () {
			class C {
				#m() { return "m"; }
				#v = 1;
				tail(o) { o.#m(); return g(); }
				read(o) { return o.#v; }
				write(o) { o.#v = 2; return 0; }
			}
			return new C();
		};
		function cross(name) {
			var r = [];
			var c1 = mk(), c2 = mk();
			c1[name](c1);
			c2[name](c2);
			try { r.push(c1[name](c2)); } catch (e) { r.push(e.constructor.name); }
			try { r.push(c2[name](c1)); } catch (e) { r.push(e.constructor.name); }
			return r.join();
		}`
	r := jitAgreesForTest(t, setup, `cross("tail")`, `cross("read")`, `cross("write")`, `cross("tail")`)
	for _, name := range []string{"tail", "read", "write"} {
		v, err := r.Run(compileForTest(t, `cross("`+name+`")`))
		if err != nil {
			t.Fatal(err)
		}
		if got := r.strGo(v.String()); got != "TypeError,TypeError" {
			t.Errorf("%s: got %s, want TypeError,TypeError", name, got)
		}
	}
}

// A read or definition of a private member checks that its key, a binding
// of the class's scope, is the one the code was compiled for (ssa's
// OpSameSymbol). The binding's loads in an object's making and in the
// reads after it are one value only once the facts say so, and the
// repeated check is then dropped there: a peeled loop that makes and reads
// objects checks no key again. The class made again, whose keys are
// others, runs the same code and leaves it at the check that is left. Each
// answer is the interpreter's.
func TestJITPrivateKeyCheckedOnce(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		const make = k => class {
			#x; #y;
			constructor(v) { this.#x = v; this.#y = v + k }
			get x() { return this.#x }
			get y() { return this.#y }
		}
		let C = make(1), first = C, foreign = new (make(5))(3)
		const getX = Object.getOwnPropertyDescriptor(C.prototype, "x").get
		function loop(n) {
			let o, s = 0
			for (let i = 0; i < n; i++) { o = new C(i); s += o.x + o.y }
			return s
		}
		const caught = f => { try { return f() } catch (e) { return e.name } }
	`
	var mu sync.Mutex
	compiled, inLoop := 0, 0
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
			if f.FrameAt != 0 || fn.Name != "loop" {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			compiled++
			for _, g := range f.PeelGuards() {
				if g.Guard.Op == ssa.OpSameSymbol {
					inLoop++
				}
			}
		}
	})
	var rounds []string
	for range 60 {
		rounds = append(rounds, `loop(50)`)
	}
	rounds = append(rounds, `C = make(10), loop(50)`, `C = first, loop(9)`, `caught(() => getX.call(foreign))`, `loop(50)`)
	jitAgreesForTestWith(t, jitStressConfig{}, setup, rounds...)
	mu.Lock()
	defer mu.Unlock()
	if compiled == 0 || inLoop != 0 {
		t.Errorf("%d compiles of loop, %d checks of a private key left in its peeled loop, want some and none", compiled, inLoop)
	}
}
