//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"context"
	"runtime"
	"testing"
)

// holderSetup reads values from the cells of objects that nothing holds
// but a keep cell or another object's cell, and uses them after calls of
// Go and stores that could lose those objects: an exec's array read for
// its [0] or its groups, then more calls whose results could take the
// array's keep cell; o.p[0] and o.p.q read, then o.p written. Each string
// is made at the call, so that a collection frees it with its holder.
const holderSetup = `
function execs(n) {
  var out = [];
  for (var i = 0; i < n; i++) {
    var s = "x" + i + "y".repeat(i);
    out.push(/x(\d+)/.exec(s)[0], /(?<y>y+)$/.exec(s + "y")?.groups.y,
      "a,b".split(/,/).length, /(\d)/.exec(s)[1], s.split(/y/).length);
  }
  return out.join();
}
function elem(o) {
  var x = o.p[0];
  o.p = null;
  return x + "a,b".split(/,/).length + "c,d,e".split(/,/).length;
}
function prop(o) {
  var x = o.p.q;
  o.p = 1;
  return x + "a,b".split(/,/).length + "c,d,e".split(/,/).length;
}
function stores(n) {
  var out = [];
  for (var i = 0; i < n; i++) {
    out.push(elem({p: ["s" + i + "t".repeat(i)]}), prop({p: {q: "u" + i + "v".repeat(i)}}));
  }
  return out.join();
}
`

// A value read from an object's cell is read there again by an exit, so the
// object must stay reachable while the value is used (ssa's Holder): the
// keep cell an exec's array is in stays the array's while its [0] is live,
// and a store over the cell an object was read from keeps the values read
// from that object. With a collection at every call of Go, the code read
// those values' words from freed memory: wrong strings, or a fault at
// 0xdeadbeef under GODEBUG=clobberfree=1.
func TestJITHolderKept(t *testing.T) {
	// Serial: forces collections (runtime.GC at every call of Go), each of
	// every running test's heap.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	calls := 0
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.goCallWork = func() {
			calls++
			runtime.GC()
		}
	})
	stack := Config{StackSize: collectingStack}
	for _, c := range []jitStressConfig{{threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
		jitAgreesForTestIn(t, stack, c, holderSetup, `execs(4)`, `execs(4)`, `execs(4)`, `stores(4)`, `stores(4)`, `stores(4)`)
	}
	if calls == 0 {
		t.Error("no call of Go")
	}
}

// A chain's validity cell guards the slot, whose contents can change
// without breaking the cell. Both an inherited method and a value read
// for a return must see a replacement at the same nonzero offset.
func TestJITHolderLoad(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		name := "idle"
		if marking {
			name = "marking"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			both := jitBothForTest(t, `
				class Parent { first() { return -1 } method() { return 2 } }
				class Child extends Parent {}
				Parent.prototype.value = "old"
				const obj = new Child()
				function read(o) { return o.value }
				function call(o) { return o.method() }
				function run(n) {
					let s = 0
					for (let i = 0; i < n; i++) s += call(obj)
					return read(obj) + s
				}`)
			both.agree(t, "run(2000)", "run(2000)")
			both.script(t, `
				Parent.prototype.method = function () { return 7 }
				Parent.prototype.value = "new"`)
			both.agree(t, "run(2000)", "run(2000)")
			both.script(t, `Object.defineProperty(Parent.prototype, "value", {get() { return "getter" }})`)
			both.agree(t, "run(2000)")
			jitNativeForTest(t, both.jit, "run")
		})
	}
}

const holderTableSetup = `
	class Parent { method() { return 2 } }
	class Child extends Parent {}
	const obj = new Child()
	function work(o, n) {
		let s = 0
		for (let i = 0; i < n; i++) s += o.method()
		return s
	}
`

// A reservation moves the last holder's table without changing any
// prototype's layout. Code depending on a cell further down the chain
// must stop using the old address even if the method stays in its slot.
func TestJITHolderTable(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	both := jitBothForTest(t, holderTableSetup)
	both.agree(t, "work(obj, 2000)", "work(obj, 2000)")
	r := both.jit
	v, err := r.Run(compileForTest(t, "Parent.prototype"))
	if err != nil || !v.IsObject() {
		t.Fatalf("Parent.prototype: %v, %v", v, err)
	}
	p := v.Object()
	e := jitRegEntryForTest(r, "work")
	if e == nil || e.code == nil || e.invalid || len(e.code.Cells()) == 0 {
		t.Fatal("work has no valid code depending on the prototype chain")
	}
	s, old := r.objShape(p), r.head(p).Vals
	r.reserveProps(p, int(r.objValc(p))+16)
	if r.head(p).Vals == old || r.objShape(p) != s {
		t.Fatal("expected a new table at the same layout")
	}
	if !e.invalid {
		t.Fatal("the reservation left work's code valid")
	}
	both.script(t, "Parent.prototype.method = function () { return 7 }")
	both.agree(t, "work(obj, 2000)", "work(obj, 2000)")
}

// The worker can finish after a reservation moved the table its snapshot
// saw. Warm the cache without installing code, so the move breaks only
// the snapshot's cell and no earlier code's deoptimization drops the job.
func TestJITBackgroundHolderTable(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitBackgroundForTest(t, 0)
	r.jitState().unavailable = true
	v, err := r.Run(compileForTest(t, holderTableSetup+"work(obj, 100); Parent.prototype"))
	if err != nil || !v.IsObject() {
		t.Fatalf("Parent.prototype: %v, %v", v, err)
	}
	r.jitState().unavailable = false
	p := v.Object()
	j := jitRegJobForTest(t, r, jitGlobalClosureForTest(r, "work"))
	r.reserveProps(p, int(r.objValc(p))+16)
	refused := r.jit.depRefused
	r.jitRegSubmit(j)
	if r.jit.depRefused != refused+1 || !j.e.invalid {
		t.Fatalf("old table: %d dependencies refused, invalid %v, discarded %d, miss %v, refusal %q",
			r.jit.depRefused-refused, j.e.invalid, r.jit.bgDiscarded, j.missed, j.e.refusal)
	}
	jitCallForTest(t, r, "Parent.prototype.method = function () { return 7 }; work(obj, 100)", 700)
}

// A prototype of methods, large enough that a write cannot go through
// compiled code's scan. The first instance gives it a layout of its own.
const holderMethodPrototype = `
	function C() { this.x = 1 }
	var initial = function () { return 2 }
	C.prototype.method = initial
	C.prototype.extra0 = initial
	C.prototype.extra1 = initial
	C.prototype.extra2 = initial
	C.prototype.extra3 = initial
	C.prototype.extra4 = initial
	C.prototype.extra5 = initial
	C.prototype.extra6 = initial
	C.prototype.extra7 = initial
	C.prototype.extra8 = initial
	function create() { return new C() }
	var obj = create()
`

const holderMethodSetup = holderMethodPrototype + holderMethodWork

const holderMethodWork = `
	function work(o, n) {
		var sum = 0
		for (var i = 0; i < n; ++i) sum += o.method()
		return sum
	}
`

func TestJITHolderMethod(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, write string }{
		{"named", "C.prototype.method = next"},
		{"keyed", "C.prototype[key] = next"},
		{"define", "Object.defineProperty(C.prototype, key, {value: next})"},
		{"reflect", "Reflect.set(C.prototype, key, next)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			both := jitBothForTest(t, holderMethodSetup)
			r := both.jit
			both.agree(t, "work(obj, 2000)", "work(obj, 2000)")
			v, err := r.Run(compileForTest(t, "C.prototype"))
			if err != nil || !v.IsObject() || !r.objShape(v.Object()).pristine {
				t.Fatalf("method table not protected: %v, %v", v, err)
			}
			e := jitRegEntryForTest(r, "work")
			if e == nil || e.code == nil || e.invalid || len(e.code.Cells()) == 0 {
				t.Fatal("work has no code depending on the method's chain")
			}
			both.script(t, "var key = 'method', next = function () { return 7 }; "+tc.write)
			if !e.invalid || r.objShape(v.Object()).pristine {
				t.Fatal("overwrite left the old method protected")
			}
			jitCallForTest(t, r, "work(obj, 2000)", 14000)
			both.agree(t, "work(obj, 2000)", "(obj.method = function () { return 9 }, work(obj, 2000))")
		})
	}
}

// A worker that took the previous method must not install its code even
// though overwriting the method changed neither the table nor the layout.
func TestJITBackgroundHolderMethod(t *testing.T) {
	t.Parallel()
	r := jitBackgroundForTest(t, 0)
	r.jitState().unavailable = true
	v, err := r.Run(compileForTest(t, holderMethodSetup+"work(obj, 100); C.prototype"))
	if err != nil || !v.IsObject() || !r.objShape(v.Object()).pristine {
		t.Fatalf("method table not protected: %v, %v", v, err)
	}
	r.jitState().unavailable = false
	j := jitRegJobForTest(t, r, jitGlobalClosureForTest(r, "work"))
	jitCallForTest(t, r, "C.prototype.method = function () { return 7 }; 1", 1)
	refused := r.jit.depRefused
	r.jitRegSubmit(j)
	if r.jit.depRefused != refused+1 || !j.e.invalid {
		t.Fatal("compiled code for the old method was not refused")
	}
	jitCallForTest(t, r, "work(obj, 100)", 700)
}

// A write in the running code or one of its callees must leave the code
// before the next method call, including while the collector marks.
func TestJITHolderMethodActive(t *testing.T) {
	t.Parallel()
	testChainCells(t, holderMethodPrototype+`
		function brk(i, at) { if (i === at) { MUT } }
		function work(n, at) {
			var s = 0
			for (var i = 0; i < n; ++i) {
				WAY
				s += obj.method()
			}
			return s
		}
	`, []chainCellsMut{{name: "method", mut: "C.prototype.method = function () { return 7 }; "}})
}

// Only one receiver gets its method from the protected prototype. The
// other has its own slot at a different offset. Each path must keep the
// selected word through the argument call, even if it replaces the method.
func TestJITHolderMethodCases(t *testing.T) {
	t.Parallel()
	for _, marking := range []bool{false, true} {
		name := "idle"
		if marking {
			name = "marking"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			both := jitBothForTest(t, holderMethodPrototype+`
				var own = {a: 0, b: 1, c: 2, method: initial}
				function replace(o, change) {
					if (change) o.method = function () { return 7 }
				}
				function work(n, at) {
					var sum = 0
					for (var i = 0; i < n; ++i) {
						var o = (i & 1) ? own : obj
						sum += o.method(replace((i & 1) ? own : C.prototype, i === at))
					}
					return sum
				}
			`)
			both.agree(t, "work(2000, -1)", "work(2000, -1)")
			jitNativeForTest(t, both.jit, "work")
			// The call in progress still returns 2. The next call on
			// the same receiver sees the replacement.
			jitCallForTest(t, both.jit, "work(6, 1)", 22)
			jitCallForTest(t, both.jit, "work(6, 0)", 37)
		})
	}
}

// A guard that reads the shape through the receiver's register
// must still find the receiver itself in an own-property case.
func TestJITHolderReceiver(t *testing.T) {
	t.Parallel()
	jitMarkingForTest(t)
	both := jitBothForTest(t, `
		const proto = {x: 5}, a = Object.create(proto), b = {y: 1, x: 7}
		function work(n) {
			let sum = 0
			for (let i = 0; i < n; i++) sum += (i & 1 ? a : b).x
			return sum
		}
	`)
	both.agree(t, "work(2000)", "work(2000)")
	jitNativeForTest(t, both.jit, "work")
	jitCallForTest(t, both.jit, "work(6)", 36)
	jitCallForTest(t, both.jit, "b.x = 9; work(6)", 42)
	jitCallForTest(t, both.jit, "a.x = 11; work(6)", 60)
	jitCallForTest(t, both.jit, "delete a.x; proto.x = 13; work(6)", 66)
}

// Both cases have a prototype table, with the method at different
// offsets. Each chain must protect the slot its case selected.
func TestJITHolderMethodTables(t *testing.T) {
	t.Parallel()
	for _, marking := range []bool{false, true} {
		name := "idle"
		if marking {
			name = "marking"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			both := jitBothForTest(t, holderMethodPrototype+`
				function D() { this.y = 1 }
				for (var i = 0; i < 9; ++i) D.prototype["extra" + i] = initial
				D.prototype.method = function () { return 5 }
				var other = new D()
				function work(n) {
					var sum = 0
					for (var i = 0; i < n; ++i)
						sum += ((i & 1) ? other : obj).method()
					return sum
				}
			`)
			both.agree(t, "work(2000)", "work(2000)")
			jitNativeForTest(t, both.jit, "work")
			jitCallForTest(t, both.jit, "work(6)", 21)
			jitCallForTest(t, both.jit, "D.prototype.method = function () { return 7 }; work(6)", 27)
			jitCallForTest(t, both.jit, "C.prototype.method = function () { return 4 }; work(6)", 33)
		})
	}
}

// Each case of a polymorphic method load selects a different
// protected slot. A miss at the last case must not use that slot.
func TestJITHolderSlotChoice(t *testing.T) {
	t.Parallel()
	jitMarkingForTest(t)
	both := jitBothForTest(t, `
		function make(n) {
			function C() { this.x = 0 }
			for (let i = 0; i < n; i++) C.prototype["k" + i] = i
			C.prototype.method = function () { return n }
			return new C()
		}
		const a = [make(8), make(9), make(10), make(11)]
		function work(n) {
			let sum = 0
			for (let i = 0; i < n; i++) sum += a[i & 3].method()
			return sum
		}
	`)
	both.agree(t, "work(2000)", "work(2000)")
	jitNativeForTest(t, both.jit, "work")
	// Check each prefix. Swapping two slots preserves the full sum.
	jitCallForTest(t, both.jit, "work(1)", 8)
	jitCallForTest(t, both.jit, "work(2)", 17)
	jitCallForTest(t, both.jit, "work(3)", 27)
	jitCallForTest(t, both.jit, "work(4)", 38)
	jitCallForTest(t, both.jit, "a[3] = make(17); work(4)", 44)
	jitCallForTest(t, both.jit, "Object.getPrototypeOf(a[1]).method = () => 7; work(4)", 42)
}

// The old method has no other slot once the argument overwrites it.
// The call under way must see the old word even if it leaves native code.
func TestJITHolderMethodArgument(t *testing.T) {
	t.Parallel()
	for _, marking := range []bool{false, true} {
		name := "idle"
		if marking {
			name = "marking"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			both := jitBothForTest(t, holderMethodPrototype+`
				function E() { this.x = 3 }
				for (var j = 0; j < 9; ++j) E.prototype["extra" + j] = initial
				E.prototype.method = function (x) { return this.x + x }
				var e = new E()
				function arg(change) {
					if (change) E.prototype.method = function (x) { return 10 + x }
					return 2
				}
				function work(n, at) {
					var sum = 0
					for (var i = 0; i < n; ++i) sum += e.method(arg(i === at))
					return sum
				}
			`)
			both.agree(t, "work(2000, -1)", "work(2000, -1)")
			jitNativeForTest(t, both.jit, "work")
			jitCallForTest(t, both.jit, "work(6, 2)", 51)
			jitCallForTest(t, both.jit, "work(6, -1)", 72)
		})
	}
}

// The protected method must still be the one the call read when a
// guard inside it exits. A later call must see the changed method.
func TestJITHolderMethodExit(t *testing.T) {
	t.Parallel()
	jitMarkingForTest(t)
	r, run := jitTierRuntimeForTest(t, 8, `
		function D() { this.x = 1 }
		function initial(n) { return this.x + n }
		D.prototype.method = initial
		for (var i = 0; i < 9; ++i) D.prototype["extra" + i] = initial
		var obj = new D()
		function use(o, n) { return o.method(n) }
	`)
	r.SetJITBackground(false)
	for range 40 {
		run("use(obj, 2)")
	}
	e := jitRegEntryForTest(r, "use")
	if e == nil || e.code == nil || e.frameOnly || e.inlined == 0 || len(e.code.Cells()) == 0 {
		t.Fatal("use did not inline the protected method")
	}
	v, err := r.Run(compileForTest(t, "D.prototype"))
	if err != nil || !v.IsObject() || !r.objShape(v.Object()).pristine {
		t.Fatalf("method table not protected: %v, %v", v, err)
	}
	before := e.code
	jitCallForTest(t, r, `use(obj, { valueOf() {
		D.prototype.method = function () { return 97 }
		return 41
	} })`, 42)
	if !e.invalid && before == e.code {
		t.Fatal("prototype write left the old method protected")
	}
	jitCallForTest(t, r, "use(obj, 2)", 97)
}

// A megamorphic write can find the slot by scanning a small table.
// It must leave the first overwrite to Go even if it has never seen
// the prototype before. The method read depends on that overwrite.
func TestJITSmallMethodScan(t *testing.T) {
	t.Parallel()
	jitMarkingForTest(t)
	both := jitBothForTest(t, holderTableSetup+`
		const others = Array.from({length: 12}, (_, i) =>
			({["p" + i]: i, method: null}))
		function write(n, o) {
			for (let i = 0; i < n; i++) {
				let target = i + 1 === n ? o : others[i % others.length]
				target.method = replacement
			}
			return n
		}
		function replacement() { return 7 }
	`)
	both.agree(t, "work(obj, 2000)", "write(2000, others[0])", "write(2000, others[1])")
	r := both.jit
	e := jitNativeForTest(t, r, "work")
	jitNativeForTest(t, r, "write")
	p, err := r.Run(compileForTest(t, "Parent.prototype"))
	if err != nil || !p.IsObject() || !r.objShape(p.Object()).pristine {
		t.Fatalf("small method table not protected: %v, %v", p, err)
	}
	jitCallForTest(t, r, "write(100, Parent.prototype)", 100)
	if !e.invalid || r.objShape(p.Object()).pristine {
		t.Fatal("the first overwrite left the method protected")
	}
	jitCallForTest(t, r, "work(obj, 100)", 700)
}

// A store to a layout checked before a call of Go that runs no script
// compares nothing after it. Such a call may be the first to take the
// object as a prototype, and Go would not hear of the store: the object's
// methods stay without protection.
func TestJITMethodStoreAfterGo(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, between string }{
		{"has", "sum += k in o ? 2 : 1"},
		{"poll", "sum += 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := jitRuntimeForTest(t, Config{JIT: true})
			if _, err := r.Run(compileForTest(t, `
				const first = function () { return 1 }, second = function () { return 2 }
				const keys = Array.from({length: 40}, (_, i) => "k" + i)
				function made() { return {method: first, other: first} }
				function on(p) { const o = {}; Object.setPrototypeOf(o, p); return o }
				function work(p, o, n, k) {
					let sum = 0
					p.method = first
					for (let i = 0; i < n; i++) {
						`+tc.between+`
						p.method = second
					}
					return sum
				}
				for (let i = 0; i < 400; i++) {
					const o = {method: 1}
					o[keys[i % 40]] = i
					work(made(), o, 20, "method")
				}
				let p = made(), o = on(p)`)); err != nil {
				t.Fatal(err)
			}
			jitNativeForTest(t, r, "work")
			v, err := r.Run(compileForTest(t, "p"))
			if err != nil || !v.IsObject() {
				t.Fatalf("p: %v, %v", v, err)
			}
			p := v.Object()
			was := r.objShape(p)
			if was.unique {
				t.Fatal("the object has a layout of its own before it is a prototype's")
			}
			n := "3"
			if tc.name == "poll" {
				// As a compile asked for at the poll takes it.
				n = "1e6"
				done := make(chan struct{})
				close(done)
				r.SetContext(askedContext{context.Background(), done, func() {
					if r.objShape(p) == was && r.jit.layoutsHeld {
						r.optimizeAsPrototype(p)
						r.ensureProtoShape(p)
					}
				}})
			}
			code := jitRegEntryForTest(r, "work").code
			if _, err := r.Run(compileForTest(t, "work(p, o, "+n+`, "method")`)); err != nil {
				t.Fatal(err)
			}
			if e := jitRegEntryForTest(r, "work"); e.code != code || e.invalid {
				t.Fatal("the code was left for another")
			}
			s := r.objShape(p)
			if s == was || !s.unique {
				t.Fatal("no call of Go gave the prototype a layout of its own")
			}
			if s.pristine {
				t.Fatal("the methods are protected, and were written without a word to Go")
			}
			jitCallForTest(t, r, "o.method()", 2)
		})
	}
}

// A computed key's read remembers what it finds up the chain, and may be a
// call of native code's that goes by layouts it has checked: it protects no
// prototype, and leaves what held them as it was. A name's read, which no
// such call makes, protects the same one.
func TestJITKeyedFillProtectsNothing(t *testing.T) {
	t.Parallel()
	r := jitRuntimeForTest(t, Config{JIT: true})
	j := r.jitState() // whether or not anything is compiled
	made := func() (o, p Object) {
		v, err := r.Run(compileForTest(t, `(() => {
			function F() {}
			F.prototype = {method: function () {}, other: function () {}}
			return new F
		})()`))
		if err != nil || !v.IsObject() {
			t.Fatalf("o: %v, %v", v, err)
		}
		return v.Object(), r.objProto(v.Object())
	}
	method, absent := r.atoms.intern("method"), r.atoms.intern("absent")
	for _, key := range []Atom{method, absent} {
		for _, held := range []bool{false, true} {
			o, p := made()
			if s := r.objShape(p); !s.unique || s.seen() || s.pristine {
				t.Fatalf("the prototype's layout: unique %v, seen %v, protected %v", s.unique, s.seen(), s.pristine)
			}
			j.layoutsHeld = held
			_, ok := r.jitKeyedRead(Obj(o), Str(r.newString(r.atoms.name(key))))
			was := j.layoutsHeld
			j.layoutsHeld = false
			if !ok || was != held {
				t.Errorf("%s, held %v: read %v, held after it %v", r.atoms.name(key), held, ok, was)
			}
			if r.objShape(p).pristine {
				t.Errorf("%s, held %v: the prototype is protected", r.atoms.name(key), held)
			}
		}
		o, p := made()
		if r.sharedProp(o, key, true); !r.objShape(p).pristine {
			t.Errorf("%s: a name's read protects the prototype no more, and this test shows nothing", r.atoms.name(key))
		}
	}
}

// Both small prototypes protect their method, but the field the
// methods read has a different offset on each receiver. Replacing
// one method by the other makes the target ambiguous.
func TestJITMethodDispatch(t *testing.T) {
	t.Parallel()
	jitMarkingForTest(t)
	both := jitBothForTest(t, `
		class A {
			constructor() { this.x = 2 }
			read() { return this.x }
		}
		class B {
			constructor() { this.y = 77; this.x = 3 }
			read() { return this.x + 1 }
		}
		const a = new A(), b = new B()
		function work(n) {
			let sum = 0
			for (let i = 0; i < n; i++)
				sum += (i & 1 ? a : b).read()
			return sum
		}
	`)
	both.agree(t, "work(2000)", "work(2000)")
	r := both.jit
	e := jitNativeForTest(t, r, "work")
	jitCallForTest(t, r, "work(100)", 300)
	for _, name := range []string{"A.prototype", "B.prototype"} {
		p, err := r.Run(compileForTest(t, name))
		if err != nil || !p.IsObject() || !r.objShape(p.Object()).pristine {
			t.Fatalf("%s not protected: %v, %v", name, p, err)
		}
	}
	jitCallForTest(t, r, "B.prototype.read = A.prototype.read; 1", 1)
	if !e.invalid {
		t.Fatal("replacing the method left the dispatch valid")
	}
	jitCallForTest(t, r, "work(100)", 250)
	jitCallForTest(t, r, "work(2000)", 5000)
}

// The guard, numeric update, write barrier and paired return all use
// the same receiver. Growing the object must still miss the guard.
func TestJITReceiverSlots(t *testing.T) {
	t.Parallel()
	jitMarkingForTest(t)
	both := jitBothForTest(t, `
		const a = {n: 1, step: 2, next: null}, b = {n: 7}
		function update(n, o, x) {
			for (let i = 0; i < n; i++) {
				o.n += o.step
				o.next = x
			}
			return o.next
		}
	`)
	both.agree(t, "update(2000, a, b).n")
	jitNativeForTest(t, both.jit, "update")
	jitCallForTest(t, both.jit, "update(1, a, b).n + a.n", 4010)
	jitCallForTest(t, both.jit, "a.more = 1; update(1, a, {n: 11}).n + a.n", 4016)
}

// The same store updates an existing slot and adds it to a fresh
// object. The transition needs the receiver's Ref even when a read
// just used the address of the object.
func TestJITReceiverTransition(t *testing.T) {
	t.Parallel()
	jitMarkingForTest(t)
	both := jitBothForTest(t, `
		const old = {n: 5, added: null}, x = {n: 7}
		function work(n) {
			let sum = 0
			for (let i = 0; i < n; i++) {
				let o = i & 1 ? old : {n: 3}
				let a = o.n
				o.added = x
				sum += a + o.added.n
			}
			return sum
		}
	`)
	both.agree(t, "work(2000)", "work(2000)")
	jitNativeForTest(t, both.jit, "work")
	jitCallForTest(t, both.jit, "work(6)", 66)
	jitCallForTest(t, both.jit, "delete old.added; work(6)", 66)
}
