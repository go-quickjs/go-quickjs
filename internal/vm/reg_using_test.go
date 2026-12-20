package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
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
		scope := regs[0].Object().dataOf().(*usingScope)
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
		if scope.cap.stack != nil || scope.step != nil || scope.first[0].value.ref != nil || scope.first[0].method.ref != nil {
			t.Fatalf("async %v: scope kept a resource", async)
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
			if err != nil || v.String().Go() != want {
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
		if r.usingFree != spare || spare.cap.stack != nil || spare.first[0].value.ref != nil {
			t.Fatal("suspension took the spare scope or reuse kept a resource")
		}
		run(`
			try { nested() } catch (e) { log += e.name }
			it.return(); use("z"); log
		`, "xybaRangeErrorgz")
	}
}
