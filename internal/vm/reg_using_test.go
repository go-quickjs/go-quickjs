package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// The capability can outlive disposal in a register. Neither its first
// slot nor a stack that outgrew it may keep a resource or its method.
func TestUsingScopeReleasesResources(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	regs := new([1 << 16]Value)
	resource, err := r.Run(compileForTest(t, `({
		[Symbol.dispose]() { throw 17 },
		[Symbol.asyncDispose]() { return 23 }
	})`))
	if err != nil {
		t.Fatal(err)
	}
	for _, async := range []bool{false, true} {
		if err := r.regNewDispose(bytecode.MakeR(bytecode.RNewDispose, 0, 0, 0, 0), regs, async); err != nil {
			t.Fatal(err)
		}
		scope := r.objData(regs[0].Object()).(*usingScope)
		regs[1] = resource
		if async {
			for range 2 {
				if err := r.regAddDisposable(bytecode.MakeR(bytecode.RAddDisposable, 0, 0, 1, 1), regs); err != nil {
					t.Fatal(err)
				}
			}
			for i, mode := range []uint32{bytecode.DisposeStart, 0, 0, bytecode.DisposeFinish} {
				v, more, err := usingStep(r, regs[0], Undefined, Undefined, mode)
				if err != nil || more != (i < 2) || more && (!v.IsNumber() || v.Number() != 23) {
					t.Fatalf("step %d: %v, %v, %v", i, v, more, err)
				}
			}
		} else {
			if err := r.regAddDisposable(bytecode.MakeR(bytecode.RAddDisposable, 0, 0, 1, 0), regs); err != nil {
				t.Fatal(err)
			}
			err := r.regDispose(bytecode.MakeR(bytecode.RDispose, 0, 0, 0, 0), regs)
			if th, ok := err.(*Thrown); !ok || !th.Value.IsNumber() || th.Value.Number() != 17 {
				t.Fatalf("dispose: %v", err)
			}
		}
		if scope.cap.stack != nil || scope.step != nil || scope.first[0].value.IsHeapRef() || scope.first[0].method.IsHeapRef() {
			t.Fatalf("async %v: scope kept a resource", async)
		}
	}
}

// What a disposal is at work with lies in its stack's capability, one for each: a
// disposer that disposes of the same stack again
// finds it disposed of, one that disposes of another stack or runs a using scope,
// of the same function too, has that one's, and what each throws is folded into
// its own disposal's completion.
func TestDisposalInsideADisposal(t *testing.T) {
	t.Parallel()
	const src = `(() => {
		const log = [];
		function f(n) { using r = { [Symbol.dispose]() { collect(); if (n) f(n - 1); log.push("f" + n) } } }
		function D(s) { return { [Symbol.dispose]() { collect(); throw new Error(s) } } }
		function h() { using a = D("ha"), b = D("hb"); throw new Error("body") }
		const stack = new DisposableStack();
		stack.defer(() => { collect(); log.push("first") });
		stack.defer(() => {
			collect();
			stack.dispose();
			log.push("again " + stack.disposed);
			try { stack.defer(() => {}) } catch (e) { log.push(e.name) }
		});
		stack.defer(() => {
			const other = new DisposableStack();
			other.defer(() => { collect(); log.push("other"); throw new Error("o") });
			try { other.dispose() } catch (e) { log.push(e.message) }
			collect();
			throw new Error("a");
		});
		stack.defer(() => {
			f(3);
			try { h() } catch (e) { log.push(e.error.message, e.suppressed.error.message, e.suppressed.suppressed.message) }
			throw new Error("b");
		});
		try { stack.dispose() } catch (e) { log.push(e.name, e.error.message, e.suppressed.message) }
		stack.dispose();
		return log.join(" ");
	})()`
	const want = "f0 f1 f2 f3 ha hb body other o again true ReferenceError first SuppressedError a b"
	// What a disposal has for later nothing but its own list holds while a method
	// runs: each of them begins with a collection, of every kind.
	for _, c := range []struct {
		name   string
		stress heap.Stress
		steps  heap.StepMode
		times  int
		one    func(*heap.Heap)
	}{
		{name: "none"},
		{name: "stress minor", stress: heap.StressMinor},
		{name: "stress major", stress: heap.StressMajor},
		{name: "minor", times: 1, one: (*heap.Heap).CollectMinor},
		{name: "major", times: 1, one: (*heap.Heap).CollectMajor},
		{name: "major in steps", steps: heap.StepMode{On: true, Every: 1, Objects: 1 << 20, Hold: 1}, times: 3, one: (*heap.Heap).CollectMinor},
	} {
		for _, jit := range []bool{false, jitBuilt} {
			t.Run(fmt.Sprintf("%s/jit=%v", c.name, jit), func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{JIT: jit, test: &testConfig{heapChecks: &heap.Checks{Stress: c.stress, Poison: true}, heapSteps: &c.steps}})
				defer r.Close()
				if err := r.SetProp(Obj(r.Global()), r.Intern("collect"), r.NewFunction("collect", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
					for range c.times {
						c.one(r.heap)
					}
					return Undefined, nil
				})); err != nil {
					t.Fatal(err)
				}
				fn := compileForTest(t, src)
				for i := range 20 {
					v, err := r.Run(fn)
					if err != nil {
						t.Fatal(err)
					}
					if got := r.strGo(v.String()); got != want {
						t.Fatalf("run %d: %q, want %q", i, got, want)
					}
				}
			})
		}
	}
}

// A disposer can enter another using scope. A suspended generator's
// resources stay its own across both calls.
func TestUsingScopeReuse(t *testing.T) {
	t.Parallel()
	for _, jit := range []bool{false, jitBuilt} {
		r := newTestRuntime(t, Config{JIT: jit})
		defer r.Close()
		run := func(src, want string) {
			t.Helper()
			v, err := r.Run(compileForTest(t, src))
			if err != nil || r.strGo(v.String()) != want {
				t.Fatalf("jit %v: got %v, %v, want %q", jit, v, err, want)
			}
		}
		run(`
			var log = "";
			function resource(s) { return { [Symbol.dispose]() { log += s } } }
			function use(s) { using r = resource(s) }
			function* hold() { using r = resource("g"); yield 1 }
			function nested() {
				using first = resource("a"), last = {
					[Symbol.dispose]() { use("b"); throw new RangeError("stop") }
				};
			}
			use("x"); log
		`, "x")
		spare := r.usingFree
		if spare == nil {
			t.Fatal("no spare scope after disposal")
		}
		run(`var it = hold(); it.next(); use("y"); log`, "xy")
		if r.usingFree != spare || spare.cap.stack != nil || spare.first[0].value.IsHeapRef() {
			t.Fatal("suspension took the spare scope or reuse kept a resource")
		}
		run(`
			try { nested() } catch (e) { log += e.name }
			it.return(); use("z"); log
		`, "xybaRangeErrorgz")
	}
}

// A declaration finds its resource's method by Symbol.dispose's atom, which the
// runtime keeps (disposeAtom): the symbol's own after collections, in every
// realm, and an error names the symbol the method was looked for by.
func TestUsingKeepsTheSymbolsAtom(t *testing.T) {
	t.Parallel()
	const src = `(() => {
		const out = [], bad = { [Symbol.dispose]: 1 }, badAsync = { [Symbol.asyncDispose]: 1 };
		const take = f => { try { f(); out.push("none") } catch (e) { out.push(e.name + ": " + e.message) } };
		{ using a = { [Symbol.dispose]() { out.push("closed") } } }
		take(() => { using a = bad });
		take(() => { using a = {} });
		take(() => new DisposableStack().use(bad));
		take(() => new AsyncDisposableStack().use(bad));
		take(() => new AsyncDisposableStack().use(badAsync));
		return out.join("|") })()`
	const want = "closed|TypeError: Symbol.dispose is not a function|TypeError: the value has no Symbol.dispose method|" +
		"TypeError: Symbol.dispose is not a function|TypeError: Symbol.dispose is not a function|TypeError: Symbol.asyncDispose is not a function"
	r := newTestRuntime(t, Config{JIT: jitBuilt})
	realm, root := r.NewHostRealm()
	defer r.heap.ReleaseHostRoot(root)
	fn := compileForTest(t, src)
	for i := range 3 {
		for _, re := range []*Realm{r.mainRealm, realm} {
			if v, err := r.RunIn(re, fn); err != nil || r.strGo(v.String()) != want {
				t.Fatalf("after %d collections: %v, %v, want %q", i, v, err, want)
			}
		}
		r.heap.CollectMajor()
		if a, ok := r.atoms.ofSymbol(r.wellKnown.dispose); !ok || a != r.disposeAtom || r.atoms.symbol(a) != r.wellKnown.dispose {
			t.Fatalf("after %d collections the symbol's atom is %d (%v), the runtime keeps %d", i+1, a, ok, r.disposeAtom)
		}
	}
}
