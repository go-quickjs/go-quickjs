package vm

import (
	"testing"

	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// restShapeSrc takes objects of many layouts apart with patterns of a rest
// (restshape.go): more patterns than a layout keeps rests of, sources a
// layout's copy does not take -- accessors, symbols, indices, prototypes
// of none, records -- and keys given as values. The answers are Node's.
const restShapeSrc = `
var sym = Symbol('s');
function show(o) {
	return Object.keys(o).map(k => k + '=' + String(o[k])).join(' ') + (sym in o ? ' sym=' + o[sym] : '') +
		(Object.getPrototypeOf(o) === Object.prototype ? '' : ' !proto');
}
class P { constructor(i) { this.a = i; this.b = i + 1; this.c = 'c' + i; } }
function wide(n, i) { var o = {}; for (var j = 0; j < n; j++) o['w' + j] = i + j; return o; }
var kinds = {
	plain: i => ({ a: i, b: i + 1, c: 'c' + i }),
	order: i => ({ c: 'c' + i, b: i + 1, a: i }),
	made: i => new P(i),
	hidden: i => Object.defineProperty({ a: i, b: i + 1, c: 'c' + i }, 'b', { enumerable: false }),
	getter: i => ({ a: i, get b() { return i * 2; }, c: 'c' + i }),
	symbol: i => ({ a: i, b: i + 1, [sym]: 'y' + i, c: 'c' + i }),
	index: i => ({ a: i, 1: 'one', b: i + 1, c: 'c' + i }),
	nullproto: i => Object.assign(Object.create(null), { a: i, b: i + 1, c: 'c' + i }),
	frozen: i => Object.freeze({ a: i, b: i + 1, c: 'c' + i }),
	cut: i => { var o = { a: i, x: 0, b: i + 1, c: 'c' + i }; delete o.x; return o; },
	one: i => ({ a: i }),
	wide: i => wide(20, i),
	array: i => [i, i + 1],
};
function first(o) { var { a, ...r } = o; return r; }
function middle(o) { var { b, ...r } = o; return r; }
function two(o) { var { c, a, ...r } = o; return r; }
function none(o) { var { ...r } = o; return r; }
function missing(o) { var { zz, ...r } = o; return r; }
function twice(o) { var { a, a: a2, ...r } = o; return r; }
function all(o) { var { a, b, c, ...r } = o; return r; }
function param({ w0, a, ...r }) { return r; }
function many(o) { var { a, w1, w2, w3, w4, w5, w6, w7, ...r } = o; return r; }
function more(o) { var { a, w1, w2, w3, w4, w5, w6, w7, w8, ...r } = o; return r; }
function computed(o, k) { var { [k]: v, ...r } = o; return r; }
var fns = { first, middle, two, none, missing, twice, all, param, many, more };
// Every pattern of every kind of source, n times over: each result is what
// the first was, but for i, and is an object of its own.
function run(n) {
	var out = [];
	for (var k in kinds) { out.push('\n' + k); for (var f in fns) {
		var make = kinds[k], fn = fns[f], last, prev;
		for (var i = 0; i < n; i++) {
			var o = make(i);
			prev = last; last = fn(o);
			if (last === o || last === prev) throw new Error(k + ' ' + f + ': not made anew');
			last.own = i;
			if ('own' in o) throw new Error(k + ' ' + f + ': shared');
		}
		out.push(' | ' + (show(fn(make(7))) || 'none'));
	} }
	return out.join('').slice(1);
}
// Keys given as values: made anew each time, built up, numbers, symbols and
// objects whose conversion runs code, in place of constants.
function keys(n) {
	var out = [], calls = 0, obj = { toString() { calls++; return 'b'; } };
	for (var i = 0; i < n; i++) {
		var built = ''; built += 'a'; built += '';
		var long = 'the_first_part_of_a_long_key'; long += '_and_its_rest';
		var src = { a: i, b: i + 1, 1: 'one', [long]: 2, [sym]: 3 };
		var plain = { a: i, b: i + 1, [long]: 2 };
		out = [built, long, 'xa'.slice(1), 1, sym, obj, 'b'].flatMap(k => [show(computed(src, k)), show(computed(plain, k))]);
	}
	return out.join('\n').replaceAll(String(n - 1), 'I').replaceAll(String(n), 'J') + '\n' + (calls === 2 * n);
}
`

const restShapeWant = `plain | b=8 c=c7 | a=7 c=c7 | b=8 | a=7 b=8 c=c7 | a=7 b=8 c=c7 | b=8 c=c7 | none | b=8 c=c7 | b=8 c=c7 | b=8 c=c7
order | c=c7 b=8 | c=c7 a=7 | b=8 | c=c7 b=8 a=7 | c=c7 b=8 a=7 | c=c7 b=8 | none | c=c7 b=8 | c=c7 b=8 | c=c7 b=8
made | b=8 c=c7 | a=7 c=c7 | b=8 | a=7 b=8 c=c7 | a=7 b=8 c=c7 | b=8 c=c7 | none | b=8 c=c7 | b=8 c=c7 | b=8 c=c7
hidden | c=c7 | a=7 c=c7 | none | a=7 c=c7 | a=7 c=c7 | c=c7 | none | c=c7 | c=c7 | c=c7
getter | b=14 c=c7 | a=7 c=c7 | b=14 | a=7 b=14 c=c7 | a=7 b=14 c=c7 | b=14 c=c7 | none | b=14 c=c7 | b=14 c=c7 | b=14 c=c7
symbol | b=8 c=c7 sym=y7 | a=7 c=c7 sym=y7 | b=8 sym=y7 | a=7 b=8 c=c7 sym=y7 | a=7 b=8 c=c7 sym=y7 | b=8 c=c7 sym=y7 |  sym=y7 | b=8 c=c7 sym=y7 | b=8 c=c7 sym=y7 | b=8 c=c7 sym=y7
index | 1=one b=8 c=c7 | 1=one a=7 c=c7 | 1=one b=8 | 1=one a=7 b=8 c=c7 | 1=one a=7 b=8 c=c7 | 1=one b=8 c=c7 | 1=one | 1=one b=8 c=c7 | 1=one b=8 c=c7 | 1=one b=8 c=c7
nullproto | b=8 c=c7 | a=7 c=c7 | b=8 | a=7 b=8 c=c7 | a=7 b=8 c=c7 | b=8 c=c7 | none | b=8 c=c7 | b=8 c=c7 | b=8 c=c7
frozen | b=8 c=c7 | a=7 c=c7 | b=8 | a=7 b=8 c=c7 | a=7 b=8 c=c7 | b=8 c=c7 | none | b=8 c=c7 | b=8 c=c7 | b=8 c=c7
cut | b=8 c=c7 | a=7 c=c7 | b=8 | a=7 b=8 c=c7 | a=7 b=8 c=c7 | b=8 c=c7 | none | b=8 c=c7 | b=8 c=c7 | b=8 c=c7
one | none | a=7 | none | a=7 | a=7 | none | none | none | none | none
wide | w0=7 w1=8 w2=9 w3=10 w4=11 w5=12 w6=13 w7=14 w8=15 w9=16 w10=17 w11=18 w12=19 w13=20 w14=21 w15=22 w16=23 w17=24 w18=25 w19=26 | w0=7 w1=8 w2=9 w3=10 w4=11 w5=12 w6=13 w7=14 w8=15 w9=16 w10=17 w11=18 w12=19 w13=20 w14=21 w15=22 w16=23 w17=24 w18=25 w19=26 | w0=7 w1=8 w2=9 w3=10 w4=11 w5=12 w6=13 w7=14 w8=15 w9=16 w10=17 w11=18 w12=19 w13=20 w14=21 w15=22 w16=23 w17=24 w18=25 w19=26 | w0=7 w1=8 w2=9 w3=10 w4=11 w5=12 w6=13 w7=14 w8=15 w9=16 w10=17 w11=18 w12=19 w13=20 w14=21 w15=22 w16=23 w17=24 w18=25 w19=26 | w0=7 w1=8 w2=9 w3=10 w4=11 w5=12 w6=13 w7=14 w8=15 w9=16 w10=17 w11=18 w12=19 w13=20 w14=21 w15=22 w16=23 w17=24 w18=25 w19=26 | w0=7 w1=8 w2=9 w3=10 w4=11 w5=12 w6=13 w7=14 w8=15 w9=16 w10=17 w11=18 w12=19 w13=20 w14=21 w15=22 w16=23 w17=24 w18=25 w19=26 | w0=7 w1=8 w2=9 w3=10 w4=11 w5=12 w6=13 w7=14 w8=15 w9=16 w10=17 w11=18 w12=19 w13=20 w14=21 w15=22 w16=23 w17=24 w18=25 w19=26 | w1=8 w2=9 w3=10 w4=11 w5=12 w6=13 w7=14 w8=15 w9=16 w10=17 w11=18 w12=19 w13=20 w14=21 w15=22 w16=23 w17=24 w18=25 w19=26 | w0=7 w8=15 w9=16 w10=17 w11=18 w12=19 w13=20 w14=21 w15=22 w16=23 w17=24 w18=25 w19=26 | w0=7 w9=16 w10=17 w11=18 w12=19 w13=20 w14=21 w15=22 w16=23 w17=24 w18=25 w19=26
array | 0=7 1=8 | 0=7 1=8 | 0=7 1=8 | 0=7 1=8 | 0=7 1=8 | 0=7 1=8 | 0=7 1=8 | 0=7 1=8 | 0=7 1=8 | 0=7 1=8`

const restKeysWant = `1=one b=J the_first_part_of_a_long_key_and_its_rest=2 sym=3
b=J the_first_part_of_a_long_key_and_its_rest=2
1=one a=I b=J sym=3
a=I b=J
1=one b=J the_first_part_of_a_long_key_and_its_rest=2 sym=3
b=J the_first_part_of_a_long_key_and_its_rest=2
a=I b=J the_first_part_of_a_long_key_and_its_rest=2 sym=3
a=I b=J the_first_part_of_a_long_key_and_its_rest=2
1=one a=I b=J the_first_part_of_a_long_key_and_its_rest=2
a=I b=J the_first_part_of_a_long_key_and_its_rest=2
1=one a=I the_first_part_of_a_long_key_and_its_rest=2 sym=3
a=I the_first_part_of_a_long_key_and_its_rest=2
1=one a=I the_first_part_of_a_long_key_and_its_rest=2 sym=3
a=I the_first_part_of_a_long_key_and_its_rest=2
true`

// Rests made by layout are the ones made key by key.
func TestRestByLayout(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, restShapeSrc)); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ src, want string }{
		{"run(1)", restShapeWant}, {"run(3)", restShapeWant}, {"keys(40)", restKeysWant},
	} {
		v, err := r.Run(compileForTest(t, c.src))
		if err != nil {
			t.Fatal(err)
		}
		if got := r.strGo(v.String()); got != c.want {
			t.Errorf("%s:\ngot  %s\nwant %s", c.src, got, c.want)
		}
	}
}

// TestRestAdoptsLayout pins the mechanism: a pattern's rest of a plain
// source takes the layout the copy key by key reached, kept on the source's
// layout's side, at most restsKept of them, the last made first. A rest by
// keys made anew each time finds the one of the same atoms, which takes its
// strings. One of a source whose chain has no Object.prototype, or by more
// than restKeys keys, keeps nothing.
func TestRestAdoptsLayout(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, restShapeSrc)); err != nil {
		t.Fatal(err)
	}
	object := func(src string) Object {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return v.Object()
	}
	kept := func(o Object) (n int) {
		if r.objShape(o).side != nil {
			for e := r.objShape(o).side.rest; e != nil; e = e.next {
				n++
			}
		}
		return n
	}
	src := object("var src = {p0: 1, p1: 2, p2: 3}; src")
	object("function p0(o) { var {p0, ...r} = o; return r }; p0(src)")
	if n := kept(src); n != 1 {
		countErrorf(t, "one rest made: %d kept, want 1", n)
	}
	x := keepValue(t, r, Obj(object("p0(src)"))).Object()
	y := keepValue(t, r, Obj(object("p0(src)"))).Object()
	if x == y || r.objShape(x) != r.objShape(y) || r.objShape(x).n != 2 || r.objShape(x).proto != r.proto.object {
		t.Fatalf("rests by one pattern of one layout have layouts %p and %p", r.objShape(x), r.objShape(y))
	}
	e := r.objShape(src).side.rest
	if n := kept(src); n != 1 || e.to != r.objShape(x) || e.n != 1 || e.block != 0 || len(e.slots) != 2 || e.slots[0] != 1 || e.slots[1] != 2 {
		countErrorf(t, "%d kept, the last %+v", n, e)
	}
	object("function p2(o) { var {p2, ...r} = o; return r }; p2(src); p2(src); p2(src)")
	if e := r.objShape(src).side.rest; kept(src) != 2 || e.block != 2 {
		countErrorf(t, "%d kept, the last %+v, want 2 and a block of 2", kept(src), e)
	}
	object(`function by(o, k) { var {[k]: v, ...r} = o; return r }
		for (var i = 0; i < 20; i++) r = by(src, last = 'xp0'.slice(1)); r`)
	last := r.objVals(object("({last})"))[0]
	if e := r.objShape(src).side.rest.next; kept(src) != 2 || e.keys[0] != last {
		countErrorf(t, "rests by keys made anew: %d kept, want 2, the first of the last such string", kept(src))
	}
	object("for (var i = 0; i < 3; i++) for (var f in fns) fns[f](src); src")
	if n := kept(src); n != restsKept {
		countErrorf(t, "rests by ten patterns: %d kept, want %d", n, restsKept)
	}
	if n := kept(object("var bare = kinds.nullproto(1); for (var i = 0; i < 5; i++) first(bare); bare")); n != 0 {
		t.Errorf("a source of no prototype keeps %d", n)
	}
	if n := kept(object("var w = wide(20, 1); for (var i = 0; i < 5; i++) more(w); w")); n != 0 {
		t.Errorf("rests by nine keys: %d kept, want 0", n)
	}
}

// A source taken apart in a realm of another prototype keeps none of that
// realm's layouts (keepRest), and its rests there have the realm's own.
func TestRestKeepsNoRealm(t *testing.T) {
	// Serial: forces collections.
	r := newTestRuntime(t, Config{})
	defer r.Close()
	src, err := r.Run(compileForTest(t, "({a: 1, b: 2, c: 3})"))
	if err != nil {
		t.Fatal(err)
	}
	keepValue(t, r, src)
	fn := compileForTest(t, `(function (o) {
		var ok = true;
		for (var i = 0; i < 20; i++) {
			var {a, ...r} = o;
			ok = ok && Object.getPrototypeOf(r) === Object.prototype && Object.keys(r).join() === 'b,c';
		}
		return ok })`)
	var refs []weak.Pointer[Realm]
	for range 10 {
		re, drop := rootedRealm(r)
		refs = append(refs, weak.Make(re))
		f, err := r.RunIn(re, fn)
		if err != nil {
			t.Fatal(err)
		}
		held := r.NewHostRoot(f)
		v, err := r.call(f, Undefined, []Value{src})
		if err != nil {
			t.Fatal(err)
		}
		if !v.BoolValue() {
			t.Fatal("a rest made in a realm is not the realm's own of b and c")
		}
		r.ReleaseHostRoot(held)
		drop()
	}
	if r.objShape(src.Object()).side.rest != nil {
		t.Error("the source's layout keeps another realm's rest")
	}
	if n := realmsAlive(r, refs); n != 0 {
		t.Errorf("%d of %d realms alive", n, len(refs))
	}
}
