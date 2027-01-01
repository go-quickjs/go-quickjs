//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// forInStartSetup's loops start over objects whose keys their layout's
// cache has (mir's forInStart) and over every object it must leave to Go:
// one with elements, one whose prototype gained an element or an
// enumerable key after its loops ran, one of no prototype, a class's
// instance, a dictionary, an array, a proxy, a string, null -- and loops
// inside loops, whose outer cursor is not the last done, and a key deleted
// as a loop walks.
const forInStartSetup = `
var o = { a: 1, b: 2, c: 3, d: 4 }
class C { constructor() { this.x = 1; this.y = 2 } m() { return 1 } }
var inst = new C()
var proto = { }
var child = Object.create(proto); child.p = 1; child.q = 2
var bare = Object.create(null); bare.u = 1; bare.v = 2
var withElems = { a: 1 }; withElems[0] = 'e'
var dict = { }; for (var i = 0; i < 40; i++) dict['k' + i] = i; delete dict.k3
var arr = [5, 6, 7]
var prox = new Proxy({ a: 1, b: 2 }, { })
function keys(x) { var s = ''; for (var k in x) s += k; return s }
function count(x, n) { var c = 0; for (var j = 0; j < n; j++) for (var k in x) c += k.length; return c }
function brk(x, n) { var c = 0; for (var j = 0; j < n; j++) { for (var k in x) { c++; break } } return c }
function nested(x) { var s = ''; for (var k in x) { for (var l in x) s += k + l; s += ';' } return s }
function del(x) { var s = ''; for (var k in x) { s += k; delete x.c } x.c = 3; return s }
function all() {
	return [keys(o), keys(inst), keys(child), keys(bare), keys(withElems), keys(dict).length, keys(arr), keys(prox),
		keys('ab'), keys(null), nested(o), del({ a: 1, b: 2, c: 3, d: 4 }), brk(o, 5), count(inst, 5)].join('|')
}
function grow() { proto[0] = 'z'; proto.e = 1; return all() }
`

// forInStartWant and forInStartGrown are all()'s answers before and after
// grow(), Node's (v26.10.0).
const (
	forInStartWant  = "abcd|xy|pq|uv|0a|108|012|ab|01||aaabacad;babbbcbd;cacbcccd;dadbdcdd;|abd|5|10"
	forInStartGrown = "abcd|xy|pq0e|uv|0a|108|012|ab|01||aaabacad;babbbcbd;cacbcccd;dadbdcdd;|abd|5|10"
)

// A for...in's start over an ordinary object whose keys its layout's cache
// has, its prototypes none or a chain the realm found no enumerable key on,
// takes the runtime's last cursor natively, as V8's ForInPrepare takes the
// receiver's map's enum cache (mir's forInStart): a loop over such an
// object makes no call of Go at all, where its start had been one each
// (jitForInPlain), the round trip the most of what for_in_break spent.
// Every answer is Node's and the interpreter's, idle and while Go's
// collector marks, the cursor's pointers of Go's written through Go's
// write barrier then: the loops make the same calls either way.
func TestJITForInStart(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
				jitClobberStoresForTest(t)
			}
			var rounds []string
			for range 30 {
				rounds = append(rounds, "all()", "count(o, 200)", "brk(o, 200)", "count(inst, 200)")
			}
			r := jitAgreesForTest(t, forInStartSetup, rounds...)
			v, err := r.Run(compileForTest(t, "all()"))
			if err != nil || r.strGo(v.String()) != forInStartWant {
				t.Fatalf("all() = %v, %v; want Node's %s", v, err, forInStartWant)
			}
			for _, c := range []struct {
				src, want string
			}{
				{`''+count(o, 1000)`, "4000"},
				{`''+brk(o, 1000)`, "1000"},
				{`''+count(inst, 1000)`, "2000"},
			} {
				fn := c.src[len("''+"):strings.IndexByte(c.src, '(')]
				uses := jitNativeUsesForTest(r, fn)
				v, calls := jitCountGoCalls(t, r, c.src)
				if r.strGo(v.String()) != c.want {
					t.Fatalf("%s = %v, want %s", c.src, v, c.want)
				}
				if jitNativeUsesForTest(r, fn) == uses {
					t.Errorf("%s ran in the interpreter: its calls of Go say nothing", c.src)
				}
				// A thousand loops, each started and stepped natively: at
				// most a loop's polls are calls of Go.
				if calls > 10 {
					t.Errorf("%s made %d calls of Go; want none a loop", c.src, calls)
				}
			}
			// A prototype that gains an element, which no validity cell
			// sees, or an enumerable key, which invalidates its chain's:
			// the loops over its objects see both.
			v, err = r.Run(compileForTest(t, "grow()"))
			if err != nil || r.strGo(v.String()) != forInStartGrown {
				t.Fatalf("grow() = %v, %v; want Node's %s", v, err, forInStartGrown)
			}
		})
	}
}

// TestJITForInNoKeys is forInNoKeysSetup's loops compiled, idle and while
// the collector marks: each answer the interpreter's and Node's.
func TestJITForInNoKeys(t *testing.T) {
	// Serial: the write-barrier flag (jitMarkingForTest).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
				jitClobberStoresForTest(t)
			}
			var rounds []string
			for range 30 {
				rounds = append(rounds, "run()")
			}
			r := jitAgreesForTest(t, forInNoKeysSetup, rounds...)
			v, err := r.Run(compileForTest(t, "run()"))
			if err != nil || r.strGo(v.String()) != forInNoKeysWant {
				t.Fatalf("run() = %v, %v; want Node's %s", v, err, forInNoKeysWant)
			}
		})
	}
}

// forInRecordSetup's loops start over ordinary objects with a record of
// their index keys of one word: two of one layout and the same indices,
// one of that layout and other indices, one whose record is an ordElems
// (an index of 63 or more), an index and a name deleted as a loop walks,
// an index added, and a loop inside a loop over one object.
const forInRecordSetup = `
var o = { b: 1, 3: 2, 1: 3, a: 4, 20: 5, 7: 6, 2: 7, c: 8 }
var p = { b: 9, 3: 9, 1: 9, a: 9, 20: 9, 7: 9, 2: 9, c: 9 }
var q = { b: 1, 3: 2, 1: 3, a: 4, 20: 5, 7: 6, 2: 7, c: 8 }; delete q[7]
var big = { x: 1, 5: 1 }; big[100] = 2
function keys(x) { var s = ''; for (var k in x) s += k + ','; return s }
function count(x, n) { var c = 0; for (var j = 0; j < n; j++) for (var k in x) c += k.length; return c }
function del(x) { var s = ''; for (var k in x) { s += k + ','; delete x[7]; delete x.c } return s }
function add(x) { var s = ''; for (var k in x) { s += k + ','; x[5] = 1 } return s }
function nested(x) { var s = ''; for (var k in x) { for (var l in x) s += l; s += ';' } return s }
function all() {
	return [keys(o), keys(p), keys(q), keys(big), del({ b: 1, 3: 2, 1: 3, a: 4, 20: 5, 7: 6, 2: 7, c: 8 }),
		add({ b: 1, 3: 2, 1: 3, a: 4 }), keys(o), keys(q), count(o, 3), nested({ 2: 1, z: 1 })].join('|')
}
`

// forInRecordWant is all()'s answer, Node's (v22.22.1).
const forInRecordWant = "1,2,3,7,20,b,a,c,|1,2,3,7,20,b,a,c,|1,2,3,20,b,a,c,|5,100,x,|1,2,3,20,b,a,|1,3,b,a,|1,2,3,7,20,b,a,c,|1,2,3,20,b,a,c,|27|2z;2z;"

// A for...in's start over an ordinary object with a record of its index
// keys of one word, of a shared layout, whose keys the runtime keeps from
// the last such loop (dictKeys) for that layout and word, takes the
// runtime's last cursor natively (mir's forInStartRecord), as one over a
// layout's own keys does: a loop over such an object makes no call of Go
// once its keys are kept. Every answer is Node's and the interpreter's,
// idle and while the collector marks.
func TestJITForInStartRecord(t *testing.T) {
	// Serial: the write-barrier flag (jitMarkingForTest).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
				jitClobberStoresForTest(t)
			}
			var rounds []string
			for range 30 {
				rounds = append(rounds, "all()", "count(o, 200)", "count(p, 200)")
			}
			r := jitAgreesForTest(t, forInRecordSetup, rounds...)
			v, err := r.Run(compileForTest(t, "all()"))
			if err != nil || r.strGo(v.String()) != forInRecordWant {
				t.Fatalf("all() = %v, %v; want Node's %s", v, err, forInRecordWant)
			}
			for _, c := range []struct {
				src, want string
			}{
				{`''+count(o, 1000)`, "9000"},
				{`''+count(p, 1000)`, "9000"},
			} {
				fn := c.src[len("''+"):strings.IndexByte(c.src, '(')]
				uses := jitNativeUsesForTest(r, fn)
				v, calls := jitCountGoCalls(t, r, c.src)
				if r.strGo(v.String()) != c.want {
					t.Fatalf("%s = %v, want %s", c.src, v, c.want)
				}
				if jitNativeUsesForTest(r, fn) == uses {
					t.Errorf("%s ran in the interpreter: its calls of Go say nothing", c.src)
				}
				// A thousand loops, the first making the keys, each
				// started and stepped natively after: at most a loop's
				// polls are calls of Go.
				if calls > 10 {
					t.Errorf("%s made %d calls of Go; want none a loop", c.src, calls)
				}
			}
		})
	}
}

// TestForInRecordReplaced in native code, its loops started and stepped there.
func TestJITForInRecordReplaced(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var rounds []string
	for range 60 {
		rounds = append(rounds, "round()", "walk(make(), none)")
	}
	r := jitAgreesForTest(t, forInReplacedSrc, rounds...)
	uses := jitNativeUsesForTest(r, "walk")
	v, err := r.Run(compileForTest(t, "round()"))
	if err != nil || r.strGo(v.String()) != forInReplacedWant {
		t.Fatalf("round() = %s, %v; want %s", r.strGo(v.String()), err, forInReplacedWant)
	}
	if jitNativeUsesForTest(r, "walk") == uses {
		t.Error("the loops ran in the interpreter")
	}
}

// forInChainsSetup's loops start over objects of prototype chains of one to
// four prototypes, two chains a time as the realm keeps two, and each
// prototype in turn gains an element, which no validity cell sees, and loses
// it: a loop's start looks at every prototype's elements, those above the
// first by the chain's own word of them where there is at most one
// (forInChain). between's cursor is not the runtime's last any more when its
// steps and its end run: loops inside, of other objects, made or took
// another, and a collection has the runtime let go of the last.
const forInChainsSetup = `
function keys(x) { let s = ''; for (const k in x) s += k; return s }
function first(x) { for (const k in x) return k; return '-' }
function chain(n) {
	const protos = [Object.prototype]
	for (let i = 1; i < n; i++) protos.unshift(Object.create(protos[0]))
	const o = Object.create(protos[0]); o.a = 1; o.b = 2
	return { o, protos }
}
const chains = [chain(1), chain(2), chain(3), chain(4)]
function grown() {
	const out = []
	for (const { o, protos } of chains) {
		for (let i = 0; i < 20; i++) keys(o)
		for (const p of protos) {
			p[3] = 'e'; out.push(keys(o) + first(o)); delete p[3]; out.push(keys(o) + first(o))
		}
	}
	return out.join()
}
function between(x, y, n) {
	let s = 0
	for (let i = 0; i < n; i++) {
		for (const k in x) {
			for (const l in y) { s += k.length + l.length; if (i & 1) break }
			if (i % 50 === 9) collect()
			if (i % 3 === 0) break
		}
	}
	return s
}
function all() { return grown() + ' ' + between({ a: 1, b: 2, c: 3 }, { dd: 1, ee: 2 }, 60) }
`

func TestJITForInChains(t *testing.T) {
	// Serial: the write-barrier flag (jitMarkingForTest).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
				jitClobberStoresForTest(t)
			}
			var rounds []string
			for range 20 {
				rounds = append(rounds, "all()")
			}
			r := jitAgreesForTestMade(t, Config{}, jitStressConfig{}, func(r *Runtime) {
				r.objSetOwnRaw(r.global, r.atoms.intern("collect"), Obj(r.newNativeFunc("collect", 0,
					func(r *Runtime, _ Value, _ []Value) (Value, error) {
						r.heap.RequestMajorGC()
						return Undefined, nil
					})), propDefault)
			}, forInChainsSetup, rounds...)
			for _, fn := range []string{"keys", "between"} {
				if jitNativeUsesForTest(r, fn) == 0 {
					t.Errorf("%s ran no native code", fn)
				}
			}
			// The element's key, 3, after the object's own two, wherever on
			// the chain it was, and gone with it.
			var want []string
			for n := 1; n <= 4; n++ {
				for range n {
					want = append(want, "ab3a", "aba")
				}
			}
			v, err := r.Run(compileForTest(t, "grown()"))
			if err != nil || r.strGo(v.String()) != strings.Join(want, ",") {
				t.Fatalf("grown() = %v, %v; want %s", v, err, strings.Join(want, ","))
			}
			// Of 60 turns 20 end at x's first key and 40 walk its three, and
			// half of each kind end y's walk at its first of two: 3 a step.
			if v, err := r.Run(compileForTest(t, "between({ a: 1, b: 2, c: 3 }, { dd: 1, ee: 2 }, 60)")); err != nil || v.Number() != 630 {
				t.Fatalf("between = %v, %v; want 630", v, err)
			}
		})
	}
}

// forInNestedSetup's loops run inside others: two deep, where the runtime's
// two cursors serve both, three and five deep, where they cannot, and with a
// loop's end between, so that the last cursor is now the outer loop's and now
// the inner's (forInCursor); over objects of one layout, of two by turns, of
// none's keys, an array and a dictionary, whose walks leave the cursor other
// keys, an index's or a record's, for the next loop over a layout's; with the
// inner loop left early, by a throw, which leaves its cursor in use, and by a
// generator that never goes on; and with a collection inside.
const forInNestedSetup = `
const o = { a: 1, b: 2, c: 3 }, p = { x: 1, y: 2 }, none = {}, arr = [7, 8], rec = { 1: 'i', 2: 'j', n: 3 }
const dict = {}; for (let i = 0; i < 40; i++) dict['k' + i] = i; delete dict.k0
function two(x, y) { let s = ''; for (const k in x) { s += k; for (const l in y) s += l } return s }
function three(x, y, z) { let s = ''; for (const k in x) { for (const l in y) { for (const m in z) s += k + l + m } s += ';' } return s }
function five(x) { let n = 0; for (const a in x) for (const b in x) for (const c in x) for (const d in x) for (const e in x) n++; return n }
function between(x, y) { let s = ''; for (const k in x) { for (const l in y) { s += l; break } for (const m in x) s += m; s += k } return s }
function thrown(x, y) { let s = ''; for (const k in x) { try { for (const l in y) { s += k + l; if (l === 'y') throw 0 } } catch { s += '!' } } return s }
function* gen(x) { for (const k in x) for (const l in x) yield k + l }
function left(x) { let s = ''; for (const k in x) { const g = gen(x); s += k + g.next().value + g.next().value } return s }
function collected(x, y) { let s = ''; for (const k in x) { collect(); for (const l in y) { s += l; collect() } s += k } return s }
function all() {
	return [two(o, o), two(o, p), two(p, o), two(o, none), two(none, o), two(o, arr), two(arr, o), two(o, rec), two(rec, p),
		two(p, dict).length, two(dict, p).length, three(p, o, p), three(o, arr, rec), five(p), between(o, p), thrown(p, p), left(o),
		collected(o, p)].join(' ')
}
function many(n) { let c = 0; for (let j = 0; j < n; j++) for (const k in o) for (const l in p) c++; return c }
`

const forInNestedWant = "aabcbabccabc axybxycxy xabcyabc abc  a01b01c01 0abc1abc a12nb12nc12n 1xy2xynxy 218 186 xaxxayxbxxbyxcxxcy;yaxyayybxybyycxycy; a01a02a0na11a12a1n;b01b02b0nb11b12b1n;c01c02c0nc11c12c1n; 32 xabcaxabcbxabcc xxxy!yxyy! aaaabbaaabcaaab xyaxybxyc"

func TestJITForInNested(t *testing.T) {
	// Serial: the write-barrier flag (jitMarkingForTest).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
				jitClobberStoresForTest(t)
			}
			var rounds []string
			for range 30 {
				rounds = append(rounds, "all()", "many(50)")
			}
			r := jitAgreesForTestMade(t, Config{}, jitStressConfig{}, func(r *Runtime) {
				r.objSetOwnRaw(r.global, r.atoms.intern("collect"), Obj(r.newNativeFunc("collect", 0,
					func(r *Runtime, _ Value, _ []Value) (Value, error) {
						r.heap.RequestMajorGC()
						return Undefined, nil
					})), propDefault)
			}, forInNestedSetup, rounds...)
			if v, err := r.Run(compileForTest(t, "all()")); err != nil || r.strGo(v.String()) != forInNestedWant {
				t.Fatalf("all() = %v, %v; want Node's %s", r.toGoString(t, v), err, forInNestedWant)
			}
			// Two loops deep every start and step is native, the inner one's
			// too, whose cursor had been Go's to make at each turn.
			uses := jitNativeUsesForTest(r, "many")
			v, calls := jitCountGoCalls(t, r, "'' + many(1000)")
			if r.strGo(v.String()) != "6000" {
				t.Fatalf("many(1000) = %v", v)
			}
			if jitNativeUsesForTest(r, "many") == uses {
				t.Error("many ran in the interpreter: its calls of Go say nothing")
			}
			if calls > 10 {
				t.Errorf("many(1000) made %d calls of Go; want none a loop", calls)
			}
		})
	}
}
