package vm

import (
	"runtime"
	"runtime/debug"
	"testing"
)

// TestChainLinks runs testdata/chain_links.js: an object in the middle of a
// chain that was read is given a prototype, and what is changed on that
// prototype, or on what its own chain comes to, is found by every reader of
// the chain -- a property read, an addition, a construction, in, for-in, the
// array iterator's loops and patterns, JSON's elements, instanceof -- in the
// interpreter, its handlers in native code and in Go, and in code compiled
// for a debugger. TestJITChainLinks runs it in the JIT's tiers.
func TestChainLinks(t *testing.T) {
	t.Parallel()
	interpreterAnswers(t, "chain_links", "chainLinks()")
}

// chainScript runs src in a runtime made with cfg and returns its value as a
// string.
func chainScript(t *testing.T, cfg Config, src string) string {
	t.Helper()
	r := newTestRuntime(t, cfg)
	defer r.Close()
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	return r.strGo(v.String())
}

// TestChainSwapped has two objects change places as each other's prototype,
// their chains read before and after, and a property added to each in turn
// found below. Each was once on the other's list of the objects whose chains
// go through it: a walk of the lists that does not end there takes the whole
// test process down with it, by a stack overflow no recover catches, which is
// why the program has a runtime and a test of its own.
func TestChainSwapped(t *testing.T) {
	t.Parallel()
	const src = `
var A = { a: 1 }, B = { b: 1 };
function read(o) { return o.none }
function warm(o) { for (var i = 0; i < 20; i++) read(o) }
Object.setPrototypeOf(A, B); warm(Object.create(A)); warm(Object.create(Object.create(A)));
Object.setPrototypeOf(A, null); Object.setPrototypeOf(B, A);
warm(Object.create(B)); warm(Object.create(Object.create(B)));
A.none = 5;
var s = '' + read(Object.create(B));
B.none = 6;
s + ',' + read(Object.create(B))`
	for _, native := range []bool{true, false} {
		if got := chainScript(t, Config{}.withNative(native), src); got != "5,6" {
			t.Errorf("native %v: %s, want 5,6", native, got)
		}
	}
}

// TestChainDeep reads through a chain of 400,000 prototypes, one read of a
// property four above as each is made or none until the last, changes the
// one at the top and reads again, on a stack that has not room for a call to
// each: a chain is as long as a program makes it, and a stack overflow ends
// the process.
func TestChainDeep(t *testing.T) {
	// Serial: the process's stack limit.
	defer debug.SetMaxStack(debug.SetMaxStack(8 << 20))
	for _, each := range []string{"false", "true"} {
		got := chainScript(t, Config{}, `
var top = { x: 0, y: 0 }, p = top;
function near(o) { return o.x }
function far(o) { return o.y }
for (var i = 0; i < 400000; i++) { p = i & 3 ? { __proto__: p, k: i } : { __proto__: p, x: i }; if (`+each+`) near(p) }
var q = Object.create(p), v;
for (var i = 0; i < 9; i++) v = far(q);
top.z = 5;
var s = v + ',' + far(q);
top.y = 1; s += ',' + far(q);
Object.setPrototypeOf(top, { y: 2 }); delete top.y;
s + ',' + far(q)`)
		if got != "0,0,1,2" {
			t.Errorf("read as each is made %s: %s, want 0,0,1,2", each, got)
		}
	}
}

// TestChainUsersBounded gives an object one prototype and another in turn,
// 5,000 times, its chain's cell asked for each time, among 100 others that
// keep theirs: each prototype's list of the objects whose chains go through
// it stays within twice those that do, and holds each of the 100, whose
// cells a change of the prototype reaches; and the object that moves, given
// each prototype 2,500 times, is on the list it ends on once when that has
// next filled.
func TestChainUsersBounded(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	p, q, c, x := r.NewObject(), r.NewObject(), r.NewObject(), r.Intern("x")
	var others []Object
	below := func(n int) {
		t.Helper()
		for range n {
			o := r.NewObject()
			if !r.setProtoOfChecked(o, Obj(p)) || r.chainCell(o) == nil {
				t.Fatal("an object below p has no cell")
			}
			others = append(others, o)
		}
	}
	list := func(o Object) (all, moves int) {
		users := infoOf[struct{}](r.objShape(o)).users
		for _, w := range users {
			if w == c {
				moves++
			}
		}
		return len(users), moves
	}
	below(100)
	for i := range 5000 {
		to := p
		if i&1 == 0 {
			to = q
		}
		if !r.setProtoOfChecked(c, Obj(to)) || r.chainCell(c) == nil {
			t.Fatal("the object that moves has no cell")
		}
	}
	pn, _ := list(p)
	qn, _ := list(q)
	t.Logf("p's list has %d entries, q's %d", pn, qn)
	if pn < 101 || pn > 256 {
		t.Errorf("p's list has %d entries for 101 objects", pn)
	}
	if qn > 64 {
		t.Errorf("q's list has %d entries for no object", qn)
	}
	below(300)
	if all, moves := list(p); moves != 1 || all != 401 {
		t.Errorf("p's list has the object that moved %d times, of %d entries for 401 objects", moves, all)
	}
	cells := []*protoCell{r.chainCell(c)}
	for _, o := range others {
		cells = append(cells, r.chainCell(o))
	}
	if err := r.SetProp(Obj(p), x, Int(1)); err != nil {
		t.Fatal(err)
	}
	for i, cell := range cells {
		if cell.valid {
			t.Fatalf("a change of p left the cell of object %d of %d valid", i, len(cells))
		}
	}
	runtime.KeepAlive(others)
}
