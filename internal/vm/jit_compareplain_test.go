//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// comparePlainSetup has a branch on each comparison of a and b, turned n
// times, and row, which compares a with every operand of pool: what each
// made, or threw with its stack, and what log says a script saw of it.
const comparePlainSetup = `
	var log = []
	function seen(s, v) { log.push(s); return v }
	class Point { constructor(x, y) { this.x = x; this.y = y } }
	class Far extends Point { constructor() { super(1, 2); this.z = 3 } }
	class Tagged { get [Symbol.toStringTag]() { return seen("tag " + (this instanceof Tagged), "Tagged") } }
	class Under extends Tagged {}
	class Valued { valueOf() { return seen("valueOf", 3) } }
	class Named { toString() { return seen("toString", "[object Objecu]") } }
	class Prim { [Symbol.toPrimitive](h) { return seen("prim " + h, "[object") } }
	class Reads { get valueOf() { return seen("get valueOf", function () { return seen("got", 7) }) } }
	const handler = name => ({
		get(t, k, r) { seen(name + " get " + String(k)); return Reflect.get(t, k, r) },
		getPrototypeOf(t) { seen(name + " proto"); return Reflect.getPrototypeOf(t) },
	})
	const many = {}
	for (let i = 0; i < 40; i++) many["k" + i] = i
	const manyValued = Object.assign({}, many, { valueOf() { return seen("many", 5) } })
	const manyPrim = Object.assign({}, many, { [Symbol.toPrimitive]() { return seen("many prim", 6) } })
	const manyTag = Object.assign({}, many, { [Symbol.toStringTag]: "M" })
	const manyText = Object.assign({}, many, { toString() { return seen("many text", "[") } })
	const deleted = { a: 1, valueOf() { return 1 }, b: 2 }
	delete deleted.valueOf
	const manyDeleted = Object.assign({}, many, { toString() { return "z" } })
	delete manyDeleted.toString
	const moved = Object.setPrototypeOf({ a: 1 }, Valued.prototype)
	const pool = {
		plain: {}, point: new Point(1, 2), far: new Far, many, deleted, manyDeleted,
		made: Object.create({ a: 1 }),
		ownValue: { valueOf() { return seen("own valueOf", 4) } },
		ownText: { toString() { return seen("own toString", "[object Object]") } },
		ownPrim: { [Symbol.toPrimitive](h) { return seen("own prim " + h, 9) } },
		nullPrim: { [Symbol.toPrimitive]: null }, undefinedPrim: { [Symbol.toPrimitive]: undefined },
		badPrim: { [Symbol.toPrimitive]: 1 },
		getsPrim: { get [Symbol.toPrimitive]() { return seen("get prim", undefined) } },
		getsText: { get toString() { return seen("get toString", () => "g") } },
		ownTag: { [Symbol.toStringTag]: "A" }, notTag: { [Symbol.toStringTag]: 5 },
		getsTag: { get [Symbol.toStringTag]() { return seen("get tag", "Z") } },
		dataValue: { valueOf: 1 }, noText: { toString: null }, neither: { valueOf: null, toString: undefined },
		objects: { valueOf() { return {} }, toString() { return seen("objects", {}) } },
		throws: { valueOf() { seen("throws"); throw new RangeError("no value") } },
		tagged: new Tagged, under: new Under, valued: new Valued, named: new Named, prim: new Prim, reads: new Reads,
		manyValued, manyPrim, manyTag, manyText, moved,
		bare: Object.create(null), bareValue: Object.assign(Object.create(null), { valueOf: Object.prototype.valueOf, toString: Object.prototype.toString }),
		proxy: new Proxy({}, handler("proxy")), onProxy: Object.create(new Proxy({}, handler("chain"))),
		farProxy: Object.create(Object.create(new Proxy(Object.prototype, handler("far")))),
		fn() {}, arrow: () => 1, array: [], array2: [1, 2], arrayOf: [{ toString() { return seen("element", "e") } }],
		date: new Date(5), onDate: Object.create(Date.prototype), boxedN: new Number(3), boxedS: new String("[object Object]"),
		boxedB: new Boolean(true), regexp: /a/, error: new Error("e"), map: new Map, args: (function () { return arguments })(1),
		math: Math, symbol: Symbol("s"), boxedSymbol: Object(Symbol("t")), big: 5n, one: 1, nan: NaN, zero: 0,
		same: "[object Object]", before: "[object Objecs", after: "[object Objecu", empty: "", digits: "12",
		nul: null, undef: undefined, yes: true, no: false,
		foreign: typeof foreign === "undefined" ? 0 : foreign,
	}
	const names = Object.keys(pool)
	const plains = ["plain", "point", "far", "many", "deleted", "manyDeleted", "made", "tagged", "same", "after", "one", "nul"]
	function lt(a, b) { return a < b ? 1 : 2 }
	function le(a, b) { return a <= b ? 1 : 2 }
	function gt(a, b) { return a > b ? 1 : 2 }
	function ge(a, b) { return a >= b ? 1 : 2 }
	function eq(a, b) { return a == b ? 1 : 2 }
	function own_lt(a, b, n) { let s = 0; for (let i = 0; i < n; i++) s = lt(a, b) + s * 2 % 64; return s }
	function own_le(a, b, n) { let s = 0; for (let i = 0; i < n; i++) s = le(a, b) + s * 2 % 64; return s }
	function own_gt(a, b, n) { let s = 0; for (let i = 0; i < n; i++) s = gt(a, b) + s * 2 % 64; return s }
	function own_ge(a, b, n) { let s = 0; for (let i = 0; i < n; i++) s = ge(a, b) + s * 2 % 64; return s }
	function own_eq(a, b, n) { let s = 0; for (let i = 0; i < n; i++) s = eq(a, b) + s * 2 % 64; return s }
	function row(f, a, all) {
		const out = []
		for (const k of all) {
			log = []
			let r
			try { r = f(pool[a], pool[k], 2) } catch (e) { r = e.name + ": " + e.message + e.stack }
			out.push(k + " " + r + " [" + log + "]")
		}
		return out.join("\n")
	}`

var comparePlainOps = []string{"lt", "le", "gt", "ge", "eq"}

// A comparison of objects that convert by Object.prototype's own valueOf and
// toString, which Go makes with no frame (jitConvertsPlain), and one of every
// object that converts otherwise, is the interpreter's with the Go table:
// its answer, the scripts it runs and their order, its throw and the stack
// it has. So it is from code called, inlined and of the baseline tier, and
// after a script gives Object.prototype, or a class, a conversion of its own
// and takes it away again.
func TestJITComparePlain(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	tiers := []struct {
		name string
		set  func(t *testing.T)
	}{
		{"inlined", func(t *testing.T) { nativeForTest(t, true) }},
		{"called", func(t *testing.T) { nativeForTest(t, true); regNoInline(t) }},
		{"baseline", func(t *testing.T) { nativeForTest(t, true); baselineTierForTest(t) }},
		{"nonative", func(t *testing.T) { nativeForTest(t, false) }},
	}
	// Each changes what the objects of plains convert by, and undoes it.
	changes := [][2]string{
		{"Object.prototype.valueOf = function () { return seen('new valueOf', 3) }", "Object.prototype.valueOf = kept.valueOf"},
		{"Object.prototype.toString = function () { return seen('new toString', 'x') }", "Object.prototype.toString = kept.toString"},
		{"Object.defineProperty(Object.prototype, 'toString', { get() { return seen('get toString', kept.toString) }, configurable: true })",
			"Object.defineProperty(Object.prototype, 'toString', { value: kept.toString, writable: true, configurable: true })"},
		{"delete Object.prototype.valueOf", "Object.prototype.valueOf = kept.valueOf"},
		{"delete Object.prototype.toString", "Object.prototype.toString = kept.toString"},
		{"Object.prototype[Symbol.toPrimitive] = function (h) { return seen('new prim ' + h, 4) }", "delete Object.prototype[Symbol.toPrimitive]"},
		{"Object.prototype[Symbol.toStringTag] = 'Tag'", "delete Object.prototype[Symbol.toStringTag]"},
		{"Object.defineProperty(Object.prototype, Symbol.toStringTag, { get() { return seen('new tag', 'T') }, configurable: true })",
			"delete Object.prototype[Symbol.toStringTag]"},
		{"Point.prototype.valueOf = function () { return seen('point', this.x) }", "delete Point.prototype.valueOf"},
		{"Far.prototype.toString = function () { return seen('far', '[p') }", "delete Far.prototype.toString"},
		{"Object.setPrototypeOf(Point.prototype, new Proxy(Object.prototype, handler('late')))", "Object.setPrototypeOf(Point.prototype, Object.prototype)"},
		{"pool.plain.valueOf = () => seen('late own', 2)", "delete pool.plain.valueOf"},
		{"pool.many.toString = () => seen('late many', '[')", "delete pool.many.toString"},
		{"Object.setPrototypeOf(pool.made, null)", "Object.setPrototypeOf(pool.made, { a: 1 })"},
	}
	for _, tier := range tiers {
		t.Run(tier.name, func(t *testing.T) {
			t.Parallel()
			tier.set(t)
			for _, marking := range jitMarkingModes() {
				t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
					t.Parallel()
					if marking {
						jitMarkingForTest(t)
					}
					// The interpreter to compare with runs the Go table.
					want := newTestRuntime(t, Config{}.withNative(false))
					t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
					r := jitRuntimeForTest(t, Config{JIT: true})
					r.jitCallThreshold, r.jitICThreshold = 100, 100
					do := func(rt *Runtime, src string) string {
						t.Helper()
						v, err := rt.Run(compileForTest(t, src))
						if err != nil {
							t.Fatal(err)
						}
						return rt.strGo(v.String())
					}
					run := func(src string) {
						t.Helper()
						w, g := strings.Split(do(want, src), "\n"), strings.Split(do(r, src), "\n")
						for i := range min(len(w), len(g)) {
							if w[i] != g[i] {
								t.Fatalf("%s\ngot  %s\nwant %s", src, g[i], w[i])
							}
						}
						if len(w) != len(g) {
							t.Fatalf("%s: %d lines, want %d", src, len(g), len(w))
						}
					}
					for _, rt := range []*Runtime{want, r} {
						v, err := rt.RunIn(rt.NewRealm(), compileForTest(t, "({ a: 1 })"))
						if err != nil {
							t.Fatal(err)
						}
						if err := rt.SetProp(Obj(rt.Global()), rt.Intern("foreign"), v); err != nil {
							t.Fatal(err)
						}
					}
					run(comparePlainSetup + "\nconst kept = { valueOf: Object.prototype.valueOf, toString: Object.prototype.toString }; ''")
					for _, op := range comparePlainOps {
						for range 6 {
							run("''+own_" + op + "(pool.point, pool.far, 1000)")
							run("''+own_" + op + "(pool.point, 'x', 1000)")
						}
					}
					if tier.name == "inlined" {
						for _, op := range comparePlainOps {
							own := jitGlobalClosureForTest(r, "own_"+op)
							if own.jitReg == nil || own.jitReg.keep == nil || !slices.Contains(own.jitReg.keep.inlined, jitGlobalClosureForTest(r, op)) {
								t.Fatalf("%s is not inlined in own_%s", op, op)
							}
						}
					}
					all := strings.Split(do(want, "names.join()"), ",")
					plains := strings.Split(do(want, "plains.join()"), ",")
					for _, op := range comparePlainOps {
						for _, a := range all {
							run(fmt.Sprintf("row(own_%s, %q, names)", op, a))
						}
					}
					rows := func() {
						t.Helper()
						for _, op := range comparePlainOps {
							for _, a := range plains {
								run(fmt.Sprintf("row(own_%s, %q, plains)", op, a))
							}
						}
					}
					for _, c := range changes {
						run(c[0] + "; ''")
						rows()
						run(c[1] + "; ''")
						rows()
					}
				})
			}
		})
	}
}

// Go makes a comparison of two objects that convert by Object.prototype's own
// methods, and of one with a string, before it looks for the level that
// compares: it finds no level and makes no view, whether the code that
// compares is called or inlined.
func TestJITComparePlainFindsNoLevel(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	nativeForTest(t, true)
	for _, inline := range []bool{true, false} {
		for _, marking := range jitMarkingModes() {
			for _, op := range comparePlainOps {
				t.Run(fmt.Sprintf("%s/inline=%v/marking=%v", op, inline, marking), func(t *testing.T) {
					t.Parallel()
					if !inline {
						regNoInline(t)
					}
					if marking {
						jitMarkingForTest(t)
					}
					r, run := jitTierRuntimeForTest(t, 100, comparePlainSetup)
					operands := []string{"pool.point, pool.far", "pool.many, 'x'"}
					if op == "eq" {
						// Two objects are the same or not, and convert to nothing.
						operands = []string{"pool.point, 'x'", "'x', pool.many"}
					}
					for _, ab := range operands {
						src := "own_" + op + "(" + ab + ", 2000)"
						for range 8 {
							run(src)
						}
						found, views := r.jit.regLevelsFound, r.jit.viewsMade
						_, _, plain := r.JITCompareCounts()
						run(src)
						if _, _, now := r.JITCompareCounts(); now-plain < 1900 {
							t.Errorf("%s: %d of 2000 comparisons made with no frame", src, now-plain)
						}
						if found, views := r.jit.regLevelsFound-found, r.jit.viewsMade-views; found > 20 || views > 20 {
							t.Errorf("%s: %d levels found and %d views made for 2000 comparisons, want none for them", src, found, views)
						}
					}
				})
			}
		}
	}
}

// Where the two methods' calls would show, they are made: at the frame limit,
// where their frames throw, and where memory is metered, which their strings
// are charged to.
func TestJITComparePlainLimits(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	nativeForTest(t, true)
	const src = `
		class Point { constructor(x) { this.x = x } }
		const p = new Point(1), q = new Point(2)
		function le(a, b) { return a <= b ? 1 : 2 }
		function both(a, b) { return le(a, b) * 10 + le(b, a) }
		function down(k, a, b) { return k > 0 ? down(k - 1, a, b) : both(a, b) }
		function at(k, a, b) { try { return "" + down(k, a, b) } catch (e) { return e.name } }`
	const limit = 200
	for _, inline := range []bool{true, false} {
		t.Run(fmt.Sprintf("frames/inline=%v", inline), func(t *testing.T) {
			t.Parallel()
			if !inline {
				regNoInline(t)
			}
			answers := func(jit bool) string {
				r := newTestRuntime(t, Config{JIT: jit, MaxCallDepth: limit})
				t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
				if jit {
					jitDefaultsForTest(r)
				}
				run := func(src string) string {
					v, err := r.Run(compileForTest(t, src))
					if err != nil {
						t.Fatal(err)
					}
					return r.strGo(v.String())
				}
				run(src + "\n''")
				for range 20 {
					run("for (let i = 0; i < 300; i++) at(5, p, q); ''")
				}
				if jit {
					if _, _, plain := r.JITCompareCounts(); plain == 0 {
						t.Error("Go made no comparison with no frame")
					}
				}
				depths := fmt.Sprintf("{ let s = []; for (let k = 0; k < %d; k++) s.push(k + ':' + at(k, p, q) + at(k, p, '[')); s.join(' ') }", limit+3)
				for range 10 {
					run(depths)
				}
				return run(depths)
			}
			want, got := answers(false), answers(true)
			if want != got {
				t.Errorf("with the JIT %s\nthe interpreter's %s", got, want)
			}
			if !strings.Contains(want, "0:1121 ") || !strings.Contains(want, "Error") {
				t.Errorf("the depths do not span the limit: %s", want)
			}
		})
	}
	t.Run("metered", func(t *testing.T) {
		t.Parallel()
		r := jitRuntimeForTest(t, Config{JIT: true, MemoryLimit: 1 << 30})
		run := func(src string) string {
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			return r.strGo(v.String())
		}
		run(src + "\nfunction own(n) { let s = 0; for (let i = 0; i < n; i++) s += le(p, q); return s }\n''")
		for range 5 {
			if got := run("''+own(2000)"); got != "2000" {
				t.Fatalf("got %s, want 2000", got)
			}
		}
		if r.RegNativeStats().Entries == 0 {
			t.Error("no native code ran")
		}
		if _, _, plain := r.JITCompareCounts(); plain != 0 {
			t.Errorf("%d comparisons made without the methods' strings", plain)
		}
	})
}
