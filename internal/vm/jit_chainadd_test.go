//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// chainAddSetup makes, for sup superclasses, a class whose topmost
// constructor adds x and y to the object, and what the tests ask of it: as
// constructors calling theirs through call, or as classes.
func chainAddSetup(sup int, class bool) string {
	var b strings.Builder
	b.WriteString("'use strict'\n")
	if class {
		b.WriteString("class T0 { constructor(v) { this.x = v; this.y = v + 1 } }\n")
	} else {
		b.WriteString("function T0(v) { this.x = v; this.y = v + 1 }\n")
	}
	for i := 1; i <= sup; i++ {
		if class {
			fmt.Fprintf(&b, "class T%d extends T%d { constructor(v) { super(v) } }\n", i, i-1)
		} else {
			fmt.Fprintf(&b, "function T%d(v) { T%d.call(this, v) }\nT%d.prototype = Object.create(T%d.prototype)\n", i, i-1, i, i-1)
		}
	}
	fmt.Fprintf(&b, "const Top = T0.prototype, C = T%d\n", sup)
	b.WriteString(`
		class Bare {} Object.setPrototypeOf(Bare.prototype, C.prototype)
		let set = 0, at = -1, out = ''
		function add(o, v) { for (let i = 0; i < 2; i++) v += i; o.x = v; return o }
		function adds(n) { let s = 0; for (let i = 0; i < n; i++) s += add(new Bare(), i).x; return s }
		function make(n) {
			const got = new Set()
			set = 0
			for (let i = 0; i < n; i++) {
				if (i === at) Object.defineProperty(Top, 'y', { set(v) { set += v }, configurable: true })
				try { const o = new C(i); got.add(Object.keys(o).join('') + (o.x - i) + ((o.y ?? 0) - i > 0)) } catch (e) { got.add(e.constructor.name) }
			}
			return [...got].join('/') + ' ' + set
		}`)
	return b.String()
}

// A write that adds one property past a prototype chain longer than a
// site's cache holds, which the interpreter remembers by the chain's
// validity cell (fillChainStore), is compiled for that addition alone, as
// one past two prototypes is: not megamorphic, with the search of the
// object's table and the megamorphic cache behind it, for the chain's
// length. The native code neither leaves nor deoptimizes there.
func TestJITChainAdditionIsNotMegamorphic(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for sup := range 4 {
		both := jitBothForTest(t, chainAddSetup(sup, true))
		r := both.jit
		for range 6 {
			both.agree(t, `adds(2000)`)
		}
		// add's own code, compiled at the call, asked what its site knows:
		// adds inlines it. Its loop keeps it from being a leaf.
		o, err := r.Run(compileForTest(t, `new Bare()`))
		if err != nil {
			t.Fatal(err)
		}
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern("add"))
		if res := r.RegNativeCall(fn, []Value{o, Float(1)}, false); res.Skipped != "" {
			t.Fatal(res.Skipped)
		}
		site := regLearnSite(t, r, "add", ir.PropertyWrite)
		if site.Add == nil || site.Megamorphic || len(site.Adds) != 0 {
			t.Errorf("%d superclasses: the site has addition %v, %d more, megamorphic %v", sup, site.Add != nil, len(site.Adds), site.Megamorphic)
		}
		e := jitNativeForTest(t, r, "adds")
		stats := e.ssaStats
		both.agree(t, `adds(2000)`)
		if e.ssaStats.entries == stats.entries || e.ssaStats.hosts != stats.hosts || e.ssaStats.guards != stats.guards {
			t.Errorf("%d superclasses: %d entries, %d exits, %d guards failed", sup, e.ssaStats.entries-stats.entries, e.ssaStats.hosts-stats.hosts, e.ssaStats.guards-stats.guards)
		}
	}
}

// Code compiled for such an addition depends on the chain's cell, which any
// change of the chain breaks: a setter or a read-only property of the name
// put on any prototype, Object.prototype included, before the code runs or
// in the middle of its loop; a prototype replaced; a Proxy on the chain.
// Each write is then what the interpreter makes it, and the addition again
// once the chain is as it was. The answers are Node's.
func TestJITChainAdditionFollowsTheChain(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	steps := []struct{ change, want string }{
		{``, "xy0true 0"},
		{`Object.defineProperty(Top, 'x', { set(v) { set++ }, configurable: true })`, "yNaNtrue 1000"},
		{`delete Top.x`, "xy0true 0"},
		{`Object.defineProperty(Object.prototype, 'y', { value: 0, writable: false, configurable: true })`, "TypeError 0"},
		{`delete Object.prototype.y`, "xy0true 0"},
		{`at = 700`, "xy0true/x0false 255150"},
		{`at = -1; delete Top.y`, "xy0true 0"},
		{`Object.setPrototypeOf(Top, { set y(v) { set++ } })`, "x0false 1000"},
		{`Object.setPrototypeOf(Top, new Proxy({}, { set(t, k, v, o) { set++; return Reflect.defineProperty(o, k, { value: v, writable: true, enumerable: true, configurable: true }) } }))`, "xy0true 2000"},
		{`Object.setPrototypeOf(Top, Object.prototype)`, "xy0true 0"},
	}
	for _, class := range []bool{false, true} {
		for sup := 1; sup < 4; sup++ {
			t.Run(fmt.Sprintf("class=%v/%d", class, sup), func(t *testing.T) {
				t.Parallel()
				both := jitBothForTest(t, chainAddSetup(sup, class))
				for range 6 {
					both.agree(t, `make(1000)`)
				}
				jitNativeForTest(t, both.jit, "make")
				for _, s := range steps {
					both.script(t, s.change+"\nout = make(1000)")
					v, err := both.jit.Run(compileForTest(t, `out`))
					if err != nil {
						t.Fatal(err)
					}
					if got := both.jit.strGo(v.String()); got != s.want {
						t.Errorf("after %q: %s, want %s", s.change, got, s.want)
					}
					both.agree(t, `out`, `make(1000)`, `make(1000)`)
				}
			})
		}
	}
}

// A base class's additions, compiled for the layouts they have met, fail a
// guard at the first object of a further subclass, and are compiled again:
// four times (jitPropertyCases), however many subclasses come after, since
// the site is megamorphic then. The count is held after each subclass, whose
// objects are enough for the code to be compiled again before the next
// one's.
func TestJITChainAdditionLayouts(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regNoInline(t)
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	jitDefaultsForTest(r)
	r.SetJITBackground(false)
	if _, err := r.Run(compileForTest(t, `
		function work(x) { let s = 0; for (let i = 0; i < 3; i++) s += x * i; return s }
		class T { constructor(v) { this.a = v; this.b = v + 1; this.c = v + 2; this.w = work(v) } }
		function make(C, n) { let s = 0; for (let i = 0; i < n; i++) { const o = new C(i); s += o.a + o.b + o.c + o.w } return s }`)); err != nil {
		t.Fatal(err)
	}
	for sub := range 32 {
		v, err := r.Run(compileForTest(t, `make(class extends T {}, 4000)`))
		if err != nil {
			t.Fatal(err)
		}
		if v.Number() != 48_000_000 {
			t.Errorf("subclass %d: %v, want 48000000", sub, v.Number())
		}
		guards := ^uint64(0)
		for k, l := range r.jit.regLearned {
			if fn := k.Value(); fn != nil && fn.Name == "T" {
				guards = l.ssaStats.guards
			}
		}
		if want := uint64(min(sub, jitPropertyCases)); guards != want {
			t.Errorf("after subclass %d: %d guards of the base's constructor failed, want %d", sub, guards, want)
		}
	}
}

// A site may know two additions to objects of one layout: along the
// prototype chain it met first, and along the one the prototype was given
// after. The code, which loads an object's layout once for all of a site's
// additions, goes on to the second where the first's chain is no longer the
// object's, and fails no guard there.
func TestJITAdditionsToOneLayout(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	both := jitBothForTest(t, `
		class A {} class B {} class C {}
		const K = [A, B, C]
		function add(o, v) { for (let i = 0; i < 2; i++) v += i; o.x = v; return o }
		function run(k, n) { let s = 0; for (let i = 0; i < n; i++) s += add(new K[k](), i).x; return s }`)
	r := both.jit
	// The first chain is A's no more once its prototype has another: a
	// cycle of Go's, which this process's compiles may bring on, has the
	// next turn collect a small heap, and the site lets its addition go.
	noGoCycles(t, r)
	call := func(k int) {
		t.Helper()
		o, err := r.Run(compileForTest(t, fmt.Sprintf(`new K[%d]()`, k)))
		if err != nil {
			t.Fatal(err)
		}
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern("add"))
		if res := r.RegNativeCall(fn, []Value{o, Float(1)}, false); res.Skipped != "" {
			t.Fatal(res.Skipped)
		}
	}
	for _, src := range []string{`run(0, 2000)`, `run(1, 2000)`, `(Object.setPrototypeOf(A.prototype, Object.create(Object.create({}))), run(0, 2000))`, `run(1, 2000)`, `run(2, 2000)`} {
		both.agree(t, src)
		call(1)
	}
	site := regLearnSite(t, r, "add", ir.PropertyWrite)
	same := 0
	for i, a := range site.Adds {
		for _, b := range site.Adds[i+1:] {
			if a.From == b.From {
				same++
			}
		}
	}
	if same != 1 || site.Megamorphic {
		countFatalf(t, "%d pairs of the site's %d further additions are to one layout, want 1 (megamorphic %v)", same, len(site.Adds), site.Megamorphic)
	}
	e := jitNativeForTest(t, r, "add")
	stats := e.ssaStats
	for range 10 {
		for k := range 3 {
			call(k)
		}
	}
	if e.ssaStats.entries-stats.entries != 30 || e.ssaStats.guards != stats.guards {
		countErrorf(t, "%d entries, want 30; %d guards failed, want 0", e.ssaStats.entries-stats.entries, e.ssaStats.guards-stats.guards)
	}
}

// A write whose site has met more layouts than it is compiled for adds its
// property to an object of a further one by the megamorphic cache's entry,
// looked for before the object's own keys are searched. What the entry does
// not name, or an object is no longer fit for, is made as the interpreter
// makes it: a function or an array with the prototype of the others; an
// object that has the property, writable, read-only or a setter's; one
// closed to new properties; a setter put on a prototype and taken off; a
// table with no room. The answers are Node's.
func TestJITMegamorphicAdditionFirst(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	both := jitBothForTest(t, `
		let set = 0, out
		class Made {}
		function put(o, v) { for (let i = 0; i < 2; i++) v += i; o.x = v; return o }
		function made(k) { const o = new Made(); for (let j = 0; j < k; j++) o['a' + j] = j; return o }
		function warm(n) { let s = 0; for (let i = 0; i < n; i++) for (let k = 11; k >= 0; k--) s += put(made(k), i).x; return s }
		function times(n, make) { let o; for (let i = 0; i < n; i++) o = put(make(), 1); return o }
		function show(o) {
			const d = Object.getOwnPropertyDescriptor(o, 'x')
			return Object.getOwnPropertyNames(o).join() + ' ' + (d && String(d.value) + d.writable + d.enumerable + d.configurable) + ' ' + set
		}`)
	for range 6 {
		both.agree(t, `warm(300)`)
	}
	jitNativeForTest(t, both.jit, "warm")
	fn, _ := both.jit.GetProp(Obj(both.jit.Global()), both.jit.Intern("put"))
	o, err := both.jit.Run(compileForTest(t, `made(6)`))
	if err != nil {
		t.Fatal(err)
	}
	if res := both.jit.RegNativeCall(fn, []Value{o, Float(1)}, false); res.Skipped != "" {
		t.Fatal(res.Skipped)
	}
	if site := regLearnSite(t, both.jit, "put", ir.PropertyWrite); site.Add == nil || site.Shape != 0 || len(site.Cases) != 0 || !site.Megamorphic || site.Add.Slot <= 7 {
		countFatalf(t, "the site has addition %+v, %d cases, megamorphic %v: want additions alone, to objects of more than 6 properties", site.Add, len(site.Cases), site.Megamorphic)
	}
	for _, s := range []struct{ src, want string }{
		{`show(put(made(6), 1))`, "a0,a1,a2,a3,a4,a5,x 2truetruetrue 0"},
		{`show(put(Object.setPrototypeOf(function () { 'use strict' }, Made.prototype), 1))`, "length,name,prototype,x 2truetruetrue 0"},
		{`show(put(Object.setPrototypeOf([7], Made.prototype), 1))`, "0,length,x 2truetruetrue 0"},
		{`show(put(put(made(6), 1), 5))`, "a0,a1,a2,a3,a4,a5,x 6truetruetrue 0"},
		{`show(put(Object.defineProperty(made(6), 'x', { value: 9 }), 5))`, "a0,a1,a2,a3,a4,a5,x 9falsefalsefalse 0"},
		{`show(put(Object.defineProperty(made(6), 'x', { set(v) { set += v } }), 5))`, "a0,a1,a2,a3,a4,a5,x undefinedundefinedfalsefalse 6"},
		{`show(put(Object.preventExtensions(made(6)), 1))`, "a0,a1,a2,a3,a4,a5 undefined 6"},
		{`(Object.defineProperty(Object.prototype, 'x', { set(v) { set += v }, configurable: true }), show(times(2000, () => made(6))))`, "a0,a1,a2,a3,a4,a5 undefined 4006"},
		{`(delete Object.prototype.x, show(times(2000, () => made(6))))`, "a0,a1,a2,a3,a4,a5,x 2truetruetrue 4006"},
		{`show(times(2000, () => Object.setPrototypeOf({ b0: 0, b1: 1, b2: 2, b3: 3 }, Made.prototype)))`, "b0,b1,b2,b3,x 2truetruetrue 4006"},
		{`show(put(made(40), 1)).slice(-30)`, "7,a38,a39,x 2truetruetrue 4006"},
		{`'' + warm(300)`, "541800"},
	} {
		both.script(t, "out = "+s.src)
		for i, r := range []*Runtime{both.want, both.jit} {
			v, err := r.Run(compileForTest(t, `out`))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != s.want {
				t.Errorf("JIT %v: %s: %s, want %s", i == 1, s.src, got, s.want)
			}
		}
	}
}

// The first addition must check extensibility and log the receiver.
// The next still has to grow the property store if the first filled it,
// and keep the reference stored there alive.
func TestJITAdjacentAdditions(t *testing.T) {
	t.Parallel()
	for _, marking := range jitMarkingModes() {
		t.Run(fmt.Sprint(marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			both := jitBothForTest(t, `
				'use strict'
				function fill(a) {
					for (let i = 0; i < a.length; i++) {
						let o = a[i], v = {i}
						o.x = i
						o.y = v
					}
				}
				function objects() { return Array.from({length: 1000}, () => ({})) }
				let a = objects()`)
			for range 6 {
				both.script(t, "fill(objects())")
			}
			jitNativeForTest(t, both.jit, "fill")
			both.jit.heap.CollectMinor()
			both.script(t, "fill(a)")
			both.jit.heap.CollectMinor()
			both.jit.heap.VerifyMinor()
			both.agree(t, "a.reduce((s, o) => s + o.x + o.y.i, 0)")
			both.script(t, "a = objects(); Object.preventExtensions(a[501])")
			both.agree(t, "fill(a)", "a[500].y.i", "Object.keys(a[501])", "Object.keys(a[502])")
		})
	}
}

// TestJITPairReceiver changes the constructor's prototype and then the
// constructor itself after enough allocations to refill its pool.
func TestJITPairReceiver(t *testing.T) {
	t.Parallel()
	for _, marking := range jitMarkingModes() {
		t.Run(fmt.Sprint(marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			both := jitBothForTest(t, `
		function Pair(x, y) { this.x = x; this.y = y }
		Pair.prototype.k = 1
		let make = Pair
		function pairs(n) {
			let p = null
			for (let i = 0; i < n; i++) p = new make(i, p)
			return p
		}
		function sum(p) {
			let n = 0
			for (; p; p = p.y) n += p.x + p.k
			return n
		}
	`)
			for range 6 {
				both.script(t, "pairs(1000)")
			}
			jitNativeForTest(t, both.jit, "pairs")
			both.script(t, "let before = pairs(300); Pair.prototype = {k: 2}")
			both.jit.heap.CollectMinor()
			both.agree(t, "sum(before)", "sum(pairs(300))")
			both.script(t, "make = function Other(x,y) { this.x = -x; this.y = y }; make.prototype.k = 3")
			both.agree(t, "sum(pairs(300))", "sum(before)")
			both.script(t, "make = 17")
			both.agree(t, "pairs(1)")
		})
	}
}

// The first of two additions may find no room, which Go makes: it logs
// the old object as it stores the layout, so that the second, made by the
// code, stores a young reference in an object the collector knows of.
func TestJITAdjacentAdditionsFirstByGo(t *testing.T) {
	t.Parallel()
	for _, marking := range jitMarkingModes() {
		t.Run(fmt.Sprint(marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			// The old objects whose first addition the code had Go make.
			byGo := 0
			var r *Runtime
			var x uint64
			var old Object
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.goCallWork = func() {
					if old == 0 {
						return
					}
					for _, ctx := range r.jit.ssaCtxs {
						if ctx != nil && ssa.GoOp(ctx.GoOp&0xff) == ssa.GoAddProp && ctx.GoOp>>abi.GoOpIndexShift == x && r.jitGoHeldObj(ctx, 0) == old {
							byGo++
							return
						}
					}
				}
			})
			for n := range 9 {
				both := jitBothForTest(t, fmt.Sprintf(`
					'use strict'
					function fill(a) {
						for (let i = 0; i < a.length; i++) {
							let o = a[i], v = {i}
							o.x = i
							o.y = v
						}
					}
					function objects() {
						return Array.from({length: 300}, () => {
							const o = {}
							for (let i = 0; i < %d; i++) o['p' + i] = i
							return o
						})
					}
					let a = objects()`, n))
				r, old = both.jit, 0
				for range 12 {
					both.script(t, "fill(objects())")
				}
				jitNativeForTest(t, r, "fill")
				x = uint64(r.Intern("x")) // held by fill's code, and by nobody before it is compiled
				r.heap.CollectMinor()
				r.heap.CollectMinor()
				v, err := r.Run(compileForTest(t, "a[150]"))
				if err != nil || !v.IsObject() {
					t.Fatalf("a[150]: %v, %v", v, err)
				}
				old = v.Object()
				both.script(t, "fill(a)")
				old = 0
				r.heap.CollectMinor()
				r.heap.VerifyMinor()
				both.agree(t, "a.reduce((s, o) => s + o.x + o.y.i, 0)")
			}
			if byGo == 0 {
				t.Fatal("Go made no first addition")
			}
		})
	}
}
