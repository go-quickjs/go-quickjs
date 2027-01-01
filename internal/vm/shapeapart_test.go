package vm

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

// apartSteps is the ways a script changes where an object's values are or
// what layout it has, each a statement over o, an object kept, and n, a
// number. The keys come from few names, so that objects meet on layouts.
var apartSteps = []string{
	"o.K = n", "o.K = n", "o.K = n", "o.K = n",
	"o.K = n; o.L = n; o.M = n",
	// By functions called again and again, whose caches, and code, take
	// the transitions the first objects made.
	"setK(o, n)", "setL(o, n)", "setAll(o, n)", "setAll(o, n)", "copyIn(o)", "copyIn(o)",
	"for (let i = 0; i < n % 24; i++) o['w' + i] = i",
	"delete o.K",
	"o.last = n; delete o.last",
	"Object.assign(o, { K: 1, L: 2, M: 3 })",
	"Object.assign(o, wide)",
	"Object.defineProperty(o, 'K', { value: n, enumerable: false, configurable: true, writable: true })",
	"Object.defineProperty(o, 'K', { get() { return 1 }, configurable: true, enumerable: true })",
	"Object.freeze(o)", "Object.preventExtensions(o)",
	"Object.setPrototypeOf(o, protos[n % protos.length])",
	"o.__proto__ = {}",
	"o[n % 12] = n", "delete o[n % 12]",
	"keep(Object.create(o))",
	"keep({ ...o })", "keep({ ...o, K: 1 })", "keep({ K: 1, ...o })",
	"keep(Object.assign({}, o))",
	"{ const { K, ...rest } = o; keep(rest) }",
	"keep(JSON.parse(JSON.stringify(o)))",
}

// apartMakes is the ways a script makes an object.
var apartMakes = []string{
	"{}", "{ K: 1 }", "{ K: 1, L: 2, M: 3 }", "new Object()",
	"{ a: 1, b: 2, c: 3, d: 4, e: 5, f: 6, g: 7, h: 8, i: 9 }",
	"new Point(n)", "new Grown(n)", "new Wide(n)", "new Sub(n)", "new Late(n)",
	"new Twin(n)", "new Other(n)", "new Other(n % 7 ? 0 : n)", "copyIn({})", "copyIn({ K: 1 })",
	"Object.create(null)", "Object.create(Point.prototype)", "Object.create(protos[n % protos.length])",
	"Object.create({}, { K: { value: 1, writable: true, enumerable: true, configurable: true } })",
	"Object.fromEntries([['K', 1], ['L', 2], ['M', 3], ['N', 4]])",
	"JSON.parse('{\"K\":1,\"L\":{\"M\":2},\"3\":4}')", "JSON.parse(wideText)",
	"Reflect.construct(Point, [n], Grown)",
	"Object.setPrototypeOf({}, {})", "Object.setPrototypeOf({ K: 1 }, protos[n % protos.length])",
	"({ __proto__: protos[n % protos.length], K: 1 })",
	"new Factory(n)", "literal(n)", "wideLiteral(n)",
}

const apartSetup = `
	var kept = [];
	function keep(o) { kept.push(o); return o }
	class Point { constructor(n) { this.K = n; this.L = n } }
	class Sub extends Point { constructor(n) { super(n); this.M = 1; this.N = 2 } }
	class Wide { constructor(n) { for (let i = 0; i < 11; i++) this['w' + i] = i } }
	function Grown(n) { this.K = n; if (n % 3 == 0) for (let i = 0; i < 14; i++) this['g' + i] = i }
	function Late(n) { this.K = n; this.L = n; this.M = n; this.N = n }
	function Factory(n) { class C { constructor() { this.K = n; this.L = n } } ; return new C }
	function literal(n) { const o = { K: n }; o.L = 1; o.M = 2; if (n % 5 == 0) { o.N = 3; o.O = 4; o.P = 5 } return o }
	function wideLiteral(n) {
		return { a0: n, a1: 1, a2: 2, a3: 3, a4: 4, a5: 5, a6: 6, a7: 7, a8: 8, a9: 9, b0: 0, b1: 1, b2: 2, b3: 3,
			b4: 4, b5: 5, b6: 6, b7: 7, b8: 8, b9: 9, c0: 0, c1: 1, c2: 2, c3: 3, c4: 4 }
	}
	function setK(o, n) { o.K = n }
	function setL(o, n) { o.L = n }
	function setAll(o, n) { o.K = n; o.L = n; o.M = n; o.N = n; o.O = n }
	var source = { s0: 0, s1: 1, s2: 2, s3: 3, s4: 4, s5: 5 };
	function copyIn(o) { return { ...o, ...source } }
	// Two constructors of one prototype: the second's objects take the
	// layouts of the first's.
	function Twin(n) { this.K = n }
	function Other(n) { this.K = n; if (n) for (let i = 0; i < 11; i++) this['t' + i] = i }
	Other.prototype = Twin.prototype;
	var protos = [{}, { p: 1 }, Point.prototype, Late.prototype, { a: 1, b: 2, c: 3, d: 4, e: 5 }];
	var wide = {}; for (let i = 0; i < 13; i++) wide['w' + i] = i;
	var wideText = JSON.stringify(wide);
`

// checkApartNow fails t where an object of r's heap is apart and its layout
// does not say so.
func checkApartNow(t *testing.T, r *Runtime, what string) ApartHeap {
	t.Helper()
	h := r.ApartHeap()
	if h.Unmarked != 0 {
		t.Fatalf("%s: %d objects apart whose layouts do not say so; the first: %v", what, h.Unmarked, h.First)
	}
	return h
}

// Every way a script has of making an object, and of moving its values or its
// layout, one after another in a random order, leaves each object apart on a
// layout that says so. The objects are all kept, and the heap walked after
// each step: a way that marked nothing -- an object given a prototype that
// its table keeps, say, whose one layout every such object starts from -- is
// found by the object it was done to, whatever way it is.
func TestApartLayoutsMarked(t *testing.T) {
	t.Parallel()
	names := []string{"K", "L", "M", "N", "O", "P", "Q"}
	for seed := range uint64(12) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			rnd := rand.New(rand.NewPCG(seed, 7))
			r := newTestRuntime(t, Config{JIT: seed%2 == 0})
			r.SetJITWarmUp(3, 3)
			run := func(src string) {
				if _, err := r.Run(compileForTest(t, src)); err != nil && !strings.Contains(err.Error(), "TypeError") {
					t.Fatalf("%v\n%s", err, src)
				}
			}
			run(apartSetup)
			named := func(s string) string {
				p := rnd.Perm(len(names))
				for i, k := range []string{"K", "L", "M", "N"} {
					s = strings.ReplaceAll(s, "."+k+" ", ".@"+names[p[i]]+" ")
					s = strings.ReplaceAll(s, "{ "+k+":", "{ @"+names[p[i]]+":")
					s = strings.ReplaceAll(s, "'"+k+"'", "'@"+names[p[i]]+"'")
				}
				return strings.ReplaceAll(s, "@", "")
			}
			// The last objects made, or some made before them, of layouts
			// others have come to since.
			window := func() string {
				k := 1 + rnd.IntN(16)
				if rnd.IntN(2) == 0 {
					return fmt.Sprint(-k)
				}
				return fmt.Sprintf("(kept.length * %d / 100) | 0, ((kept.length * %[1]d / 100) | 0) + %d", rnd.IntN(100), k)
			}
			var log []string
			inside := 0
			for i := range 400 {
				if i%25 == 24 {
					// What no cache keeps the tree drops, and an object of
					// it moves to another layout as a cache next meets it.
					sweepShapes[struct{}](r.shapes)
				}
				var src string
				if n := rnd.IntN(1000); rnd.IntN(5) < 2 || len(log) == 0 {
					// Several of the kind, as a loop makes them.
					src = fmt.Sprintf("(function () { for (let k = 0; k < %d; k++) { const n = %d + k; keep(%s) } })()", 1+rnd.IntN(12), n, named(apartMakes[rnd.IntN(len(apartMakes))]))
				} else {
					src = fmt.Sprintf("(function () { const n = %d; for (const o of kept.slice(%s)) { try { %s } catch (e) { if (!(e instanceof TypeError)) throw e } } })()", n, window(), named(apartSteps[rnd.IntN(len(apartSteps))]))
				}
				log = append(log, src)
				run(src)
				h := checkApartNow(t, r, "after "+strings.Join(log[max(0, len(log)-6):], "\n"))
				inside = max(inside, h.Promised)
			}
			// The marks say something only while some layouts have none.
			if inside < 50 {
				t.Errorf("at most %d objects of layouts not apart, want 50", inside)
			}
		})
	}
}

// Each way a layout comes to have an object apart, alone: that the object is
// apart and its layout marked, and what the count says of it. A layout beside
// it, whose objects keep their room, stays unmarked.
func TestApartLayoutKinds(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, src string
		apart     bool
		why       apartWhy
	}{
		{"room kept", "o = { a: 1, b: 2 }; o", false, 0},
		{"room outgrown", "function f() { const o = { a: 1 }; o.b = 1; o.c = 2; o.d = 3; return o } f()", true, apartGrown},
		{"a prototype kept in the table", "o = {}; for (let i = 0; i < 5; i++) o['k' + i] = i; const p = new Object; Object.setPrototypeOf(p, {}); p", true, apartGrown},
		{"reserved", "const from = { a: 1, b: 2, c: 3, d: 4, e: 5, f: 6 }; ({ ...from })", true, apartReserved},
		{"made wide", "({ a: 1, b: 2, c: 3, d: 4, e: 5, f: 6, g: 7, h: 8, i: 9 })", false, 0},
		{"made wider than an allocation has room for", "function W() {" + thisProps(79) + "} new W", true, apartMade},
		{"the last key deleted", "function g() { const o = { a: 1 }; o.b = 1; o.c = 2; delete o.c; return o } g()", true, apartGrown},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{})
			before := r.ShapeStats().Apart
			v, err := r.Run(compileForTest(t, "var o; "+tt.src))
			if err != nil {
				t.Fatal(err)
			}
			o := v.Object()
			if got := r.objFlags(o)&objInlineProps == 0; got != tt.apart {
				t.Fatalf("apart %v, want %v", got, tt.apart)
			}
			if r.objShape(o).unique || r.objShape(o).isApart() != tt.apart || r.objShape(o).valuesInside() == tt.apart {
				t.Fatalf("its layout: unique %v, apart %v, values inside %v; want a shared one, apart %v", r.objShape(o).unique, r.objShape(o).isApart(), r.objShape(o).valuesInside(), tt.apart)
			}
			after := r.ShapeStats().Apart
			if tt.apart && after[tt.why] == before[tt.why] {
				t.Errorf("counted %v after %v, want one more at %d", after, before, tt.why)
			}
			if !tt.apart && after != before {
				t.Errorf("counted %v after %v, want no more", after, before)
			}
			checkApartNow(t, r, tt.name)
		})
	}
}

// Objects apart that come to a layout no object has marked: along a
// transition a cache kept from one with room to spare, from a second
// constructor's root to the first's layouts, and off a layout a sweep
// dropped to the one made of its keys since.
func TestApartLayoutsReached(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, before, after string
		sweep               bool
	}{
		{name: "a cached transition outgrows the room", after: "p0",
			before: `function P() { this.a = 1 } function b(o) { o.b = 1 }
				for (let i = 0; i < 7; i++) new P; var p0 = new P, p1 = new P; p1.c = 1; p1.d = 1; p1.e = 1;
				for (let i = 0; i < 4; i++) b(new P); var p2 = new P; b(p2); b(p0)`},
		{name: "emptied, then given a prototype", after: "o",
			before: `var o = {}; for (let i = 0; i < 7; i++) o["k" + i] = i; for (let i = 6; i >= 0; i--) delete o["k" + i];
				var p = { q: 1 }; Object.create(p); Object.setPrototypeOf(o, p); for (let i = 0; i < 7; i++) o["k" + i] = i`},
		{name: "a second constructor's root", after: "wide",
			before: `function A() { this.x = 1 } function B(n) { this.x = 1; if (n) for (let i = 0; i < 90; i++) this["k" + i] = i }
				B.prototype = A.prototype; var a = new A; new B(1); for (let i = 0; i < 7; i++) new B; var wide = new B(0)`},
		{name: "off a dropped layout", sweep: true, after: "o",
			before: `var warm = JSON.parse('{"warm":1}'); var o = JSON.parse('{"q1":1}');
				for (const k of ["uniq", "more", "yet", "last"]) Object.defineProperty(o, k, { value: 1, writable: true, enumerable: true, configurable: true })`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{})
			if _, err := r.Run(compileForTest(t, tt.before)); err != nil {
				t.Fatal(err)
			}
			if tt.sweep {
				sweepShapes[struct{}](r.shapes)
				if s := r.objShape(globalObject(r, tt.after)); s.marks&shapeDropped == 0 {
					t.Fatal("the sweep kept the layout")
				}
				if _, err := r.Run(compileForTest(t, `JSON.parse('{"q1":1,"uniq":2,"more":3,"yet":4,"last":5}'); o.q1`)); err != nil {
					t.Fatal(err)
				}
			}
			o := globalObject(r, tt.after)
			if r.objFlags(o)&objInlineProps != 0 || r.objShape(o).unique {
				t.Fatalf("not apart on a shared layout: flags %#x, unique %v", r.objFlags(o), r.objShape(o).unique)
			}
			checkApartNow(t, r, tt.name)
		})
	}
}

// An object given a table for properties it is then not given stays at its
// layout, apart.
func TestApartReservedAlone(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	v, err := r.Run(compileForTest(t, "var kept = { a: 1, b: 2 }; kept"))
	if err != nil {
		t.Fatal(err)
	}
	o := v.Object()
	if r.objShape(o).isApart() {
		t.Fatal("apart as made")
	}
	before := r.ShapeStats().Apart[apartReserved]
	r.objReserveProps(o, 9)
	if !r.objShape(o).isApart() || r.ShapeStats().Apart[apartReserved] != before+1 {
		t.Errorf("apart %v, counted %d after %d", r.objShape(o).isApart(), r.ShapeStats().Apart[apartReserved], before)
	}
	checkApartNow(t, r, "reserved")
}

// checkApart tells a layout that lies: the same object, its layout's mark
// taken away.
func TestCheckApartFinds(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	v, err := r.Run(compileForTest(t, "function f() { const o = { a: 1 }; o.b = 1; o.c = 2; o.d = 3; return o } var kept = f(); kept"))
	if err != nil {
		t.Fatal(err)
	}
	o := v.Object()
	if err := r.checkApart(o); err != nil {
		t.Fatal(err)
	}
	var was []*shape
	for s := r.objShape(o); s != nil; s = s.parent {
		if s.apart {
			s.apart = false
			was = append(was, s)
		}
	}
	if len(was) == 0 || r.checkApart(o) == nil {
		t.Fatalf("%d marks taken away, and the object apart passes", len(was))
	}
	if h := r.ApartHeap(); h.Unmarked != 1 || h.First == nil {
		t.Errorf("the walk finds %d (%v), want the one", h.Unmarked, h.First)
	}
	for _, s := range was {
		s.apart = true
	}
}

// thisProps is a constructor's body that gives its object n properties.
func thisProps(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "this.p%d = 1; ", i)
	}
	return b.String()
}
