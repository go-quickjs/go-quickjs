//go:build amd64 || arm64

package vm

import (
	"runtime"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// Reflect.construct of a derived class for a plain function as new.target,
// whose object its super() makes, is made by the native handlers alone, as
// for a class: the base constructor's body runs with no construction of
// Go's on the stack.
func TestSuperPrototypeNative(t *testing.T) {
	t.Parallel()
	op := bytecode.RNewArray
	if nativePlain.has[op] {
		t.Fatalf("%s has a native handler: the test needs an operation that exits", op)
	}
	exits := nativeExitTable
	orig := exits[op]
	setTestSwitch(t, func(c *testConfig) { c.exits = &exits })
	var bodies, inGo int
	exits[op] = func(regs *[1 << 16]Value, w bytecode.RInstr, pc int, st *regState) int {
		bodies++
		pcs := make([]uintptr, 64)
		frames := runtime.CallersFrames(pcs[:runtime.Callers(1, pcs)])
		for {
			f, more := frames.Next()
			if strings.Contains(f.Function, "onstructWithTarget") || strings.Contains(f.Function, "reflect") {
				inGo++
				break
			}
			if !more {
				break
			}
		}
		return orig(regs, w, pc, st)
	}
	r := newTestRuntime(t, Config{}.withNative(true))
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		class B { constructor(x) { this.x = x; this.a = [x, x + 1]; } }
		class M extends B { constructor(x) { super(x); this.m = 1; } }
		class D extends B { constructor(x) { super(x); this.d = 1; } }
		class E extends M { constructor(x) { super(x); this.e = 1; } }
		function F1() {} function F2() {} class C {}
		function run(K, T, U, n) {
			const args = [0], out = new Set();
			for (let i = 0; i < n; i++) {
				args[0] = i;
				const t = i & 1 ? T : U, o = Reflect.construct(K, args, t);
				out.add(Object.keys(o).join('') + (o.x === i && Object.getPrototypeOf(o) === t.prototype));
			}
			return [...out].join();
		}
		function all(n) { return [run(D, F1, F2, n), run(E, F1, F2, n), run(D, C, F1, n)].join(); }
		all(40)`))
	if err != nil {
		t.Fatal(err)
	}
	const want = "xadtrue,xametrue,xadtrue"
	if got := r.strGo(v.String()); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	// The constructors' code and the room of their objects are settled.
	bodies, inGo = 0, 0
	if v, err = r.Run(compileForTest(t, "all(100)")); err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	// The arrays of the bodies, and of run and all themselves. A call whose
	// site's cache does not hold Reflect.construct is Go's, which fills it.
	if bodies < 300 || inGo > 3 {
		countErrorf(t, "%d of %d bodies run by a construction of Go's, want at most the 3 runs' first", inGo, bodies)
	}
}
