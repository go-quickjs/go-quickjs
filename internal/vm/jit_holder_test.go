//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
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

const holderMethodSetup = holderMethodPrototype + `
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
