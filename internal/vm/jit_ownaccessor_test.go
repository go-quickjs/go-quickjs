//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// TestJITOwnAccessors checks that own accessors (such as CommonJS / ES module
// namespace getters defined with Object.defineProperty on an exports object)
// and method-read accessors (get_method_w) are compiled natively and inlined
// without calling Go once warm, while per-object distinct own getters settle
// to megamorphic Go calls without thrashing, and reconfigured or shadowed own
// accessors preserve exact interpreter semantics.
func TestJITOwnAccessors(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		const inner = { val: 7, bias: 3 }
		const targetFn = function(x) { return x * 2 + this.bias }
		const ns = { bias: 5 }
		Object.defineProperty(ns, "VAL", {
			enumerable: true,
			configurable: true,
			get() { return inner.val },
		})
		Object.defineProperty(ns, "fn", {
			enumerable: true,
			configurable: true,
			get() { return targetFn },
		})
		const box = { _v: 0 }
		Object.defineProperty(box, "v", {
			enumerable: true,
			configurable: true,
			get() { return this._v },
			set(x) { this._v = x * 3 },
		})
		const shapeBox = { _v: 0 }
		Object.defineProperty(shapeBox, "s", {
			enumerable: true,
			configurable: true,
			set(x) { this._v = x; if (x === 50) this.extra = 1 },
		})
		class ProtoMeth {
			constructor(b) { this.bias = b }
			get run() { return targetFn }
		}
		const pm = new ProtoMeth(11)

		function readOwnProp(o, n) {
			let s = 0
			for (let i = 0; i < n; i++) s += o.VAL
			return s
		}
		function callOwnMethod(o, n) {
			let s = 0
			for (let i = 0; i < n; i++) s += o.fn(i & 7)
			return s
		}
		function callProtoMethod(o, n) {
			let s = 0
			for (let i = 0; i < n; i++) s += o.run(i & 7)
			return s
		}
		function writeOwnSetter(o, n) {
			for (let i = 0; i < n; i++) o.v = i
			return o.v
		}
		function writeShapeSetter(o, n) {
			for (let i = 0; i < n; i++) o.s = i
			return o._v + (o.extra || 0)
		}
		function helperOwn(o) { return o.VAL + 1 }
		function callerInlined(o, n) {
			let s = 0
			for (let i = 0; i < n; i++) s += helperOwn(o)
			return s
		}
		function deepCheck(o, x) { return o.fn(x) }
		function d4(o, x) { return deepCheck(o, x) }
		function d3(o, x) { return d4(o, x) }
		function d2(o, x) { return d3(o, x) }
		function d1(o, x) { return d2(o, x) }
		function callerDeepInlined(o, n) {
			let s = 0
			for (let i = 0; i < n; i++) s += d1(o, i & 7)
			return s
		}
		function callDeepCheckDirect(o, n) {
			let s = 0
			for (let i = 0; i < n; i++) s += deepCheck(o, i & 7)
			return s
		}
		function mkDistinct(k) {
			return { get x() { return k } }
		}
		const distinct = []
		for (let i = 0; i < 16; i++) distinct.push(mkDistinct(i + 1))
		function readDistinct(n) {
			let s = 0
			for (let i = 0; i < n; i++) s += distinct[i & 15].x
			return s
		}
		// A getter that throws at its 300th call, one that reads the same
		// site again from inside it, one whose value turns from a number to
		// a string, and a setter that throws.
		const thrower = { n: 0 }
		Object.defineProperty(thrower, "VAL", {
			configurable: true,
			get() { if (++this.n === 300) throw new RangeError("getter " + this.n); return 1 },
		})
		const reenter = { inside: false }
		Object.defineProperty(reenter, "VAL", {
			configurable: true,
			get() {
				if (this.inside) return 1
				this.inside = true
				try { return readOwnProp(this, 2) + 1 } finally { this.inside = false }
			},
		})
		const turns = { n: 0 }
		Object.defineProperty(turns, "VAL", {
			configurable: true,
			get() { return ++this.n > 350 ? "s" : 1 },
		})
		const setThrows = { _v: 0 }
		Object.defineProperty(setThrows, "v", {
			configurable: true,
			get() { return this._v },
			set(x) { if (x === 150) throw new TypeError("setter " + x); this._v = x },
		})
		function caught(f) {
			try { return f() } catch (e) { return e.constructor.name + ": " + e.message }
		}
		function rwMixed(o, n) {
			let s = 0
			for (let i = 0; i < n; i++) {
				o.x = o.x + 1
				s += o.x
			}
			return s
		}
		const mixedData = { x: 7 }
		const mixedAcc = { _x: 3, get x() { return this._x }, set x(v) { this._x = v } }
	`
	for _, marking := range []bool{false, true} {
		for _, bg := range []bool{false, true} {
			t.Run(fmt.Sprintf("marking=%v/bg=%v", marking, bg), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				ref := newTestRuntime(t, Config{})
				defer ref.Close()
				if _, err := ref.Run(compileForTest(t, setup)); err != nil {
					t.Fatal(err)
				}
				r := newTestRuntime(t, Config{JIT: true})
				defer r.Close()
				r.SetJITBackground(bg)
				r.SetJITWarmUp(1, 1)
				if _, err := r.Run(compileForTest(t, setup)); err != nil {
					t.Fatal(err)
				}
				check := func(expr string) {
					t.Helper()
					src := "String((" + expr + "))"
					want, err := ref.Run(compileForTest(t, src))
					if err != nil {
						t.Fatalf("ref %s: %v", expr, err)
					}
					got, err := r.Run(compileForTest(t, src))
					if err != nil {
						t.Fatalf("jit %s: %v", expr, err)
					}
					if r.strGo(got.String()) != ref.strGo(want.String()) {
						t.Fatalf("%s: got %s, want %s", expr, r.strGo(got.String()), ref.strGo(want.String()))
					}
				}
				// Warm up and let background compiles settle.
				for range 6 {
					check(`readOwnProp(ns, 400)`)
					check(`callOwnMethod(ns, 400)`)
					check(`callProtoMethod(pm, 400)`)
					check(`writeOwnSetter(box, 200)`)
					check(`writeShapeSetter(shapeBox, 100)`)
					check(`callerInlined(ns, 400)`)
					check(`callerDeepInlined(ns, 200)`)
					check(`callDeepCheckDirect(ns, 400)`)
					check(`readDistinct(400)`)
				}
				// Measure warm steady-state Go calls and host exits for own & method accessors.
				st0 := r.RegNativeStats()
				check(`readOwnProp(ns, 1000)`)
				check(`callOwnMethod(ns, 1000)`)
				check(`callProtoMethod(pm, 1000)`)
				check(`writeOwnSetter(box, 500)`)
				check(`callerInlined(ns, 1000)`)
				check(`callDeepCheckDirect(ns, 1000)`)
				st1 := r.RegNativeStats()
				if !bg {
					if n := st1.GoCallOps["get_prop"] - st0.GoCallOps["get_prop"]; n != 0 {
						t.Errorf("warm own getter made %d get_prop Go calls, want 0", n)
					}
					if n := st1.GoCallOps["get_method_w"] - st0.GoCallOps["get_method_w"]; n != 0 {
						t.Errorf("warm method getter made %d get_method_w Go calls, want 0", n)
					}
					if n := st1.GoCallOps["set_prop"] - st0.GoCallOps["set_prop"]; n != 0 {
						t.Errorf("warm own setter made %d set_prop Go calls, want 0", n)
					}
					if n := st1.HostOps["get_prop"] - st0.HostOps["get_prop"] + st1.HostOps["get_method_w"] - st0.HostOps["get_method_w"] + st1.HostOps["set_prop"] - st0.HostOps["set_prop"]; n != 0 {
						t.Errorf("warm own/method accessors made %d host exits, want 0", n)
					}
				}
				// Distinct per-object own getters must not thrash (no host exits once megamorphic).
				st2 := r.RegNativeStats()
				check(`readDistinct(1000)`)
				st3 := r.RegNativeStats()
				if !bg {
					if n := st3.HostOps["get_prop"] - st2.HostOps["get_prop"]; n != 0 {
						t.Errorf("distinct own getters made %d host exits after settling, want 0", n)
					}
				}
				// Reconfigure own getter to a new getter function, then to a data property.
				reconf := `Object.defineProperty(ns, "VAL", { get() { return 99 } }), readOwnProp(ns, 50)`
				check(reconf)
				toData := `Object.defineProperty(ns, "VAL", { value: 42, writable: true }), readOwnProp(ns, 50)`
				check(toData)
				reconfM := `Object.defineProperty(ns, "fn", { get() { return function(x) { return x + 100 } } }), callOwnMethod(ns, 50)`
				check(reconfM)
				// Deleted, then an accessor again on a fresh shape.
				check(`delete ns.VAL, readOwnProp(ns, 50)`)
				check(`Object.defineProperty(ns, "VAL", { configurable: true, get() { return 3 } }), readOwnProp(ns, 50)`)
				// The prototype's getter replaced by another prototype.
				check(`Object.setPrototypeOf(pm, { get run() { return function(x) { return -x } } }), callProtoMethod(pm, 50)`)
				// A getter that throws, re-enters its own read, or whose value
				// changes type mid-loop; a setter that throws.
				for range 3 {
					check(`caught(() => (thrower.n = 0, readOwnProp(thrower, 400)))`)
					check(`readOwnProp(reenter, 200)`)
					check(`(turns.n = 0, readOwnProp(turns, 400))`)
					check(`caught(() => (setThrows._v = 0, writeOwnSetter(setThrows, 200)))`)
				}
				// Read+write loop alternating between a plain data property and an own
				// accessor: the write promotes its single PropertyCase with empty rest,
				// which must stay monomorphic (not dispatched to holder with Known).
				for range 6 {
					check(`(mixedData.x = 7, rwMixed(mixedData, 40))`)
					check(`(mixedAcc._x = 3, rwMixed(mixedAcc, 40))`)
				}
			})
		}
	}
}

// TestJITAddAccessorCase holds a site's accessor cases to their rules: a
// shape the site has, met again with its cases full, changes nothing; a
// getter's and a setter's case at one site -- a compound assignment's,
// which reads and writes -- are each of their own kind, not two functions
// of one; a second getter of another function is one more the site calls,
// of a shape it has or a new one, once; a shape past the cases makes the
// site megamorphic.
func TestJITAddAccessorCase(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	fns, err := r.Run(compileForTest(t, "globalThis.kept = [{}, {}, {}, {}]"))
	if err != nil {
		t.Fatal(err)
	}
	at := func(i int) Object { return r.objElems(fns.Object())[i].Object() }
	get, set, other, third := at(0), at(1), at(2), at(3)
	shapes := make([]*shape, jitPropertyCases+1)
	for i := range shapes {
		shapes[i] = &shape{}
	}
	var p jitPolySite
	for i := range jitPropertyCases {
		if !r.jitAddAccessorCase(&p, jitAccessorCase{shape: shapes[i], jitAccessorFn: jitAccessorFn{fn: get}}) || p.mega {
			t.Fatalf("getter case %d: not added, or megamorphic", i)
		}
	}
	if r.jitAddAccessorCase(&p, jitAccessorCase{shape: shapes[0], jitAccessorFn: jitAccessorFn{fn: get}}) || p.mega {
		t.Fatalf("a shape the full site has: changed it, megamorphic %v", p.mega)
	}
	if !r.jitAddAccessorCase(&p, jitAccessorCase{shape: shapes[0], jitAccessorFn: jitAccessorFn{fn: set, set: true}}) || p.mega {
		t.Fatalf("the setter's case beside the getter's: not added, or megamorphic")
	}
	if !r.jitAddAccessorCase(&p, jitAccessorCase{shape: shapes[jitPropertyCases], jitAccessorFn: jitAccessorFn{fn: get}}) || !p.mega {
		t.Fatalf("a getter's shape past the cases: not megamorphic")
	}
	var q jitPolySite
	r.jitAddAccessorCase(&q, jitAccessorCase{shape: shapes[0], jitAccessorFn: jitAccessorFn{fn: get}})
	if !r.jitAddAccessorCase(&q, jitAccessorCase{shape: shapes[1], jitAccessorFn: jitAccessorFn{fn: other}}) || q.mega || len(q.accessors) != 2 {
		t.Fatalf("a second getter: not added, or megamorphic")
	}
	if !r.jitAddAccessorCase(&q, jitAccessorCase{shape: shapes[1], jitAccessorFn: jitAccessorFn{fn: third}}) || q.mega || len(q.accessors) != 2 || len(q.accessorFns) != 1 {
		t.Fatalf("a third getter, of a shape the site has: not added, or megamorphic")
	}
	if r.jitAddAccessorCase(&q, jitAccessorCase{shape: shapes[1], jitAccessorFn: jitAccessorFn{fn: other}}) {
		t.Fatalf("a getter the site has: changed it")
	}
}

// TestJITReexportedGetterNotInlinedWhereItLeaves runs a module's re-export of
// a re-export -- each name a getter of the outer exports reading the inner
// exports by its name, whose property is a getter too, as a CommonJS
// bundle's re-exports are -- read as a method at two sites in a loop,
// against the interpreter. The outer getter, inlined, met the inner getter
// at its element read, which Go calls, and left native code there at each
// call until its sites settled; once that read has met a getter
// (keyedGetters) the getter is called, not inlined, Go calling the inner
// getter from it, and the warm loop leaves native code nowhere.
func TestJITReexportedGetterNotInlinedWhereItLeaves(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
		var gen = {}
		for (let i = 0; i < 200; i++) gen["k" + i] = function (x) { return x + i }
		var inner = {}
		Object.keys(gen).forEach(function (key) {
			Object.defineProperty(inner, key, { enumerable: true, get: function () { return gen[key] } })
		})
		var outer = {}
		Object.keys(inner).forEach(function (key) {
			Object.defineProperty(outer, key, { enumerable: true, get: function () { return inner[key] } })
		})
		function use(n) { let s = 0; for (let i = 0; i < n; i++) { s += outer.k5(i); s += outer.k7(i) } return s }`
	ref := newTestRuntime(t, Config{})
	defer ref.Close()
	if _, err := ref.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	want, err := ref.Run(compileForTest(t, `use(2000)`))
	if err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t, Config{JIT: true})
	defer r.Close()
	r.SetJITWarmUp(1, 1)
	r.SetJITReport(true)
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	for range 40 {
		if _, err := r.Run(compileForTest(t, `use(500)`)); err != nil {
			t.Fatal(err)
		}
	}
	st0 := r.RegNativeStats()
	got, err := r.Run(compileForTest(t, `use(2000)`))
	if err != nil || got.Number() != want.Number() {
		t.Fatalf("use(2000) = %v, %v; want %v", got, err, want)
	}
	st1 := r.RegNativeStats()
	left := uint64(0)
	for why, n := range st1.Ended {
		if strings.HasPrefix(why, "inlined callee left") {
			left += n
		}
	}
	// Its leavings, over every run: at most while the read learns. They
	// had been 62.
	if left > jitInlineExits {
		t.Errorf("the inlined getter left native code %d times, want at most %d", left, jitInlineExits)
	}
	if n := st1.HostOps["get_method_w"] - st0.HostOps["get_method_w"] + st1.HostOps["get_index"] - st0.HostOps["get_index"]; n != 0 {
		t.Errorf("the warm loop left native code %d times, want 0", n)
	}
}

// jitOwnAccessorWindows runs src's drive(n) in a runtime with the JIT and
// in one without it, windows times, and returns the calls of Go that read
// or wrote a property in each window of the JIT's runs, each window's
// result checked against the interpreter's.
func jitOwnAccessorWindows(t *testing.T, src string, windows int) []uint64 {
	t.Helper()
	ref := newTestRuntime(t, Config{})
	defer ref.Close()
	r := newTestRuntime(t, Config{JIT: true})
	defer r.Close()
	r.SetJITBackground(false)
	r.SetJITReport(true)
	for _, rt := range []*Runtime{ref, r} {
		if _, err := rt.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	var counts []uint64
	for range windows {
		want, err := ref.Run(compileForTest(t, `String(drive(3000))`))
		if err != nil {
			t.Fatal(err)
		}
		st0 := r.RegNativeStats()
		got, err := r.Run(compileForTest(t, `String(drive(3000))`))
		if err != nil || r.strGo(got.String()) != ref.strGo(want.String()) {
			t.Fatalf("drive(3000) = %v, %v; want %v", got, err, want)
		}
		st1 := r.RegNativeStats()
		n := uint64(0)
		for _, op := range []string{"get_prop", "set_prop", "get_method_w"} {
			n += st1.GoCallOps[op] - st0.GoCallOps[op]
		}
		counts = append(counts, n)
	}
	return counts
}

// jitTooLargeToInline is a branch never taken, of a switch large enough
// that the function it is in is not inlined: its code is its own.
func jitTooLargeToInline(v string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "if (%s) { var s = 0; switch (%s) {\n", v, v)
	for i := range 80 {
		fmt.Fprintf(&b, "case %d: s = s * %d + %d; break;\n", i, i+3, i*7)
	}
	b.WriteString("} return s }\n")
	return b.String()
}

// TestJITOwnSetterLearnedAtGoCompiledAgain writes a property a large
// table has as its own setter, from a writer too large to inline, which
// only native code calls: a loop a built-in's call of Go entered. The
// writer's write met the setter at its calls of Go, learned it there and
// asked to be compiled again; a call of Go that reads or writes a property
// then leaves once that is due, as every other call of Go leaves, and the
// code compiled again calls the setter natively. It had never been
// compiled again: nothing but the writer's own calls of Go asks, and each
// of 3,000 writes a window was Go's.
func TestJITOwnSetterLearnedAtGoCompiledAgain(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	src := `
		var box = {_v: 0};
		for (var i = 0; i < 20; i++) (function (i) { Object.defineProperty(box, "k" + i, {enumerable: true, get: function () { return i } }) })(i);
		Object.defineProperty(box, "v", {enumerable: true, get: function () { return this._v }, set: function (x) { this._v = x }});
		var total = 0;
		function write(x, junk) {
			box.v = x;
			` + jitTooLargeToInline("junk") + `
			return x;
		}
		function cb(x) { var s = 0; for (var j = 0; j < x; j++) s += write(j, 0); total += s }
		for (var i = 0; i < 50; i++) [2000].forEach(cb);
		function drive(n) { [n].forEach(cb); return total + ":" + box._v }`
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			counts := jitOwnAccessorWindows(t, src, 6)
			for i, n := range counts[2:] {
				if n != 0 {
					t.Fatalf("window %d: %d property calls of Go, want 0 (every window: %v)", i+2, n, counts)
				}
			}
		})
	}
}

// TestJITOwnGetterFromCacheFirstCompile reads a property a receiver has as
// its own getter, at a site compiled for a data property of another
// receiver, called natively by a loop a built-in's call of Go entered. The
// site's cache remembers the getter at the first read Go makes of it, and
// notes the getter's function, which the entry names no object to read
// from (jitNoteOwnAccessor): the code compiled again calls the getter
// natively. Without the note the compile took no own getter from the
// cache, and each of 3,000 reads a window was Go's.
func TestJITOwnGetterFromCacheFirstCompile(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
		var VK = {A: [1], B: [2, 3]};
		var tData = {VISITOR_KEYS: VK}, tAcc = {};
		Object.defineProperty(tAcc, "VISITOR_KEYS", {enumerable: true, get: function () { return VK }});
		var cur = tData, total = 0, nodes = [{type: "A"}, {type: "B"}, {type: "C"}];
		function t() { return cur }
		function shouldVisit(node) {
			var keys = t().VISITOR_KEYS[node.type];
			if (!keys || !keys.length) return false;
			for (var k of keys) if (k) return true;
			return false;
		}
		function cb(x) { var s = 0; for (var j = 0; j < x; j++) s += shouldVisit(nodes[j % 3]) ? 1 : 0; total += s }
		for (var i = 0; i < 50; i++) [2000].forEach(cb);
		cur = tAcc;
		function drive(n) { [n].forEach(cb); return total }`
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			counts := jitOwnAccessorWindows(t, src, 6)
			for i, n := range counts[1:] {
				if n != 0 {
					t.Fatalf("window %d: %d property calls of Go, want 0 (every window: %v)", i+1, n, counts)
				}
			}
		})
	}
}

// TestJITRecursionLeavesOncePerCompile writes a property a large table has
// as its own setter from a recursive walker, each level calling three
// below it, the walker too large to inline and called natively by a loop
// a built-in's call of Go entered. The walker learns the setter at a
// write Go makes and is due to be compiled again; its outer levels go on
// natively in its code, which keeps the compile off until they return. A
// level leaves for the compile only where no level of the walker is under
// way below it, so the walker leaves at most once for each compile. Each
// inner level's write had left, eight times for one compile, the rest of
// each level finished in the interpreter.
func TestJITRecursionLeavesOncePerCompile(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	src := `
		var box = {_v: 0};
		for (var i = 0; i < 20; i++) (function (i) { Object.defineProperty(box, "k" + i, {enumerable: true, get: function () { return i } }) })(i);
		Object.defineProperty(box, "v", {enumerable: true, get: function () { return this._v }, set: function (x) { this._v = x }});
		var total = 0;
		function walk(d, junk) {
			box.v = d;
			if (d > 0) { var s = 1; for (var k = 0; k < 3; k++) s += walk(d - 1, junk); return s }
			` + jitTooLargeToInline("junk") + `
			return 0;
		}
		function cb(x) { var s = 0; for (var j = 0; j < x; j++) s += walk(6, 0); total += s }
		function drive(n) { [n].forEach(cb); return total + ":" + box._v }`
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			ref := newTestRuntime(t, Config{})
			defer ref.Close()
			r := newTestRuntime(t, Config{JIT: true})
			defer r.Close()
			r.SetJITBackground(false)
			for _, rt := range []*Runtime{ref, r} {
				if _, err := rt.Run(compileForTest(t, src)); err != nil {
					t.Fatal(err)
				}
			}
			for range 6 {
				want, err := ref.Run(compileForTest(t, `String(drive(20))`))
				if err != nil {
					t.Fatal(err)
				}
				got, err := r.Run(compileForTest(t, `String(drive(20))`))
				if err != nil || r.strGo(got.String()) != ref.strGo(want.String()) {
					t.Fatalf("drive(20) = %v, %v; want %v", got, err, want)
				}
			}
			e := jitRegLifeForTest(r, "walk")
			if e == nil || e.reopts == 0 {
				t.Fatalf("walk was not compiled again for the setter it learned: %+v", e)
			}
			if leaves := e.ssaStats.hosts; leaves > uint64(e.reopts) {
				t.Errorf("walk left native code %d times for %d compiles again, want at most one each", leaves, e.reopts)
			}
		})
	}
}
