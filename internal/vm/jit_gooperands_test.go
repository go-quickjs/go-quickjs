//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// goOperandsSetup's functions make the kinds of calls of Go an instruction
// makes whole (abi.GoCallMethod and its kind).
const goOperandsSetup = iterCallSetup + `
	class Base { constructor(a, b) { this.a = a; this.b = b } get g() { return { v: this.a } } set s(v) { this.b = v } }
	class Built extends Array { constructor(...a) { super(...a) } }
	class Made extends Map { constructor(a) { super(); this.a = a } }
	const bound = function (a, b) { return a + b }.bind(null), obj = { [Symbol.toPrimitive]() { return { v: 3 }.v } };
	const odd = { __proto__: { get p() { return { v: 1 }.v }, set p(v) { closed += v } } }, proxy = new Proxy({ x: 1, y: 2 }, {});
	class Has { static [Symbol.hasInstance](x) { return { v: x }.v > 2 } }
	function apply() { return Math.max.apply(null, arguments) }
	function other() { return bound.apply(null, arguments) }
	const many = []; for (let i = 0; i < 24; i++) many.push({ ['q' + i]: i, get g() { return { v: i }.v } });
	const results = [() => ({ value: 1, done: false }), () => ({ done: false, value: 2 }), () => ({ get value() { return { v: 3 }.v } }), () => ({ get done() { return { v: true }.v } })];
	const odds = () => { let i = 0; return { [Symbol.iterator]() { return { next: () => results[i++]() } } } };
	function kinds(n) {
		let s = 0;
		for (let i = 0; i < 2 * n; i++) { s += many[i % 24].g; const k = typeof many[i % 24]; s += k.length }
		for (let i = 0; i < n; i++) { for (const v of odds()) s += v; const [a, b, c, d = 4] = odds(); s += a + b + c + d }
		for (let i = 0; i < n; i++) {
			s += bound(i, 1) + [i, 2].concat([3]).length + new Base(i, 1).a + new Made({ v: i }).a.v + new Built(1, 2).length;
			s += new Date(i).getTime() + apply(i, 2) + other(i, 2) + obj * 2 + (obj < i ? 1 : 0) + (obj == i ? 1 : 0) + (i + obj);
			s += odd.p; odd.p = i & 1; s += (i instanceof Has) ? 1 : 0; s += typeof proxy === 'object' ? 1 : 0;
			for (const k in proxy) s += k.length;
			for (const k in { a: 1, b: i }) s += k.length;
			const { a, ...rest } = { a: i, b: 1, c: { v: 2 } }; s += rest.c.v + a;
			const [x, y, ...z] = [i, { v: 1 }, 3, 4]; s += x + y.v + z.length;
			const [p, q] = new Set([i, 5]); s += p + q;
			for (const v of new Map([[i, 1], [2, 3]])) s += v[0];
			s += [...it(3), ...[1, 2]].length + { ...{ m: i }, ['k' + (i & 3)]: 1 }.m;
			s += Math.max(...[i, 3]);
		}
		return s;
	}
	class Rooms { room(n) { const a = new Array(n); return a.length + (0 in a) } }
	const rooms = new Rooms(), room = (n) => new Array(n).length;
	function arrays(n) {
		let s = 0;
		for (let i = 0; i < n; i++) s += rooms.room(i) + room(i + 1) + rooms.room(70000 + i) + room(80000 + i);
		return s;
	}`

// TestJITGoOperandsHeld holds a collection within each call of Go that an
// instruction makes whole to take exactly the call's operands for the values
// of the context's GoArgs: in a checked heap, where each place no operand is
// in has jitSpentArg, no operand's place has it as the call begins, a
// collection finds no other place, and the operands stand after it.
func TestJITGoOperandsHeld(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true, test: &testConfig{heapChecks: &heap.Checks{Poison: true}}})
	want := newTestRuntime(t, Config{})
	kinds, parts, arrays := map[uint64]int{}, map[uint64]int{}, map[uint64]int{}
	var array Value
	work := func() {
		for _, c := range r.jit.ssaCtxs {
			st := jitGoCallState(c)
			if r.jitContextIdle(c) || st == nil || ssa.GoOp(st.Op&0xff) != ssa.GoCall {
				continue
			}
			op := c.GoOp
			held := jitGoArgsHeld(r, c)
			if c.GoState == 0 && c.FrameMap == 0 && (c != r.jit.ssaCtx || r.jit.viewRunsUp != 0) {
				// Its last call of Go is over: it has called another function
				// natively, which makes this one. Or it is the run's own, and
				// this call is described by the view Go has of the level that
				// makes it (jitTopView), a context of its own.
				if held != 0 {
					t.Errorf("a call of Go %#x that is over: %d operands held", op, held)
				}
				continue
			}
			if op&abi.GoOpWindow != 0 {
				if held != 0 {
					t.Errorf("a call of Go %#x with its operands in its window: %d held of GoArgs", op, held)
				}
				continue
			}
			if n := abi.GoCallOperands(op); held != n {
				t.Errorf("a call of Go %#x: %d operands held, want %d", op, held, n)
			}
			kinds[op>>abi.GoOpKindShift&0xff]++
			if op>>abi.GoOpKindShift&0xff == abi.GoCallIter {
				parts[op>>abi.GoOpIndexShift]++
			}
			was := c.GoArgs
			if op>>abi.GoOpKindShift&0xff == abi.GoCallNew && held == 2 {
				if n := was[1].Num; was[0].Num == uint64(array) && (n == uint64(Int(70001)) || n == uint64(Int(80001))) {
					arrays[n]++
				}
			}
			for i := range held {
				if was[i].Num == jitSpentArg {
					t.Fatalf("a call of Go %#x: operand %d of %d is not written", op, i, held)
				}
			}
			r.heap.CollectMinor()
			for i := range c.GoArgs {
				if got := c.GoArgs[i].Num; i < held && got != was[i].Num || i >= held && got != jitSpentArg {
					t.Fatalf("a call of Go %#x: place %d of GoArgs, %d of them operands, has %#x after a collection, had %#x", op, i, held, got, was[i].Num)
				}
			}
		}
	}
	for _, rt := range []*Runtime{want, r} {
		if _, err := rt.Run(compileForTest(t, goOperandsSetup)); err != nil {
			t.Fatal(err)
		}
	}
	var err error
	if array, err = r.Run(compileForTest(t, `Array`)); err != nil {
		t.Fatal(err)
	}
	r.jitTest.goCallWork = work
	r.jitTest.jitStubWorks()
	r.jit.jitSetEncoding()
	for range 6 {
		for _, src := range []string{`kinds(12)`, `starts(12)`, `breaks(12)`, `pats(12)`, `rests(12)`, `throwsIn(12)`, `mixed(22)`, `bad(40)`, `arrays(12)`} {
			src = "''+" + src
			wv, werr := want.Run(compileForTest(t, src))
			gv, gerr := r.Run(compileForTest(t, src))
			if werr != nil || gerr != nil {
				t.Fatalf("%s: %v, %v without the JIT", src, gerr, werr)
			}
			if got, want := r.strGo(gv.String()), want.strGo(wv.String()); got != want {
				t.Fatalf("%s: %s, want %s", src, got, want)
			}
		}
	}
	t.Logf("kinds %v, an iterator's parts %v, arrays past their pool's room %d", kinds, parts, arrays)
	if len(arrays) != 2 {
		// Made in a method and in a function; their word is made where the
		// array is, not by the call's instruction.
		countErrorf(t, "arrays past their pool's room made by calls of Go in %d functions, want 2", len(arrays))
	}
	for kind := range uint64(abi.GoCallIter + 1) {
		// A typeof, and an operation by its opcode, none of these programs has.
		if kinds[kind] == 0 && kind != abi.GoCallTypeOf && kind != abi.GoCallOp {
			countErrorf(t, "no call of Go of kind %d", kind)
		}
	}
	for part := range uint64(abi.IterReturned) {
		if parts[part+1] == 0 {
			countErrorf(t, "no call of Go for an iterator's part %d", part+1)
		}
	}
}

// TestJITScrubsWhatNoVisitTook holds a collection to clear the operands of a
// call of Go in a context that no run uses, whose fields it does not visit
// (jitContextIdle), though they still describe the call: what they name may
// have died.
func TestJITScrubsWhatNoVisitTook(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true, test: &testConfig{heapChecks: &heap.Checks{}}})
	if _, err := r.Run(compileForTest(t, `function f(n) { let s = 0; for (let i = 0; i < n; i++) s += i; return s } for (let i = 0; i < 40; i++) f(40)`)); err != nil {
		t.Fatal(err)
	}
	if r.jit == nil || len(r.jit.ssaCtxs) == 0 {
		t.Fatal("no native code ran")
	}
	for _, major := range []bool{false, true} {
		c := r.jit.ssaCtxs[0]
		st := onHeap(abi.GoCallState{Op: uint64(ssa.GoCall) | abi.GoCallMethod<<abi.GoOpKindShift})
		o := r.NewObject()
		c.GoState = uintptr(unsafe.Pointer(st))
		c.GoArgs[0].Num = uint64(Obj(o))
		if !r.jitContextIdle(c) || jitGoArgsHeld(r, c) == 0 {
			t.Fatal("the context is in use, or describes no call")
		}
		if major {
			r.heap.CollectMajor()
		} else {
			r.heap.CollectMinor()
		}
		if got := c.GoArgs[0].Num; got != 0 {
			t.Errorf("major %v: an operand nothing visited is %#x after the collection", major, got)
		}
		c.GoState = 0
		runtime.KeepAlive(st)
	}
}
