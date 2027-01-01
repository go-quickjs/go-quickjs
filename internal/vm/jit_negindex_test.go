//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"testing"
)

// negIndexSrc's readers read an array's element before its start once
// the array is empty, or by an offset below 0: the key is the name "-1",
// not an index, which no array, nor Array.prototype or Object.prototype,
// has, so the read is undefined.
const negIndexSrc = `
function top(s) { return s[s.length - 1]; }
function last(xs) { return xs[xs.length - 1] || null; }
function at(a, k) { return a[k]; }
function Path() { this.contexts = []; this.ctx = 0; }
Path.prototype.setContext = function (c) { this.ctx = c; return this; };
function popContext() {
	this.contexts.pop();
	this.setContext(this.contexts[this.contexts.length - 1]);
	return this.ctx;
}
Path.prototype.popContext = popContext;
var p = new Path();
function drive(i) {
	var s = i % 3 == 0 ? [i] : [];
	var a = [i, i + 1, i + 2];
	p.contexts.length = 0;
	p.contexts.push(i);
	if (i % 2 == 0) p.contexts.push(i + 1);
	return [top(s), last(s), at(a, -1), at(a, -(i % 4)), at(a, 0 * -1), at(a, (i % 2) * -0),
		at(a, -0.5), at(a, NaN), p.popContext()].map(String).join(",");
}
`

// negIndexWant is drive(i)'s answer when nothing has an "-1" or other
// negative key: -0 is index 0, and the rest undefined.
func negIndexWant(i int) string {
	s := "undefined"
	if i%3 == 0 {
		s = fmt.Sprint(i)
	}
	l := "null"
	if i%3 == 0 && i != 0 {
		l = fmt.Sprint(i)
	}
	neg := "undefined"
	if i%4 == 0 {
		neg = fmt.Sprint(i)
	}
	pop := "undefined"
	if i%2 == 0 {
		pop = fmt.Sprint(i)
	}
	return fmt.Sprintf("%s,%s,undefined,%s,%d,%d,undefined,undefined,%s", s, l, neg, i, i, pop)
}

// TestJITNegativeIndexAnsweredInPlace holds that a plain array's read at an
// integer index below 0 -- a name, "-1", which no array or prototype of
// the realm's has -- is undefined in native code with no exit to Go, as a
// read past its length is (ssa.GoElemCell): stackTop's, getLast's and
// popContext's reads of an emptied array's [length - 1] had each left
// native code. -0 is index 0, and a key not an integer keeps its own path.
func TestJITNegativeIndexAnsweredInPlace(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			want, r := negIndexRuntimes(t)
			const calls = 300
			var before uint64
			for i := range calls {
				if i == calls/2 {
					before = r.RegNativeStats().HostOps["get_index"]
				}
				for k, rt := range []*Runtime{want, r} {
					if got := negIndexCall(t, rt, i); got != negIndexWant(i) {
						t.Fatalf("runtime %d, call %d: %s, want %s", k, i, got, negIndexWant(i))
					}
				}
			}
			st := r.RegNativeStats()
			if st.Entries == 0 {
				t.Fatal("drive never ran natively")
			}
			if n := st.HostOps["get_index"] - before; n != 0 {
				t.Errorf("%d host exits at get_index in %d calls once warm, want none: %v", n, calls/2, st.HostOps)
			}
		})
	}
}

// negOwnSrc's reader reads before the start of arrays with keys of their
// own, as a syntax tree's node lists have their positions: a shared
// layout's (pos, end), and a unique one's, an array that lost its first.
const negOwnSrc = `
function elementAt(a, k) { return a[a.length + k]; }
function list(i) {
	var a = i % 2 ? [] : [i];
	a.pos = i;
	a.end = i + 1;
	if (i % 3 == 0) delete a.pos;
	return a;
}
function driveOwn(i) {
	var a = list(i);
	return String(elementAt(a, -1)) + "," + String(elementAt(a, -2));
}
`

// TestJITNegativeIndexOwnKeysAnsweredInPlace holds that an array's own
// keys, none a number's name, keep no read before its start from being
// undefined in native code, with no exit to Go: TypeScript's elementAt
// reads its node lists, which have their positions as keys, so.
func TestJITNegativeIndexOwnKeysAnsweredInPlace(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			want, r := negIndexRuntimes(t)
			for _, rt := range []*Runtime{want, r} {
				if _, err := rt.Run(compileForTest(t, negOwnSrc)); err != nil {
					t.Fatal(err)
				}
			}
			// Counted over every call: code that exits at each read is
			// soon thrown away for a form that leaves through Go.
			const calls = 300
			for i := range calls {
				w := "undefined,undefined"
				if i%2 == 0 {
					w = fmt.Sprintf("%d,undefined", i)
				}
				for k, rt := range []*Runtime{want, r} {
					fn, err := rt.GetProp(Obj(rt.Global()), rt.Intern("driveOwn"))
					if err != nil {
						t.Fatal(err)
					}
					v, err := rt.Call(fn, Undefined, []Value{Float(float64(i))})
					if got := regNativeShow(rt, v, err); got != w {
						t.Fatalf("runtime %d, call %d: %s, want %s", k, i, got, w)
					}
				}
			}
			st := r.RegNativeStats()
			if st.Entries == 0 {
				t.Fatal("driveOwn never ran natively")
			}
			if n := st.HostOps["get_index"]; n != 0 {
				t.Errorf("%d host exits at get_index in %d calls, want none: %v", n, calls, st.HostOps)
			}
		})
	}
}

// TestJITNegativeIndexSeesItsKey holds that a negative index's read sees
// a property of that name wherever one is -- on Array.prototype, on
// Object.prototype, on the array itself, on a prototype the array was
// given -- once code has answered it undefined: the interpreter's answer
// each time, as is a read at another number that is no index, NaN, a
// fraction or Infinity, whose name a prototype has. A typed array's negative index is a canonical numeric key,
// never looked up on its prototype: undefined, whatever has "-1".
func TestJITNegativeIndexSeesItsKey(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	cases := []struct{ name, setup, read, want string }{
		{"Array.prototype", `Array.prototype[-1] = 7`, `String(at([1, 2], -1))`, "7"},
		{"Object.prototype", `Object.prototype["-1"] = 8`, `String(at([1, 2], -1))`, "8"},
		{"own", `var o = [1, 2]; o["-1"] = 9`, `String(at(o, -1))`, "9"},
		{"setPrototypeOf", `var o = [1, 2]; Object.setPrototypeOf(o, {"-1": 10})`, `String(at(o, -1))`, "10"},
		{"NaN", `Object.prototype.NaN = 13`, `String(at([1, 2], NaN))`, "13"},
		{"fraction", `Array.prototype["-0.5"] = 14`, `String(at([1, 2], -0.5))`, "14"},
		{"Infinity", `Object.defineProperty(Array.prototype, "Infinity", {get() { return 15; }})`, `String(at([1, 2], 1 / 0))`, "15"},
		{"index", `Array.prototype[5] = 16`, `String(at([1, 2], 5))`, "16"},
		{"minus zero", `Array.prototype[0] = 17`, `String(at([], -0))`, "17"},
		{"proxy", `var o = new Proxy([1, 2], {get(t, k) { return k === "-1" ? 18 : t[k]; }})`, `String(at(o, -1))`, "18"},
		{"exponent", `Array.prototype["1e+21"] = 19`, `String(at([1, 2], 1e21))`, "19"},
		{"past the last index", `Array.prototype["4294967295"] = 20`, `String(at([1, 2], 4294967295))`, "20"},
		{"own NaN", `var o = [1, 2]; o.pos = 0; o.NaN = 21`, `String(at(o, NaN))`, "21"},
		{"own key added", `var o = [1, 2]; o.pos = 0; at(o, -1); o["-1"] = 22`, `String(at(o, -1))`, "22"},
		{"unique layout", `var o = [1, 2]; o.pos = 0; o.end = 1; delete o.pos; at(o, -1); o["-1"] = 23`, `String(at(o, -1))`, "23"},
		{"Array.prototype's new layout", `Array.prototype.x = 1; at([1, 2], -1); Array.prototype[-1] = 24`, `String(at([1, 2], -1))`, "24"},
		{"Object.prototype's new layout", `Object.prototype.x = 1; at([1, 2], -1); Object.prototype[-1] = 25`, `String(at([1, 2], -1))`, "25"},
		{"Array.prototype's prototype", `Object.setPrototypeOf(Array.prototype, {"-1": 26})`, `String(at([1, 2], -1))`, "26"},
		{"typed", `Object.prototype["-1"] = 11; Array.prototype[-1] = 12; var o = new Int8Array(3)`, `String(at(o, -1))`, "undefined"},
	}
	for _, marking := range []bool{false, true} {
		for _, c := range cases {
			t.Run(fmt.Sprintf("marking=%v/%s", marking, c.name), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				want, r := negIndexRuntimes(t)
				for k, rt := range []*Runtime{want, r} {
					// Warm: the readers' code answers [-1] undefined first.
					for i := range 100 {
						if got := negIndexCall(t, rt, i); got != negIndexWant(i) {
							t.Fatalf("runtime %d, call %d: %s, want %s", k, i, got, negIndexWant(i))
						}
					}
					if _, err := rt.Run(compileForTest(t, c.setup)); err != nil {
						t.Fatal(err)
					}
					for range 3 {
						v, err := rt.Run(compileForTest(t, c.read))
						if got := regNativeShow(rt, v, err); got != c.want {
							t.Errorf("runtime %d: %s, want %s", k, got, c.want)
						}
					}
				}
			})
		}
	}
}

// TestLayoutsKnownNumberless: a layout is known to have no key that is a number's name
// (shapeNumberless) once its keys have been looked at and only where they stay as they
// are, and the layout the next key gives the object is not.
func TestLayoutsKnownNumberless(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	object := func(src string) Object {
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return v.Object()
	}
	const own = `var a = [1, 2]; a.pos = 0; a.end = 1; delete a.pos; a`
	for _, c := range []struct {
		name, src   string
		as          func(s *shape, o Object)
		found, kept bool
	}{
		{"shared", `var a = [1, 2]; a.pos = 0; a`, nil, true, true},
		{"its own", own, nil, true, false},
		{"its own, remembered", own, func(s *shape, o Object) { remember(s) }, true, true},
		{"its own, remembered as a realm is made", own, func(s *shape, o Object) { remember(s); s.tree.building = true }, true, false},
		{"a dictionary's", own, func(s *shape, o Object) {
			// Marked as kept, which none that changes in place is (remember).
			l := newLooseShape(s.proto, slices.Clone(s.keys[:s.n]))
			l.marks |= shapeSeen
			r.objSetShape(o, l)
		}, false, false},
		{"Array.prototype", `Array.prototype.x = 1; Array.prototype`, nil, true, true},
		{"Object.prototype", `Object.prototype.x = 1; Object.prototype`, nil, true, true},
	} {
		o := object(c.src)
		if c.as != nil {
			c.as(r.objShape(o), o)
		}
		s := r.objShape(o)
		if s.numberless() {
			t.Errorf("%s: known before its keys are looked at", c.name)
		}
		if found := r.jitNegKeys(o); found != c.found || s.numberless() != c.kept || r.objShape(o) != s {
			t.Errorf("%s: found %v and kept %v, want %v and %v", c.name, found, s.numberless(), c.found, c.kept)
		}
		s.tree = r.shapes
		r.shapes.building = false
		r.objSetOwnRaw(o, r.atoms.intern("-1"), Float(1), propDefault)
		if now := r.objShape(o); now.numberless() || r.jitNegKeys(o) {
			t.Errorf("%s: known to have no such key with -1", c.name)
		}
	}
}

// negIndexRuntimes are the interpreter's runtime and one whose JIT
// compiles at the first call, each having run negIndexSrc.
func negIndexRuntimes(t *testing.T) (want, r *Runtime) {
	t.Helper()
	want, r = newTestRuntime(t, Config{}), jitRuntimeForTest(t, Config{JIT: true})
	for _, rt := range []*Runtime{want, r} {
		if _, err := rt.Run(compileForTest(t, negIndexSrc)); err != nil {
			t.Fatal(err)
		}
	}
	return want, r
}

// negIndexCall is drive(i) in r, as text.
func negIndexCall(t *testing.T, r *Runtime, i int) string {
	t.Helper()
	fn, err := r.GetProp(Obj(r.Global()), r.Intern("drive"))
	if err != nil {
		t.Fatal(err)
	}
	v, err := r.Call(fn, Undefined, []Value{Float(float64(i))})
	return regNativeShow(r, v, err)
}
