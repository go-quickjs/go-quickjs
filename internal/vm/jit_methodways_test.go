//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// holderPrototypes are prototypes of more methods than native code searches
// itself and of two, whose table it does search.
var holderPrototypes = []struct{ name, src string }{
	{"many", holderMethodPrototype},
	{"two", `
		function C() { this.x = 1 }
		var initial = function () { return 2 }
		C.prototype.method = initial
		function create() { return new C() }
		var obj = create()
	`},
}

// Every way a method of a protected prototype is written in place breaks the
// chain before the store: code that left out the method's identity check is
// invalid after it, and a call answers with what the slot has.
func TestJITHolderMethodWays(t *testing.T) {
	t.Parallel()
	const warm = `
		var next = function () { return 7 }, key = 'method', src = {method: next}
		function update(o) { o.method += '' }
		function step(o) { o.method++ }
		function orAssign(o) { o.method &&= next }
		function store(o, v) { o.method = v }
		function storeKeyed(o, k, v) { o[k] = v }
		function updateKeyed(o, k) { o[k] += '' }
		function each(o, xs) { for (o.method of xs) ; }
		function objs() { return [{method: 1}, {a: 1, method: 2}, {b: 1, method: 3}] }
		function heat(f) { for (var i = 0; i < 3000; i++) f({method: 1}, 1, 1) }
		function heatKeyed(f) { for (var i = 0; i < 3000; i++) f({method: 1}, key, 1) }
		class Up { static set(v) { super.method = v } }
		function stepAll(os) { for (let i = 0; i < os.length; i++) os[i].method++ }
		function updateAll(os, x) { for (let i = 0; i < os.length; i++) os[i].method += x }
		var many = []
		for (var i = 0; i < 100; i++) many.push({method: 1})
		for (var i = 0; i < 100; i++) { stepAll(many); updateAll(many, 1) }
		heat(update); heat(step); heat(orAssign); heat(store); heatKeyed(storeKeyed); heatKeyed(updateKeyed)
	`
	for _, tc := range []struct{ name, write string }{
		{"named", "C.prototype.method = next"},
		{"keyed", "C.prototype[key] = next"},
		{"define", "Object.defineProperty(C.prototype, key, {value: next})"},
		{"defines", "Object.defineProperties(C.prototype, {method: {value: next}})"},
		{"accessor", "Object.defineProperty(C.prototype, key, {get() { return next }})"},
		{"legacy accessor", "C.prototype.__defineGetter__(key, function () { return next })"},
		{"reflect", "Reflect.set(C.prototype, key, next)"},
		{"reflect receiver", "Reflect.set({}, key, next, C.prototype)"},
		{"reflect define", "Reflect.defineProperty(C.prototype, key, {value: next})"},
		{"assign", "Object.assign(C.prototype, src)"},
		{"delete", "delete C.prototype.method; Object.prototype.method = next"},
		{"with", "with (C.prototype) { method = next }"},
		{"pattern", "({method: C.prototype.method} = src)"},
		{"array pattern", "[C.prototype.method] = [next]"},
		{"for of", "each(C.prototype, [next])"},
		{"proxy", "new Proxy(C.prototype, {}).method = next"},
		{"compiled", "store(C.prototype, next)"},
		{"compiled twice", "store(C.prototype, initial); store(C.prototype, next)"},
		{"compiled keyed", "storeKeyed(C.prototype, key, next)"},
		{"compiled logical", "orAssign(C.prototype)"},
		{"compiled update", "update(C.prototype)"},
		{"compiled update twice", "update(C.prototype); update(C.prototype)"},
		{"compiled step", "step(C.prototype)"},
		{"compiled keyed update", "updateKeyed(C.prototype, key)"},
		{"stepped in a loop", "stepAll([C.prototype])"},
		{"added to in a loop", "updateAll([C.prototype], 1)"},
		{"super", "Object.setPrototypeOf(Up, {}); Up.set.call(C.prototype, next)"},
		{"set prototype", "Object.setPrototypeOf(C.prototype, {}); work(obj, 2000); C.prototype.method = next"},
		{"freeze", "Object.freeze(C.prototype); obj.__proto__ = {method: next}"},
		{"swap", "obj.__proto__ = {method: next}"},
		{"reviver", "JSON.parse('{\"a\":1,\"b\":2}', function (k, v) { if (k === 'a') this.b = C.prototype; return k === 'method' ? next : v })"},
	} {
		for _, p := range holderPrototypes {
			t.Run(tc.name+"/"+p.name, func(t *testing.T) {
				t.Parallel()
				both := jitBothForTest(t, p.src+holderMethodWork+warm)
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
				both.script(t, tc.write)
				both.agree(t, "work(obj, 3)", "work(obj, 2000)", "work(obj, 2000)")
				if !e.invalid && tc.name != "swap" {
					t.Error("the write left the code valid")
				}
			})
		}
	}
}

// The host's writes and another realm's do the same, made between the calls
// of a loop that has left the check out.
func TestJITHolderMethodFromOutside(t *testing.T) {
	t.Parallel()
	for _, way := range []string{"host", "realm"} {
		t.Run(way, func(t *testing.T) {
			t.Parallel()
			regBothMarkingNative(t, func(t *testing.T) {
				both := jitBothForTest(t, holderMethodPrototype)
				for _, r := range []*Runtime{both.want, both.jit} {
					set := r.NewFunction("replace", 2, func(r *Runtime, _ Value, args []Value) (Value, error) {
						return Undefined, r.SetProp(args[0], r.atoms.intern("method"), args[1])
					})
					if way == "realm" {
						theirs := r.NewRealm()
						v, err := r.RunIn(theirs, compileForTest(t, "(function (o, v) { o.method = v })"))
						if err != nil {
							t.Fatal(err)
						}
						set = v
					}
					r.objSetOwnRaw(r.global, r.atoms.intern("replace"), set, propDefault)
				}
				both.script(t, `
					function work(n, at) {
						var s = 0
						for (var i = 0; i < n; ++i) {
							if (i === at) replace(C.prototype, function () { return 7 })
							s += obj.method()
						}
						return s
					}`)
				both.agree(t, "work(2000, -1)", "work(2000, -1)", "work(2000, -1)")
				e := jitRegEntryForTest(both.jit, "work")
				if e == nil || e.code == nil || e.invalid || len(e.code.Cells()) == 0 {
					t.Fatal("work has no code depending on the method's chain")
				}
				both.agree(t, "work(100, 50)", "work(2000, -1)")
			})
		})
	}
}

// A prototype of methods alone is protected whatever their number. Native
// code writes through an entry of a cache and tells nothing: a layout a
// cache has is not protected, and one written is not protected again.
func TestJITMethodsNotProtected(t *testing.T) {
	t.Parallel()
	const make = `
		function C() {}
		var f = function () { return 2 }
		function fill(n) { for (var i = 0; i < n; i++) C.prototype['m' + i] = f }
		function store(o, v) { o.m0 = v }
		function call(o, n) { var s = 0; for (var i = 0; i < n; i++) s += o.m0(); return s }
	`
	for _, tc := range []struct {
		name, src string
		want      bool
	}{
		{"eight and the constructor", "fill(8)", true},
		{"seven and the constructor", "fill(7)", true},
		{"one and the constructor", "fill(1)", true},
		{"one and a value", "fill(1); C.prototype.v = 1", false},
		{"a value", "fill(9); C.prototype['v' + 0] = 1", false},
		{"a getter", "fill(9); Object.defineProperty(C.prototype, 'g', {get: f})", false},
		{"written before", "fill(9); for (var i = 0; i < 100; i++) store(C.prototype, f)", false},
		{"written after", "fill(9); call(new C, 1); store(C.prototype, f)", false},
		{"written after and read", "fill(9); call(new C, 1); store(C.prototype, f); call(new C, 2000)", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := jitRuntimeForTest(t, Config{JIT: true})
			v, err := r.Run(compileForTest(t, make+tc.src+"; call(new C, 2000); C.prototype"))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.objShape(v.Object()).pristine; got != tc.want {
				t.Errorf("protected %v, want %v", got, tc.want)
			}
		})
	}
}

// A write of a protected method that native code makes without a frame would
// break the code that asks for it, or the code waiting for that: Go leaves it
// to its call with a frame (jitWriteBreaks), after which the code it broke
// leaves, and the turns after it call the new method.
func TestJITHolderMethodBreaksAsker(t *testing.T) {
	t.Parallel()
	const src = holderMethodWork + `
		var next = function () { return 7 }, objs = []
		for (var k = 0; k < 24; k++) { var o = {}; o['q' + k] = 1; o.method = 0; objs.push(o) }
		function setNamed(x, k, v) { x.method = v }
		function setKeyed(x, k, v) { x[k] = v }
		for (var k = 0; k < 4000; k++) { setNamed(objs[k % 24], 'method', k); setKeyed(objs[k % 24], 'method', k) }
		function asksNamed(n, at) {
			var s = 0
			for (var i = 0; i < n; i++) { if (i === at) setNamed(C.prototype, 'method', next); s += obj.method() }
			return s
		}
		function asksKeyed(n, at) {
			var s = 0
			for (var i = 0; i < n; i++) { if (i === at) setKeyed(C.prototype, 'method', next); s += obj.method() }
			return s
		}
	`
	for _, way := range []string{"Named", "Keyed"} {
		for _, inlined := range []bool{true, false} {
			name := way + " callee"
			if inlined {
				name = way + " inlined"
			}
			for _, p := range holderPrototypes {
				t.Run(name+"/"+p.name, func(t *testing.T) {
					t.Parallel()
					jitTestSwitch(t, func(jc *jitTestConfig) {
						jc.noInline = func(fn *bytecode.Function) bool { return !inlined && fn.Name == "set"+way }
					})
					both := jitBothForTest(t, p.src+src)
					r, asks := both.jit, "asks"+way
					for range 3 {
						both.script(t, "for (var j = 0; j < 300; j++) "+asks+"(20, -1)")
					}
					e := jitRegEntryForTest(r, asks)
					if e == nil || e.code == nil || e.invalid || len(e.code.Cells()) == 0 {
						t.Fatal("no valid code depends on the method's chain")
					}
					if got := slices.Contains(jitInlinedNamesForTest(r, asks), "set"+way); got != inlined {
						t.Fatalf("the writer inlined: %v, want %v", got, inlined)
					}
					both.agree(t, asks+"(200, 150)", asks+"(200, -1)")
					if !e.invalid {
						t.Error("the write left the code valid")
					}
				})
			}
		}
	}
}

// A deletion that takes the deleted ones out of a prototype's table moves
// the methods after them and may move the table: it breaks the chain itself,
// as no earlier deletion does for code compiled since.
func TestJITHolderTableCompacted(t *testing.T) {
	t.Parallel()
	both := jitBothForTest(t, `
		function C() { this.x = 1 }
		for (var i = 0; i < 60; i++) C.prototype['extra' + i] = i
		C.prototype.method = function () { return 2 }
		var obj = new C(), gone = 0
		function work(o, n) { var sum = 0; for (var i = 0; i < n; ++i) sum += o.method(); return sum }
	`)
	r := both.jit
	both.agree(t, "work(obj, 2000)", "work(obj, 2000)")
	v, err := r.Run(compileForTest(t, "C.prototype"))
	if err != nil || !v.IsObject() {
		t.Fatalf("C.prototype: %v, %v", v, err)
	}
	p := v.Object()
	for n := 0; !r.objShape(p).mostlyDeleted(1); n++ {
		if n == 60 {
			t.Fatal("no deletion takes the deleted ones out")
		}
		both.script(t, "delete C.prototype['extra' + gone++]")
	}
	both.agree(t, "work(obj, 2000)", "work(obj, 2000)", "work(obj, 2000)")
	e, n := jitRegEntryForTest(r, "work"), r.objShape(p).n
	if e == nil || e.code == nil || e.invalid || len(e.code.Cells()) == 0 {
		t.Fatal("work has no valid code depending on the prototype chain")
	}
	both.script(t, "delete C.prototype['extra' + gone++]")
	if r.objShape(p).n >= n {
		t.Fatalf("%d places after the deletion, %d before it", r.objShape(p).n, n)
	}
	if !e.invalid {
		t.Error("the deletion left work's code valid")
	}
	both.agree(t, "work(obj, 2000)", "(C.prototype.method = function () { return 7 }, work(obj, 2000))")
}

// A megamorphic read of a protected method fills the cache native code finds
// it in, whose entry a megamorphic write must not store through.
func TestJITHolderMethodMegamorphic(t *testing.T) {
	t.Parallel()
	regBothMarkingNative(t, func(t *testing.T) {
		// The baseline's writes ask the layout itself.
		jitTestSwitch(t, func(jc *jitTestConfig) { jc.noBaseline = true })
		both := jitBothForTest(t, holderMethodSetup+`
			var next = function () { return 7 }, objs = []
			for (var k = 0; k < 24; k++) {
				var o = {}
				for (var i = 0; i < 12; i++) o['q' + k + '_' + i] = i
				o.method = k; objs.push(o)
			}
			function readAny(os) { var v; for (var i = 0; i < os.length; i++) v = os[i].method; return v }
			function writeAny(os, v) { for (var i = 0; i < os.length; i++) os[i].method = v }
			for (var k = 0; k < 400; k++) { readAny(objs); writeAny(objs, k) }
		`)
		r := both.jit
		both.agree(t, "work(obj, 2000)", "work(obj, 2000)")
		e := jitRegEntryForTest(r, "work")
		if e == nil || e.code == nil || e.invalid || len(e.code.Cells()) == 0 {
			t.Fatal("work has no code depending on the method's chain")
		}
		both.agree(t, "readAny([C.prototype])()", "readAny([C.prototype])()")
		if e.invalid {
			t.Fatal("the reads left work's code invalid")
		}
		v, err := r.Run(compileForTest(t, "C.prototype"))
		if err != nil || !v.IsObject() {
			t.Fatalf("C.prototype: %v, %v", v, err)
		}
		// As a read that asks Go fills it, whatever the reads above took.
		r.jit.megaFill(v.Object(), r.Intern("method"))
		both.script(t, "writeAny([C.prototype], next)")
		both.agree(t, "work(obj, 2000)", "work(obj, 2000)")
		if !e.invalid {
			t.Error("the write left the code valid")
		}
	})
}

// What a compile in the background has of a protected prototype's methods is
// its own copy, which a write after it does not change, and it keeps them.
func TestJITBackgroundHolderMethodsKept(t *testing.T) {
	t.Parallel()
	r := jitBackgroundForTest(t, 0)
	r.jitState().unavailable = true
	v, err := r.Run(compileForTest(t, `
		function C() { this.x = 1 }
		for (var i = 0; i < 9; i++) C.prototype['extra' + i] = function () { return i }
		C.prototype['method'] = function () { return 3 }
		var obj = new C()
		function work(o, n) { var sum = 0; for (var i = 0; i < n; ++i) sum += o.method(); return sum }
		work(obj, 100); C.prototype`))
	if err != nil || !v.IsObject() || !r.objShape(v.Object()).pristine {
		t.Fatalf("method table not protected: %v, %v", v, err)
	}
	r.jitState().unavailable = false
	p := v.Object()
	i := r.objFindOwn(p, r.Intern("method"))
	were := slices.Clone(r.objVals(p))
	j := jitRegJobForTest(t, r, jitGlobalClosureForTest(r, "work"))
	jitCallForTest(t, r, "C.prototype.method = function () { return 7 }; 1", 1)
	if r.objVals(p)[i] == were[i] {
		t.Fatal("the method was not replaced")
	}
	if !slices.Equal(j.snap.s.jitSnapRoot.protoNow[p].methods, were) {
		t.Fatal("the compile has not the methods there were")
	}
	refused := r.jit.depRefused
	j.collectRefs()
	for i, m := range were {
		if !slices.Contains(j.list.refs, m) {
			t.Errorf("the compile does not keep the method at %d", i)
		}
	}
	j.refsDone()
	r.jitRegSubmit(j)
	if r.jit.depRefused != refused+1 || !j.e.invalid {
		t.Error("compiled code for the old method was not refused")
	}
	jitCallForTest(t, r, "work(obj, 100)", 700)
}
