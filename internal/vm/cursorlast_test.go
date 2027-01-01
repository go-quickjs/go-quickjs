package vm

import (
	"fmt"
	"testing"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// cursorLoops is a program of loops of every kind, one in another and by turns:
// left by a throw, a break and a generator's end and entered again, and held in
// the middle by generators that are resumed from another's loop, or never again.
// look and collect are the host's.
const cursorLoops = `(() => {
	const a = [1, 2, 3], o = { p: 1, q: 2, r: 3 }, m = new Map([['x', 1], ['y', 2]]), s = new Set(['u', 'v']);
	function* g() { for (const v of ['g', 'h']) { look(); yield v } }
	function* over(x) { for (const v of x) { look(); yield v } }
	function* keysOf(x) { for (const k in x) { look(); yield k } }
	function nested(some) {
		let out = '';
		for (const v of a) { out += v; if (some) collect();
			for (const k in o) { out += k; look();
				for (const [x, n] of m) { out += x + n; if (some && n === 2 && k === 'q') collect() }
				for (const u of s) { out += u; look() }
				for (const i in a) out += i;
				for (const h of g()) { out += h; if (some && v === 2) collect() }
			}
		}
		return out;
	}
	function pairs() { let out = ''; for (const x of a) for (const y of [x]) { out += x * y; look() } return out }
	function thrown(at) {
		let out = '';
		for (let turn = 0; turn < 3; turn++) {
			try { for (const v of a) for (const k in o) { out += v + k; look(); if (v === at && k === 'q') throw 0 } } catch (e) { out += '!' }
			for (const v of a) { out += v; if (v === turn) break }
		}
		return out;
	}
	// Generators in the middle of their loops, by turns, and a loop around.
	function turns(some) {
		let out = '';
		const all = [over(a), keysOf(o), over(m.keys()), over(s), over(a)];
		for (const k in { i: 1, j: 1 }) { out += k; for (const it of all) { out += it.next().value; look() } if (some) collect() }
		return out;
	}
	// Loops never ended, whose cursors the next collection frees.
	function dropped(n) { for (let i = 0; i < n; i++) { over(a).next(); keysOf(o).next(); over(m.values()).next() } return n }
	function round(some) { return [nested(some), pairs(), thrown(2), turns(some), dropped(20), pairs()].join() }
	const wants = [
		[1, 2, 3].map(v => v + ['p', 'q', 'r'].map(k => k + 'x1y2uv012gh').join('')).join(''),
		'149', '1p1q1r2p2q!1231p1q1r2p2q!11p1q1r2p2q!12', 'i1pxu1j2qyv2', 20, '149'].join();
	let wrong = '';
	for (let i = 0; i < 6 && !wrong; i++) for (const some of [true, false]) { const got = round(some); if (got !== wants) wrong = got + ', want ' + wants }
	return wrong })()`

// The native handlers know the cursor they stepped last by its bits
// (Runtime.cursorIs), and find its state where they had it then. Wherever a
// program is, that is the state of the cursor with those bits; and every
// collection, which alone frees an object, whose bits another may have from
// then on, forgets it: a minor one, a major one, one at a stroke, in steps or of
// an idle runtime's.
func TestCursorSteppedLast(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]testConfig{
		"plain":  {},
		"steps":  {heapSteps: &heap.StepMode{On: true, Small: true, Every: 1, Objects: 50, Hold: 3}, heapChecks: &heap.Checks{Poison: true}},
		"minors": {heapChecks: &heap.Checks{Stress: heap.StressMinor, Poison: true}},
		"majors": {heapChecks: &heap.Checks{Stress: heap.StressMajor, Every: 3, Poison: true}},
	} {
		for _, native := range nativeModes {
			t.Run(fmt.Sprintf("%s/native=%v", name, native), func(t *testing.T) {
				t.Parallel()
				c := c
				r := newTestRuntime(t, Config{test: &c}.withNative(native))
				known, turn := 0, 0
				look := func(r *Runtime, _ Value, _ []Value) (Value, error) {
					if r.cursorIs == noCursor {
						return Undefined, nil
					}
					known++
					if want := r.cursorStateForTest(Value(r.cursorIs)); want == 0 || r.cursorAt != want {
						return Undefined, fmt.Errorf("the state of cursor %#x is at %#x, and known at %#x", r.cursorIs, want, r.cursorAt)
					}
					return Undefined, nil
				}
				collections := func() uint64 { st := r.heap.MemoryStats(); return st.MinorGCs + st.MajorGCs }
				collect := func(r *Runtime, _ Value, _ []Value) (Value, error) {
					if _, err := look(r, Undefined, nil); err != nil {
						return Undefined, err
					}
					was := collections()
					switch turn++; turn % 3 {
					case 0:
						collectBelow(r, r.heap.CollectMajor)
					case 1:
						collectBelow(r, r.heap.CollectMinor)
					default:
						for n := 0; n < 1000 && r.heap.CollectIdle(time.Millisecond); n++ {
						}
					}
					if collections() != was && r.cursorIs != noCursor {
						return Undefined, fmt.Errorf("a cursor is known after a collection")
					}
					return Undefined, nil
				}
				run := func(re *Realm) {
					global := re.Global()
					for name, f := range map[string]NativeFunc{"look": look, "collect": collect} {
						if err := r.SetProp(Obj(global), r.Intern(name), r.NewFunction(name, 0, f)); err != nil {
							t.Error(err)
							return
						}
					}
					v, err := r.RunIn(re, compileForTest(t, cursorLoops))
					if err != nil {
						t.Error(err)
						return
					}
					if got := r.strGo(v.String()); got != "" {
						t.Error(got)
					}
				}
				run(r.Realm)
				// A realm of its own, which is dropped, and another goroutine.
				re, drop := rootedRealm(r)
				run(re)
				drop()
				r.heap.CollectMajor()
				done := make(chan struct{})
				go func() { defer close(done); run(r.Realm) }()
				<-done
				if native && len(r.nativeCtxs) != 0 && known == 0 {
					countErrorf(t, "no cursor was known")
				}
			})
		}
	}
}

// cursorStateForTest is the address of the iterState of the cursor v, 0 if it
// is none.
func (r *Runtime) cursorStateForTest(v Value) uintptr {
	switch c := r.objData(v.Object()).(type) {
	case *iterObject:
		return uintptr(unsafe.Pointer(&c.st))
	case *forInObject:
		return uintptr(unsafe.Pointer(&c.st))
	}
	return 0
}
