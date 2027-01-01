package vm

import (
	"fmt"
	"runtime"
	"testing"
)

// idleSetup and idleLib, run again and again, make functions of one source,
// each a template of its own, that requests are served by: a prototype's
// method called, an own property read and one added, by sites that each keep
// the layouts they met.
const idleSetup = `
	const libs = []
	function request(i) {
		const data = {i: i}
		track(data)
		class Req {
			constructor() { this.a = 1 }
			m(x) { return x + data.i }
		}
		return libs[i % libs.length](new Req())
	}`

const idleLib = `libs.push(function (o) { let s = 0; for (let i = 0; i < 3; i++) s += o.m(o.a); o.n = s; return s }); 0`

// idleHeld runs idleSetup's functions, each for five requests and then none
// more, and returns how many of the 200 requests are alive after turns more
// turns, each after a collection, that run other code.
func idleHeld(t *testing.T, cfg Config, turns int, each func(*Runtime)) int {
	t.Helper()
	r := newTestRuntime(t, cfg)
	defer r.Close()
	var refs []*heapWeakObj
	r.objSetOwnRaw(r.global, r.atoms.intern("track"), Obj(r.newNativeFunc("track", 0, func(_ *Runtime, _ Value, args []Value) (Value, error) {
		refs = append(refs, watchObject(r, args[0].Object()))
		return Undefined, nil
	})), propDefault)
	run := func(src string) float64 {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return v.Number()
	}
	run(idleSetup)
	for range 40 {
		run(idleLib)
	}
	for i := range 200 {
		if got, want := run(fmt.Sprintf("request(%d)", i)), float64(3*(i+1)); got != want {
			t.Fatalf("request %d gave %v, want %v", i, got, want)
		}
	}
	for range turns {
		collectCycle(r)
		if each != nil {
			each(r)
		}
		run("0")
	}
	r.heap.CollectMajor()
	alive := 0
	for _, ref := range refs {
		if ref.alive() {
			alive++
		}
	}
	// The functions, called again, answer as they did.
	for i := range 40 {
		if got, want := run(fmt.Sprintf("request(%d)", i)), float64(3*(i+1)); got != want {
			t.Fatalf("request %d, after, gave %v, want %v", i, got, want)
		}
	}
	return alive
}

// collectCycle has Go's collector end a cycle that the runtimes see
// (gcEpoch), and r's heap a major collection.
func collectCycle(r *Runtime) {
	r.heap.CollectMajor()
	for e := gcEpoch.Load(); gcEpoch.Load() == e; {
		runtime.GC()
		runtime.Gosched()
	}
}

// TestIdleFunctionsLetGo: functions that no longer run hold none of the
// requests they served once two looks have passed (idleLook), where each
// site held the last four, for good.
func TestIdleFunctionsLetGo(t *testing.T) {
	// Serial: collections, forced, between its counts.
	if got := idleHeld(t, Config{}, 3, nil); got != 0 {
		t.Errorf("%d requests alive after the functions went idle, want none", got)
	}
}

// siteEntries is how many entries the property sites of the function the
// global name names hold.
func siteEntries(r *Runtime, name string) int {
	n := 0
	cc := r.objFn(globalObject(r, name)).closure.closureCode
	for i := range cc.ic {
		if c := &cc.ic[i]; c.shape != noShape {
			n++
			if c.poly != nil {
				n += int(c.poly.n)
			}
		}
	}
	return n
}

// TestIdleBusyFunctionsKeep: a function that runs in every turn never loses
// its caches, whichever way it is called -- from a function, as a built-in's
// callback, as a getter, a method that reads one property alone, a
// generator, and by the host -- while a collection ends before each. Those
// that stop running lose them.
func TestIdleBusyFunctionsKeep(t *testing.T) {
	// Serial: collections, forced, between its turns.
	r := newTestRuntime(t, Config{})
	defer r.Close()
	idleBusyKeep(t, r, 8, nil)
}

func idleBusyKeep(t *testing.T, r *Runtime, turns int, each func()) {
	t.Helper()
	run := func(src string) Value {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	look := func() {
		collectCycle(r)
		if each != nil {
			each()
		}
	}
	run(`
		var objs = [{a: 1}, {b: 1}, {c: 1}]
		objs.forEach((o, i) => { for (let k = 0; k < 12; k++) o["p" + k] = k; o.x = i + 1 }) // too large to search
		function called(o) { let s = 0; for (let i = 0; i < 2; i++) s += o.x; return s }
		var arrow = o => o.x + 1
		function onlyThis() { return this.x }
		function getter() { return this.x * 2 }
		for (const o of objs) { Object.defineProperty(o, "g", {get: getter}); o.m = onlyThis }
		function* gen(o) { yield o.x; yield o.x }
		function hosted(o) { return o ? o.x : 0 }
		function turn() {
			let s = 0
			for (const o of objs) {
				s += called(o) + o.g + o.m() + hosted(o)
				for (const v of gen(o)) s += v
			}
			return s + objs.map(arrow).reduce((a, b) => a + b)
		}
		for (let i = 0; i < 4; i++) turn()`)
	const want = 6*2 + 6*2 + 6 + 6 + 6*2 + 9
	names := []string{"called", "arrow", "onlyThis", "getter", "gen", "hosted", "turn"}
	before := map[string]int{}
	for _, name := range names {
		if before[name] = siteEntries(r, name); before[name] == 0 {
			t.Errorf("%s: its sites hold nothing", name)
		}
	}
	for i := range turns {
		look()
		if got := run("turn()").Number(); got != want {
			t.Fatalf("turn() = %v, want %v", got, want)
		}
		for _, name := range names {
			if got := siteEntries(r, name); got < before[name] {
				t.Errorf("%s: %d entries after turn %d, %d before", name, got, i, before[name])
			}
		}
	}
	// None runs but the host's: their caches go. hosted and its argument
	// are read from Go, so that no turn but the host's calls comes after
	// the last turn(): a cycle before such a turn would have its look find
	// hosted idle and empty its caches (idleLook).
	hosted := r.objGetOwn(r.global, r.atoms.intern("hosted")).value()
	arg, err := r.getValueProp(r.objGetOwn(r.global, r.atoms.intern("objs")).value(), Atom(atomIndexTag|0))
	if err != nil || !hosted.IsObject() || !arg.IsObject() {
		t.Fatal(hosted, arg, err)
	}
	for range 4 {
		look()
		if v, err := r.Call(hosted, Undefined, []Value{arg}); err != nil || v.Number() != 1 {
			t.Fatalf("hosted = %v, %v, want 1", v, err)
		}
		if err := r.DrainJobs(); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range names {
		got, kept := siteEntries(r, name), 0
		if name == "hosted" {
			kept = before[name]
		}
		if got != kept {
			t.Errorf("%s: %d entries once it alone, or not at all, runs; want %d", name, got, kept)
		}
	}
	if got := run("turn()").Number(); got != want {
		t.Errorf("turn() = %v after its caches went, want %v", got, want)
	}
}

// TestIdleSuspended: a generator and an async function suspended while
// their function goes idle go on where they were, resumed by next, by a
// for-of, by a throw and by a job.
func TestIdleSuspended(t *testing.T) {
	// Serial: collections, forced, between its turns.
	r := newTestRuntime(t, Config{})
	defer r.Close()
	run := func(src string) string {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		if !v.IsString() {
			t.Fatalf("%s gave no string", src)
		}
		return r.strGo(v.String())
	}
	run(`
		var o = {}, log = [], go
		for (let k = 0; k < 12; k++) o["p" + k] = k
		o.x = 1; o.y = 2
		function* gen(o) { try { for (let i = 0; ; i++) yield o.x + o.y + i } catch (e) { yield e + o.x } }
		var a = gen(o), b = gen(o), c = gen(o)
		a.next(); b.next(); c.next()
		async function f(o) { log.push(o.x); await new Promise(r => go = r); log.push(o.y); await null; log.push(o.x + o.y) }
		f(o); ""`)
	idle := func() {
		for range 3 {
			collectCycle(r)
			run(`""`)
		}
		for _, name := range []string{"gen", "f"} {
			if n := siteEntries(r, name); n != 0 {
				t.Fatalf("%s does not run, and its sites hold %d entries", name, n)
			}
		}
	}
	idle()
	for _, c := range []struct{ src, want string }{
		{`String(a.next().value)`, "4"},
		{`{ let s = []; for (const v of b) { s.push(v); if (s.length == 3) break } s.join() }`, "4,5,6"},
		{`String(c.throw("e").value)`, "e1"},
		{`go(); ""`, ""},
	} {
		if got := run(c.src); got != c.want {
			t.Errorf("%s = %q, want %q", c.src, got, c.want)
		}
		idle()
	}
	if err := r.DrainJobs(); err != nil {
		t.Fatal(err)
	}
	if got := run("log.join()"); got != "1,2,3" {
		t.Errorf("the async function logged %q, want 1,2,3", got)
	}
}

// idleSeenForTest is the length and the room of the JIT's list.
var idleSeenForTest func(k *idleKeep) (n, room int)

// TestIdleListWaitsForNoMark: the list of the functions that were given their code is not
// looked through while Go's collector marks: a weak pointer read as the marking is about to end waits for
// that. It grows, and is looked through when it is next full.
func TestIdleListWaitsForNoMark(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	for _, jit := range []bool{false, true} {
		if jit && !jitBuilt {
			continue
		}
		r := newTestRuntime(t, Config{JIT: jit})
		defer r.Close()
		if jit && !r.heap.ScansStack() {
			continue // where no stack is read there is no JIT (QJS_NOSTACKSCAN)
		}
		marks := true
		r.heap.GoMarks = func() bool { return marks }
		k := &r.weakMapRegistry().idle
		size := func() (n, room int) {
			if jit {
				return idleSeenForTest(k)
			}
			return len(k.ran), cap(k.ran)
		}
		note := func() { r.idleNote(&closureCode{ic: make([]propCache, 2)}) }
		note()
		for n, room := size(); n < room; n, room = size() {
			note()
		}
		n, _ := size()
		runtime.GC() // which finds all of them dead
		if note(); true {
			if got, room := size(); got != n+1 || room <= n {
				t.Errorf("jit %v: %d of %d are left while Go marks, want all", jit, got, n+1)
			}
		}
		for n, room := size(); n < room; n, room = size() {
			note()
		}
		runtime.GC()
		marks = false
		note()
		if got, _ := size(); got > 2 { // the stack may name the last
			t.Errorf("jit %v: %d are left once it does not mark, want those that live", jit, got)
		}
	}
}
