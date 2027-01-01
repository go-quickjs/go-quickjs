package vm

import (
	"fmt"
	"strings"
	"testing"
)

// TestSlackOutgrown pins the room a site's next object is made with, once
// its objects have grown: the room they came to need, in the object's own
// allocation while one has it (maxBlockRoom), and past that a table of
// its own made at that size, which no object carries and outgrows; a
// constructor's, once its first objects are built, what they used (slack
// tracking). A literal's is learned on the root its keys share; {}'s on
// its site's own record, the realm's root for {} keeping its fixed room.
// Room for maxSlack had been carried by every object of a site
// whose objects outgrew it, and outgrown: an object of twenty properties
// built as a tree held a third more than the interpreter's.
func TestSlackOutgrown(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, src string
		room      int
		inline    bool
	}{
		{"literal of six", `function f(fill) { let o = {z: 0}; if (fill) { o.a = 1; o.b = 2; o.c = 3; o.d = 4; o.e = 5; o.f = 6 } return o }`, 7, true},
		{"literal of twenty", `function f(fill) { let o = {z: 0}; if (fill) for (let k = 0; k < 20; k++) o["p" + k] = k; return o }`, 9, true},
		// {}'s site learns what its objects hold (literalkeys.go), but of a
		// table of names, a dictionary past the soft limit, nothing.
		{"{} of six", `function f(fill) { let o = {}; if (fill) { o.a = 1; o.b = 2; o.c = 3; o.d = 4; o.e = 5; o.f = 6 } return o }`, 6, true},
		{"{} of twenty", `function f(fill) { let o = {}; if (fill) for (let k = 0; k < 20; k++) o["p" + k] = k; return o }`, emptyLiteralRoom, true},
		{"constructor of six", `function C(fill) { if (fill) { this.a = 1; this.b = 2; this.c = 3; this.d = 4; this.e = 5; this.f = 6 } } function f(fill) { return new C(fill) }`, 6, true},
		{"constructor of twenty", `function C(fill) { if (fill) for (let k = 0; k < 20; k++) this["p" + k] = k } function f(fill) { return new C(fill) }`, 20, true},
		{"constructor of ninety", `function C(fill) { if (fill) for (let k = 0; k < 90; k++) this["p" + k] = k } function f(fill) { return new C(fill) }`, 90, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newTestRuntime(t, Config{})
			defer r.Close()
			v, err := r.Run(compileForTest(t, tt.src+`; for (let i = 0; i < 8; i++) f(true); f(false)`))
			if err != nil {
				t.Fatal(err)
			}
			o := v.Object()
			if room, inline := int(r.objValc(o)), r.objFlags(o)&objInlineProps != 0; room != tt.room || inline != tt.inline {
				// A collection reads the sample of a {} site that it lets go
				// of, here an object with only some of its names yet.
				countErrorf(t, "made with room for %d (inline %v), want %d (inline %v)", room, inline, tt.room, tt.inline)
			}
		})
	}
}

// An empty literal with learned room keeps that exact capacity even when
// its inline allocation has spare slots. Growing past it preserves every value.
func TestEmptyLiteralLearnedCapacity(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	for _, n := range []int{9, 10, 11, 12, 13, 15, 16, 17, 19, 20, 21, 22, 31, 47, 77, 78, 79, 90} {
		root := &shape{rootClass: emptyRootClass, tree: &shapeTree{rt: r, stats: new(ShapeStats)}}
		o := r.newShapedLiteral(root, ClassObject, n)
		if int(r.objValc(o)) != n || (r.objFlags(o)&objInlineProps != 0) != (n <= maxBlockRoom) {
			t.Fatalf("learned capacity %d: got %d slots, flags %x", n, r.objValc(o), r.objFlags(o))
		}
		for i := 0; i <= n; i++ {
			r.objAppendVal(o, Int(i))
		}
		for i, v := range r.objVals(o) {
			if v != Int(i) {
				t.Fatalf("learned capacity %d: slot %d lost its value", n, i)
			}
		}
	}
}

// A constructor's objects are made with room for the properties its body
// assigns to this by name, as many as V8 keeps in an object (maxRoom):
// Gameboy's emulator, of 215, had been made with room for 16 and grown
// four times. The first are given some to spare (spareRoom). A body that
// names more than its objects get -- a property in each branch of a switch
// -- has its objects made with what its first slackTracking used, as V8's
// slack tracking shrinks a map's instance size.
func TestSlackTracking(t *testing.T) {
	t.Parallel()
	var big strings.Builder
	big.WriteString("function Big() {")
	for i := 0; i < 215; i++ {
		fmt.Fprintf(&big, " this.p%d = %d;", i, i)
	}
	big.WriteString(" }")
	var sw strings.Builder
	sw.WriteString("function Sw(k) { this.k = k; switch (k % 40) {")
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&sw, " case %d: this.q%d = %d; break;", i, i, i)
	}
	sw.WriteString(" } }")
	r := newTestRuntime(t, Config{})
	defer r.Close()
	room := func(src string) int {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return int(r.objValc(v.Object()))
	}
	if _, err := r.Run(compileForTest(t, big.String()+"; "+sw.String())); err != nil {
		t.Fatal(err)
	}
	if n := room(`new Big()`); n != 215+spareRoom {
		t.Errorf("an object of 215 named properties made with room for %d", n)
	}
	if n := room(`for (let i = 1; i < 10; i++) new Big(); new Big()`); n != 215 {
		t.Errorf("after tracking, one made with room for %d", n)
	}
	if n := room(`new Sw(0)`); n != 41+spareRoom {
		t.Errorf("before tracking, Sw's object made with room for %d, want the 41 its body names and %d", n, spareRoom)
	}
	if n := room(`for (let i = 1; i < 10; i++) new Sw(i); new Sw(3)`); n != 2 {
		t.Errorf("after tracking, Sw's object made with room for %d, want the 2 its objects used", n)
	}
	// Given many more once the room is settled, by the code that made it,
	// one says little of the others: their room grows to spareRoom past
	// what the first used, by one object that leaves its allocation and one
	// whose values are in a table already.
	fill := "; " + strings.ReplaceAll(thisProps(90), "this", "o")
	if n := room(`function Few(n) { this.a = n } for (let i = 0; i < 10; i++) new Few(i); new Few(3)`); n != 1 {
		t.Errorf("Few's object made with room for %d, want the 1 its objects used", n)
	}
	for range 2 {
		if n := room(`{ const o = new Few(1)` + fill + ` } new Few(3)`); n != 1+spareRoom {
			t.Errorf("after one of Few's was given 90 more, the next made with room for %d, want %d", n, 1+spareRoom)
		}
	}
}

// The room a constructor's objects are given counts what the classes it
// extends name, and what its first objects were given once built, by the code
// that made them, not what an object another function constructs with its
// prototype was, as TypeScript's __extends makes a class's: none of either's
// outgrow it, so that no layout of theirs is apart. An object made after them
// has what they came to, and one given more than its first had to spare
// leaves its layout apart.
func TestFirstRooms(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, src string
		room      int
		apart     bool
	}{
		{"given more once built", `class A { constructor() { this.a = 1 } }
			mk = () => { const o = new A; o.b = 1; o.c = 1; o.d = 1; o.e = 1; return o }`, 5, false},
		{"a class's and its parents'", `class A { constructor() { this.a = 1; this.b = 1; this.c = 1; this.d = 1 } }
			class B extends A { constructor() { super(); this.e = 1; this.f = 1; this.g = 1; this.h = 1 } }
			class C extends B { constructor() { super(); this.i = 1; this.j = 1; this.k = 1; this.l = 1 } }
			mk = () => new C`, 12, false},
		{"a class's without a constructor", `class A { constructor() { this.a = 1; this.b = 1; this.c = 1; this.d = 1 } } class B extends A {}
			mk = () => { const o = new B; o.e = 1; return o }`, 5, false},
		{"a class's made anew each time, and its prototype", `class A { constructor() { this.a = 1; this.b = 1 } }
			mk = () => new (class extends A { constructor() { super(); this.c = 1 } })`, 4, false},
		{"fields", `class A { a = 1; b = 1; c = 1; d = 1; e = 1 } mk = () => new A`, 5, false},
		{"a parent's of a class made with its prototype", `function A() { this.a = 1; this.b = 1 }
			function __() { this.constructor = B } function B() { A.call(this) }
			__.prototype = A.prototype; B.prototype = new __;
			` + strings.ReplaceAll(thisProps(20), "this", "B.prototype") + `
			mk = () => new A`, 2, false},
		{"another in each object", `function A() { this.a = 1 } let n = 0;
			mk = () => { const o = new A; n++; if (n % 2) o.b = 1; else { o.c = 1; o.d = 1 } return o }`, 3, false},
		{"more than there is to spare", `function A() { this.a = 1 }
			mk = () => { const o = new A; for (const k of "bcdefghijkl") o[k] = 1; return o }`, 12, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{})
			v, err := r.Run(compileForTest(t, "var mk; "+tt.src+"; for (let i = 0; i < 20; i++) mk(); mk()"))
			if err != nil {
				t.Fatal(err)
			}
			o := v.Object()
			if n := int(r.objValc(o)); n != tt.room {
				t.Errorf("made with room for %d, want %d", n, tt.room)
			}
			if r.objShape(o).isApart() != tt.apart {
				t.Errorf("its layout apart: %v, want %v", !tt.apart, tt.apart)
			}
		})
	}
}
