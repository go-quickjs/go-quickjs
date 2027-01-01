package vm

import (
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// A for-of's cursor and its object -- every for-of's, spread's and array
// destructuring's -- are 56 bytes, and what only for-in walks is kept apart in
// its own cursor's allocation, which fits 192 bytes.
func TestCursorSizes(t *testing.T) {
	t.Parallel()
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Skip("sizes of a 64-bit build")
	}
	if size := unsafe.Sizeof(iterObject{}); size != 56 {
		t.Errorf("iterObject is %d bytes, want 56", size)
	}
	if size := unsafe.Sizeof(forInObject{}); size > 192 {
		t.Errorf("forInObject is %d bytes, want at most 192", size)
	}
}

// TestCursorOneAllocation pins that a for-of's cursor is one allocation of
// 96 bytes, and a for-in's one of at most 192, with nothing else made for
// either: a loop over an array and one over an object's keys.
func TestCursorOneAllocation(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Skip("sizes of a 64-bit build")
	}
	r := newTestRuntime(t, Config{})
	defer r.Close()
	arr := Obj(r.newArrayFrom([]Value{Int(1), Int(2), Int(3)}))
	if n := allocsPerRun(t, r, 100, heap.ExoticHdrSize, func() {
		cur, err := r.startForOf(arr)
		if err != nil || r.cursorOf(cur) == nil || r.cursorOf(cur).arr == 0 {
			t.Fatal("no cursor over the array")
		}
	}); n != 1 && allocsOrdinary() {
		t.Errorf("a for-of's cursor over an array: %v allocations, want 1", n)
	}
	for _, tt := range []struct{ src, want string }{
		{`var s = 0; for (const x of [1, 2, 3]) s += x; s`, "6"},
		{`var s = ''; for (const k in {a: 1, b: 2}) s += k; s`, "ab"},
		{`var s = ''; for (const k in [5, 6]) s += k; for (const k in 'xy') s += k; s`, "0101"},
		{`var o = {a: 1, b: 2, c: 3}, s = ''; for (const k in o) { delete o.c; s += k } s`, "ab"},
		{`var [a, , b] = new Set([1, 2, 3]); a + b`, "4"},
		{`function* g() { yield 1; yield 2 } [...g(), ...'ab'].join()`, "1,2,a,b"},
	} {
		v, err := r.Run(compileForTest(t, tt.src))
		if err != nil {
			t.Fatalf("%s: %v", tt.src, err)
		}
		if got, _ := r.ToString(v); r.strGo(got) != tt.want {
			t.Errorf("%s = %s, want %s", tt.src, r.strGo(got), tt.want)
		}
	}
}

// A for-in walks its keys in its loop's step (regIterNext, iterNext's
// walk): each answer is Node v26.10.0's -- an object's keys,
// an array's with holes and an index its prototype has, keys deleted and
// added and an array shortened during the walk, a string's indices, an
// inherited key, an array's index and named keys, twenty keys -- but for
// a proxy's, whose has trap the walk calls before each key once the
// target's layout changed (Node asks for its own property descriptor
// instead, and calls no has trap: "a|" and "a"), and whose throw ends it.
func TestTreeForInAsInterpreter(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ src, want string }{
		{"var o = { a: 1, b: 2, c: 3 }, s = ''; for (var k in o) s += k + o[k]; return s", "a1b2c3"},
		{"var a = [1, , 3, 4], s = ''; for (var k in a) s += k + ':' + a[k] + ','; return s", "0:1,2:3,3:4,"},
		{"Array.prototype[1] = 'p'; var a = [1, , 3], s = ''; for (var k in a) s += k; delete Array.prototype[1]; return s", "021"},
		{"var o = { a: 1, b: 2, c: 3, d: 4 }, s = ''; for (var k in o) { s += k; if (k == 'a') delete o.c } return s", "abd"},
		{"var o = { a: 1, b: 2 }, s = ''; for (var k in o) { s += k; o.z = 1 } return s", "ab"},
		{"var a = [0, 1, 2, 3, 4], s = ''; for (var k in a) { s += k; if (k == '1') a.length = 3 } return s", "012"},
		{"var s = ''; for (var k in 'abc') s += k; return s", "012"},
		{"var p = Object.create({ inh: 1 }); p.own = 2; var s = ''; for (var k in p) s += k; return s", "owninh"},
		{"var log = [], t = { a: 1, b: 2 }; var px = new Proxy(t, { has(o, k) { log.push('has ' + String(k)); return k in o } }); var s = ''; for (var k in px) { s += k; delete t.b } return s + '|' + log.join()", "a|has a,has b"},
		{"var t = { a: 1, b: 2 }; var px = new Proxy(t, { has() { throw new RangeError('h') } }); var s = ''; try { for (var k in px) { s += k; delete t.b } } catch (e) { s += e.name } return s", "RangeError"},
		{"var o = {}; for (var i = 0; i < 20; i++) o['k' + i] = i; var s = 0; for (var k in o) s += o[k]; return s", "190"},
		{"var a = []; a[5] = 5; a[2] = 2; a.x = 'x'; var s = ''; for (var k in a) s += k + ','; return s", "2,5,x,"},
	} {
		r := newTestRuntime(t, Config{})
		v, err := r.Run(compileForTest(t, "(function () { var r; for (var j = 0; j < 3; j++) r = (function () { "+tc.src+" })(); return r })()"))
		if err != nil {
			t.Fatalf("%s: %v", tc.src, err)
		}
		if got, _ := r.ToString(v); r.strGo(got) != tc.want {
			t.Errorf("%s = %q, want %q", tc.src, r.strGo(got), tc.want)
		}
		r.Close()
	}
}

// A loop steps a Map's or a Set's iterator of its realm itself
// (regStepNext, as stepIter's case steps one): each answer is Node
// v26.10.0's -- a Map's values, keys and entries, a Set's,
// entries deleted, added and cleared during the walk, the iterators'
// next replaced on their prototype and on one iterator, which Go's step
// calls, and a walk left by break and taken up again.
func TestTreeMapIterAsInterpreter(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ src, want string }{
		{"var m = new Map([[1, 'a'], [2, 'b'], [3, 'c']]), s = ''; for (var v of m.values()) s += v; return s", "abc"},
		{"var m = new Map([[1, 'a'], [2, 'b']]), s = ''; for (var k of m.keys()) s += k; for (var e of m) s += e[0] + e[1]; for (var e of m.entries()) s += e.join('='); return s", "121a2b1=a2=b"},
		{"var t = new Set([3, 1, 2]), s = ''; for (var v of t) s += v; for (var v of t.values()) s += v; for (var e of t.entries()) s += e.join(); return s", "3123123,31,12,2"},
		{"var m = new Map([[1, 1], [2, 2], [3, 3], [4, 4]]), s = ''; for (var [k] of m) { s += k; if (k == 1) { m.delete(2); m.set(5, 5) } } return s", "1345"},
		{"var m = new Map([[1, 1], [2, 2]]), s = ''; for (var v of m.values()) { s += v; if (v == 1) m.clear() } return s + m.size", "10"},
		{"var m = new Map([[1, 1], [2, 2]]); var it = m.values(); var P = Object.getPrototypeOf(it), orig = P.next; P.next = function () { var r = orig.call(this); if (!r.done) r.value *= 10; return r }; var s = ''; for (var v of it) s += v + ','; P.next = orig; return s", "10,20,"},
		{"var m = new Map([[1, 1], [2, 2]]); var it = m.values(); it.next = function () { return { done: true } }; var s = 'x'; for (var v of it) s += v; return s", "x"},
		{"var t = new Set(); for (var i = 0; i < 50; i++) t.add(i); var s = 0; for (var v of t) { s += v; if (v % 10 == 0) t.delete(v + 1) } return s", "1120"},
		{"var m = new Map([[1, 'a'], [2, 'b'], [3, 'c']]), s = ''; var it = m.values(); for (var v of it) { s += v; break } for (var v of it) s += v; return s", "abc"},
	} {
		r := newTestRuntime(t, Config{})
		v, err := r.Run(compileForTest(t, "(function () { var r; for (var j = 0; j < 3; j++) r = (function () { "+tc.src+" })(); return r })()"))
		if err != nil {
			t.Fatalf("%s: %v", tc.src, err)
		}
		if got, _ := r.ToString(v); r.strGo(got) != tc.want {
			t.Errorf("%s = %q, want %q", tc.src, r.strGo(got), tc.want)
		}
		r.Close()
	}
}

// cursorOf, which asks for an object's class and not for its payload's type,
// finds the state that the type says, in each cursor there is: over an array, a
// generator, a Map's iterator and any other, of a loop over keys, and in one
// released. What is no cursor has none, and neither has an object's element
// record, which is of the class: cursorOf tells it by its value's tag, cursorAny
// by its payload.
func TestCursorOfEveryKind(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	run := func(src string) Value {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		if v.IsHeapRef() {
			r.heap.PinValue(v.HeapValue())
		}
		return v
	}
	for _, tt := range []struct {
		src   string
		start func(Value) (Value, error)
		forIn bool
	}{
		{`[1, 2]`, r.startForOf, false},
		{`(function* () { yield 1 })()`, r.startForOf, false},
		{`new Map([[1, 2]])`, r.startForOf, false},
		{`({ [Symbol.iterator]() { return { next() { return { done: true } } } } })`, r.startForOf, false},
		{`'ab'`, r.startForOf, false},
		{`({ a: 1, b: 2 })`, r.startForIn, true},
		{`[1, 2]`, r.startForIn, true},
		{`null`, r.startForIn, true},
	} {
		cur, err := tt.start(run(tt.src))
		if err != nil {
			t.Fatalf("%s: %v", tt.src, err)
		}
		r.heap.PinValue(cur.HeapValue())
		for _, released := range []bool{false, true} {
			if released {
				r.loopEnded(cur)
			}
			st := r.cursorOf(cur)
			if st == nil || st != r.cursorAny(cur) || st.forIn != tt.forIn || st.released != released {
				t.Errorf("a cursor of %s, released %v: %p, its payload's type says %p", tt.src, released, st, r.cursorAny(cur))
			}
		}
	}
	for _, src := range []string{`1`, `'a'`, `undefined`, `({})`, `[1]`, `new Map`, `[1][Symbol.iterator]()`, `(function* () {})()`, `new Uint8Array(1)`, `(() => 1)`} {
		if st := r.cursorOf(run(src)); st != nil {
			t.Errorf("%s has a cursor's state", src)
		}
	}
	o := run(`({ 3: 'a', 70: 'b', 1000: 'c' })`).Object()
	box, _ := r.recordRefOf(o)
	if r.ordElemsOfRef(box) == nil || r.objClass(Object(box)) != ClassCursor {
		t.Fatal("the object's element record is no object of a cursor's class")
	}
	if st := r.cursorOf(elemsRecordValue(box)); st != nil {
		t.Error("an element record, as its slot has it, has a cursor's state")
	}
	if st := r.cursorAny(Obj(Object(box))); st != nil {
		t.Error("an element record's reference has a cursor's state")
	}
}
