//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// hostCallsSetup's functions call the host's in each way that native code has for a call
// of Go. The host's functions are: first and second, which give one of their arguments;
// three and yes, which give 3 and true; self, which gives its this; pulled, which gives an
// iterator's next result, and closed, its return's.
const hostCallsSetup = `
	class Way { constructor(a) { this.a = a } }
	Object.defineProperty(Way.prototype, 'g', { get: self, set: second }); Way.prototype.m = first;
	const under = { __proto__: { get p() { return 0 } } }; Object.defineProperty(under.__proto__, 'h', { get: three, set: first });
	const prim = { [Symbol.toPrimitive]: three }, val = { valueOf: three }, Has = { [Symbol.hasInstance]: yes };
	const from = { [Symbol.iterator]: self, next: pulled, return: closed, n: 0 };
	const bound = first.bind(null, { b: 1 }), proxy = new Proxy({ x: { v: 1 } }, { get: second3, has: yes, ownKeys: keys, getOwnPropertyDescriptor: described });
	class Under extends Set { constructor(a) { super(a) } }
	const boxed = (n) => { let i = 0; return { [Symbol.iterator]() { return { next() { const k = i++; return Object.defineProperty({ done: k > n, n: { v: k } }, 'value', { get: unpacked }) } } } } };
	const got = Object.defineProperties({ n: 0 }, { [Symbol.iterator]: { get: give_self }, next: { get: give_pulled }, return: { get: give_closed } });
	const ends = (n) => { let i = 0; return { [Symbol.iterator]() { return this }, next() { return { value: { v: i++ }, done: i > n } }, return: closed } };
	function spreads(...a) { return first(...a) } function forwards() { return first.apply(null, arguments) }
	function calls(n) {
		let s = 0;
		for (let i = 0; i < n; i++) {
			const w = new Way({ v: i });
			s += first({ v: i }, 't' + i).v + w.m({ v: 2 }, { u: 1 }).v + second('u' + i, { v: 'w' + i }).v.length + w.g.a.v;
			w.g = { v: i }; under.h = { v: i }; s += under.h;
			s += bound(i).b + spreads({ v: i }, 2).v + forwards({ v: 5 }, i).v + first(...[{ v: 1 }, i]).v + first.call(null, { v: 7 }).v;
			s += Reflect.apply(first, null, [{ v: 1 }]).v + [{ v: 1 }, { v: 2 }].map(first)[1].v;
		}
		return s;
	}
	const opens = (n) => ({ [Symbol.iterator]: self, i: 0, n, next() { return { value: { v: this.i++ }, done: this.i > this.n } }, return: closed });
	function closes(n) { let s = 0; for (let i = 0; i < n; i++) for (const v of ends(4)) { if (v.v === 2) break; s += v.v } return s }
	function opened(n) { let s = 0; for (let i = 0; i < n; i++) for (const v of opens(4)) { if (v.v === 2) break; s += v.v } return s }
	const giving = { [Symbol.iterator]() { got.n = 0; return got } };
	function given(n) { let s = 0; for (let i = 0; i < n; i++) for (const v of giving) { if (v.v === 2) break; s += v.v } return s }
	function taken(n) { let s = 0; for (let i = 0; i < n; i++) { const [a, b] = i & 1 ? opens(3) : ends(3); s += a.v + b.v } return s }
	function got3(n) { let s = 0; for (let i = 0; i < n; i++) { got.n = 0; for (const v of got) { if (v.v === 2) break; s += v.v } } return s }
	function operates(n) {
		let s = 0;
		for (let i = 0; i < n; i++) {
			const t = { v: 'k' + i };
			s += prim * 2 + (prim < i ? 1 : 0) + (prim == i ? 1 : 0) + (i + prim) + -val + (val & 7) + (val >= i ? 1 : 0) + ` + "`${prim}`" + `.length;
			s += (t instanceof Has ? 1 : 0) + ({ v: i })[prim === 0 ? 'x' : 'v'] + [1, 2, 3, { v: 4 }][prim].v + t.v.length;
		}
		return s;
	}
	function iterates(n) {
		let s = 0;
		for (let i = 0; i < n; i++) {
			from.n = 0; for (const v of from) s += v.v;
			from.n = 0; for (const v of from) { if (v.v === 2) break; s += v.v }
			from.n = 0; const [a, b, ...c] = from; s += a.v + b.v + c.length;
			from.n = 0; const [d] = from; s += d.v;
			from.n = 0; s += [...from, { v: i }].at(-1).v; from.n = 1; s += first(...from).v;
			from.n = 0; s += new Under(from).size; from.n = 1; s += new Set(from).size; new Promise(first);
			for (const v of boxed(3)) s += v.v; const [e, f] = boxed(2); s += e.v + f.v;
			got.n = 0; for (const v of got) { if (v.v === 2) break; s += v.v } got.n = 0; const [h] = got; s += h.v;
			for (const v of ends(4)) { if (v.v === 2) break; s += v.v } const [g] = ends(3); s += g.v;
			for (const k in proxy) s += k.length;
			s += proxy.x.length;
		}
		return s;
	}`

// TestJITHostCallsEndWithACollection: native code calls functions of the host's in each way
// that it has, and each makes a value by an entry of its own, at whose end a collection
// overwrites what is dead. The results are those of a runtime that collects nothing there.
func TestJITHostCallsEndWithACollection(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	kinds, native, parts := map[uint64]int{}, 0, map[uint64]int{}
	host := func(r *Runtime, collects bool) {
		define := func(name string, f func(this Value, args []Value) Value) {
			fn := r.NewFunction(name, 0, func(r *Runtime, this Value, args []Value) (Value, error) {
				if collects {
					var ctxs []*abi.Context
					if r.jit != nil { // which the first compile makes
						ctxs = r.jit.ssaCtxs
					}
					for _, c := range ctxs {
						st := jitGoCallState(c)
						if r.jitContextIdle(c) || st == nil {
							continue
						}
						native++
						if ssa.GoOp(st.Op&0xff) == ssa.GoCall {
							kinds[c.GoOp>>abi.GoOpKindShift&0xff]++
							if c.GoOp>>abi.GoOpKindShift&0xff == abi.GoCallIter {
								parts[c.GoOp>>abi.GoOpIndexShift]++
							}
						}
					}
					was := r.heap.MemoryStats().MajorGCs
					g := r.EnterEntry(false, nil)
					r.NewHostRoot(Obj(r.NewPlainObject()))
					g.Complete()
					g.Exit()
					if r.heap.MemoryStats().MajorGCs == was {
						t.Errorf("an entry within %s ended with no collection", name)
					}
				}
				return f(this, args), nil
			})
			if err := r.SetProp(Obj(r.Global()), r.Intern(name), fn); err != nil {
				t.Fatal(err)
			}
		}
		nth := func(args []Value, i int) Value {
			if i < len(args) {
				return args[i]
			}
			return Undefined
		}
		object := func(props ...any) Value {
			o := Obj(r.NewPlainObject())
			for i := 0; i < len(props); i += 2 {
				if err := r.SetProp(o, r.Intern(props[i].(string)), props[i+1].(Value)); err != nil {
					t.Error(err)
				}
			}
			return o
		}
		define("first", func(_ Value, args []Value) Value { return nth(args, 0) })
		define("second", func(_ Value, args []Value) Value { return nth(args, 1) })
		define("second3", func(_ Value, args []Value) Value { return nth(args, 1) })
		define("three", func(Value, []Value) Value { return Int(3) })
		define("yes", func(Value, []Value) Value { return True })
		define("self", func(this Value, _ []Value) Value { return this })
		define("closed", func(Value, []Value) Value { return object() })
		define("keys", func(Value, []Value) Value {
			return Obj(r.NewArrayOf([]Value{Str(r.NewString("x")), Str(r.NewString("yy"))}))
		})
		define("described", func(Value, []Value) Value {
			return object("value", Int(1), "enumerable", True, "configurable", True, "writable", True)
		})
		next := func(this Value) (Value, bool) {
			n, err := r.GetProp(this, r.Intern("n"))
			if err != nil {
				t.Error(err)
			}
			if err := r.SetProp(this, r.Intern("n"), Float(n.Number()+1)); err != nil {
				t.Error(err)
			}
			return n, n.Number() > 3
		}
		define("pulled", func(this Value, _ []Value) Value {
			n, done := next(this)
			return object("value", object("v", n), "done", Bool(done))
		})
		define("unpacked", func(this Value, _ []Value) Value {
			v, err := r.GetProp(this, r.Intern("n"))
			if err != nil {
				t.Error(err)
			}
			return v
		})
		for _, of := range []string{"self", "pulled", "closed"} {
			define("give_"+of, func(Value, []Value) Value {
				fn, err := r.GetProp(Obj(r.Global()), r.Intern(of))
				if err != nil {
					t.Error(err)
				}
				return fn
			})
		}
	}
	r := jitRuntimeForTest(t, Config{JIT: true, test: &testConfig{heapChecks: &heap.Checks{Stress: heap.StressMajor, Every: 1, Poison: true}}})
	want := newTestRuntime(t, Config{})
	host(r, true)
	host(want, false)
	for _, rt := range []*Runtime{want, r} {
		if _, err := entryRun(t, rt, hostCallsSetup); err != nil {
			t.Fatal(err)
		}
	}
	for range 4 {
		for _, src := range []string{`calls(9)`, `operates(9)`, `iterates(5)`, `closes(20)`, `opened(20)`, `taken(20)`, `got3(20)`, `given(20)`} {
			w, werr := entryRun(t, want, `'' + `+src)
			v, err := entryRun(t, r, `'' + `+src)
			if werr != nil || err != nil {
				t.Fatalf("%s: %v, %v without the JIT", src, err, werr)
			}
			if got, want := r.strCopyGo(v.String()), want.strCopyGo(w.String()); got != want {
				t.Errorf("%s: %s, want %s", src, got, want)
			}
		}
	}
	t.Logf("%d calls below native code, by kind %v, an iterator's parts %v", native, kinds, parts)
	for kind := range uint64(abi.GoCallIter + 1) {
		// A typeof runs nothing of the host's, nor does an operation by its opcode that these
		// programs do not have.
		if kinds[kind] == 0 && kind != abi.GoCallTypeOf && kind != abi.GoCallOp {
			countErrorf(t, "no call of the host's below a call of Go of kind %d", kind)
		}
	}
	if parts[abi.IterOpen] == 0 {
		countErrorf(t, "no call of the host's as native code opens an iterator")
	}
}
