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
		if err := r.regNewDispose(bytecode.MakeR(bytecode.RNewDispose, 0, 0, 0, 0), regs); err != nil {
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
