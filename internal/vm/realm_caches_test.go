package vm

import (
	"fmt"
	"maps"
	"runtime"
	"testing"

	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// turnCachesBack has r hold what its last turn's end let go of, as the next
// turn's start does, for a test that reads its caches.
func (r *Runtime) turnCachesBack() *Realm {
	r.weakMapRegistry().turn.want = 1
	r.turnStarts()
	return r.Realm
}

// filledCaches runs fill, whose turns fill r's caches, and has r hold them
// again: once more while a cycle of the collector's, a parallel test's too,
// ended since, past which they are not taken back.
func (r *Runtime) filledCaches(fill func()) *Realm {
	for {
		e := gcEpoch.Load()
		fill()
		if re := r.turnCachesBack(); gcEpoch.Load() == e {
			return re
		}
	}
}

// requestSetup is a library function whose sites -- a prototype's method, an
// own property, one it adds, the in operator -- every request reaches with
// an object of a class the request makes, whose method captures data: what
// is left of data says which requests something still holds.
const requestSetup = `
	function lib(o) {
		let s = 0
		for (let i = 0; i < 3; i++) s += o.m(o.a) + ("m" in o ? 1 : 0)
		o.n = s
		return o.n
	}
	function request(i) {
		const data = {i: i}
		track(data)
		class Req {
			constructor() { this.a = 1; this.b = 2; this.c = 3 }
			m(x) { return x + data.i }
		}
		let s = 0
		for (let k = 0; k < 3; k++) s += lib(new Req())
		return s
	}
	function busy(n) {
		let s = 0
		for (let i = 0; i < n; i++) {
			s += request(i)
			if (i % 50 == 49) { collect(); spin(3000) }
		}
		held()
		return s
	}
	function spin(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + i) | 0; return s }`

// requestsHeld runs 400 requests through one library function and returns
// how many are alive once each kind of host has collected: busy, inside the
// one turn that makes them all, the last still running; short, a turn a
// request and more after the collections; idle, a turn a request and none
// after; call, idle's, the requests the host's calls of the function.
func requestsHeld(t *testing.T, cfg Config, made func(*Runtime)) map[string]int {
	t.Helper()
	const requests = 400
	// Each request's three calls of lib: 3 turns of i+1 and the in
	// operator's 1.
	want := 0
	for i := range requests {
		want += 3 * 3 * (i + 1 + 1)
	}
	held := map[string]int{}
	for _, host := range []string{"busy", "short", "idle", "call"} {
		func() {
			r := newTestRuntime(t, cfg)
			defer r.Close()
			if made != nil {
				made(r)
			}
			var refs []*heapWeakObj
			alive := func() int {
				n := 0
				for _, ref := range refs {
					if ref.alive() {
						n++
					}
				}
				return n
			}
			set := func(name string, fn NativeFunc) {
				r.objSetOwnRaw(r.global, r.atoms.intern(name), Obj(r.newNativeFunc(name, 0, fn)), propDefault)
			}
			set("track", func(_ *Runtime, _ Value, args []Value) (Value, error) {
				refs = append(refs, watchObject(r, args[0].Object()))
				return Undefined, nil
			})
			set("collect", func(*Runtime, Value, []Value) (Value, error) {
				collectApart(r)
				runtime.GC()
				return Undefined, nil
			})
			set("held", func(*Runtime, Value, []Value) (Value, error) {
				collectApart(r)
				runtime.GC()
				held[host] = alive()
				return Undefined, nil
			})
			run := func(src string) Value {
				t.Helper()
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				return v
			}
			run(requestSetup)
			got := 0
			if host == "busy" {
				got = int(run(fmt.Sprintf("busy(%d)", requests)).Number())
			} else {
				request := run("request")
				for i := range requests {
					if host != "call" {
						got += int(run(fmt.Sprintf("request(%d)", i)).Number())
						continue
					}
					v, err := r.Call(request, Undefined, []Value{Int(i)})
					if err != nil {
						t.Fatal(err)
					}
					got += int(v.Number())
					if r.weakMaps.turn.held != nil {
						t.Fatal("caches held after a call from the host")
					}
				}
				if host == "call" {
					// A call ends no turn, whose end lets go of what the last
					// left on the stack and in the call caches (endTurn).
					if err := r.DrainJobs(); err != nil {
						t.Fatal(err)
					}
				}
				if host == "short" {
					for range 3 {
						collectCycle(r)
						run("spin(3000)")
					}
				}
				for range 2 {
					collectApart(r)
					runtime.GC()
				}
				held[host] = alive()
			}
			if got != want {
				t.Errorf("%s: the requests gave %d, want %d", host, got, want)
			}
		}()
	}
	return held
}

// TestRequestsLetGo: a server's library function whose sites have given up
// their own caches holds no request once a collection has ended, whichever
// kind of host runs it. The realm's caches of reads, additions and the in
// operator had held the last thousand such requests for good
// (realm_caches.go). Nor do the sites keep the shapes they met before they
// gave up: a site's cache names shapes and objects without keeping them, and
// the collection that frees one empties the entry (codeRecord.SweepRecordWeak).
func TestRequestsLetGo(t *testing.T) {
	// Serial: collections, forced, between its counts.
	want := map[string]int{"busy": 0, "short": 0, "idle": 0, "call": 0}
	if got := requestsHeld(t, Config{}, nil); !maps.Equal(got, want) {
		t.Errorf("requests alive %v, want %v", got, want)
	}
}

// megaSource has sites of rd give up over 24 layouts: a read of an own
// property, a call of a prototype's method and the in operator, each
// answered after by the tables a turn holds (turnCaches).
const megaSource = `
	var objs = []
	for (let i = 0; i < 24; i++) {
		const C = class { constructor() { this["f" + i] = 1; for (let k = 0; k < 10; k++) this["g" + k] = k; this.y = i } }
		C.prototype.m = function (x) { return x + 1 }
		objs.push(new C())
	}
	function rd(o) { return o.y + o.m(1) + ("y" in o ? 1 : 0) }
	function all() { let s = 0; for (let i = 0; i < 24; i++) s += rd(objs[i]); return s }
	function deep(n) { return n == 0 ? all() : deep(n - 1) }
	for (let i = 0; i < 400; i++) all()`

// megaAnswer is what all returns.
const megaAnswer = 23*24/2 + 24*3

// TestTurnCachesTaken: a turn takes back the caches the last let go of, the
// same tables, as it starts while turns ask for them, and leaves them after
// turnWants turns that no fill followed, until the next fill; none is taken
// back past a cycle of the collector's.
func TestTurnCachesTaken(t *testing.T) {
	// Serial: collections, held off and forced.
	holdCollector(t)
	r := newTestRuntime(t, Config{})
	defer r.Close()
	run := func(src string) Value {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	var k *turnKeep
	// The tables the script let go of and what the turns after it did with
	// them, each turn a program of its own: a cycle among them, which the
	// process's memory limit asks for with the collector held, ends the
	// tables' taking back (turnCachesTake), and the turns are made again
	// then.
	var (
		first      *turnCaches
		turns      int
		wantAll    uint8
		held, same bool
		all        float64
	)
	nativeStill(t, "the turns after the script", func() {
		run(megaSource)
		k = &r.weakMaps.turn
		if k.held != nil || r.shared != nil || r.deep != nil || r.has != &hasNone || r.caches != nil {
			t.Fatal("caches held between turns")
		}
		if first = k.away.Value(); first == nil || first.realms[0].has == nil {
			return
		}
		for turns = 0; k.want != 0; turns++ {
			run("0")
		}
		r.turnStarts()
		held = k.held != nil
		all = run("all()").Number()
		wantAll, same = k.want, k.away.Value() == first
	})
	if first == nil || first.realms[0].has == nil {
		t.Fatal("no caches to take back")
	}
	if turns > turnWants {
		countErrorf(t, "%d turns took the caches back, want at most %d", turns, turnWants)
	}
	if held {
		t.Error("a turn took the caches back that no turn asked for")
	}
	if all != megaAnswer {
		t.Errorf("all() = %v, want %v", all, megaAnswer)
	}
	if wantAll != turnWants || !same {
		countErrorf(t, "after a turn that asked: want %d, the same tables %v; want %d, true", wantAll, same, turnWants)
	}
	for e := gcEpoch.Load(); gcEpoch.Load() == e; {
		runtime.GC()
		runtime.Gosched()
	}
	r.turnStarts()
	if k.held != nil {
		t.Error("a turn took back caches a collection ended since")
	}
	r.turnCachesAway()
	if got := run("all()").Number(); got != megaAnswer {
		t.Errorf("all() after a collection = %v, want %v", got, megaAnswer)
	}
}

// TestTurnCachesDropRealm: a realm the host has dropped, whose code filled
// caches, is collected while the host's turns go on, each with a collection
// in it: a turn that empties the caches keeps the current realm's alone
// (turnCachesEmpty).
func TestTurnCachesDropRealm(t *testing.T) {
	// Serial: collections, forced.
	r := newTestRuntime(t, Config{})
	defer r.Close()
	r.objSetOwnRaw(r.global, r.atoms.intern("collect"), Obj(r.newNativeFunc("collect", 0, func(*Runtime, Value, []Value) (Value, error) {
		runtime.GC()
		return Undefined, nil
	})), propDefault)
	run := func(src string) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	run(megaSource)
	gone := func() weak.Pointer[Realm] {
		re := r.NewRealm()
		if _, err := r.RunIn(re, compileForTest(t, megaSource)); err != nil {
			t.Fatal(err)
		}
		return weak.Make(re)
	}()
	for range 20 {
		run("all(); collect(); for (let i = 0; i < 3000; i++); all()")
	}
	if gone.Value() != nil {
		t.Error("a dropped realm is kept by the caches its code filled")
	}
}
