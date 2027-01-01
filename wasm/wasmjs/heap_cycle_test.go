//go:build quickjs_wasm

package wasmjs_test

import (
	"fmt"
	"strconv"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/wasm/wasmjs"
)

// cycleModule holds JavaScript's values in each place wasm has for them.
const cycleModule = `(module
	(type $s (struct (field (mut externref)) (field (mut (ref null $s)))))
	(type $a (array (mut externref)))
	(import "m" "f" (func $f (param externref) (result externref)))
	(table (export "t") 4 externref)
	(table (export "fs") 4 funcref)
	(global (export "g") (mut externref) (ref.null extern))
	(func (export "call") (param externref) (result externref) (call $f (local.get 0)))
	(func (export "struct") (param externref) (result (ref $s))
		(struct.new $s (ref.null extern) (struct.new $s (local.get 0) (ref.null $s))))
	(func (export "field") (param (ref $s)) (result externref)
		(struct.get $s 0 (struct.get $s 1 (local.get 0))))
	(func (export "array") (param externref) (result (ref $a)) (array.new $a (local.get 0) (i32.const 3)))
	(func (export "elem") (param (ref $a)) (result externref) (array.get $a (local.get 0) (i32.const 2)))
	(func (export "setg") (param externref) (global.set 0 (local.get 0))))`

// TestHeapWasmInstanceCycle: a cycle through WebAssembly's objects and
// JavaScript's goes with a major collection, whichever of wasm's places it
// goes through. A value wasm holds was a root of the heap's, and no such
// cycle, nor what it held, went before the runtime's end.
func TestHeapWasmInstanceCycle(t *testing.T) {
	t.Parallel()
	wasmjs.EachTier(t, func(t *testing.T, native bool, mode func(quickjs.Value)) {
		for _, shape := range []struct{ name, src string }{
			{"none", `const v = {}; const e = inst(() => v); e.call(v); return [e, v]`},
			{"import", `const v = {}; const e = inst(() => [e, v]); e.call(v); return [e, v]`},
			{"suspending import", `const v = {}; const e = inst(new WebAssembly.Suspending(() => [e, v])); return [e, v]`},
			{"table", `const v = {}; const t = new WebAssembly.Table({element: "externref", initial: 2}); t.set(1, v); v.t = t; return [t, v]`},
			{"an instance's table", `const v = {}; const e = inst(x => x); e.t.set(3, v); v.e = e; return [e, v]`},
			{"a table of functions", `const v = {}; const e = inst(() => v), o = inst(x => x); o.fs.set(1, e.call); v.o = o; return [e, o, v]`},
			{"global", `const v = {}; const g = new WebAssembly.Global({value: "externref", mutable: true}, v); v.g = g; return [g, v]`},
			{"an instance's global", `const v = {}; const e = inst(x => x); e.setg(v); v.e = e; return [e, v]`},
			{"struct", `const v = {}; const e = inst(x => x); const s = e.struct(v); if (e.field(s) !== v) throw "field"; v.s = s; return [s, v]`},
			{"array", `const v = {}; const e = inst(x => x); const a = e.array(v); if (e.elem(a) !== v) throw "elem"; v.a = a; return [a, v]`},
			{"exception", `const v = {}; const x = new WebAssembly.Exception(tag, [v]); v.x = x; return [x, v]`},
			{"thrown", `const v = {}; const e = inst(() => { throw v }); v.e = e; try { e.call(1); throw "none" } catch (x) { if (x !== v) throw x } return [e, v]`},
			{"memory", `const m = new WebAssembly.Memory({initial: 1}), b = m.buffer; b.m = m; return [m, b]`},
		} {
			for _, inSteps := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, in steps %v", shape.name, inSteps), func(t *testing.T) {
					// Serial: the tier's own subtest looks at the modules it
					// was given as its function returns.
					rt := newRuntime(t)
					mod, err := rt.Eval(`globalThis.mod = new WebAssembly.Module(` + watBytes(t, cycleModule) + `)`)
					if err != nil {
						t.Fatal(err)
					}
					mode(mod)
					const n = 100
					if _, err := rt.Eval(`
					const inst = f => new WebAssembly.Instance(mod, {m: {f}}).exports;
					const tag = new WebAssembly.Tag({parameters: ["externref"]});
					const make = () => { ` + shape.src + ` };
					globalThis.refs = [];
					// The mode asks that the module ran.
					inst(x => x).call(1);
					(() => { for (let i = 0; i < ` + strconv.Itoa(n) + `; i++) refs.push(make().map(o => new WeakRef(o))) })();`); err != nil {
						t.Fatal(err)
					}
					if err := rt.RunJobs(); err != nil {
						t.Fatal(err)
					}
					alive := func() string {
						t.Helper()
						return eval(t, rt, `globalThis.out = Math.max(...refs[0].map((_, k) => refs.filter(r => r[k].deref() !== undefined).length))`)
					}
					if inSteps {
						// The cycles are old by now, and a mark in steps comes to
						// them no more than one at a stroke.
						h := hostaccess.VM(rt).Heap()
						h.SetChecks(heap.Checks{Poison: true})
						h.SetSteps(heap.StepMode{On: true, Every: 1, Objects: 500, Hold: 3})
						for was, i := h.Steps().Finished, 0; h.Steps().Finished < was+2; i++ {
							if i == 1000 {
								t.Fatal("no mark in steps comes to its end")
							}
							h.CollectMinor()
						}
					} else {
						rt.GC()
					}
					left, _ := strconv.Atoi(alive())
					// A word of Go's stack may name one or two still.
					if left > 3 {
						t.Errorf("%d of %d are alive after a collection", left, n)
					}
				})
			}
		}
	})
}

// TestHeapWasmRefsTraced: what only a call of wasm's has of JavaScript's
// -- in a local, on its operand stack, in a struct a local has, among the
// arguments of the call it makes, in an exception it caught -- stays while
// it calls JavaScript, which collects at every safepoint, and while it is
// suspended. Values that died are overwritten, and each collection checks
// the frames for one it frees (checkWalked).
func TestHeapWasmRefsTraced(t *testing.T) {
	t.Parallel()
	const src = `(module
		(type $s (struct (field (mut externref))))
		(type $three (func (param externref externref externref) (result i32)))
		(import "m" "make" (func $make (result externref)))
		(import "m" "num" (func $num (param externref) (result i32)))
		(import "m" "sum" (func $sum (type $three)))
		(import "m" "two" (func $two (result externref externref)))
		(import "m" "wait" (func $wait (result externref)))
		(import "m" "churn" (func $churn))
		(import "m" "late" (func $late (result externref i32)))
		(tag $e (export "tag") (param externref externref))
		(table 2 funcref)
		(elem (i32.const 0) $sum $sum3)
		(global $g (mut externref) (ref.null extern))
		(func $sum3 (type $three)
			(i32.add (call $num (local.get 0)) (i32.add (call $num (local.get 1)) (call $num (local.get 2)))))
		(func $locals (export "locals") (param $p externref) (result i32)
			(local $x externref) (local $y (ref null $s))
			(local.set $x (call $make))
			(local.set $y (struct.new $s (call $make)))
			(i32.add (call $num (local.get $p))
				(i32.add (call $num (local.get $x)) (call $num (struct.get $s 0 (local.get $y))))))
		(func (export "operands") (result i32)
			(call $sum (call $make) (call $make) (call $make)))
		(func (export "last") (result i32)
			(call $make) (call $make) (call $make) (call $churn) (call $sum3))
		(func (export "given") (param externref i32) (result i32)
			(i32.add (call $num (local.get 0)) (local.get 1)))
		(func (export "late") (result i32) (local $n i32)
			(call $late) (local.set $n) (i32.add (call $num) (local.get $n)))
		(func (export "both") (param externref) (result externref (ref $s) externref)
			(local.get 0) (struct.new $s (call $make)) (call $make))
		(func (export "field") (param (ref $s)) (result externref) (struct.get $s 0 (local.get 0)))
		(func (export "indirect") (param i32) (result i32)
			(call_indirect (type $three) (call $make) (call $make) (call $make) (local.get 0)))
		(func (export "several") (result i32) (local $z externref)
			(call $two) (local.set $z (call $make)) (local.get $z) (call $sum3))
		(func $deep (export "deep") (param $n i32) (param $p externref) (result i32) (local $x externref)
			(if (result i32) (i32.eqz (local.get $n)) (then (call $num (local.get $p)))
				(else (local.set $x (call $make))
					(i32.add (call $deep (i32.sub (local.get $n) (i32.const 1)) (call $make))
						(i32.add (call $num (local.get $p)) (call $num (local.get $x)))))))
		(func $tail (export "tail") (param $n i32) (param $p externref) (result i32)
			(if (result i32) (i32.eqz (local.get $n)) (then (call $num (local.get $p)))
				(else (drop (call $num (local.get $p)))
					(return_call $tail (i32.sub (local.get $n) (i32.const 1)) (call $make)))))
		(func (export "caught") (result i32) (local $a externref) (local $b externref)
			(block $h (result externref externref)
				(try_table (catch $e $h) (throw $e (call $make) (call $make)))
				(unreachable))
			(local.set $b) (local.set $a)
			(i32.add (call $num (local.get $a)) (call $num (local.get $b))))
		(func (export "global") (result i32)
			(global.set $g (call $make))
			(i32.add (call $num (call $make)) (call $num (global.get $g))))
		(func (export "suspended") (param $p externref) (result i32) (local $x externref)
			(local.set $x (call $make))
			(call $sum3 (call $wait) (local.get $x) (local.get $p))))`
	// The exception that waits for its rethrow lies in the last slot of native
	// code's frame, and nowhere else once the call has written over the slots
	// its values were thrown from: a walk one slot short misses it. A module
	// has one kind of handler.
	const legacy = `(module
		(import "m" "make" (func $make (result externref)))
		(import "m" "churn" (func $churn (param externref externref)))
		(tag $e (export "tag") (param externref externref))
		(func (export "rethrown")
			(try (do (throw $e (call $make) (call $make)))
				(catch_all (call $churn (ref.null extern) (ref.null extern)) (rethrow 0)))))`
	wasmjs.EachTier(t, func(t *testing.T, native bool, mode func(quickjs.Value)) {
		rt := newRuntime(t)
		mod, err := rt.Eval(`globalThis.mod = new WebAssembly.Module(` + watBytes(t, src) + `)`)
		if err != nil {
			t.Fatal(err)
		}
		mode(mod)
		if mod, err = rt.Eval(`globalThis.legacyMod = new WebAssembly.Module(` + watBytes(t, legacy) + `)`); err != nil {
			t.Fatal(err)
		}
		mode(mod)
		h := hostaccess.VM(rt).Heap()
		h.SetChecks(heap.Checks{Stress: heap.StressMajor, Every: 1, Poison: true, VerifyHeap: true})
		before := h.MemoryStats().MajorGCs
		got := eval(t, rt, `
			let next = 0, want = 0, pad;
			const churn = () => { for (let i = 0; i < 3; i++) pad = {i, s: "s" + i} };
			const make = () => { churn(); const o = {n: ++next, of: [next]}; churn(); return o };
			const num = o => { churn(); if (o.of[0] !== o.n) throw new Error("another's"); return o.n };
			const e = new WebAssembly.Instance(mod, {m: {
				make, num, churn, late: () => [make(), {valueOf() { churn(); return 0 }}],
				sum(a, b, c) { churn(); return num(a) + num(b) + num(c) },
				two: () => ({ *[Symbol.iterator]() { yield make(); churn(); yield make() } }),
				wait: new WebAssembly.Suspending(async () => { churn(); await null; churn(); const o = make(); await null; churn(); return o }),
			}}).exports;
			const old = new WebAssembly.Instance(legacyMod, {m: {make, churn}}).exports;
			const bad = [];
			// What wasm answers is the sum of the numbers of all it was given.
			const is = (name, f) => { const from = next; const got = f(); let w = 0; for (let k = from + 1; k <= next; k++) w += k; if (got !== w) bad.push(name + ": " + got + ", want " + w) };
			for (let i = 0; i < 20; i++) {
				is("locals", () => e.locals(make()));
				is("operands", () => e.operands());
				is("last", () => e.last());
				is("given", () => e.given(make(), {valueOf() { churn(); return 0 }}));
				is("late", () => e.late());
				is("both", () => { const [a, s, b] = e.both(make()); churn(); return num(a) + num(e.field(s)) + num(b) });
				is("exception", () => { const x = new WebAssembly.Exception(e.tag, {length: 2, get 0() { return make() }, get 1() { return make() }}); churn(); return num(x.getArg(e.tag, 0)) + num(x.getArg(e.tag, 1)) });
				is("indirect", () => e.indirect(0)); is("indirect", () => e.indirect(1));
				is("several", () => e.several());
				is("caught", () => e.caught());
				is("rethrown", () => { try { old.rethrown() } catch (x) { churn(); return num(x.getArg(old.tag, 0)) + num(x.getArg(old.tag, 1)) } });
				is("global", () => e.global());
			}
			is("deep", () => e.deep(40, make()));
			{ const first = next + 1; if (e.tail(30, make()) !== next) bad.push("tail") }
			globalThis.out = "waiting";
			(async () => {
				for (let i = 0; i < 5; i++) {
					const from = next, p = WebAssembly.promising(e.suspended)(make());
					churn();
					const got = await p;
					if (got !== 3 * from + 6) bad.push("suspended: " + got + ", want " + (3 * from + 6));
				}
				globalThis.out = bad.join("; ") || "right";
			})();`)
		if got != "right" {
			t.Error(got)
		}
		if n := h.MemoryStats().MajorGCs - before; n < 500 {
			t.Errorf("%d collections: the calls were not made over them", n)
		}
	})
}

// TestHeapWasmMemoryDropped: a memory whose WebAssembly.Memory is gone grows
// from wasm. Its buffer, if script has it still, is refreshed, and one that
// is gone is not looked for: the memory had kept a reference to the buffer
// no collection knew of.
func TestHeapWasmMemoryDropped(t *testing.T) {
	t.Parallel()
	const src = `(module (import "m" "mem" (memory 1 100))
		(func (export "grow") (result i32) (memory.grow (i32.const 1)))
		(func (export "size") (result i32) (memory.size)))`
	wasmjs.EachTier(t, func(t *testing.T, native bool, mode func(quickjs.Value)) {
		rt := newRuntime(t)
		mod, err := rt.Eval(`globalThis.mod = new WebAssembly.Module(` + watBytes(t, src) + `)`)
		if err != nil {
			t.Fatal(err)
		}
		mode(mod)
		hostaccess.VM(rt).Heap().SetChecks(heap.Checks{Poison: true})
		if _, err := rt.Eval(`
			globalThis.kept = [], globalThis.es = [];
			(() => { for (let i = 0; i < 40; i++) {
				const mem = new WebAssembly.Memory({initial: 1, maximum: 100});
				const b = i % 4 < 2 ? mem.buffer : mem.toResizableBuffer();
				es.push(new WebAssembly.Instance(mod, {m: {mem}}).exports);
				kept.push(i % 2 ? b : null);
			} })();`); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			rt.GC()
		}
		if got := eval(t, rt, `
			let junk; for (let i = 0; i < 20000; i++) junk = {i, a: [i, i]};
			es.forEach(e => { e.grow() });
			globalThis.out = es.map((e, i) => e.size() + ":" + (kept[i] === null ? "" : kept[i].byteLength)).slice(0, 4).join() +
				" " + new Set(es.map((e, i) => i % 4 + ":" + e.size() + ":" + (kept[i] === null ? "" : kept[i].byteLength))).size`); got != "2:,2:0,2:,2:131072 4" {
			t.Errorf("sizes and buffers %s", got)
		}
	})
}

// TestHeapWasmStartFunction: an instance is reached by nothing while its
// start function runs, an import's own function perhaps, and neither are
// what it imports, or a global and a segment made of an imported value.
func TestHeapWasmStartFunction(t *testing.T) {
	t.Parallel()
	const src = `(module
		(import "m" "start" (func $start))
		(import "m" "v" (global $v externref))
		(import "m" "num" (func $num (param externref) (result i32)))
		(global $own externref (global.get $v))
		(table 3 externref)
		(elem $seg externref (item (global.get $v)))
		(start $start)
		(func (export "sum") (result i32)
			(table.init $seg (i32.const 1) (i32.const 0) (i32.const 1))
			(i32.add (call $num (global.get $own)) (call $num (table.get (i32.const 1))))))`
	wasmjs.EachTier(t, func(t *testing.T, native bool, mode func(quickjs.Value)) {
		rt := newRuntime(t)
		mod, err := rt.Eval(`globalThis.mod = new WebAssembly.Module(` + watBytes(t, src) + `)`)
		if err != nil {
			t.Fatal(err)
		}
		mode(mod)
		hostaccess.VM(rt).Heap().SetChecks(heap.Checks{Stress: heap.StressMajor, Every: 1, Poison: true})
		if got := eval(t, rt, `
			let pad;
			const churn = () => { for (let i = 0; i < 5; i++) pad = {i, s: "s" + i} };
			const make = k => new WebAssembly.Instance(mod, {m: {get start() { churn(); return () => churn() }, get v() { churn(); return {n: k} }, get num() { churn(); return o => { churn(); return o.n } }}});
			const sums = [];
			for (let k = 1; k < 20; k++) { const inst = make(k); churn(); sums.push(inst.exports.sum() - 2 * k) }
			globalThis.out = new Set(sums).size + ":" + sums[0]`); got != "1:0" {
			t.Errorf("sums off by %s", got)
		}
	})
}

// TestHeapWasmInstanceOfAFrame: an instance whose function runs, called
// through a table that no longer has it, is reached by its frame alone.
func TestHeapWasmInstanceOfAFrame(t *testing.T) {
	t.Parallel()
	const src = `(module
		(import "m" "drop" (func $drop (result i32)))
		(import "m" "num" (func $num (param externref) (result i32)))
		(import "m" "t" (table 1 funcref))
		(global $g (export "g") (mut externref) (ref.null extern))
		(func (export "run") (result i32)
			(i32.add (call $drop) (call $num (global.get $g))))
		(func (export "call") (result i32) (call_indirect (result i32) (i32.const 0))))`
	wasmjs.EachTier(t, func(t *testing.T, native bool, mode func(quickjs.Value)) {
		rt := newRuntime(t)
		mod, err := rt.Eval(`globalThis.mod = new WebAssembly.Module(` + watBytes(t, src) + `)`)
		if err != nil {
			t.Fatal(err)
		}
		mode(mod)
		hostaccess.VM(rt).Heap().SetChecks(heap.Checks{Stress: heap.StressMajor, Every: 1, Poison: true})
		if got := eval(t, rt, `
			let pad;
			const churn = () => { for (let i = 0; i < 5; i++) pad = {i, s: "s" + i} };
			const t = new WebAssembly.Table({element: "anyfunc", initial: 1});
			const make = drop => new WebAssembly.Instance(mod, {m: {t, drop, num(o) { churn(); return o.n }}}).exports;
			const caller = make(() => 0), wrong = [];
			for (let k = 1; k < 20; k++) {
				(() => { const e = make(() => { t.set(0, null); churn(); return 0 }); e.g.value = {n: k}; t.set(0, e.run) })();
				churn();
				const got = caller.call();
				if (got !== k) wrong.push(k + ": " + got);
			}
			globalThis.out = wrong.join() || "right"`); got != "right" {
			t.Error(got)
		}
	})
}

// TestHeapWasmSuspendingFunction: an import calls its function when the
// WebAssembly.Suspending it was given as, which nothing else has, is long
// collected, and the function is what the instance alone holds.
func TestHeapWasmSuspendingFunction(t *testing.T) {
	t.Parallel()
	const src = `(module
		(import "m" "wait" (func $wait (param i32) (result i32)))
		(func (export "run") (param i32) (result i32) (i32.add (call $wait (local.get 0)) (i32.const 1))))`
	wasmjs.EachTier(t, func(t *testing.T, native bool, mode func(quickjs.Value)) {
		rt := newRuntime(t)
		mod, err := rt.Eval(`globalThis.mod = new WebAssembly.Module(` + watBytes(t, src) + `)`)
		if err != nil {
			t.Fatal(err)
		}
		mode(mod)
		hostaccess.VM(rt).Heap().SetChecks(heap.Checks{Poison: true})
		if _, err := rt.Eval(`
			globalThis.es = [], globalThis.refs = [];
			(() => { for (let i = 0; i < 40; i++) {
				const own = {n: 100 * i}, wait = new WebAssembly.Suspending(async x => { await null; return x + own.n });
				es.push(new WebAssembly.Instance(mod, {m: {wait}}).exports);
				refs.push(new WeakRef(wait));
			} })();`); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			rt.GC()
		}
		if got := eval(t, rt, `
			let junk; for (let i = 0; i < 20000; i++) junk = {i, a: [i, i]};
			const left = refs.filter(r => r.deref() !== undefined).length;
			globalThis.out = "waiting";
			Promise.all(es.map((e, i) => WebAssembly.promising(e.run)(i))).then(a =>
				globalThis.out = (left > 3 ? left + " are alive, " : "") + a.filter((x, i) => x !== 101 * i + 1).length + " wrong",
				e => globalThis.out = String(e))`); got != "0 wrong" {
			t.Error(got)
		}
	})
}
