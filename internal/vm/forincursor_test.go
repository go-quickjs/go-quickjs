package vm

import (
	"runtime"
	"testing"
)

// forInCursorTestSrc runs loops around, inside and after one another, which
// a used cursor must not confuse: one in another, over the same object and
// over others; over null, undefined, an array, a string and a number; left
// by a break, a return and a throw; with keys deleted and added as they go;
// stopped in a generator while others run; with a proxy's traps running
// loops at their start and in their steps, and throwing; and in recursion.
// Three rounds, so that native code meets them too.
const forInCursorTestSrc = `
const out = []
function keys(o) { const r = []; for (const k in o) r.push(k); return r.join() }
const a = { x: 1, y: 2, z: 3 }, b = { p: 1, q: 2 }
for (let r = 0; r < 3; r++) {
  out.push(keys(a), keys(b), keys(null), keys(undefined), keys(a), keys([7, 8, 9]), keys('hi'), keys(5))
  // One inside another, over the same object and over another.
  let s = ''
  for (const i in a) for (const j in b) s += i + j + ' '
  for (const i in a) for (const j in a) s += i + j + ' '
  out.push(s)
  // A loop inside a loop's body, finished, and the outer one going on.
  s = ''
  for (const i in a) { s += i + ':' + keys(b) + ':' + keys(null) + ';' }
  out.push(s)
  // A loop left by a break, the next taking none of its keys.
  s = ''
  for (const i in a) { s += i; break }
  for (const i in b) { s += i }
  for (const i in a) { for (const j in b) { s += j; break } s += i }
  out.push(s)
  // Left by a return.
  function first(o) { for (const k in o) return k }
  out.push(first(a), first(b), first({}), keys(a))
  // Left by a throw, and caught in the loop around it.
  s = ''
  for (const i in a) {
    try { for (const j in b) { s += j; throw new Error(i) } } catch (e) { s += e.message }
  }
  out.push(s)
  // A loop over null inside one, and one started before null's first step.
  s = ''
  for (const i in a) { for (const j in null) s += 'no'; for (const j in b) s += j; s += i }
  out.push(s)
  // Deleted and added as the loop goes.
  const d = { a: 1, b: 2, c: 3, d: 4 }
  s = ''
  for (const k in d) { s += k; delete d.c; d.e = 5 }
  out.push(s, keys(d))
  // A generator stopped in its loop while others run, and left there.
  function* g(o) { for (const k in o) yield k }
  const g1 = g(a), g2 = g(b)
  s = g1.next().value + g2.next().value + keys(a) + g1.next().value + keys(b) + g2.next().value
  s += g1.next().value + g1.next().done + g2.next().done + keys(a)
  const g3 = g(a); g3.next(); g3.return(1)
  s += keys(b)
  out.push(s)
  // A proxy whose traps run loops, in the loop's start and in its steps.
  const seen = []
  const p = new Proxy({ m: 1, n: 2 }, {
    ownKeys(t) { seen.push(keys(b)); return Reflect.ownKeys(t) },
    getOwnPropertyDescriptor(t, k) { keys(a); return Reflect.getOwnPropertyDescriptor(t, k) },
  })
  for (const k in p) seen.push(k + keys(b))
  out.push(seen.join('/'))
  // A trap that throws in a step.
  const q = new Proxy({ m: 1 }, { getOwnPropertyDescriptor() { throw new RangeError('trap') } })
  try { for (const k in q) out.push('no') } catch (e) { out.push(e.name) }
  out.push(keys(a))
  // Recursion, each level in its loop.
  function walk(o) { let s = ''; for (const k in o) s += typeof o[k] === 'object' ? k + '(' + walk(o[k]) + ')' : k; return s }
  out.push(walk({ a: { b: { c: 1, d: 2 }, e: 3 }, f: { g: 4 } }))
  // A prototype's keys, shadowed and not.
  function P() { this.own = 1 }
  P.prototype.up = 1; P.prototype.own = 2
  out.push(keys(new P()))
}
out.join('|')
`

// forInCursorTestWant is Node's answer.
const forInCursorTestWant = "x,y,z|p,q|||x,y,z|0,1,2|0,1||xp xq yp yq zp zq xx xy xz yx yy yz zx zy zz |x:p,q:;y:p,q:;z:p,q:;|xpqpxpypz|x|p||x,y,z|pxpypz|pqxpqypqz|abd|a,b,d,e|xpx,y,zyp,qqztruetruex,y,zp,q|p,q/mp,q/np,q|RangeError|x,y,z|a(b(cd)e)f(g)|own,up|x,y,z|p,q|||x,y,z|0,1,2|0,1||xp xq yp yq zp zq xx xy xz yx yy yz zx zy zz |x:p,q:;y:p,q:;z:p,q:;|xpqpxpypz|x|p||x,y,z|pxpypz|pqxpqypqz|abd|a,b,d,e|xpx,y,zyp,qqztruetruex,y,zp,q|p,q/mp,q/np,q|RangeError|x,y,z|a(b(cd)e)f(g)|own,up|x,y,z|p,q|||x,y,z|0,1,2|0,1||xp xq yp yq zp zq xx xy xz yx yy yz zx zy zz |x:p,q:;y:p,q:;z:p,q:;|xpqpxpypz|x|p||x,y,z|pxpypz|pqxpqypqz|abd|a,b,d,e|xpx,y,zyp,qqztruetruex,y,zp,q|p,q/mp,q/np,q|RangeError|x,y,z|a(b(cd)e)f(g)|own,up"

// Loops answer as Node does, whichever cursor they are given.
func TestForInCursor(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	v, err := r.Run(compileForTest(t, forInCursorTestSrc))
	r.Close()
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != forInCursorTestWant {
		t.Errorf("got\n%s\nwant\n%s", got, forInCursorTestWant)
	}
}

// A loop takes the last loop's cursor once that has finished: loops run one
// after another make one cursor between them, not one each.
func TestForInCursorUsedAgain(t *testing.T) {
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `
		var o = { a: 1, b: 2, c: 3 }
		function loops(n) {
			var c = 0
			for (var i = 0; i < n; i++)
				for (var k in o) c++
			return c
		}
		loops(100)`)); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	a := figuresOf(r)
	v, err := r.Run(compileForTest(t, `loops(10000)`))
	b := a.since(t, r, few)
	if err != nil || v.Number() != 30000 {
		t.Fatalf("= %v, %v", v, err)
	}
	if n := b.mallocs; n > 1000 && allocsOrdinary() {
		countErrorf(t, "10,000 loops made %d allocations", n)
	}
}

// A cursor made done, of null or undefined, is done before its loop's first
// step, so it is never there for another loop to take. A cursor that is
// not done is not taken: the next loop has one of its own.
func TestForInCursorKept(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.startForIn(Null); err != nil {
		t.Fatal(err)
	}
	if r.forInLast != nil {
		t.Errorf("a cursor of null was kept")
	}
	o := Obj(r.NewObject())
	first, err := r.startForIn(o)
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.startForIn(o)
	if err != nil {
		t.Fatal(err)
	}
	if first.Object() == second.Object() {
		t.Errorf("a loop took a cursor whose loop had not finished")
	}
	if _, ok, _ := r.iterNext(second); ok {
		t.Fatalf("an empty object's loop made a step")
	}
	third, err := r.startForIn(o)
	if err != nil {
		t.Fatal(err)
	}
	if third.Object() != second.Object() {
		t.Errorf("a loop did not take the cursor of a loop that had finished")
	}
	if st := r.cursorOf(third); st.done || st.idx != 0 || !st.forIn {
		t.Errorf("the cursor taken is done %v at %d, for-in %v", st.done, st.idx, st.forIn)
	}
}

// The runtime keeps two cursors, each the other's spare: a loop takes the
// spare where the last is under way, and one made where both are takes the
// spare's place, which keeps none of those made after it.
func TestForInCursorSpare(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	o := Obj(r.NewObject())
	start := func() (Value, *forInObject) {
		t.Helper()
		v, err := r.startForIn(o)
		if err != nil {
			t.Fatal(err)
		}
		return v, r.forInLast
	}
	end := func(v Value) {
		t.Helper()
		if _, ok, err := r.iterNext(v); ok || err != nil {
			t.Fatalf("an empty object's loop: %v, %v", ok, err)
		}
	}
	outer, a := start()
	inner, b := start()
	if a == b || a.spare != b || b.spare != a {
		t.Fatal("two loops' cursors are not each other's spares")
	}
	end(inner)
	if again, fo := start(); again != inner || fo != b {
		t.Error("the inner loop did not take its own cursor again")
	}
	end(outer)
	if again, fo := start(); again != outer || fo != a || a.spare != b {
		t.Error("a loop did not take the spare, or the last is not its spare")
	}
	_, c := start()
	if c == a || c == b || c.spare != a || a.spare != c || b.spare != nil {
		t.Error("a third loop's cursor did not take the spare's place")
	}
	forInLetGo[struct{}](r)
	if r.forInLast != nil || a.spare != nil || c.spare != nil {
		t.Error("the cursors let go keep each other")
	}
}

// What a loop walked goes when its turn ends and each time the collector has
// run, though no loop follows it.
func TestForInCursorLetsGo(t *testing.T) {
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		var big = { a: 1, b: 2 }
		for (var k in big);
		big`))
	if err != nil {
		t.Fatal(err)
	}
	if r.forInLast != nil {
		t.Errorf("the turn's end left the cursor")
	}
	p := watchObject(r, v.Object())
	v = Undefined
	if _, err := r.Run(compileForTest(t, `big = null`)); err != nil {
		t.Fatal(err)
	}
	r.Heap().CollectMajor()
	if p.alive() {
		t.Errorf("the object a loop walked was not collected")
	}
	r.sweepStaleSlots(0)
	r.forInLast = new(forInObject)
	r.sweptEpoch = gcEpoch.Load()
	r.sweepStaleSlots(0)
	if r.forInLast == nil {
		t.Errorf("the cursor went with no collection since the last sweep")
	}
	r.sweptEpoch = gcEpoch.Load() - 1
	r.sweepStaleSlots(0)
	if r.forInLast != nil {
		t.Errorf("a collection left the cursor")
	}
}

// forInReplacedSrc is loops over an object with a record of its index keys,
// which their first turn has the object replace -- by one of more room, and
// by one that holds an index past a word's -- and then take an index out of.
const forInReplacedSrc = `
function walk(o, f) {
	let s = "", n = 0
	for (const k in o) { s += k + ","; if (n++ === 0) f(o) }
	return s
}
const make = () => ({ 1: 1, 2: 2, 3: 3, b: 1 })
const none = o => {}
const grown = o => { for (let i = 30; i < 50; i++) o[i] = 1; delete o[3] }
const past = o => { o[100] = 1; delete o[3] }
const round = () => [walk(make(), none), walk(make(), grown), walk(make(), past)].join(";")
`

const forInReplacedWant = "1,2,3,b,;1,2,b,;1,2,b,"

// A loop over the index keys of a record asks the record it started with: one
// its object has replaced has none, whatever is taken out of the new one.
func TestForInRecordReplaced(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, forInReplacedSrc+`
		const rounds = new Set
		for (let i = 0; i < 20; i++) rounds.add(round());
		[...rounds].join("|")`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != forInReplacedWant {
		t.Errorf("got %s, want %s", got, forInReplacedWant)
	}
}

// A loop keeps the layout its keys are of: it asks for it by its identity,
// which another layout would be given once it was gone.
func TestForInKeepsItsLayout(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	// The program that makes the object, whose sites name its layout, goes.
	v, err := r.Run(compileForTest(t, `(function () {
		const o = {}; o.forInKeeps1 = 1; o.forInKeeps2 = 1; o.forInKeeps3 = 1; return o
	})()`))
	if err != nil {
		t.Fatal(err)
	}
	o := v.Object()
	defer runtime.KeepAlive(r.NewHostRoot(Obj(o)))
	cur, err := r.startForIn(Obj(o))
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.KeepAlive(r.NewHostRoot(cur))
	if _, ok, err := r.iterNext(cur); !ok || err != nil {
		t.Fatalf("the first step: %v, %v", ok, err)
	}
	id := r.cursorOf(cur).forInOf().shapeID
	s := r.shapeByID(id)
	if s == nil || s != r.objShape(o) {
		t.Fatalf("the loop is of layout %d, not its object's", id)
	}
	// An object of its layout alone, given another prototype and a key less.
	r.objSetProto(o, r.NewObject())
	if ok, err := r.deleteProp(o, r.Intern("forInKeeps2"), false); !ok || err != nil {
		t.Fatalf("the delete: %v, %v", ok, err)
	}
	if r.objShape(o) == s {
		t.Fatal("the object kept its layout")
	}
	s = nil
	r.forInLast = nil
	for range 3 {
		r.heap.CollectMajor()
	}
	if s := r.shapeByID(id); s == nil || s.recordID != id {
		t.Error("the layout a loop under way asks for by its identity was let go")
	}
	k, ok, err := r.iterNext(cur)
	if !ok || err != nil || r.strGo(k.String()) != "forInKeeps3" {
		t.Errorf("the next step: %v, %v, %v; want forInKeeps3", k, ok, err)
	}
}
