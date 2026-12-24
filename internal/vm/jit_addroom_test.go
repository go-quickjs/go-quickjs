//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"slices"
	"testing"
	"unsafe"
	"weak"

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
		{"own", "own(K[r & 7] = Object.assign(new Object(), { ref: { v: r } }), r)", 8, 8},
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
				want, err := newTestRuntime(t, Config{}).Run(compileForTest(t, src))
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
				if got.String().Go() != want.String().Go() {
					t.Errorf("%s, the interpreter %s", got.String().Go(), want.String().Go())
				}
				if r.jit.compiled == 0 {
					t.Fatal("nothing compiled")
				}
				if left != c.left || r.jit.reoptimized != c.reopts || r.jit.topDeopts != 0 {
					t.Errorf("left native code %d times, compiled again %d, want %d and %d", left, r.jit.reoptimized, c.left, c.reopts)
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
				if o.valn == o.valc {
					full++
				}
				o.appendProp(Property{key: r.Intern(fmt.Sprintf("p%d", i)), flags: propDefault, value: Int(1)})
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
								if m[i].Next != nil {
									entries++
								}
							}
						}
					}
				}
			})
			v := run("fills(os)")
			if v.num != objects-1 {
				t.Errorf("fills(os) = %v, want %d", v.num, objects-1)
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
		o    *Object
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
			p := c.o.proto()
			p.appendProp(Property{key: c.key, flags: propDefault &^ propWritable, value: Int(1)})
		}},
		{"not extensible", false, func(c *call) { c.o.flags &^= objExtensible }},
		{"another class", false, func(c *call) { c.o.class = ClassArray }},
		{"another shape after", false, func(c *call) { c.next = c.o.shape }},
		{"no transition", false, func(c *call) { c.key = c.r.Intern("unseen") }},
		{"an index", false, func(c *call) { c.key = c.r.Intern("7") }},
		{"a layout of its own", false, func(c *call) { c.o.layoutChanged() }},
		{"watched", false, func(c *call) { c.o.flags |= objElemsWatched }},
		{"dropped", false, func(c *call) { c.o.shape.marks |= shapeDropped }},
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
			pair := v.Object().elemsOf()
			a, o := pair[0].Object(), pair[1].Object()
			add := func(x *Object, k Atom) { x.appendProp(Property{key: k, flags: propDefault, value: Int(1)}) }
			// One site made both, of one root. The object is given names until its table is full, the other
			// the same names and then the key: the transition by it. Their
			// tables need not fill together, the first to outgrow its room
			// having the next made with more.
			for i := 0; o.valn == 0 || o.valn != o.valc; i++ {
				if i == 4*maxSlack {
					t.Fatalf("%d properties of room for %d: the table never fills", o.valn, o.valc)
				}
				add(o, r.Intern(fmt.Sprintf("k%d", i)))
			}
			for _, k := range o.shape.keys[:o.shape.n] {
				add(a, k.key)
			}
			if a.shape != o.shape || o.shape.unique || o.shape.loose {
				t.Fatalf("two objects given the same %d properties share no layout: one root %v, %d and %d keys", o.valn, a.shape.root() == o.shape.root(), a.shape.n, o.shape.n)
			}
			key := r.Intern("added")
			add(a, key)
			at := &call{r, o, key, a.shape}
			c.set(at)
			was, n, room := o.shape, o.valn, o.valc
			vals := slices.Clone(o.vals())
			ctx := new(abi.Context)
			ctx.GoOp = uint64(ssa.GoAddProp) | uint64(at.key)<<abi.GoOpIndexShift
			ctx.GoArgs[0].Ref = uintptr(unsafe.Pointer(o))
			*(*Value)(unsafe.Pointer(&ctx.GoArgs[1])) = Int(42)
			ctx.GoArgs[2].Num = uint64(uintptr(unsafe.Pointer(at.next)))
			made := r.jitGoAddProp(ctx)
			if made != c.made {
				t.Errorf("made %v, want %v", made, c.made)
			}
			if made {
				if o.shape != at.next || o.valn != n+1 || o.vals()[n] != Int(42) || o.valc <= room {
					t.Errorf("added: the next layout %v, %d values of %d, the last %v", o.shape == at.next, o.valn, o.valc, o.vals()[n])
				}
			} else if o.shape != was || o.valc != room {
				t.Errorf("refused, the layout changed %v, room %d, was %d", o.shape != was, o.valc, room)
			}
			if !slices.Equal(o.vals()[:len(vals)], vals) {
				t.Error("the values before the addition are not what they were")
			}
			runtime.KeepAlive(at)
		})
	}
}
