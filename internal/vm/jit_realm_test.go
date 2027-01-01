//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// jitRealmProgram makes each kind of value native code makes from a pool or
// asks the realm for, in hot loops, and says which came out of another
// realm's, as a list of names. first is what a loop makes first, from what
// the pool holds when the realm's turn comes, and last what it makes after
// the pool has been filled again. __tag is the realm's own.
const jitRealmProgram = `
function object(n) { var f, o; for (var i = 0; i < n; i++) { o = {a: i}; f = f || o; } return [f, o]; }
function array(n) { var f, o; for (var i = 0; i < n; i++) { o = [i, 2]; f = f || o; } return [f, o]; }
function empty(n) { var f, o; for (var i = 0; i < n; i++) { o = []; f = f || o; } return [f, o]; }
function func(n) { var f, o; for (var i = 0; i < n; i++) { o = function () { return i; }; f = f || o; } return [f, o]; }
function arrow(n) { var f, o; for (var i = 0; i < n; i++) { o = () => i; f = f || o; } return [f, o]; }
function regexp(n) { var f, o; for (var i = 0; i < n; i++) { o = /a/g; f = f || o; } return [f, o]; }
function args() { return arguments; }
function argsLoop(n) { var f, o; for (var i = 0; i < n; i++) { o = args(i); f = f || o; } return [f, o]; }
function make(i) { return {b: i}; }
function called(n) { var f, o; for (var i = 0; i < n; i++) { o = make(i); f = f || o; } return [f, o]; }
function* gen() { yield 1; }
function genResult(n) { var f, o; for (var i = 0; i < n; i++) { o = gen().next(); f = f || o; } return [f, o]; }
function construct(n) { function C(v) { this.v = v; } var f, o; for (var i = 0; i < n; i++) { o = new C(i); f = f || o; } return [Object.getPrototypeOf(f), Object.getPrototypeOf(o)]; }
function newArray(n) { var f, o; for (var i = 0; i < n; i++) { o = new Array(2); f = f || o; } return [f, o]; }
function tag(n) { var o; for (var i = 0; i < n; i++) o = __tag; return o; }
function global(n) { var o; for (var i = 0; i < n; i++) o = Math; return o; }
function abs(n) { var o = 0; for (var i = 0; i < n; i++) o = Math.abs(-i); return o; }
function thrown(n) { var o; for (var i = 0; i < n; i++) { try { null.x; } catch (e) { o = e; } } return o; }
function check(n) {
	var bad = [];
	function own(name, pair, proto) {
		if (Object.getPrototypeOf(pair[0]) !== proto) bad.push(name + ":first");
		if (Object.getPrototypeOf(pair[1]) !== proto) bad.push(name + ":last");
	}
	own("object", object(n), Object.prototype);
	own("array", array(n), Array.prototype);
	own("empty", empty(n), Array.prototype);
	own("func", func(n), Function.prototype);
	own("arrow", arrow(n), Function.prototype);
	own("regexp", regexp(n), RegExp.prototype);
	own("arguments", argsLoop(n), Object.prototype);
	own("called", called(n), Object.prototype);
	own("generator", genResult(n), Object.prototype);
	own("construct", construct(n), Object.prototype);
	own("newArray", newArray(n), Array.prototype);
	if (tag(n) !== __tag) bad.push("tag");
	if (global(n) !== Math) bad.push("global");
	if (abs(n) !== n - 1) bad.push("abs");
	if (!(thrown(n >> 4) instanceof TypeError)) bad.push("thrown");
	return bad.join(",");
}
`

// jitRealmsForTest makes n realms of r, each with __tag its own.
func jitRealmsForTest(t *testing.T, r *Runtime, n int) []*Realm {
	t.Helper()
	realms := make([]*Realm, n)
	for i := range realms {
		realms[i] = keepRealm(t, r)
		jitRealmTag(r, realms[i], i)
	}
	return realms
}

// jitRealmTag gives re the global __tag n.
func jitRealmTag(r *Runtime, re *Realm, n int) {
	r.InRealm(re, func() {
		r.objSetOwnRaw(r.global, r.atoms.intern("__tag"), Float(float64(n)), propDefault)
	})
}

// jitRealmCheck runs check(n) in re, which must find nothing of another
// realm's.
func jitRealmCheck(t *testing.T, r *Runtime, re *Realm, fn *bytecode.Function, n int, say string) {
	t.Helper()
	v, err := r.RunIn(re, fn)
	if err != nil {
		t.Fatalf("%s: %v", say, err)
	}
	if s := r.strGo(v.String()); s != "" {
		t.Errorf("%s: of another realm: %s", say, s)
	}
}

// A compiled program run in several realms -- as a host runs one Program in
// a context for each tenant, or node:vm's scripts -- makes each realm's
// values, not those of the realm that was first to make its code hot: a
// function's code is its realm's (jitKey). Each realm's code is native, the
// realms taking turns, and what a pool held when another realm's turn came
// is no other realm's either: it was the second realm's objects, literals
// and arrays alike, that had the first's prototypes.
func TestJITRealmsHaveTheirOwnCode(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	fn := compileForTest(t, jitRealmProgram+"check(4000);")
	for _, c := range []jitStressConfig{{}, {threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7},
		{background: true, checks: 2}} {
		r := jitRuntimeForTest(t, Config{JIT: true})
		r.jitStress = c
		realms := jitRealmsForTest(t, r, 3)
		for _, re := range realms {
			root := r.NewRealmRoot(re)
			defer r.heap.ReleaseHostRoot(root)
		}
		for round := range 12 {
			for i, re := range realms {
				jitRealmCheck(t, r, re, fn, 4000, jitRealmSay(c, round, i))
			}
		}
		if t.Failed() {
			return
		}
		if c != (jitStressConfig{}) {
			continue
		}
		// Each realm compiled for itself: the same bytecode, code of each.
		var object *bytecode.Function
		for _, k := range fn.Pool() {
			if k.Kind == bytecode.ConstFunction && k.Fn.Name == "object" {
				object = k.Fn
			}
		}
		if object == nil {
			t.Fatal("no function object")
		}
		seen := map[any]bool{}
		for _, re := range realms {
			r.InRealm(re, func() {
				// The register code of the realm's key (jitKey).
				if e := r.jit.regCache[r.jitKeyOf(object)]; e != nil && e.code != nil && e.life.ssaStats.entries != 0 {
					seen[e] = true
				}
			})
		}
		if len(seen) != len(realms) {
			countErrorf(t, "%d of %d realms ran code of their own", len(seen), len(realms))
		}
	}
}

func jitRealmSay(c jitStressConfig, round, i int) string {
	return "stress " + string(rune('0'+c.budget)) + " round " + string(rune('a'+round)) + " realm " + string(rune('0'+i))
}

// A call of another realm's function makes that realm's values, in native
// callers too: a function's realm is its closure's, and a caller's code
// leaves for Go to switch it.
func TestJITCallsAcrossRealms(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	realms := jitRealmsForTest(t, r, 2)
	for _, re := range realms {
		root := r.NewRealmRoot(re)
		defer r.heap.ReleaseHostRoot(root)
	}
	fn := compileForTest(t, `
function make(i) { return {a: i, array: [i]}; }
function drive(f, n) { var o; for (var i = 0; i < n; i++) o = f(i); return o; }
globalThis.make = make; globalThis.drive = drive;`)
	for _, re := range realms {
		if _, err := r.RunIn(re, fn); err != nil {
			t.Fatal(err)
		}
	}
	read := func(re *Realm, name string) Value {
		var v Value
		r.InRealm(re, func() { v = r.objGetOwn(r.global, r.atoms.intern(name)).value() })
		return v
	}
	var protos [2][2]Object
	for i, re := range realms {
		r.InRealm(re, func() { protos[i] = [2]Object{r.proto.object, r.proto.array} })
	}
	for round := range 40 {
		for i, re := range realms {
			// Each realm's drive, called with the other's make and its own.
			for j := range realms {
				v, err := r.Call(read(re, "drive"), Undefined, []Value{read(realms[j], "make"), Float(2000)})
				if err != nil {
					t.Fatal(err)
				}
				o := v.Object()
				if r.objProto(o) != protos[j][0] {
					t.Fatalf("round %d: realm %d's drive of realm %d's make: an object of the wrong realm", round, i, j)
				}
				if a := r.objGetOwn(o, r.atoms.intern("array")).value().Object(); r.objProto(a) != protos[j][1] {
					t.Fatalf("round %d: realm %d's drive of realm %d's make: an array of the wrong realm", round, i, j)
				}
			}
		}
	}
}

// A host that runs one compiled program in a realm for each request makes
// a function hot in each: what the realms' code holds stays within the
// JIT's budget, as any other code does, the realms' entries going as old
// entries do. The smaller budget is one the JIT runs native code within,
// as TestJITRegRealmsWithinTheBudgetClocked's is: at 96 KB, below the
// first chunk of contexts since they grew, it ran nothing natively, and
// the test checked nothing.
func TestJITRealmsWithinTheBudget(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	fn := compileForTest(t, jitHotProgram(40))
	for _, limit := range []int64{128 << 10, 256 << 10} {
		r := newTestRuntime(t, Config{JIT: true, JITMemoryLimit: limit})
		r.SetJITWarmUp(8, 8)
		for i := range 60 {
			if _, err := r.RunIn(r.NewRealm(), fn); err != nil {
				t.Fatal(err)
			}
			if s := r.jit; s != nil && s.held() > s.budget {
				t.Fatalf("limit %d KB, realm %d: held %d, %d entries", limit>>10, i, s.held(), len(s.regCache))
			}
		}
		if s := r.jit; s == nil || len(s.ssaCtxs) == 0 || s.entries == 0 {
			countFatalf(t, "limit %d KB: no native code ran within the budget", limit>>10)
		}
		r.Close()
		r.ReleaseClosed()
	}
}

// jitRealmFlushed has the cache look for code to flush, its clock moved
// past the last look each time, from where it stands, a turn in the
// current realm between looks, until it holds no entry of a realm that is
// not current or a look finds nothing more to drop. A second call moves
// the clock on from the first's last look, as a host's later turns do.
func jitRealmFlushed(t *testing.T, r *Runtime, setEpoch func(uint64), keep map[weak.Pointer[Realm]]bool) int {
	t.Helper()
	cur := r.jitRealmKey()
	idle := compileForTest(t, `0`)
	left := 0
	now := r.jit.flushNow()
	for i := uint64(1); i <= 8; i++ {
		setEpoch(now + i*jitFlushAge)
		if _, err := r.Run(idle); err != nil {
			t.Fatal(err)
		}
		// A look is at a check, which installs what is done first.
		r.jitDrain()
		r.jit.flush()
		left = 0
		for key := range r.jit.regCache {
			if key.realm != cur && !keep[key.realm] {
				left++
			}
		}
		if left == 0 && i >= 2 {
			break
		}
	}
	return left
}

// Entries of realms a host has dropped leave the cache, and the realms with
// them. An entry's key holds its realm weakly, but its code's pools hold the
// realm's objects, and its feedback the closures it saw, so that a key was
// never gone: the cache lets go of a realm none of whose entries has run
// between two of its looks, its entries with no code as well, and of what it
// keeps of the realm it last ran code of, which had kept the last realm and,
// through the megamorphic cache, more. One that has only gone quiet runs on,
// compiling again, and the runtime's first realm runs on as it was.
func TestJITDroppedRealmsLeaveTheCache(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setEpoch := jitFlushForTest(t)
	fn := compileForTest(t, jitRealmProgram+"check(1000);")
	for _, c := range []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}, {background: true, checks: 2}} {
		setEpoch(1000)
		r := jitRuntimeForTest(t, Config{JIT: true})
		r.jitStress = c
		r.objSetOwnRaw(r.global, r.atoms.intern("__tag"), Int(-1), propDefault)
		quiet := jitRealmsForTest(t, r, 1)[0]
		quietRoot := r.NewRealmRoot(quiet)
		defer r.heap.ReleaseHostRoot(quietRoot)
		jitRealmCheck(t, r, quiet, fn, 1000, "the quiet realm")
		var refs []weak.Pointer[Realm]
		for i := range 3 {
			re, drop := rootedRealm(r)
			jitRealmTag(r, re, 0)
			refs = append(refs, weak.Make(re))
			for round := range 3 {
				jitRealmCheck(t, r, re, fn, 1000, jitRealmSay(c, round, i))
			}
			drop()
		}
		s := r.jit
		native := 0
		for key, e := range s.regCache {
			if key.realm.Value() != nil && e.code != nil && e.life != nil && e.life.ssaStats.entries != 0 {
				native++
			}
		}
		if native == 0 {
			t.Fatalf("%+v: no realm ran native code", c)
		}
		if n := jitRealmFlushed(t, r, setEpoch, nil); n != 0 {
			t.Errorf("%+v: %d entries of dropped realms left", c, n)
		}
		if err := regLinksHeldForTest(s); err != nil {
			t.Error(err)
		}
		if err := regEntriesFoundForTest(s); err != nil {
			t.Error(err)
		}
		if n := realmsAlive(r, refs); n != 0 {
			t.Errorf("%+v: %d of %d realms alive with %d entries in the cache", c, n, len(refs), len(s.regCache))
		}
		for round := range 3 {
			jitRealmCheck(t, r, quiet, fn, 1000, jitRealmSay(c, round, 9))
		}
		if v, err := r.Run(compileForTest(t, jitRealmProgram+"check(1000);")); err != nil || r.strGo(v.String()) != "" {
			t.Errorf("%+v: in the first realm: %v, %v", c, v, err)
		}
		if t.Failed() {
			return
		}
	}
}

// jitRealmLook is a look of r's cache for code to flush, its clock moved
// on a flush's age from where it stands, after a turn in the current
// realm: what a host's next turn and look come to.
func jitRealmLook(t *testing.T, r *Runtime, setEpoch func(uint64)) func() {
	idle := compileForTest(t, `0`)
	return func() {
		setEpoch(r.jit.flushNow() + jitFlushAge)
		if _, err := r.Run(idle); err != nil {
			t.Fatal(err)
		}
		r.jitDrain()
		r.jit.flush()
	}
}

// jitRealmCallbacks runs the cleanup callbacks of re's finalization
// registries, as a turn's DrainJobs runs them once their targets are
// collected: script of re, whose code the cache then counts as the code it
// last ran. It says how many it ran.
func jitRealmCallbacks(t *testing.T, r *Runtime, re *Realm) int {
	t.Helper()
	n := 0
	for reg := range re.finalizing {
		d := r.objData(reg).(*finalizationData)
		if _, err := r.call(d.cleanup, Undefined, []Value{Undefined}); err != nil {
			t.Fatal(err)
		}
		n++
	}
	return n
}

// What a realm dropped has run, each program of realmPrograms made hot, is
// no reason to keep it: what native code made and met -- suspended
// generators' frames in the contexts, the megamorphic cache's shapes, the
// closures an entry warming has seen -- is let go of with its entries. A
// realm's finalization callback that runs after the cache's last look --
// its target collected before it, the callback run by a turn's
// DrainJobs -- has the cache keep that realm as the one it last ran code
// of until its next look, the clock moved on: the collections look so
// between their rounds, as a host's later turns do.
func TestJITDroppedRealmsAreCollected(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setEpoch := jitFlushForTest(t)
	for _, p := range realmPrograms {
		t.Run(p.name, func(t *testing.T) {
			setEpoch(1000)
			r := jitRuntimeForTest(t, Config{JIT: true})
			r.SetJITWarmUp(8, 8)
			fn := compileForTest(t, "function hot() { "+p.src+" }\nfor (var i_ = 0; i_ < 20; i_++) hot();")
			var refs []weak.Pointer[Realm]
			// The second realm, held from its making to the end of its
			// callbacks in the finalization case, so that no collection
			// takes it before them.
			var held *Realm
			var dropHeld func()
			for range 4 {
				re, drop := rootedRealm(r)
				refs = append(refs, weak.Make(re))
				if p.name == "finalization" && len(refs) == 2 {
					held, dropHeld = re, drop
				}
				for range 3 {
					if _, err := r.RunIn(re, fn); err != nil {
						t.Fatal(err)
					}
					if err := r.DrainJobs(); err != nil {
						t.Fatal(err)
					}
				}
				if held != re {
					drop()
				}
			}
			if r.jit == nil {
				return
			}
			if n := jitRealmFlushed(t, r, setEpoch, nil); n != 0 {
				t.Errorf("%d entries of dropped realms left", n)
			}
			if p.name != "finalization" {
				if n := realmsAlive(r, refs); n != 0 {
					t.Errorf("%d of %d realms alive", n, len(refs))
				}
				return
			}
			// Its callbacks run after the looks, on purpose, a collection
			// between them as there may be one.
			runtime.GC()
			if n := jitRealmCallbacks(t, r, held); n == 0 {
				t.Fatal("no finalization callback of the second realm's to run")
			}
			dropHeld()
			held, dropHeld = nil, nil
			if n := realmsAliveLooking(r, refs, jitRealmLook(t, r, setEpoch)); n != 0 {
				t.Errorf("%d of %d realms alive", n, len(refs))
			}
		})
	}
}

// The entries of the realm that runs stay, those warming up as well as those
// with code, while another's go: warming, an entry's uses are not counted,
// and what it is compiled for needs the invocations it has.
func TestJITFlushKeepsTheRunningRealm(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setEpoch := jitFlushForTest(t)
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.SetJITWarmUp(1<<15, 1<<15)
	fn := compileForTest(t, "{"+jitHotProgram(4)+"}")
	re := r.NewRealm()
	reRoot := r.NewRealmRoot(re)
	defer r.heap.ReleaseHostRoot(reRoot)
	for range 3 {
		if _, err := r.Run(fn); err != nil {
			t.Fatal(err)
		}
		if _, err := r.RunIn(re, fn); err != nil {
			t.Fatal(err)
		}
	}
	s := r.jit
	count := func() (own, other, warming int) {
		cur := r.jitRealmKey()
		// The register form's entries are its functions' lives
		// (regLearned), with code in the cache or warming without.
		for key := range s.regLearned {
			if key.realm == cur {
				own++
				if e := s.regCache[key]; e == nil || e.code == nil {
					warming++
				}
			} else {
				other++
			}
		}
		return
	}
	own, other, warming := count()
	if own == 0 || other == 0 || warming == 0 {
		t.Fatalf("%d entries of the first realm, %d warming, %d of the other", own, warming, other)
	}
	setEpoch(1000 + jitFlushAge)
	s.flush()
	setEpoch(1000 + 2*jitFlushAge)
	s.flush()
	own2, other2, warming2 := count()
	if own2 != own || warming2 != warming {
		t.Errorf("the running realm's entries: %d, %d warming, of %d, %d", own2, warming2, own, warming)
	}
	if other2 != 0 {
		t.Errorf("%d entries of %d left of a realm with none used", other2, other)
	}
	// The other realm lives, and warms up again.
	if _, err := r.RunIn(re, fn); err != nil {
		t.Fatal(err)
	}
}

// TestJITRegRealmsWithinTheBudgetClocked is TestJITRealmsWithinTheBudget
// in register form, its cache's clocks (jitEpochNow, jitFlushNow) run by
// the calls that read them, a step each, at several steps: what code is
// young, and what the cache may let go of to make room, as a test's
// collector and time under the load of parallel tests make them -- the
// load the test failed under one run in three, its clocks the machine's.
// Each realm's run leaves the JIT holding no more than its budget: the
// register form's hint table, doubled at a link a compile's callee was
// given with no room asked for it (regHint), had left it past its
// 256 KB: 264,052 bytes at the third step's 24th realm. The smaller
// budget is one the JIT runs native code within: past the first chunk of
// contexts, which it holds while it runs any, it must let code go to make
// room. At 96 KB it no longer held that chunk once the contexts grew, ran
// nothing natively, and asked for the contexts again at every loop's back
// edge, each look at the cache made anew as the clock stepped -- 858,000
// looks a runtime -- which the test's time was.
func TestJITRegRealmsWithinTheBudgetClocked(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	fn := compileForTest(t, jitHotProgram(40))
	for _, step := range []uint64{0, 1, 2, 3} {
		for _, limit := range []int64{128 << 10, 256 << 10} {
			tick := uint64(1000)
			jitTestSwitch(t, func(jc *jitTestConfig) { jc.epochNow = func() uint64 { tick += step; return tick } })
			jitTestSwitch(t, func(jc *jitTestConfig) { jc.flushNow = func() uint64 { return tick / 4 } })
			r := newTestRuntime(t, Config{JIT: true, JITMemoryLimit: limit})
			r.SetJITWarmUp(8, 8)
			for i := range 30 {
				if _, err := r.RunIn(r.NewRealm(), fn); err != nil {
					t.Fatal(err)
				}
				if s := r.jit; s != nil && s.held() > s.budget {
					t.Fatalf("step %d, limit %d KB, realm %d: held %d of %d: register code %d, programs %d, shared %d",
						step, limit>>10, i, s.held(), s.budget, s.regHeld, s.lowerBytes, s.sharedBytes())
				}
			}
			if s := r.jit; s == nil || len(s.ssaCtxs) == 0 || s.entries == 0 {
				countFatalf(t, "step %d, limit %d KB: no native code ran within the budget", step, limit>>10)
			}
			r.Close()
			r.ReleaseClosed()
		}
	}
}

// jitRealmMakers are functions that make what a realm's code makes ahead of
// time or reads of its realm, each a function of the realm that runs this.
const jitRealmMakers = `
var z = __tag;
var protos = { Object: Object.prototype, Array: Array.prototype, RegExp: RegExp.prototype, Function: Function.prototype,
	TypeError: TypeError.prototype, ReferenceError: ReferenceError.prototype, String: String.prototype };
var self = this;
function closure(k) { return function () { return this; }; }
function closureOf(k) { return function () { return function () { return this; }; }; }
function arrow(k) { return () => this; }
function receiver() { return this; }
function construct(k) { return function () { this.k = k; }; }
function throwing(k) { return function () { return k.missing.x; }; }
function unbound(k) { return function () { return notDeclared; }; }
function object(i) { return { a: i }; }
function array(i) { return [i, 2]; }
function constants() { return [1, 2, 3]; }
function empty() { return []; }
function regexp() { return /x/g; }
function rest(...r) { return r; }
function args() { return arguments; }
function newObject() { return new Object(); }
function newArray(n) { return new Array(n); }
function primitive(s) { return s.constructor; }
function inner(i) { return receiver(); }
function literals(i) { return function () { return [{ i }, [i], /y/, function () {}]; }; }
`

// jitRealmCallers calls the makers of the realm whose global Other is, of
// this one's functions, n times, and names what came out of a realm other
// than the maker's.
const jitRealmCallers = `
function callers(n) {
	const O = Other, P = O.protos, proto = Object.getPrototypeOf, bad = new Set();
	const own = (name, i, was, want) => { if (was !== want) bad.add(name + (i < 16 ? ":first" : ":later")); };
	const thrown = f => { try { f(); } catch (e) { return e; } };
	const closure = i => O.closure(i), closureOf = i => O.closureOf(i), arrow = i => O.arrow(i), construct = i => O.construct(i);
	const throwing = i => O.throwing({}), unbound = i => O.unbound(i), object = i => O.object(i), array = i => O.array(i);
	const constants = () => O.constants(), empty = () => O.empty(), regexp = () => O.regexp(), rest = i => O.rest(i), args = i => O.args(i);
	const newObject = () => O.newObject(), newArray = i => O.newArray(i & 3), primitive = () => O.primitive("s");
	const inner = i => { const f = O.inner; return f(i); }, literals = i => O.literals(i);
	for (let i = 0; i < n; i++) {
		const f = closure(i);
		own("this", i, f(), O.self);
		own("this, Reflect.apply", i, Reflect.apply(f, undefined, []), O.self);
		own("this, a call of null", i, f.call(null), O.self);
		own("closure's prototype", i, proto(f), P.Function);
		own("closure's prototype object's", i, proto(f.prototype), P.Object);
		const g = closureOf(i)();
		own("closure in a closure", i, g(), O.self);
		own("its prototype", i, proto(g), P.Function);
		const a = arrow(i);
		own("arrow", i, a(), O.self);
		own("arrow's prototype", i, proto(a), P.Function);
		const C = construct(i), o = new C();
		own("new", i, proto(o), C.prototype);
		own("new's prototype's", i, proto(proto(o)), P.Object);
		if (o.k !== i) bad.add("new's field");
		own("TypeError", i, proto(thrown(throwing(i))), P.TypeError);
		own("ReferenceError", i, proto(thrown(unbound(i))), P.ReferenceError);
		own("object", i, proto(object(i)), P.Object);
		own("array", i, proto(array(i)), P.Array);
		own("constants", i, proto(constants()), P.Array);
		own("empty", i, proto(empty()), P.Array);
		own("regexp", i, proto(regexp()), P.RegExp);
		own("rest", i, proto(rest(i)), P.Array);
		own("arguments", i, proto(args(i)), P.Object);
		own("new Object", i, proto(newObject()), P.Object);
		own("new Array", i, proto(newArray(i)), P.Array);
		own("a primitive's", i, primitive(), P.String.constructor);
		own("an inlined callee's this", i, inner(i), O.self);
		const l = literals(i)();
		own("a closure's object", i, proto(l[0]), P.Object);
		own("a closure's array", i, proto(l[1]), P.Array);
		own("a closure's regexp", i, proto(l[2]), P.RegExp);
		own("a closure's function", i, proto(l[3]), P.Function);
	}
	return [...bad].join(", ");
}
callers(400)`

// A function's code is its realm's whichever realm's code has it compiled:
// what a native caller of another realm calls was compiled in the caller's,
// so that the closures it made had the caller's global object for their this
// and what they made the caller's prototypes, and so its literals. Each of
// two realms calls the other's functions, in every tier: the maker's this,
// prototypes, errors and constructed objects, from what a pool held first
// and from what it was filled with again.
func TestJITCodeIsOfItsFunctionsRealm(t *testing.T) {
	t.Parallel()
	const asked = "closure"
	run := func(t *testing.T, r *Runtime, native bool) {
		realms := jitRealmsForTest(t, r, 2)
		makers, callers := compileForTest(t, jitRealmMakers), compileForTest(t, jitRealmCallers)
		for _, re := range realms {
			if _, err := r.RunIn(re, makers); err != nil {
				t.Fatal(err)
			}
		}
		for i, re := range realms {
			r.InRealm(re, func() {
				r.objSetOwnRaw(r.global, r.atoms.intern("Other"), Obj(realms[1-i].global), propDefault)
			})
		}
		for round := range 4 {
			for i, re := range realms {
				v, err := r.RunIn(re, callers)
				if err != nil {
					t.Fatal(err)
				}
				if s := r.strGo(v.String()); s != "" {
					t.Errorf("round %d: realm %d calls realm %d's: of another realm than its maker's: %s", round, i, 1-i, s)
				}
			}
		}
		if !native {
			return
		}
		// The code a caller of the other realm had compiled is kept as the
		// maker's realm's, and as no other's.
		for i, re := range realms {
			cl := r.objFn(r.objGetOwn(re.global, r.atoms.intern(asked)).value().Object()).closure
			if cl.realm != re {
				t.Fatalf("realm %d's %s is of another realm", i, asked)
			}
			e := cl.closureCode.jitReg
			if e == nil || e.code == nil || e.key.realm.Value() != re {
				t.Errorf("realm %d's %s has no code of its realm", i, asked)
			}
			for key := range r.jit.regCache {
				if key.Value() == cl.fn && key.realm.Value() != realms[0] && key.realm.Value() != realms[1] {
					t.Errorf("%s has code of a realm that has no such function", asked)
				}
			}
		}
	}
	t.Run("interpreter", func(t *testing.T) {
		t.Parallel()
		for _, native := range []bool{false, true} {
			r := newTestRuntime(t, Config{}.withNative(native))
			run(t, r, false)
		}
	})
	if !jitSSABackend {
		return
	}
	for _, baseline := range []bool{false, true} {
		for _, inline := range []bool{false, true} {
			for _, c := range []jitStressConfig{{}, {threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7},
				{background: true, checks: 2}, {threshold: true, budget: 3, deopt: 7, background: true, checks: 3}} {
				t.Run(fmt.Sprintf("baseline=%v/inline=%v/%+v", baseline, inline, c), func(t *testing.T) {
					t.Parallel()
					setTestSwitch(t, func(tc *testConfig) {
						tc.jit.baselineTier, tc.jit.baselineFirst = baseline, baseline
						if !inline {
							tc.jit.noInline = func(*bytecode.Function) bool { return true }
						}
					})
					r := jitRuntimeForTest(t, Config{JIT: true})
					r.jitStress = c
					run(t, r, !c.background && c.deopt == 0)
				})
			}
		}
	}
}

// Realms a host has dropped leave Go's memory too where a collection came at
// each safepoint of what they ran: such collections let go of code, and of
// what the JIT learned of functions, that something else of the JIT's names
// yet, the last call of Go that native code made (regGoMark) among it. What
// the learning named, the code of the functions called, and by it their
// realm, was alive until another call of Go.
func TestJITDroppedRealmsCollectedAmid(t *testing.T) {
	// Serial: collects, and the flush's clock is set.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	programs := []struct{ name, src string }{{"mutual", `
		function even(n) { try { return n === 0 ? 1 : odd(n - 1) } catch (e) { return -1 } }
		function odd(n) { try { return n === 0 ? 0 : even(n - 1) } catch (e) { return -1 } }
		var s = 0;
		for (var i = 0; i < 40; i++) s += even(i % 7) + odd(i % 5);`}}
	for _, p := range realmPrograms {
		if p.name == "templates" || p.name == "derived" {
			programs = append(programs, p)
		}
	}
	for _, p := range programs {
		t.Run(p.name, func(t *testing.T) {
			// Serial: collects, and the flush's clock is set.
			setEpoch := jitFlushForTest(t)
			r := jitRuntimeForTest(t, Config{JIT: true})
			r.SetJITBackground(false)
			r.SetJITWarmUp(8, 8)
			r.heap.SetChecks(heap.Checks{Stress: heap.StressMajor})
			fn := compileForTest(t, "function hot() { "+p.src+" }\nfor (var i_ = 0; i_ < 20; i_++) hot();")
			var refs []weak.Pointer[Realm]
			for range 4 {
				re, drop := rootedRealm(r)
				refs = append(refs, weak.Make(re))
				if _, err := r.RunIn(re, fn); err != nil {
					t.Fatal(err)
				}
				drop()
			}
			if r.JITStats().SSAEntries == 0 {
				t.Fatal("nothing ran natively")
			}
			jitRealmFlushed(t, r, setEpoch, nil)
			if n := realmsAlive(r, refs); n != 0 {
				t.Errorf("%d of 4 realms dropped are alive", n)
			}
		})
	}
}
