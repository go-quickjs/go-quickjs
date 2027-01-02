package vm

import (
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/goheap"
	"github.com/go-quickjs/go-quickjs/internal/gopace"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestNoPointerIntoWhatIsGiven dumps Go's heap as the engine's gives memory back, and finds
// no word in it, of those that Go's collector takes for pointers, that leads there: in no
// object, not even a dead one, in no variable and in no frame of any goroutine (package
// addrwait says why there may be none). On 32-bit a heap gives back chunks and large
// objects while the script runs, and everywhere what is left as the runtime is closed, or
// dropped.
//
// What made an object that has such a pointer is known where the test runs with
// -test.memprofilerate=1. Not by itself: a dump has the stack of each object sampled in it,
// and takes twice as long.
func TestNoPointerIntoWhatIsGiven(t *testing.T) {
	// Serial: dumps the process's heap.
	if heap.StackInGo {
		t.Skip("the engine's heap is Go's memory, which goes with the last pointer to it")
	}
	unwound := func(r *Runtime) {
		func() {
			defer func() { recover() }()
			r.Run(compileForTest(t, `for (const x of [1, 2, 3]) [x].forEach(function f(y) { new Array(9).fill(0).map(() => unwind(y)) })`))
		}()
		r.Close()
		r.ReleaseClosed()
	}
	for _, c := range []struct {
		name    string
		jit     bool
		inTable bool // Go's handlers run it
		whole   bool // what goes back as it runs is looked at too, which how it ends makes no difference to
		end     func(r *Runtime)
	}{
		{"closed", false, false, true, func(r *Runtime) { r.Close(); r.ReleaseClosed() }},
		{"closed, with the JIT", true, false, true, func(r *Runtime) { r.Close(); r.ReleaseClosed() }},
		{"closed by its script", jitBuilt, false, false, func(r *Runtime) {
			if _, err := entryRun(t, r, `(function () { [3, 1, 2].sort((a, b) => { measure(); close(); return a - b }) })()`); !errors.Is(err, errGivenClosed) {
				t.Errorf("a script that closes its runtime ends with %v", err)
			}
		}},
		{"its script unwound", false, false, false, unwound},
		{"its script unwound, by Go's handlers", false, true, false, unwound},
	} {
		if c.jit && !jitBuilt {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			g := &givenRanges{t: t, off: !c.whole}
			cfg := Config{JIT: c.jit, MemoryLimit: 1 << 40, HeapHooks: &heap.ReserveHooks{OnRelease: g.given}}
			if c.inTable {
				cfg.test = &testConfig{native: switchOff}
			}
			r := newTestRuntime(t, cfg)
			g.stack = uint64(uintptr(unsafe.Pointer(unsafe.SliceData(r.stack))))
			r.defMethod(r.global, "collect", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
				collectBelow(r, r.heap.CollectAll)
				return Undefined, nil
			})
			r.defMethod(r.global, "measure", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
				r.HeapStats()
				return Undefined, r.measureMemory(0)
			})
			r.defMethod(r.global, "close", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
				r.Halt(errGivenClosed)
				r.Close()
				r.ReleaseClosed() // as the call ends
				return Undefined, nil
			})
			r.defMethod(r.global, "unwind", 1, func(*Runtime, Value, []Value) (Value, error) { panic("unwound") })
			if _, err := r.Run(compileForTest(t, givenScript)); err != nil {
				t.Fatal(err)
			}
			if err := r.DrainJobs(); err != nil {
				t.Fatal(err)
			}
			if v, err := r.Run(compileForTest(t, `kept.length`)); err != nil || v.Number() < 100 {
				t.Fatalf("the script kept %v values (%v)", v, err)
			}
			// A runtime has pointers into its value stack: that they are found.
			if d := g.read(g.stack, 1<<12); len(d.Words) == 0 {
				t.Fatal("no pointer into the value stack is found while the runtime has it")
			}
			chunks := g.chunks
			// What the engine has let go of on Go's heap is there until a cycle has swept it.
			defer holdCollectorNow(t)()
			if c.whole {
				g.asItRuns(r)
			}
			// Without what died in all that: a dump reads it.
			runtime.GC()
			if _, err := entryRun(t, r, givenDeep+`measure()`); err != nil {
				t.Fatal(err)
			}
			alive := g.looks
			g.ending, g.off = true, false
			c.end(r)
			if g.looks == alive || g.stackGiven == 0 || chunkedHeap && c.whole && (alive < 3 || chunks == 0) {
				t.Errorf("the heap was dumped as %d ranges were given back while the script ran, with %d chunks given till then, and as %d were after, the value stack with %d", alive, chunks, g.looks-alive, g.stackGiven)
			}
			runtime.KeepAlive(r) // which a host may have for as long as it likes
		})
	}
	t.Run("dropped", func(t *testing.T) {
		g := &givenRanges{t: t, ending: true, dead: true}
		least := 0 // on 64-bit the value stack's is the one range there is
		if chunkedHeap {
			least = 1
		}
		func() {
			r := newTestRuntime(t, Config{HeapHooks: &heap.ReserveHooks{OnRelease: g.given}})
			g.stack = uint64(uintptr(unsafe.Pointer(unsafe.SliceData(r.stack))))
			if _, err := r.Run(compileForTest(t, `globalThis.kept = []; for (let i = 0; i < 20; i++) kept.push(new Array(50000).fill(i))`)); err != nil {
				t.Fatal(err)
			}
		}()
		for end := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
			g.mu.Lock()
			looks, stack := g.looks, g.stackGiven
			g.off = stack != 0 && looks > least // what is left goes when it likes
			done := g.off
			g.mu.Unlock()
			if done {
				break
			}
			if time.Now().After(end) {
				t.Fatalf("of a runtime that was dropped %d ranges were looked at, the value stack with %d", looks, stack)
			}
			runtime.GC()
		}
	})
	// refused is a runtime that hooks have not made whole, and reports whether they have.
	refused := func(t *testing.T, hooks *heap.ReserveHooks) bool {
		g := &givenRanges{t: t, ending: true, all: true}
		hooks.OnRelease = g.given
		r := newTestRuntime(t, Config{HeapHooks: hooks})
		if r.initErr == nil {
			g.off = true
			return false
		}
		if g.looks == 0 {
			t.Errorf("nothing was given back (%v)", r.initErr)
		}
		runtime.KeepAlive(r)
		return true
	}
	t.Run("half made, with no room for the globals", func(t *testing.T) {
		if !refused(t, &heap.ReserveHooks{MaxCageBytes: heap.ChunkSize}) && chunkedHeap {
			t.Error("a runtime was made in one chunk: the test shows nothing")
		}
	})
	// The system refuses memory at one commit after the other, until a runtime is made.
	at := 1
	for more := true; more && !t.Failed(); at++ {
		more = false // where -run leaves the case out
		t.Run(fmt.Sprintf("half made, refused commit %d", at), func(t *testing.T) {
			commits := 0
			more = refused(t, &heap.ReserveHooks{Commit: func([]byte) error {
				if commits++; commits >= at {
					return errors.New("refused")
				}
				return nil
			}})
			if !more && at < 3 {
				t.Errorf("a runtime was made with %d commits: the test shows nothing", at)
			}
		})
	}
}

// givenStress, in a build with the JIT, has it compile each function as it is first called.
var givenStress = func(*Runtime) {}

// TestLeftFramesHaveNoPointerToStack closes runtimes whose scripts F has left by a panic, in
// many places and with as many kinds of frames under it, and finds no pointer into a value
// stack of theirs, in what is dead neither: they are looked for before Go has swept.
func TestLeftFramesHaveNoPointerToStack(t *testing.T) {
	// Serial: holds the collector off, dumps the process's heap, and samples each object made.
	if heap.StackInGo {
		t.Skip("the engine's heap is Go's memory, which goes with the last pointer to it")
	}
	for _, c := range []struct {
		name string
		jit  bool
		on   testSwitch
	}{{"Go's handlers", false, switchOff}, {"native handlers", false, switchOn}, {"the JIT", true, switchOn}} {
		if c.jit && !jitBuilt || c.on == switchOn && !regNativeBuilt {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			// Serial: as above.
			defer holdCollectorNow(t)()
			type stack struct{ base, size uint64 }
			var stacks []stack // each with whatever goes back with it
			left := 0
			for _, src := range leftScripts {
				at := uint64(0)
				r := newTestRuntime(t, Config{JIT: c.jit, test: &testConfig{native: c.on}, HeapHooks: &heap.ReserveHooks{OnRelease: func(base uintptr, size uint64) {
					if at-uint64(base) < size {
						stacks = append(stacks, stack{uint64(base), size})
					}
				}}})
				at = uint64(uintptr(unsafe.Pointer(unsafe.SliceData(r.stack))))
				r.SetEvaluator(captureEvaluator)
				givenStress(r)
				turn, was := 0, left
				r.defMethod(r.global, "F", 0, func(*Runtime, Value, []Value) (Value, error) {
					if turn == 2 {
						panic("left")
					}
					return Int(0), nil
				})
				for ; turn < 3; turn++ {
					func() {
						defer func() {
							if recover() != nil {
								left++
							}
						}()
						if _, err := r.Run(compileForTest(t, "{"+src+"}")); err != nil {
							t.Errorf("%s: %v", src, err)
						}
						r.DrainJobs()
					}()
				}
				if left != was+1 {
					t.Errorf("%s: left by %d panics, want one", src, left-was)
				}
				r.Close()
				r.ReleaseClosed()
				r.EndUse()
			}
			if len(stacks) != len(leftScripts) {
				t.Errorf("%d value stacks were given back, want %d", len(stacks), len(leftScripts))
			}
			runtime.MemProfileRate = 0
			d, err := goheap.Read(t.TempDir(), func(v uint64) bool {
				return slices.ContainsFunc(stacks, func(s stack) bool { return v-s.base < s.size })
			})
			if err != nil {
				t.Fatal(err)
			}
			for i, w := range d.Words {
				if i == 10 {
					t.Errorf("and %d more", len(d.Words)-i)
					break
				}
				t.Errorf("a pointer is at byte %d of the %d of a thing (%s) made by %s (named with -test.memprofilerate=1)", w.Off, w.Size, w.In, strings.Join(d.Alloc[w.Bucket], " < "))
			}
		})
	}
}

// leftScripts call F each from another kind of frame.
var leftScripts = []string{
	`(function r(n) { return n ? r(n - 1) + 1 : F() })(50)`,
	`(function r(n) { return n ? [n].map(() => r(n - 1))[0] : F() })(100)`, // more than a block's frames
	`F.call(1, 2, 3)`, `F.bind(1, 2)(3)`, `Reflect.apply(() => F(), 0, [1, 2])`, `Reflect.construct(function () { F() }, [1, 2, 3])`,
	`(function () { return [...arguments].map(() => F()) })(1, 2, 3)`,
	`eval("F()")`, `new Function("F()")()`, `with ({ p: 1 }) { (() => F())() }`,
	`for (let i = 0; i < 1; i++) { try { F() } finally { continue } }`,
	`class A { constructor() { F() } }; class B extends A { constructor() { super(...[1, 2]) } }; new B(1, 2)`,
	`({ get x() { F() } }).x`, `({ set x(v) { F() } }).x = 1`, `1 + { valueOf() { F() } }`, `[1, { toString() { F() } }] < 2`, "`${{ toString() { F() } }}`",
	`const { a = F() } = {}`, `const [b = F()] = []`,
	`for (const x of (function* () { yield 1; F() })());`, `[1, 2, 3].values().map(() => F()).toArray()`,
	`(async () => { await 1; F() })()`, `(async function* () { await 1; F() })().next()`, `new Promise(() => F())`, `Promise.resolve(1).then(() => F())`,
	`[3, 1, 2].sort((a, b) => F())`, `[1, 2, 3].reduce((a, b) => F())`, `[1, 2].flatMap(() => F())`, `Array.from({ length: 3 }, () => F())`,
	`[1].concat({ get length() { F() }, [Symbol.isConcatSpreadable]: true })`, `new Int32Array(8).fill(1).map(() => F())`,
	`new Map([[1, 2]]).forEach(() => F())`, `new Set([1]).union({ size: 1, has() { F() }, keys() { F(); return [].values() } })`, `Object.groupBy([1], () => F())`,
	`"aXb".replace(/X/, () => F())`, `"abc".split({ [Symbol.split]() { F() } })`, `new Date({ valueOf() { F() } })`,
	`JSON.stringify({ toJSON() { F() } })`, `JSON.parse("[1,2]", () => F())`,
	`new Proxy({}, { get() { F() } }).x`, `for (const k in new Proxy({ a: 1 }, { ownKeys() { F(); return [] } }));`,
	`function T(std, ffi) { "use asm"; var g = ffi.g; function f(x, y) { x = +x; y = y | 0; var a = 0.5; a = a + x; g(y | 0); return +a } return { f: f } } T(globalThis, { g: () => F() }).f(1.5, 2)`,
}

// TestGivenWhileGoMarks: what a mark of Go's that runs has noted, it looks up before it ends.
// So what a measurement has cleared as it ran, and what a closure had as it was made, is
// given back after that mark, however soon the heap lets go of the memory.
func TestGivenWhileGoMarks(t *testing.T) {
	// Serial: the collector's cycles.
	if !chunkedHeap || heap.StackInGo {
		t.Skip("the heap's memory goes back whole, after a later mark")
	}
	type node struct{ next *node }
	var chain *node // a mark follows it node by node, and lasts as long
	for range 1 << 21 {
		chain = &node{chain}
	}
	defer holdCollectorNow(t)()
	var given, early atomic.Int64 // some go on the goroutine of Go's cleanups
	var met atomic.Bool           // the mark that runs met a measurement
	// On one processor a script waits for the mark, unless it is told not to.
	r := newTestRuntime(t, Config{MemoryLimit: 1 << 40, GCYieldMode: GCYieldOff, HeapHooks: &heap.ReserveHooks{Released: func(uintptr, uint64) {
		if given.Add(1); met.Load() && gopace.Marks() {
			early.Add(1)
		}
	}}})
	r.defMethod(r.global, "collect", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
		collectBelow(r, r.heap.CollectAll)
		return Undefined, nil
	})
	times := 0
	for try := 0; try < 50 && times < 3; try++ {
		if _, err := entryRun(t, r, givenDeep+givenClosures+`globalThis.buffer = new ArrayBuffer(65536)`); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { runtime.GC(); close(done) }()
		over := false
		for looks := 0; !gopace.Marks() && !over && looks < 1<<24; looks++ {
			select {
			case <-done: // between two looks
				over = true
			default:
				runtime.Gosched()
			}
		}
		if over || !gopace.Marks() {
			<-done
			continue
		}
		if err := r.measureMemory(0); err != nil {
			t.Fatal(err)
		}
		met.Store(true)
		before := given.Load()
		if _, err := entryRun(t, r, `for (let i = 0; i < 500; i++) M(globalThis, null, buffer).get(4);
			while (deep) { const a = deep; deep = a[0]; a.fill(0) } collect(); collect()`); err != nil {
			t.Fatal(err)
		}
		if gopace.Marks() {
			times++
		}
		<-done
		met.Store(false)
		for tries := 0; given.Load() == before && tries < 100; tries++ {
			runtime.GC() // Go's goroutine for cleanups, which gives, has a turn meanwhile
		}
		if given.Load() == before {
			t.Error("nothing was given back after the mark")
		}
	}
	if times < 3 || early.Load() != 0 {
		t.Errorf("a mark ran from before the measurement to after the collection %d times, want 3, and %d of %d ranges were given back while it ran", times, early.Load(), given.Load())
	}
	runtime.KeepAlive(chain)
}

// givenRanges looks for pointers into the ranges that a heap gives back.
type givenRanges struct {
	t          *testing.T
	mu         sync.Mutex // a runtime that was dropped goes on another goroutine
	stack      uint64     // where the value stack begins
	ending     bool       // the runtime is being closed
	dead       bool       // what is dead may have a pointer to the value stack
	all        bool       // each range is looked at
	deep       bool       // each that may be of an array of givenDeep's is
	off        bool       // none is
	n, looks   int        // the ranges given that are no chunk, and those looked at
	chunks     int        // those that are
	stackGiven int
	deepChunks int // how many chunks more are looked at while deep
}

// asItRuns has r give back what a measurement has been through and what closures had, and
// each such range looked at, but of the chunks the first three.
func (g *givenRanges) asItRuns(r *Runtime) {
	g.t.Helper()
	alive := g.looks
	g.deep = true
	// Each array has let go of the next as they go: a word of the stack's may keep one, and
	// is not to keep all.
	if _, err := entryRun(g.t, r, givenDeep+`measure(); while (deep) { const a = deep; deep = a[0]; a.fill(0) } collect(); collect()`); err != nil {
		g.t.Fatal(err)
	}
	if chunkedHeap && g.looks < alive+5 {
		g.t.Errorf("the heap was dumped as %d ranges were given back that a measurement had been through, want 5 at least", g.looks-alive)
	}
	chunks := g.chunks
	g.deepChunks = 3
	if _, err := entryRun(g.t, r, givenClosures+`collect(); collect()`); err != nil {
		g.t.Fatal(err)
	}
	if chunkedHeap {
		// A collection that a script asks for keeps what any word of the stack may lead to,
		// and here a return address into Go's code is a distance from the first chunk too.
		// The frames have dozens of those, and chance may lay one in each of the few chunks
		// that would go. Between two calls of the host's no stack is read, and they go then.
		// The two counts before this one hold that memory goes while a script runs.
		r.heap.CollectAll()
	}
	if g.deep = false; chunkedHeap && g.chunks < chunks+2 {
		g.t.Errorf("%d chunks were given back that closures had been in, want 2 at least", g.chunks-chunks)
	}
}

// read is a dump's words that lead to the size bytes at base.
func (g *givenRanges) read(base, size uint64) *goheap.Dump {
	g.t.Helper()
	rate := runtime.MemProfileRate
	runtime.MemProfileRate = 0
	defer func() { runtime.MemProfileRate = rate }()
	d, err := goheap.Read(g.t.TempDir(), func(v uint64) bool { return v-base < size })
	if err != nil {
		g.t.Error(err)
		return new(goheap.Dump)
	}
	return d
}

func (g *givenRanges) given(base uintptr, size uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.off {
		return
	}
	stack := g.stack-uint64(base) < size
	if stack {
		g.stackGiven++
	}
	// A dump stops the world for some milliseconds: of many gives these few are looked at.
	n := &g.n
	if chunkedHeap && size >= heap.ChunkSize { // no object of the script's is as large
		n = &g.chunks
	}
	deep := g.deep && size>>14 == 1
	if g.deep && size >= heap.ChunkSize && g.deepChunks > 0 {
		deep = true
		g.deepChunks--
	}
	if *n++; !stack && !g.all && !deep && !slices.Contains([]int{1, 2, 5, 20, 50}, *n) && !(g.ending && *n%16 == 0) {
		return
	}
	if g.looks++; stack && g.dead || builtWithCheckptr() {
		// The states of the frames that were left are nowhere but in those: this is the
		// mark that addrwait has the range wait for (GiveLate). A build with checkptr=2
		// moves each variable to Go's heap whose address is made an unsafe.Pointer, the
		// header of a slice of values among them, which is dead as its function returns.
		runtime.GC()
	}
	d := g.read(uint64(base), size)
	for i, w := range d.Words {
		if i == 10 {
			g.t.Errorf("and %d more", len(d.Words)-i)
			break
		}
		where := w.In + " (which -test.memprofilerate=1 has the test name)"
		switch {
		case w.In == "frame":
			where = "the frame of " + w.Func
		case w.In != "object":
			where = fmt.Sprintf("the program's variables (%s) at %#x", w.In, w.At+w.Off)
		case w.Bucket != 0:
			where = "an object made by " + strings.Join(d.Alloc[w.Bucket], " < ")
		}
		g.t.Errorf("the range %d of its kind, of %d bytes, is given back (closing: %v), and a pointer to its byte %d is at byte %d of the %d of %s", *n, size, g.ending, w.Value-uint64(base), w.Off, w.Size, where)
	}
}

var errGivenClosed = errors.New("closed")

// givenDeep makes arrays within each other, so deep that a list of all that a measurement of
// the memory has yet to visit outgrows any room it has. The first ten have ranges of their
// own, where any has.
const givenDeep = `globalThis.deep = null; for (let i = 5000; i > 0; i--) deep = new Array(i > 10 ? 20 : 3000).fill(deep); `

// givenClosures makes modules of functions, and drops them.
const givenClosures = `
globalThis.M = function (std, ffi, buf) { "use asm"; var h = new std.Int32Array(buf); function get(i) { i = i | 0; return h[i >> 2] | 0 } function none() { } return { get: get, none: none } };
(function () {
	const b = new ArrayBuffer(65536), l = [];
	for (let i = 0; i < 40000; i++) { if (i % 1000 == 0) l.push([]); const m = M(globalThis, null, b); m.get(4); m.none(); l[l.length - 1].push(m) }
	while (l.length) l.pop().fill(0);
})();
`

// givenScript makes what has room of its own in the heap, drops most of it and collects,
// from within calls of each kind: what the frames below then have is there as memory goes.
const givenScript = `
globalThis.kept = [];
const o = { a: 1, b: { c: 2 } }, m = new Map([[1, 2]]), s = new Set(['x']);
class A { #p = 1; constructor(x) { this.x = x } get g() { return this.#p } m(y) { return this.x + y } }
class B extends A { m(y) { return super.m(y) * 2 } }
function* gen() { let i = 0; while (i < 50) yield i++ }
async function later(n) { let t = 0; for (let i = 0; i < n; i++) t += await i; collect(); return t }
function hot(n) {
	let t = 0;
	const f = new Float64Array(64), a = [];
	for (let i = 0; i < n; i++) { f[i & 63] += i; a.push(i * 1.5); t += new B(i).m(1) + f[i & 63]; [t, a.last] = [t + 1, i]; o['k' + (i & 7)] = i }
	return t + a.length;
}
const large = () => { for (let i = 0; i < 20; i++) new Array(20000 + i).fill(i) };
let str = '';
for (let i = 0; i < 3000; i++) str += 'abc' + i;
for (let i = 0; i < 40; i++) {
	hot(1500);
	for (const v of gen()) kept.push({ v });
	new Array(3000).fill(i);
	m.set('k' + i, i); s.add(i);
}
kept.length = 200;
collect();
// Whole chunks. On 32-bit the scan of Go's stack takes the address of a function or a type for a
// distance from the first chunk, and so may keep an object that nothing holds, for as long as
// the frame is there: of one list that was all of them, and no chunk went. Of ten it is a tenth
// for each such word, and most of the chunks go. That none does is an error still.
(function () {
	let lists = [];
	for (let i = 0; i < 20000; i++) { if (i % 2000 == 0) lists.push([]); lists[lists.length - 1].push(new Array(100).fill(i)) }
	while (lists.length) lists.pop();
	collect(); collect();
})();
large();
[3, 1, 2].sort((a, b) => { large(); collect(); return a - b });
str.replace(/7a/, x => { large(); collect(); return x });
JSON.stringify({ toJSON() { large(); collect(); return str + str } });
JSON.parse('[1,2]', (k, v) => { large(); collect(); return v });
for (const x of { *[Symbol.iterator]() { yield new Uint8Array(100000); large(); collect(); yield 1 } }) kept.push(x);
new Proxy({}, { get: () => { large(); collect(); return 1 } }).x;
new (class extends A { constructor() { super(new Array(30000).fill(0)); large(); collect() } });
try { null.x } catch (e) { kept.push(e) } finally { large(); collect() }
kept.push('x'.repeat(30000).split('').length, 'aXb'.repeat(5000).match(/X/g).length, 10n ** 200n, new DataView(new ArrayBuffer(5000)),
	[...Array(500).keys()].map(String).join('-').toUpperCase(), [1, 2, 3].map(x => { try { throw x } catch (e) { return e } }), new WeakMap([[o, 1]]));
large();
later(100).then(v => { kept.push(v); large(); collect() });
`
