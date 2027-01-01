//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// plainWriteSrc's work reads o.m() through Leaf.prototype to the m
// Base.prototype holds -- its code taking the chain by its cell -- and at
// turn at gives Leaf.prototype an m of its own through setm, whose site is
// megamorphic: a write Go makes for native code without a frame
// (jitGoCallPlain, jitStoreProp). The addition changes Leaf.prototype's
// layout and invalidates the chain's cell, which breaks work's code -- the
// very code that asked, where setm is inlined: the turns after it must
// call Leaf's m.
const plainWriteSrc = `
class Base { constructor() { this.x = 1 } m() { return 1 } }
class Leaf extends Base { constructor() { super(); this.y = 1 } }
var o = new Leaf();
var f2 = function () { return 2 };
var objs = [];
(function () { for (var k = 0; k < 24; k++) { var t = {}; t["q" + k] = 1; t.m = 0; objs.push(t) } })();
function setm(x, v) { x.m = v }
(function () { for (var k = 0; k < 4000; k++) setm(objs[k % 24], k) })();
function work(n, at) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		if (i === at) setm(Leaf.prototype, f2);
		s += o.m();
	}
	return s;
}
`

// TestJITPlainWriteBreaksAsker makes, from native code, a write without a
// frame that breaks code (plainWriteSrc): the code making it, setm inlined
// in work, and work's, setm a native callee of it, idle and while the
// collector marks. Go leaves such a write to its call with a frame
// (jitWriteBreaks), after which the code it broke leaves; made without
// one, native code had gone on in the broken code, the chain's old holder
// answering: 200 where the Go table answers 250.
func TestJITPlainWriteBreaksAsker(t *testing.T) {
	t.Parallel()
	for _, way := range []string{"inlined", "callee"} {
		t.Run(way, func(t *testing.T) {
			t.Parallel()
			regBothMarkingNative(t, func(t *testing.T) {
				ref := newTestRuntime(t, Config{}.withNative(false))
				defer ref.Close()
				show := func(r *Runtime, code string) string {
					t.Helper()
					v, err := r.Run(compileForTest(t, code))
					if err != nil {
						t.Fatalf("%s: %v", code, err)
					}
					return r.strGo(v.String())
				}
				show(ref, plainWriteSrc+"''")
				want := show(ref, "'' + work(200, 150)")
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.noInline = func(fn *bytecode.Function) bool { return way == "callee" && fn.Name == "setm" }
				})
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				jitDefaultsForTest(r)
				show(r, plainWriteSrc+"''")
				for range 3 {
					show(r, "var t = 0; for (var j = 0; j < 300; j++) t += work(20, -1); '' + t")
				}
				fn, _ := r.GetProp(Obj(r.Global()), r.Intern("work"))
				e := r.objFn(fn.Object()).closure.closureCode.jitReg
				if e == nil || e.code == nil || e.invalid || len(e.code.Cells()) == 0 {
					t.Fatalf("work has no valid code taking a chain by its cell: %+v", e)
				}
				if inl := slices.Contains(jitInlinedNamesForTest(r, "work"), "setm"); inl != (way == "inlined") {
					t.Fatalf("work's code inlined setm %v, want %v", inl, way == "inlined")
				}
				if got := show(r, "'' + work(200, 150)"); got != want {
					t.Fatalf("work(200, 150): %s, want the Go table's %s", got, want)
				}
				if !e.invalid && e.code != nil {
					t.Errorf("the addition left work's code valid")
				}
			})
		})
	}
}

// framelessSrc's work reads o.f through Leaf.prototype to Base.prototype's
// -- its code taking the chain by its cell -- and answers 0 in holes, a
// hole of an array of the realm's prototype, by the no-elements protector.
const framelessSrc = `
class Base { constructor() { this.x = 1 } }
Base.prototype.f = 1;
class Leaf extends Base { constructor() { super(); this.y = 1 } }
var o = new Leaf();
var wm = new WeakMap();
function setlen(x, n) { x.length = n }
setlen([1, 2], 1);
function work(n) {
	var s = 0, holes = [, 1];
	for (var i = 0; i < n; i++) s += o.f + (0 in holes ? 10 : 0);
	return s;
}
`

// TestJITFramelessRefusals asks each call of Go native code makes without a
// frame whose operation may change a layout or the protector's prototypes
// to make it on an object code depends on (framelessSrc's work): a
// WeakMap's first entry of a key (which under the engine heap stores in
// the WeakMap's ephemeron table and does not change the key's layout, so
// it succeeds safely without invalidating code), a field or a computed key
// defined (define_index, a class's field on the object its base's
// constructor returned), an addition by a write (jitStoreProp), a watched
// prototype's longer length (setArrayLength's holes). Each layout-mutating
// op refuses (jitBreaksCode), changing nothing, for Go's call with a frame
// to make, after which the code it broke leaves; on an object no code
// depends on, each makes it. What a frameless call that made one would
// have left -- native code going on in code it broke -- is
// TestJITPlainWriteBreaksAsker's wrong answer; the others' breaks change
// no answer the code computes -- a private key, holes, a field the code
// reads after a call, which leaves invalid code -- but break the rule all
// the same.
func TestJITFramelessRefusals(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"weakmap", "define-index", "store-add", "array-length"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			defer r.Close()
			jitDefaultsForTest(r)
			show := func(code string) Value {
				t.Helper()
				v, err := r.Run(compileForTest(t, code))
				if err != nil {
					t.Fatalf("%s: %v", code, err)
				}
				return v
			}
			show(framelessSrc + "''")
			for range 3 {
				show("var t = 0; for (var j = 0; j < 300; j++) t += work(20); '' + t")
			}
			fn, _ := r.GetProp(Obj(r.Global()), r.Intern("work"))
			e := r.objFn(fn.Object()).closure.closureCode.jitReg
			if e == nil || e.code == nil || e.invalid || len(e.code.Cells()) == 0 || !e.code.NoElements() {
				countSkipf(t, "work has no valid code taking a chain by its cell and the protector: %+v", e)
			}
			sl, _ := r.GetProp(Obj(r.Global()), r.Intern("setlen"))
			cl := r.objFn(sl.Object()).closure
			length := slices.Index(cl.names, atomLength)
			if length < 0 || len(cl.ic) == 0 {
				t.Fatalf("setlen's names %v, %d sites", cl.names, len(cl.ic))
			}
			in := jitInstr{Op: bytecode.OpSetProp, A: uint32(length), B: 0}
			wm := show("wm")
			// make makes the operation on o, the object code depends on,
			// or on an object no code depends on; and reports whether it
			// made it.
			var dep Object
			var make func(o Object) bool
			var other func() Object
			switch name {
			case "weakmap":
				dep, other = show("Leaf.prototype").Object(), func() Object { return show("({ y: 1 })").Object() }
				make = func(o Object) bool {
					_, ok := leafOps[elemWeakMapSet](r, wm, []Value{Obj(o), Int(1)}, true)
					return ok
				}
			case "define-index":
				dep, other = show("Leaf.prototype").Object(), func() Object { return show("({ y: 1 })").Object() }
				make = func(o Object) bool {
					_, ok := r.jitOpFrameless(nil, jitInstr{Op: bytecode.OpDefineIndex}, []Value{Obj(o), show("'f'"), Int(2)})
					return ok
				}
			case "store-add":
				dep, other = show("Leaf.prototype").Object(), func() Object { return show("({ y: 1 })").Object() }
				make = func(o Object) bool { return r.jitStoreProp(o, r.Intern("zz"), Int(3), true, false, -1, 0) }
			case "array-length":
				dep, other = r.proto.array, func() Object { return show("[1, 2]").Object() }
				make = func(o Object) bool { return r.jitPlainWrite(cl, in, Obj(o), Int(3)) }
			}
			was, n := r.objShape(dep), r.objArrayLength(dep)
			if name == "weakmap" {
				// Engine-heap WeakMaps use ephemeron tables, so keying an
				// object does not alter its layout or invalidate code.
				if !make(dep) || r.objShape(dep) != was || r.objArrayLength(dep) != n || e.invalid {
					t.Errorf("weakmap set on depended object failed or broke layout: layout changed %v, length %d, work's code invalid %v", r.objShape(dep) != was, r.objArrayLength(dep), e.invalid)
				}
			} else if make(dep) || r.objShape(dep) != was || r.objArrayLength(dep) != n || e.invalid {
				t.Errorf("made on the object code depends on, without a frame: layout changed %v, length %d, work's code invalid %v", r.objShape(dep) != was, r.objArrayLength(dep), e.invalid)
			}
			o := other()
			keepValue(t, r, Obj(o)) // make runs a script, which may collect
			if !make(o) {
				countErrorf(t, "refused on an object no code depends on")
			}
		})
	}
}
