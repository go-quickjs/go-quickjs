package vm

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// callbackCases are scripts whose work is one built-in's, or one operation's,
// that calls a function of the script's or the engine's for each of N turns,
// which lets go of some 100 bytes of values and more at each. big(i) lets go of
// 2 KB and has a built-in count its own work after that.
//
// piece is the most a case allocates at once besides, and more than callWorth:
// the list of N results it makes, or a call's own, which grows by half; the copy of a list; a text.
// Of "native, concat" it is what a turn of map allocates, 65,736 bytes (grownTo), past callWorth.
var callbackCases = []struct {
	name, before, src string
	piece             uint64
}{
	{"loop", "", `for (let i = 0; i < N; i++) kept = {a: i, b: [i, i, i]}`, 0},
	{"forEach", "", `turns.forEach(x => { kept = {a: x, b: [x, x, x]} })`, 0},
	{"forEach, built-in", "", `few.forEach(big)`, 0},
	{"forEach, bound", "", `turns.forEach(function (x) { kept = {a: x, b: [x, x, x]} }.bind({}))`, 0},
	{"forEach, generic", "", `Array.prototype.forEach.call(like, x => { kept = {a: x, b: [x, x, x]} })`, 0},
	{"map", "", `turns.map(x => { kept = {a: x, b: [x, x, x]}; return 1 })`, callbackList},
	{"map, built-in", "", `few.map(x => (big(x), 1))`, 0},
	{"filter", "", `turns.filter(x => { kept = {a: x, b: [x, x, x]}; return false })`, 0},
	{"some", "", `turns.some(x => { kept = {a: x, b: [x, x, x]}; return false })`, 0},
	{"every", "", `turns.every(x => { kept = {a: x, b: [x, x, x]}; return true })`, 0},
	{"find", "", `turns.find(x => { kept = {a: x, b: [x, x, x]}; return false })`, 0},
	{"findLastIndex", "", `turns.findLastIndex(x => { kept = {a: x, b: [x, x, x]}; return false })`, 0},
	{"reduce", "", `turns.reduce((s, x) => { kept = {a: x, b: [x, x, x]}; return s }, 0)`, 0},
	{"reduceRight", "", `turns.reduceRight((s, x) => { kept = {a: x, b: [x, x, x]}; return s }, 0)`, 0},
	{"flatMap", "", `turns.flatMap(x => { kept = {a: x, b: [x, x, x]}; return [] })`, 0},
	{"sort", "", `mixed.sort((x, y) => { kept = {a: x, b: [x, y, x]}; return x - y })`, 0},
	{"sort, built-in", "", `mixed.slice(0, 2000).sort((x, y) => (big(x), x - y))`, 0},
	{"toSorted", "", `mixed.toSorted((x, y) => { kept = {a: x, b: [x, y, x]}; return x - y })`, 0},
	{"sort, toString", `const a = few.map(i => ({toString() { kept = [i, {}, {}, {}, {}, {}, {}, {}, {}, {}, {}, {}, {}]; return "s" + i }}))`, `a.sort()`, 0},
	{"join, toString", "", `const o = {toString() { kept = {a: 1, b: [1, 2, 3]}; return "s" }}; turns.map(x => o).join()`, callbackList},
	{"from, length", "", `Array.from({length: N}, (_, i) => { kept = {a: i, b: [i, i, i]}; return 1 })`, callbackList},
	{"from, array", "", `Array.from(turns, (_, i) => { kept = {a: i, b: [i, i, i]}; return 1 })`, callbackList},
	{"from, next", "", `Array.from({[Symbol.iterator]() { let i = 0; return {next() { return {done: ++i > N, value: 1, b: [i, i]} }} }})`, callbackList},
	{"from, generator", "", `Array.from(function* () { for (let i = 0; i < N; i++) { kept = {a: i, b: [i, i, i]}; yield 1 } }())`, callbackList},
	{"spread, next", "", `[...{[Symbol.iterator]() { let i = 0; return {next() { return {done: ++i > N, value: 1, b: [i, i]} }} }}]`, callbackList},
	{"new Map, next", "", `new Map({[Symbol.iterator]() { let i = 0; return {next() { return {done: ++i > N, value: [1, {}]} }} }})`, callbackList},
	{"destructured, next", "", `const [a, ...rest] = {[Symbol.iterator]() { let i = 0; return {next() { return {done: ++i > N, value: 1, b: [i, i]} }} }}`, callbackList},
	{"typed forEach", "", `new Uint8Array(N).forEach(x => { kept = {a: x, b: [x, x, x]} })`, 0},
	{"typed map", "", `new Float64Array(N).map(x => { kept = {a: x, b: [x, x, x]}; return 1 })`, callbackList},
	{"typed sort", `const a = Int32Array.from(mixed)`, `a.sort((x, y) => { kept = {a: x, b: [x, y, x]}; return x - y })`, 0},
	{"typed from", "", `Uint8Array.from(turns, x => { kept = {a: x, b: [x, x, x]}; return x })`, callbackList},
	{"Map forEach", `const m = new Map(turns.map((x, i) => [i, x]));`, `m.forEach(x => { kept = {a: x, b: [x, x, x]} })`, 0},
	{"Set forEach", `const m = new Set(turns.map((x, i) => i));`, `m.forEach(x => { kept = {a: x, b: [x, x, x]} })`, 0},
	{"Object.groupBy", "", `Object.groupBy(turns, x => { kept = {a: x, b: [x, x, x]}; return "g" })`, callbackList},
	{"Map.groupBy", "", `Map.groupBy(turns, x => { kept = {a: x, b: [x, x, x]}; return "g" })`, callbackList},
	{"iterator forEach", "", `turns.values().forEach(x => { kept = {a: x, b: [x, x, x]} })`, 0},
	{"iterator helpers", "", `turns.values().map(x => { kept = {a: x, b: [x, x, x]}; return x }).filter(x => { kept = [x, {}]; return false }).toArray()`, 0},
	{"iterator reduce", "", `turns.values().reduce((s, x) => { kept = {a: x, b: [x, x, x]}; return s })`, 0},
	{"replace", "", `"x".repeat(N).replace(/x/g, x => { kept = {a: x, b: [x, x, x]}; return "" })`, 0},
	{"replaceAll", "", `"x".repeat(N).replaceAll("x", x => { kept = {a: x, b: [x, x, x]}; return "" })`, 0},
	{"replace, built-in", "", `"x".repeat(2000).replace(/x/g, x => (big(1), ""))`, 0},
	{"replace, long", "", `for (let i = 0; i < 20; i++) kept = "xy".repeat(200000).replace(/x/g, "y")`, 800 << 10},
	{"JSON reviver", "", `JSON.parse("[" + "1,".repeat(N) + "1]", (k, x) => { kept = {a: x, b: [x, x, x]}; return x })`, callbackList},
	{"JSON replacer", "", `JSON.stringify(turns, (k, x) => { kept = {a: x, b: [x, x, x]}; return x })`, callbackList},
	{"JSON toJSON", `const o = {toJSON() { kept = {a: 1, b: [1, 2, 3]}; return 1 }}, a = turns.map(x => o)`, `JSON.stringify(a)`, callbackList},
	{"getters, assign", `const o = {}; for (let i = 0; i < 1000; i++) Object.defineProperty(o, "k" + i, {enumerable: true, get() { kept = big(i); return 1 }});`, `for (let k = 0; k < 8; k++) Object.assign({}, o)`, 0},
	{"setters, assign", `const o = {}, p = {}; for (let i = 0; i < 1000; i++) { o["k" + i] = i; Object.defineProperty(p, "k" + i, {set(x) { big(x) }}) }`, `for (let k = 0; k < 8; k++) Object.assign(p, o)`, 0},
	{"Proxy traps", "", `Array.prototype.indexOf.call(new Proxy(turns, {has(t, k) { kept = {a: k, b: [1, 2, 3]}; return true }, get(t, k) { return k === "length" ? N / 2 : 1 }}), 2)`, 0},
	{"valueOf, Math.max", "", `const o = {valueOf() { kept = {a: 1, b: [1, 2, 3]}; return 1 }}; for (let k = 0; k < N / 1000; k++) Math.max(...new Array(1000).fill(o))`, 0},
	{"Reflect.construct", "", `turns.forEach(x => { Reflect.construct(C, [x]) }); few.forEach(x => Reflect.construct(Array, all))`, 0},
	{"class fields", "", `turns.forEach(function (x) { new C(x) })`, 0},
	{"native, Object", "", `for (let k = 0; k < 4; k++) Array.from({length: N}, Object)`, callbackList},
	{"native, JSON.parse", `const a = new Array(N).fill('{"a": 1, "b": [1, 2, 3], "c": {"d": [1, 2]}}')`, `a.some(x => (JSON.parse(x), false)); a.forEach(JSON.parse.bind(null, a[0]))`, 0},
	{"native, slice", "", `few.forEach(Array.prototype.slice.bind(all, 0))`, 0},
	{"native, entries", `const o = Object.fromEntries(all.map((x, i) => ["k" + i, x])), a = few.map(x => o)`, `a.forEach(Object.entries)`, 0},
	{"native, from", "", `Array.from({length: 16000}, Array.from.bind(null, all))`, 0},
	{"native, concat", `const a = few.map(x => all)`, `a.reduce((x, y) => 0 || y.concat(y), all); a.map(Array.prototype.concat.bind(all, all))`, grownTo(3*200+1+2000) - callWorth},
	{"native, getter", `const k = {}; for (const x of few) Object.defineProperty(k, "k" + x, {enumerable: true, get: Array.prototype.slice.bind(all, 0)})`, `Object.assign({}, k)`, callbackList},
	{"leaf, String", halves, `for (let k = 0; k < 4; k++) a.map(String)`, callbackList},
	{"leaf, BigInt", halves, `const b = turns.map((x, i) => 2 ** 70 + i * 2 ** 30); for (let k = 0; k < 4; k++) b.forEach(BigInt)`, 0},
	{"leaf, repeat", "", `few.map(String.prototype.repeat, "x"); Array.from(few, String.prototype.padStart, "x")`, 0},
	{"leaf, concat", halves, `for (let k = 0; k < 4; k++) Array.from(a, String.prototype.concat, "a string of some length, ")`, callbackList},
	{"leaf, own", halves, `for (let k = 0; k < 4; k++) a.forEach(x => String(x))`, 0},
	{"leaf, own map", halves, `for (let k = 0; k < 4; k++) a.map(x => String(x))`, callbackList},
	{"leaf, own find", halves, `for (let k = 0; k < 4; k++) a.find(x => String(x) === "no")`, 0},
	{"leaf, toString", halves, `const o = {toString() { return String(a[0]) + a[1] }}, l = turns.map(x => o); for (let k = 0; k < 12; k++) l.join()`, callbackList},
	{"leaf, getter", `let n = 0; const l = turns.map(x => ({get a() { return String(n += 1.5) }}))`, `for (let k = 0; k < 4; k++) l.forEach(Object.values)`, 0},
	{"leaf, sort", halves, `const l = a.slice(0, 30000).reverse(); l.sort((x, y) => (String(x + y), x - y)); for (let k = 0; k < 10; k++) l.slice().sort((x, y) => String(x + y) ? y - x : 0)`, callbackList},
	{"native, called straight", "", strings.Repeat("kept = all.slice(); ", 12000), 0},
	{"native, split", "", `turns.forEach(String.prototype.split.bind("a,b,c,d,e,f,g,h", ","))`, 0},
	{"recursion", "", `for (let k = 0; k < 8; k++) (function down(n) { kept = new Array(1000).fill(n); if (n) down(n - 1); if (n % 2) kept = {} })(500)`, 0},
	{"jobs", "", `let p = Promise.resolve(), i = 0; (function next() { kept = {a: i, b: [i, i, i]}; if (i++ < N) p.then(next) })()`, 0},
	{"await", "", `(async function () { for (let i = 0; i < N; i++) { kept = {a: i, b: [i, i, i]}; await 1 } })()`, 0},
	{"await, all", "", `Promise.all(few.map(async x => { big(x); await 1; big(x) }))`, 0},
	{"for await", "", `(async function () { for await (const x of turns) kept = {a: x, b: [x, x, x]} })()`, 0},
	{"async generator", "", `(async function () { for await (const x of async function* () { for (let i = 0; i < N; i++) { kept = {a: i, b: [i, i, i]}; yield i } }()) ; })()`, 0},
	{"fromAsync", "", `Array.fromAsync(turns, x => { kept = {a: x, b: [x, x, x]}; return x })`, callbackList},
	{"finally, thrown", "", `turns.forEach(x => { try { throw {a: x, b: [x, x, x]} } catch (e) { kept = e } })`, 0},
	{"concat", "", `for (let i = 0; i < 4000; i++) kept = few.slice(0, 500).concat([i])`, 0},
	{"tagged", "", `const t = (s, ...v) => { kept = {v} }; turns.forEach(x => t` + "`${x},${x},${x}`" + `)`, 0},
}

// grownTo is what an array allocates that comes to n elements one at a time: itself,
// and storage for 4 values, then for twice as many each time. Where a built-in's call
// makes it, all of that may lie between a collection asked for and the next call.
func grownTo(n uint32) uint64 {
	sum := uint64(heap.ArrayHdrSize)
	for room := uint32(4); ; room *= 2 {
		size, _, _ := heap.ValueArraySize(room)
		if sum += size; room >= n {
			return sum
		}
	}
}

// halves is an array of numbers whose text no cache has.
const halves = "const a = turns.map((x, i) => i + 0.5)"

const (
	callbackN = 20000
	// callbackNursery is how much is allocated until a collection is due.
	callbackNursery = 256 << 10
	// callbackList is the most a list of callbackN elements allocates as it
	// grows, to half as many again as it has.
	callbackList = 12 * callbackN
	// callWorth is what may be allocated from where the heap asks for a
	// collection until the next call: the values of one turn, and what native
	// code takes of a block of 32 KB before it asks.
	callWorth = 64 << 10
)

// waits counts what a heap allocates from where it asks for a collection until
// that is made.
type waits struct {
	h     *heap.Heap
	at    uint64 // where the one that is due was asked for, 0 for none
	most  uint64
	asked int

	due          func(int)
	major, minor func()
}

func watchWaits(h *heap.Heap) *waits {
	w := &waits{h: h, due: h.OnDue, major: h.OnMajorStart, minor: h.OnBeforeMinor}
	h.OnDue = func(within int) {
		if w.at == 0 {
			w.at = h.TotalAllocatedBytes()
			w.asked++
		}
		w.due(within)
	}
	h.OnMajorStart = func() { w.met(); w.major() }
	h.OnBeforeMinor = func() {
		w.met()
		if w.minor != nil {
			w.minor()
		}
	}
	return w
}

// end is met at the script's end, and has w count no more.
func (w *waits) end() {
	w.met()
	w.h.OnDue, w.h.OnMajorStart, w.h.OnBeforeMinor = w.due, w.major, w.minor
}

// met says that a collection is made.
func (w *waits) met() {
	if w.at != 0 {
		w.most = max(w.most, w.h.TotalAllocatedBytes()-w.at)
		w.at = 0
	}
}

// TestCallbacksCollect: while a built-in calls a function of the script's again
// and again, whatever the built-in and however its calls are made, and while
// it counts work of its own in between, a collection that the heap asks for is
// made at the next call: no more is allocated meanwhile than that call's worth,
// or the one piece that asked. A callback that called nothing and had no loop
// made no collection at all, for the check its call counted toward had filled the
// counter by which the heap asks: an array of 60,000 elements, 160 kB let go of
// at each, came to 9.6 GB.
//
// How much is allocated from one collection to the next is the heap's affair,
// which asks later where much of it stays alive, or the stack is deep.
func TestCallbacksCollect(t *testing.T) {
	t.Parallel()
	const setup = `
		var kept, N = 20000;
		const turns = new Array(N).fill(1), few = Array.from({length: 2000}, (_, i) => i), like = {length: N};
		for (let i = 0; i < N; i++) like[i] = i;
		const mixed = Array.from({length: 9000}, (_, i) => (i * 7919) % 9001);
		const all = new Array(200).fill(7);
		function big(x) { kept = new Array(200).fill(x); return all.indexOf(-1) + all.join("").length }
		class C { a = [1, 2]; b = {}; constructor(x) { this.x = x } }`
	type mode struct {
		name string
		cfg  Config
	}
	modes := []mode{{"table", Config{}.withNative(false)}}
	if regNativeBuilt {
		modes = append(modes, mode{"native", Config{}.withNative(true)})
	}
	if jitBuilt {
		modes = append(modes, mode{"jit", Config{JIT: true}.withNative(true)}, mode{"jit, table", Config{JIT: true}.withNative(false)})
	}
	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			for _, c := range callbackCases {
				cfg := m.cfg
				test := testConfig{}
				if cfg.test != nil {
					test = *cfg.test
				}
				// Its own heap makes no collection but those it is due, and
				// is due one each 256 KB.
				test.heapChecks = &heap.Checks{}
				test.heapSteps = &heap.StepMode{Nursery: callbackNursery >> 10}
				cfg.test = &test
				r := newTestRuntime(t, cfg)
				if !r.heap.ScansStack() {
					t.Skip("a built-in's calls make no collection where the goroutine's stack is not read (mayCollect)")
				}
				if _, err := r.Run(compileForTest(t, setup+"\n;"+c.before)); err != nil {
					t.Fatal(err)
				}
				r.heap.CollectAll()
				from, w := r.heap.TotalAllocatedBytes(), watchWaits(r.heap)
				_, err := r.Run(compileForTest(t, "{"+c.src+"}"))
				if err == nil {
					err = r.runMicrotasks()
				}
				if err != nil {
					t.Errorf("%s: %v", c.name, err)
				}
				w.end()
				all, most := r.heap.TotalAllocatedBytes()-from, callWorth+c.piece
				if w.asked == 0 || all < callbackNursery+3*most/2 {
					t.Errorf("%s: %d KB allocated, %d collections asked for: the case tests nothing", c.name, all>>10, w.asked)
				}
				if w.most > most {
					t.Errorf("%s: %d KB allocated from where a collection was asked for until it was made, of %d, want at most %d", c.name, w.most>>10, all>>10, most>>10)
				}
				if testing.Verbose() {
					t.Logf("%s: %d KB waited, of %d, %d collections asked for", c.name, w.most>>10, all>>10, w.asked)
				}
				r.Close()
			}
		})
	}
}

// TestRequestStands: what the heap asked for stands through checks that are at
// no safepoint, whatever they count, and through a section without collections;
// the safepoint takes it, and gives the counters their fills back.
func TestRequestStands(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{}, heapSteps: &heap.StepMode{}}})
	r.safepointGC()
	r.fillCalls(interruptCheckInterval)
	r.fillEdges(backEdgeCheckInterval)
	majors := func() uint64 { return uint64(r.heap.MemoryStats().MajorGCs) }
	made := majors()
	asks := func(when string) {
		t.Helper()
		if r.interruptCounter > 1 || r.backEdges > 1 {
			t.Errorf("%s: the next checks are %d calls and %d back edges on, want 1", when, r.interruptCounter, r.backEdges)
		}
	}
	r.heap.RequestMajorGC()
	asks("asked")
	for i := 0; i < 3*interruptCheckInterval; i++ {
		if err := r.tick(); err != nil {
			t.Fatal(err)
		}
		if err := r.countWalk(100); err != nil {
			t.Fatal(err)
		}
	}
	r.fillEdges(backEdgeCheckInterval)
	asks("counted")
	r.heap.EnterNoGC()
	for i := 0; i < 2*interruptCheckInterval && r.interruptCounter <= 1; i++ {
		if err := r.tick(); err != nil {
			t.Fatal(err)
		}
	}
	r.fillEdges(backEdgeCheckInterval)
	if r.interruptCounter < 100 || r.backEdges < 100 {
		t.Errorf("in a section without collections the next checks are %d calls and %d back edges on", r.interruptCounter, r.backEdges)
	}
	r.heap.LeaveNoGC()
	asks("after the section")
	if err := r.checkInterruptPoll(); err != nil {
		t.Fatal(err)
	}
	r.fillEdges(backEdgeCheckInterval)
	asks("polled")
	if n := majors(); n != made {
		t.Fatalf("%d collections made with no safepoint", n-made)
	}
	clock := r.edgeClock()
	if err := r.tick(); err != nil {
		t.Fatal(err)
	}
	r.safepointGC()
	if n := majors(); n != made+1 {
		t.Errorf("%d collections made at the safepoint, want 1", n-made)
	}
	if r.interruptCounter < 100 || r.interruptCounter > interruptCheckInterval || r.backEdges != backEdgeCheckInterval {
		t.Errorf("after the collection the next checks are %d calls and %d back edges on, want up to %d and %d", r.interruptCounter, r.backEdges, interruptCheckInterval, backEdgeCheckInterval)
	}
	if c := r.edgeClock(); c != clock {
		t.Errorf("the clock of back edges went from %d to %d with none run", clock, c)
	}
}

// TestOverdueSaid: a heap that poisons says that the collection it asked for
// is not made, where a counter was filled whatever it wanted, and where checks
// come that are at no safepoint; not of a built-in's own work, nor where none
// may be made.
func TestOverdueSaid(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, want string
		cfg        Config
		do         func(r *Runtime)
	}{
		{"asked", "", Config{}, func(r *Runtime) {}},
		{"filled", "its request was lost", Config{}, func(r *Runtime) {
			r.interruptCounter = interruptCheckInterval
			r.setBackEdges(backEdgeCheckInterval)
		}},
		{"own work", "", Config{}, func(r *Runtime) {
			for i := 0; i < 1000; i++ {
				if err := r.tick(); err != nil {
					t.Fatal(err)
				}
			}
		}},
		{"checks", "checks came at no safepoint", Config{}, func(r *Runtime) {
			for i := 0; i < 1000; i++ {
				if err := r.checkInterrupt(); err != nil {
					t.Fatal(err)
				}
			}
		}},
		{"no check", "no check came", Config{}, func(r *Runtime) {}},
		{"one piece", "", Config{}, func(r *Runtime) {}},
		{"stack not read", "", Config{test: &testConfig{noStackScan: true}}, func(r *Runtime) {
			for i := 0; i < 1000; i++ {
				if err := r.checkInterrupt(); err != nil {
					t.Fatal(err)
				}
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, c.cfg)
			r.heap.SetChecks(heap.Checks{Poison: true})
			r.heap.CollectMajor()
			said := ""
			defer func() {
				if e := recover(); e != nil {
					said = fmt.Sprint(e)
				}
				if c.want == "" && said != "" || !strings.Contains(said, c.want) {
					t.Errorf("said %q, want %q", said, c.want)
				}
			}()
			alloc := func(mb int) {
				for ; mb > 0; mb-- {
					if _, err := r.heap.AllocValueArray(heap.KindValueArray, 1<<17); err != nil {
						t.Error(err)
					}
				}
			}
			alloc(6)
			c.do(r)
			alloc(40)
			switch from := r.overdueAt; c.name {
			case "no check":
				for made := uint64(0); made <= overdueMost+64<<20; made += 32 << 20 {
					r.overdue(from + made)
				}
			case "one piece": // a string as long as any, and a little after it
				r.overdue(from + 2*overdueMost)
				r.overdue(from + 2*overdueMost + 1<<20)
			}
		})
	}
}

// TestStandingRequestChecks: while the heap's request stands a built-in's own
// work is checked as often as at other times, and a host's stop at once.
func TestStandingRequestChecks(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{}, heapSteps: &heap.StepMode{}}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.SetContext(ctx)
	r.safepointGC()
	r.fillCalls(interruptCheckInterval)
	r.fillEdges(backEdgeCheckInterval)
	r.heap.RequestMajorGC()
	if err := r.tick(); err != nil || r.interruptCounter != 1 {
		t.Fatalf("%d to the next check, %v; want 1, the request standing", r.interruptCounter, err)
	}
	cancel()
	n := 0
	for r.tick() == nil && n < 2*interruptCheckInterval {
		n++
	}
	if n+1 != interruptCheckInterval {
		t.Errorf("a cancelled context is met after %d ticks, want %d", n+1, interruptCheckInterval)
	}

	r.ClearStop()
	r.SetContext(context.Background())
	r.fillEdges(backEdgeCheckInterval)
	if err := r.checkInterruptNow(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel = context.WithCancel(context.Background())
	r.SetContext(ctx)
	cancel()
	r.interruptCounter, r.backEdges = 0, 0 // as the host's stop from another goroutine
	if err := r.tick(); err == nil {
		t.Error("a stop that ended both counters is not met at the next tick")
	}
}

// TestCallbackGarbageUnderLimit: what a built-in's callbacks let go of does not
// end a script for its memory, however much it is and however little it may
// have, be the callback the script's or another built-in.
func TestCallbackGarbageUnderLimit(t *testing.T) {
	t.Parallel()
	for _, native := range nativeModes {
		r := newTestRuntime(t, Config{MemoryLimit: 48 << 20}.withNative(native))
		if !r.heap.ScansStack() {
			t.Skip("callbacks let go of nothing where the goroutine's stack is not read (KI-118)")
		}
		for _, src := range []string{
			`var kept, n = 0; new Array(6000).fill(1).forEach(x => { kept = new Array(10000).fill(x); n++ }); n`,
			`n = 0; new Array(6000).fill(1).sort(() => { kept = new Array(1000).fill(1); n = 6000; return 0 }); n`,
			`const big = new Array(10000).fill(1); n = new Array(6000).fill(1).filter(Array.prototype.slice.bind(big, 0)).length`,
			`n = "x".repeat(6000).replace(/x/g, () => (kept = new Array(10000).fill(1), "yy")).length / 2`,
		} {
			v, err := r.Run(compileForTest(t, src))
			if err != nil || !v.IsNumber() || v.Number() != 6000 {
				t.Errorf("native %v: %s: %v, %v; want 6000", native, src, v, err)
			}
		}
	}
}
