//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unsafe"
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// A write that adds its property along its transition to an object with
// no room left for it has Go give the object room and add it
// (ssa.GoAddProp), the code going on after the write: objects new Object()
// makes, with the room an empty literal's have however many properties
// each is given, outgrow it at the same writes in every one, where the
// code had left, invalidated, and been compiled again, a few times at each
// write before its site was taken for a megamorphic one. A write after
// which a reference read from a property table is live, which the call
// would move, makes no call: it leaves as before, the reference's value
// the property's still.
func TestJITAddRoom(t *testing.T) {
	// Serial: its subtests hold the collector.
	if !regNativeDefault {
		t.Skip("no native code: the Go table adds every property")
	}
	const setup = `
		const K = []
		function fill(o, i) {
			o.p0 = i; o.p1 = i; o.p2 = i; o.p3 = i; o.p4 = i; o.p5 = i
			o.p6 = i; o.p7 = i; o.p8 = i; o.p9 = i; o.p10 = i; o.p11 = i
			return o.p11 + o.p0
		}
		function other(o, p, i) { const r = p.ref; o.p0 = i; o.p1 = i; o.p2 = i; o.p3 = i; o.p4 = i; o.p5 = i; o.p6 = i; o.p7 = i; o.p8 = i; return r.v + o.p8 }
		function own(o, i) { const r = o.ref; o.q0 = i; o.q1 = i; o.q2 = i; o.q3 = i; o.q4 = i; o.q5 = i; o.q6 = i; o.q7 = i; return r.v + o.q7 }
	`
	for _, c := range []struct {
		name, run    string
		left, reopts uint64
	}{
		// Every addition natively, or by Go's call that gives room: the
		// code never leaves.
		{"fill", "fill(K[r & 7] = new Object(), r)", 0, 0},
		// The reference read from p, a literal the code makes itself, not
		// from a table: never.
		{"other", "other(K[r & 7] = new Object(), { ref: { v: r } }, r)", 0, 0},
		// The reference read from o's values: the writes leave as before.
		// Engine-heap PropStore starts at capacity 4, so q3 (4->8) and q7
		// (8->16) are the two outgrow writes (4 leaves and 4 recompiles).
		{"own", "own(K[r & 7] = Object.assign(new Object(), { ref: { v: r } }), r)", 4, 4},
	} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/marking=%v", c.name, marking), func(t *testing.T) {
				// Serial: the collector is held.
				holdCollector(t)
				if marking {
					jitMarkingForTest(t)
				}
				src := fmt.Sprintf(`%s function drive(n) { let out = 0; for (let r = 0; r < n; r++) out += %s; return out }
					let out = 0; for (let k = 0; k < 40; k++) out += drive(200); String(out)`, setup, c.run)
				r0 := newTestRuntime(t, Config{})
				want, err := r0.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				left := uint64(0)
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.leftNote = func(*Runtime, *jitRegEntry, int, int) { left++ }
				})
				r := newTestRuntime(t, Config{JIT: true})
				jitDefaultsForTest(r)
				got, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				if r.strGo(got.String()) != r0.strGo(want.String()) {
					t.Errorf("%s, the interpreter %s", r.strGo(got.String()), r0.strGo(want.String()))
				}
				if r.jit.compiled == 0 {
					countFatalf(t, "nothing compiled")
				}
				if left != c.left || r.jit.reoptimized != c.reopts || r.jit.topDeopts != 0 {
					countErrorf(t, "left native code %d times, compiled again %d, want %d and %d", left, r.jit.reoptimized, c.left, c.reopts)
				}
			})
		}
	}
}

// TestJITAddRoomInSets is TestJITAddRoom's "own" in a function of so many
// values live across so many calls that the compiler keeps them as
// persistent sets by its own choice (ssa's liveSets): a write makes no call
// for room while a reference read from another of its object's properties is
// live, though that is none the write itself could change. Without the
// reference the same function's writes make the call.
func TestJITAddRoomInSets(t *testing.T) {
	// Serial: its subtests hold the collector.
	if !regNativeDefault {
		t.Skip("no native code: the Go table adds every property")
	}
	const cells, calls = 400, 400
	var decl, write, read, use strings.Builder
	for i := range cells {
		fmt.Fprintf(&decl, "let p%d = { v: %d };\n", i, i)
		fmt.Fprintf(&write, "p%d = { v: %d };\n", i, i)
		fmt.Fprintf(&read, "const c%d = p%d;\n", i, i)
		fmt.Fprintf(&use, "s += c%d.v;\n", i)
	}
	// rewrite, never called, keeps the cells from being constants.
	setup := decl.String() + "let ticks = 0; function tick() { ticks++ } function rewrite() {" + write.String() + "}\nconst K = [];\n"
	body := read.String() + strings.Repeat("tick();\n", calls) + "o.q0 = i; o.q1 = i; o.q2 = i; o.q3 = i; o.q4 = i; o.q5 = i; o.q6 = i; o.q7 = i; let s = 0;\n" + use.String()
	for _, c := range []struct {
		name, first, last string
		rooms             bool
	}{
		{"own", "const r = o.ref;", "return s + r.v + o.q7", false},
		{"none", "", "return s + o.ref.v + o.q7", true},
	} {
		src := fmt.Sprintf(`%s function f(o, i) { %s
			%s %s }
			function drive(n) { let out = 0; for (let r = 0; r < n; r++) out += f(K[r & 7] = Object.assign(new Object(), { ref: { v: r } }), r); return out }
			var few = Infinity; let out = []; for (let k = 0; k < 40; k++) { out.push(drive(20)); if (k > 30) few = Math.min(few, sets(f)) }
			out.join()`, setup, c.first, body, c.last)
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/marking=%v", c.name, marking), func(t *testing.T) {
				// Serial: the collector is held.
				holdCollector(t)
				if marking {
					jitMarkingForTest(t)
				}
				interp := callStateRuntime(t, Config{})
				wv, err := interp.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				r := callStateRuntime(t, Config{JIT: true})
				rooms := 0
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.goCallWork = func() {
						if ssa.GoOp(r.jit.ssaCtxs[0].GoOp&0xff) == ssa.GoAddProp {
							rooms++
						}
					}
				})
				got, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				if got, want := r.strGo(got.String()), interp.strGo(wv.String()); got != want {
					t.Errorf("%s, the interpreter %s", got, want)
				}
				if few, _ := r.GetProp(Obj(r.Global()), r.Intern("few")); !(few.Number() > 0) {
					t.Errorf("the values live across f's stores were kept as persistent sets %v times", few.Number())
				}
				if rooms > 0 != c.rooms {
					t.Errorf("%d calls for room, want any: %v", rooms, c.rooms)
				}
			})
		}
	}
}

// Go's call for room (ssa.GoAddProp) does no more than the addition: of
// objects given ten properties, each of which outgrows the room it was made
// with, every call is one that gives room, as many as the additions that
// found none, and none leaves the megamorphic cache an entry, which only an
// object of the shape with room could use.
func TestJITAddRoomFillsNothing(t *testing.T) {
	// Serial: forces collections and counts calls of Go.
	if !regNativeDefault {
		t.Skip("no native code: the Go table adds every property")
	}
	const objects = 2000
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			// Serial: forces collections and counts calls of Go.
			if marking {
				jitMarkingForTest(t)
			}
			r := jitRuntimeForTest(t, Config{JIT: true})
			jitDefaultsForTest(r)
			run := func(src string) Value {
				t.Helper()
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				return v
			}
			run(`
				function fill(o, i) { o.p0 = i; o.p1 = i; o.p2 = i; o.p3 = i; o.p4 = i; o.p5 = i; o.p6 = i; o.p7 = i; o.p8 = i; o.p9 = i }
				function fills(os) { for (let i = 0; i < os.length; i++) fill(os[i], i); return os.at(-1).p9 }
				const made = n => Array.from({ length: n }, () => new Object());
				let os;
				for (let i = 0; i < 20; i++) { os = made(2000); fills(os) }`)
			run(fmt.Sprintf("os = made(%d)", objects))
			// How many of an object's ten additions find no room: its
			// table's capacities, by the interpreter's own additions.
			o := run("new Object()").Object()
			full := 0
			for i := range 10 {
				if r.objValn(o) == r.objValc(o) {
					full++
				}
				r.objAppendProp(o, Property{key: r.Intern(fmt.Sprintf("p%d", i)), flags: propDefault, value: Int(1)})
			}
			if full == 0 {
				t.Fatal("no addition finds an object without room")
			}
			// The entries are counted at the last call: a turn's end lets go
			// of the cache.
			rooms, entries := 0, 0
			runtime.GC()
			defer holdCollectorNow(t)()
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.goCallWork = func() {
					if last := r.jit.ssaCtxs[0]; ssa.GoOp(last.GoOp&0xff) == ssa.GoAddProp {
						rooms++
						if m := r.jit.mega; m != nil && rooms == full*objects {
							for i := range m {
								if m[i].Index&(abi.MegaAbsent|abi.MegaWritable) == abi.MegaAbsent|abi.MegaWritable {
									entries++
								}
							}
						}
					}
				}
			})
			v := run("fills(os)")
			if v.Number() != objects-1 {
				t.Errorf("fills(os) = %v, want %d", v.Number(), objects-1)
			}
			if rooms != full*objects {
				t.Errorf("%d calls for room, want %d", rooms, full*objects)
			}
			if entries != 0 {
				t.Errorf("the megamorphic cache has %d additions, want none", entries)
			}
		})
	}
}

// What Go's call for room refuses, changing nothing, and what it makes:
// asked of the runtime directly, as the call's description says it, of an
// object whose table is full. It asks nothing of the prototypes, which
// native code compared with those of the transition just before the call:
// one given the key since, read-only, stops nothing here.
func TestJITAddRoomRefuses(t *testing.T) {
	t.Parallel()
	type call struct {
		r    *Runtime
		o    Object
		key  Atom
		next *shape
	}
	for _, c := range []struct {
		name string
		made bool
		set  func(c *call)
	}{
		{"plain", true, func(*call) {}},
		{"prototype", true, func(c *call) {
			if verifyShapes {
				return // The verifier's build looks, and panics.
			}
			p := c.r.objProto(c.o)
			c.r.objAppendProp(p, Property{key: c.key, flags: propDefault &^ propWritable, value: Int(1)})
		}},
		{"not extensible", false, func(c *call) { c.r.objClearFlags(c.o, objExtensible) }},
		{"another class", false, func(c *call) { c.r.heap.Header(heap.Ref(c.o)).Kind = heap.Kind(ClassArray) }},
		{"another shape after", false, func(c *call) { c.next = c.r.objShape(c.o) }},
		{"no transition", false, func(c *call) { c.key = c.r.Intern("unseen") }},
		{"an index", false, func(c *call) { c.key = c.r.Intern("7") }},
		{"a layout of its own", false, func(c *call) { c.r.objLayoutChanged(c.o) }},
		{"watched", false, func(c *call) { c.r.objAddFlags(c.o, objElemsWatched) }},
		{"dropped", false, func(c *call) { c.r.objShape(c.o).marks |= shapeDropped }},
		{"code relies on the layout", false, func(c *call) {
			e := new(jitRegEntry)
			d := c.r.insideOf(c.next)
			d.deps.code = append(d.deps.code, jitDepCode{e: weak.Make(e)})
			t.Cleanup(func() { runtime.KeepAlive(e) })
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true})
			v, err := r.Run(compileForTest(t, `const made = []; for (let i = 0; i < 9; i++) made.push(new Object()); made.slice(-2)`))
			if err != nil {
				t.Fatal(err)
			}
			pair := r.objElems(v.Object())
			a, o := pair[0].Object(), pair[1].Object()
			add := func(x Object, k Atom) { r.objAppendProp(x, Property{key: k, flags: propDefault, value: Int(1)}) }
			// One site made both, of one root. The object is given names until its table is full, the other
			// the same names and then the key: the transition by it. Their
			// tables need not fill together, the first to outgrow its room
			// having the next made with more.
			for i := 0; r.objValn(o) == 0 || r.objValn(o) != r.objValc(o); i++ {
				if i == 4*maxSlack {
					t.Fatalf("%d properties of room for %d: the table never fills", r.objValn(o), r.objValc(o))
				}
				add(o, r.Intern(fmt.Sprintf("k%d", i)))
			}
			os := r.objShape(o)
			for _, k := range os.keys[:os.n] {
				add(a, k.key)
			}
			as := r.objShape(a)
			if as != os || os.unique || os.loose {
				t.Fatalf("two objects given the same %d properties share no layout: one root %v, %d and %d keys", r.objValn(o), as.root() == os.root(), as.n, os.n)
			}
			key := r.Intern("added")
			add(a, key)
			at := &call{r, o, key, r.objShape(a)}
			hdr := r.heap.Header(heap.Ref(o))
			kind := hdr.Kind
			t.Cleanup(func() { hdr.Kind = kind }) // for the look at the test's end
			c.set(at)
			was, n, room := r.objShape(o), r.objValn(o), r.objValc(o)
			vals := slices.Clone(r.objVals(o))
			ctx := new(abi.Context)
			ctx.GoOp = uint64(ssa.GoAddProp) | uint64(at.key)<<abi.GoOpIndexShift
			ctx.GoArgs[0].Num = uint64(Obj(o))
			ctx.GoArgs[1].Num = uint64(Int(42))
			ctx.GoArgs[2].Num = uint64(uintptr(unsafe.Pointer(at.next)))
			made := r.jitGoAddProp(ctx)
			if made != c.made {
				t.Errorf("made %v, want %v", made, c.made)
			}
			if made {
				if r.objShape(o) != at.next || r.objValn(o) != n+1 || r.objVals(o)[n] != Int(42) || r.objValc(o) <= room {
					t.Errorf("added: the next layout %v, %d values of %d, the last %v", r.objShape(o) == at.next, r.objValn(o), r.objValc(o), r.objVals(o)[n])
				}
			} else if r.objShape(o) != was || r.objValc(o) != room {
				t.Errorf("refused, the layout changed %v, room %d, was %d", r.objShape(o) != was, r.objValc(o), room)
			}
			if !slices.Equal(r.objVals(o)[:len(vals)], vals) {
				t.Error("the values before the addition are not what they were")
			}
			runtime.KeepAlive(at)
		})
	}
}

// A compiled write adds along its transition to an object without room
// that is another's prototype: a reader of the child sees each property at
// once, where it had found it absent or further up, and the code that took
// the chain as it was is broken.
//
//   - fresh: no read has gone up the chain before the writes, so that the
//     prototype still has the layout its likes share, and Go's call for
//     room (ssa.GoAddProp) makes the additions that find none.
//   - read: compiled reads went up each chain before the writes, whose
//     additions are made as fresh's.
//   - held: one chain, whose cell the reader's code depends on, the
//     properties found on Object.prototype until the writes: the prototype
//     has a layout of its own, which no compiled write adds along, so that
//     Go's call for room is never asked for it.
func TestJITAddRoomToAPrototype(t *testing.T) {
	// Serial: counts calls of Go.
	if !regNativeDefault {
		t.Skip("no native code: the Go table adds every property")
	}
	const setup = `
		for (let i = 0; i < 10; i++) Object.defineProperty(Object.prototype, "p" + i, { value: -1, writable: true, configurable: true });
		function fill(o, i) { o.p0 = i; o.p1 = i; o.p2 = i; o.p3 = i; o.p4 = i; o.p5 = i; o.p6 = i; o.p7 = i; o.p8 = i; o.p9 = i }
		function read(c) { return c.p0 + c.p1 + c.p2 + c.p3 + c.p4 + c.p5 + c.p6 + c.p7 + c.p8 + c.p9 }
		const child = o => Object.create(o), K = [];
		let proto;
		function fresh(n) { let bad = 0; for (let i = 0; i < n; i++) { const o = K[0] = new Object(), c = child(o); fill(o, i); if (read(c) !== 10 * i) bad++ } return bad }
		function read2(n) { let bad = 0; for (let i = 0; i < n; i++) { const o = K[0] = new Object(), c = child(o); if (read(c) !== -10) bad++; fill(o, i); if (read(c) !== 10 * i) bad++ } return bad }
		function reads(c, n) { let s = 0; for (let i = 0; i < n; i++) s += read(c); return s }
		function fills(n) { for (let i = 0; i < n; i++) fill(K[0] = new Object(), i) }
	`
	for _, marking := range []bool{false, true} {
		for _, name := range []string{"fresh", "read", "held"} {
			t.Run(fmt.Sprintf("%s/marking=%v", name, marking), func(t *testing.T) {
				// Serial: counts calls of Go.
				holdCollector(t)
				if marking {
					jitMarkingForTest(t)
				}
				r := newTestRuntime(t, Config{JIT: true})
				jitDefaultsForTest(r)
				run := func(src string) Value {
					t.Helper()
					v, err := r.Run(compileForTest(t, src))
					if err != nil {
						t.Fatal(err)
					}
					return v
				}
				// The additions Go's call for room makes to o.
				rooms := func(o Object, src string) (Value, int) {
					t.Helper()
					n := 0
					jitTestSwitch(t, func(jc *jitTestConfig) {
						jc.goCallWork = func() {
							ctx := r.jit.ssaCtxs[0]
							if ssa.GoOp(ctx.GoOp&0xff) == ssa.GoAddProp && (o == 0 || o == r.jitGoHeldObj(ctx, 0)) {
								n++
							}
						}
					})
					defer jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = nil })
					return run(src), n
				}
				run(setup + "fills(4000)")
				switch name {
				case "fresh", "read":
					f := map[string]string{"fresh": "fresh", "read": "read2"}[name]
					if v := run(fmt.Sprintf("let bad = 0; for (let k = 0; k < 40; k++) bad += %s(100); bad", f)); v.Number() != 0 {
						t.Errorf("%v turns read another value than the last written", v.Number())
					}
					v, n := rooms(0, f+"(100)")
					if v.Number() != 0 {
						t.Errorf("%v turns of 100 read another value than the last written", v.Number())
					}
					if n == 0 {
						t.Error("no addition to a prototype by Go's call for room")
					}
				case "held":
					run("function H() { }; H.prototype = proto = new Object(); var held = new H(); for (let k = 0; k < 40; k++) reads(held, 100)")
					fn := run("reads").Object()
					e := r.objFn(fn).closure.closureCode.jitReg
					if e == nil || e.code == nil || e.invalid || len(e.code.Cells()) == 0 {
						t.Fatal("the reader has no valid code taking a chain by its cell")
					}
					if v := run("reads(held, 100)"); v.Number() != -1000 {
						t.Fatalf("before the writes: %v, want -1000", v.Number())
					}
					v, n := rooms(run("proto").Object(), "fill(proto, 7); reads(held, 100)")
					if v.Number() != 7000 {
						t.Errorf("after the writes: %v, want 7000", v.Number())
					}
					if n != 0 {
						t.Errorf("%d additions by Go's call for room, which has no frame, to an object code depends on", n)
					}
					if !e.invalid && e.code != nil {
						t.Error("the additions left the reader's code valid")
					}
				}
			})
		}
	}
}
