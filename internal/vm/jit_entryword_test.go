//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// entryWordSetup's callees, each with a loop of its own (no leaf), are
// called by caller in every way the handlers' bridge enters a code by: a
// call (f), a call through Function.prototype.call (f.call), a
// construction (K) and a call of a callee that keeps its arguments (kept).
// Each turn adds 13*i+1.
const entryWordSetup = `
function f(x) { var t = 0; for (var k = 0; k < 4; k++) t += x; return t }
function K(x) { var t = 0; for (var k = 0; k < 4; k++) t += x; this.v = t }
function kept(a) { var t = 0; for (var k = 0; k < arguments.length; k++) t += arguments[k]; return t }
function caller(n) { var s = 0; for (var i = 0; i < n; i++) s += f(i) + f.call(null, i) + new K(i).v + kept(i, 1); return s }`

// entryWordWant is caller(n)'s answer.
func entryWordWant(n int) string { return fmt.Sprint(13*n*(n-1)/2 + n) }

// entryWordRuntime is a runtime with entryWordSetup run, its callees
// compiled after a warm-up call and its caller kept from the optimizing
// tier -- given baseline code at its first run where baseline says, so
// that its calls are the owned handlers', else the feedback handlers' --
// and the callees' code entered by the bridge to begin with. The calls that
// have it compiled and entered run without a stress's collections, which
// come back for the test: each has the next poll due, whose exits to Go have
// the entries judged slow (jitLife's entrySlow) before the test begins.
func entryWordRuntime(t *testing.T, cfg Config, baseline bool) *Runtime {
	t.Helper()
	r := newTestRuntime(t, cfg)
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITWarmUp(1, 1)
	r.SetJITBackground(false)
	r.jitState().blFirst = baseline
	r.jitStress = jitStressConfig{}
	if heapChecksDefault.Stress != 0 {
		r.heap.SetChecks(heap.Checks{Poison: true})
		defer r.heap.SetChecks(heapChecksDefault)
	}
	if _, err := r.Run(compileForTest(t, entryWordSetup)); err != nil {
		t.Fatal(err)
	}
	jitClosureOfForTest(t, r, "caller").closureCode.jitRegRefused = true
	entryWordCall(t, r, 50)
	for _, name := range []string{"f", "K", "kept"} {
		if e := jitClosureOfForTest(t, r, name).closureCode.jitReg; e == nil || e.code == nil || e.bridgeWord == 0 {
			t.Fatalf("%s's code not entered by the bridge to begin with: %+v", name, e)
		}
	}
	return r
}

// entryWordCall runs caller(n) and checks its answer; it reports how many
// calls the bridge entered code by.
func entryWordCall(t *testing.T, r *Runtime, n int) uint64 {
	t.Helper()
	ins, _, _ := r.JITBridgeCounts()
	v, err := r.Run(compileForTest(t, fmt.Sprintf("String(caller(%d))", n)))
	if err != nil || r.strGo(v.String()) != entryWordWant(n) {
		t.Fatalf("caller(%d) = %v, %v; want %s", n, v, err, entryWordWant(n))
	}
	after, _, _ := r.JITBridgeCounts()
	return after - ins
}

// TestJITEntryWordEvents has each event that changes whether the handlers'
// bridge may enter a code set the code's entry word (jitRegEntry's
// bridgeWord), which the bridge reads at a call in place of the code's
// state: invalidated, parked and put back, let go of and compiled again,
// judged slow and retried, due to be compiled again and compiled, left
// to Go as a native callee and called natively again. After each, the
// word is 0 where the state says no -- the bridge entering none of the
// callees by any kind of call -- and set again where it says yes, the
// bridge entering them again; every answer caller's, by calls from the
// interpreter's handlers and from baseline code, and by Go's call of each
// callee, with the collector idle and marking. And every code's word is
// checked against its state at each turn's end, install and look of the
// cache (jitBridgeWordsCheck).
func TestJITEntryWordEvents(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	type event struct {
		name string
		// off makes the bridge decline f's code; on, where not nil, has it
		// enter it again (else the calls after off do, Go's policy undoing
		// off on its own).
		off, on func(t *testing.T, r *Runtime, cl *closure, e *jitRegEntry)
	}
	events := []event{
		{"invalidated", func(_ *testing.T, r *Runtime, cl *closure, e *jitRegEntry) {
			r.jitRegInvalidate(cl, e, "test", jitTierSite{cl, -1, -1})
		}, nil},
		{"parked", func(_ *testing.T, r *Runtime, _ *closure, _ *jitRegEntry) {
			r.jit.jitRegPark()
		}, nil},
		{"let go of", func(_ *testing.T, r *Runtime, cl *closure, e *jitRegEntry) {
			r.jit.regLetGo(r.jitRegKeyOf(cl), e)
		}, nil},
		{"judged slow", func(_ *testing.T, r *Runtime, _ *closure, e *jitRegEntry) {
			life := e.life
			life.entrySlow = true
			life.retryAfterForTest(life.slowBackoff)
			r.jit.jitBridgeWordOf(life)
		}, func(_ *testing.T, r *Runtime, _ *closure, e *jitRegEntry) {
			// Its retry due at the next call, Go's.
			life := e.life
			life.slowCalls = life.slowFrom + jitNativeRetry - 1
		}},
		{"due again", func(_ *testing.T, r *Runtime, cl *closure, e *jitRegEntry) {
			r.jitRegReopt(cl, e)
		}, func(t *testing.T, r *Runtime, cl *closure, e *jitRegEntry) {
			// Compiled again: the new code's word its own.
			if e == nil {
				countFatalf(t, "f's template names no code")
			}
			if ne := r.jitRegReoptimize(cl, cl.reg, e, -1); ne == nil || ne.code == nil {
				countFatalf(t, "not compiled again: %+v", ne)
			}
		}},
		{"left to Go as a callee", func(_ *testing.T, r *Runtime, _ *closure, e *jitRegEntry) {
			life := e.life
			life.notNative, life.nativeRetry, life.nativeBackoff = true, 0, 1
			r.jit.jitBridgeWordOf(life)
		}, func(_ *testing.T, r *Runtime, _ *closure, e *jitRegEntry) {
			for e.life.notNative {
				r.jitRegRetryNative(e)
			}
		}},
	}
	for _, baseline := range []bool{false, true} {
		if baseline && !blArch() {
			continue
		}
		for _, ev := range events {
			for _, marking := range jitMarkingModes() {
				t.Run(fmt.Sprintf("baseline=%v/%s/marking=%v", baseline, ev.name, marking), func(t *testing.T) {
					t.Parallel()
					nativeMarking(t, marking)
					r := entryWordRuntime(t, Config{JIT: true}.withNative(true), baseline)
					cl := jitClosureOfForTest(t, r, "f")
					e := cl.closureCode.jitReg
					ev.off(t, r, cl, e)
					if e.bridgeWord != 0 {
						t.Fatalf("f's entry word %#x after the event, want 0", e.bridgeWord)
					}
					if cur := cl.closureCode.jitReg; cur != nil && cur != e && cur.bridgeWord != 0 && !jitBridgeEnters(cur) {
						t.Fatalf("f's template names code whose word %#x its state does not make", cur.bridgeWord)
					}
					// One turn: f's calls by the handlers not the bridge's
					// while its word is 0 (the first, Go's, may undo the
					// event: an unparking, a compile).
					entryWordCall(t, r, 1)
					// Go's call of each callee.
					for _, c := range []struct{ name, src, want string }{
						{"f", "f(7)", "28"}, {"K", "new K(7).v", "28"}, {"kept", "kept(7, 1, 2)", "10"},
					} {
						if v, err := r.Run(compileForTest(t, "String("+c.src+")")); err != nil || r.strGo(v.String()) != c.want {
							t.Fatalf("%s = %v, %v; want %s", c.src, v, err, c.want)
						}
					}
					if ev.on != nil {
						ev.on(t, r, cl, cl.closureCode.jitReg)
					}
					// Then the bridge's again, once Go's policy lets it.
					var ins uint64
					for range 4 {
						if ins = entryWordCall(t, r, 200); ins != 0 {
							break
						}
					}
					if ins == 0 {
						countErrorf(t, "the bridge entered no callee's code again after %s", ev.name)
					}
				})
			}
		}
	}
}

// TestJITEntryWordInFlight has the event come while a call the bridge made
// runs: a host function the callee calls invalidates the callee's own
// code, lets go of it, or has it compiled again, the level the bridge
// entered going on to its end (Go takes it over at the call of Go), its
// answer the interpreter's, and the next calls not entering the code the
// event left -- its word 0 from the event on -- but the code the
// template names, once Go's policy gives it a word.
func TestJITEntryWordInFlight(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
	var arm = false
	function g(x) { var t = 0; for (var k = 0; k < 4; k++) t += x; if (arm && x === 7) { arm = false; ev() } return t + 1 }
	function gcaller(n) { var s = 0; for (var i = 0; i < n; i++) s += g(i); return s }`
	want := func(n int) string { return fmt.Sprint(4*n*(n-1)/2 + n) }
	for _, what := range []string{"invalidate", "let go", "compile again"} {
		for _, marking := range jitMarkingModes() {
			t.Run(fmt.Sprintf("%s/marking=%v", what, marking), func(t *testing.T) {
				t.Parallel()
				nativeMarking(t, marking)
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
				r.SetJITWarmUp(1, 1)
				r.SetJITBackground(false)
				r.jitStress = jitStressConfig{}
				var gcl *closure
				var old *jitRegEntry
				r.objSetOwnRaw(r.global, r.atoms.intern("ev"), r.NewFunction("ev", 0, func(_ *Runtime, _ Value, _ []Value) (Value, error) {
					if gcl == nil {
						// The warm-up's call, which feeds g's call of it.
						return Undefined, nil
					}
					old = gcl.closureCode.jitReg
					switch what {
					case "invalidate":
						r.jitRegInvalidate(gcl, old, "test", jitTierSite{gcl, -1, -1})
					case "let go":
						r.jit.regLetGo(r.jitRegKeyOf(gcl), old)
					case "compile again":
						if ne := r.jitRegReoptimize(gcl, gcl.reg, old, -1); ne == nil || ne == old {
							return Undefined, fmt.Errorf("not compiled again: %+v", ne)
						}
					}
					if old.bridgeWord != 0 {
						return Undefined, fmt.Errorf("the old code's word %#x in the event's call", old.bridgeWord)
					}
					return Undefined, nil
				}), propDefault)
				// g's call of ev fed first, by a run in the interpreter:
				// compiled before the call was made, g's code deoptimized
				// there, as V8's code does at a call of insufficient
				// feedback, and the event ran in the interpreter.
				jitWarmForTest(t, r, setup+"\narm = true; g(7)")()
				jitClosureOfForTest(t, r, "gcaller").closureCode.jitRegRefused = true
				gcl = jitClosureOfForTest(t, r, "g")
				run := func(n int) uint64 {
					t.Helper()
					ins, _, _ := r.JITBridgeCounts()
					v, err := r.Run(compileForTest(t, fmt.Sprintf("String(gcaller(%d))", n)))
					if err != nil || r.strGo(v.String()) != want(n) {
						t.Fatalf("gcaller(%d) = %v, %v; want %s", n, v, err, want(n))
					}
					after, _, _ := r.JITBridgeCounts()
					return after - ins
				}
				run(50)
				if e := gcl.closureCode.jitReg; e == nil || e.bridgeWord == 0 {
					t.Fatalf("g's code not entered by the bridge to begin with: %+v", e)
				}
				if _, err := r.Run(compileForTest(t, "arm = true")); err != nil {
					t.Fatal(err)
				}
				run(20)
				if old == nil {
					t.Fatal("the event never ran")
				}
				if old.bridgeWord != 0 {
					t.Errorf("the code the event left has word %#x", old.bridgeWord)
				}
				var ins uint64
				for range 4 {
					if ins = run(200); ins != 0 {
						break
					}
				}
				if cur := gcl.closureCode.jitReg; cur == old && ins != 0 {
					t.Errorf("the bridge entered the code the event left %d times", ins)
				}
			})
		}
	}
}

// TestJITEntryWordOneCodeOfALife has a function's state shared by two
// codes -- its code compiled again while the old one's call runs, the old
// dropped from the cache but running, and code for a loop of its -- and the
// function's events reach the word of the one code the cache holds for it
// (jitBridgeWordOf): judged slow, its cached code's word 0, the old's 0
// still, and retried, the cached code's set again, the old's never.
func TestJITEntryWordOneCodeOfALife(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := entryWordRuntime(t, Config{JIT: true}.withNative(true), false)
	cl := jitClosureOfForTest(t, r, "f")
	old := cl.closureCode.jitReg
	ne := r.jitRegReoptimize(cl, cl.reg, old, -1)
	if ne == nil || ne == old || ne.code == nil || ne.life != old.life {
		t.Fatalf("f not compiled again with its state: %+v", ne)
	}
	if old.bridgeWord != 0 || old.cached {
		t.Fatalf("the old code, dropped, has word %#x (cached %v)", old.bridgeWord, old.cached)
	}
	entryWordCall(t, r, 20)
	if ne.bridgeWord == 0 {
		t.Fatal("the new code has no word")
	}
	life := ne.life
	life.entrySlow = true
	life.retryAfterForTest(life.slowBackoff)
	r.jit.jitBridgeWordOf(life)
	if ne.bridgeWord != 0 || old.bridgeWord != 0 {
		t.Fatalf("judged slow: words %#x (cached) and %#x (old)", ne.bridgeWord, old.bridgeWord)
	}
	life.entrySlow = false
	r.jit.jitBridgeWordOf(life)
	if ne.bridgeWord == 0 || old.bridgeWord != 0 {
		t.Fatalf("retried: words %#x (cached) and %#x (old)", ne.bridgeWord, old.bridgeWord)
	}
	for _, o := range ne.life.osr {
		if o.bridgeWord != 0 {
			t.Errorf("code for a loop of f has word %#x", o.bridgeWord)
		}
	}
	entryWordCall(t, r, 20)
}

// TestJITBridgeBoundsKept has the bridge enter a callee at frame depths and
// levels that change -- under an interpreted recursion of varying depth,
// and from a function the handlers run for optimized code (jitIn), a
// level up -- and between entries at one: the bounds it keeps for a level
// and a depth (jitState's boundsKey) are made again where either differs,
// and are what they make where it keeps them (jitBoundsCheck, at each of
// the callee's calls of Go, where Go takes its level over, and at each
// turn's end). Each answer the interpreter's, idle and marking.
func TestJITBridgeBoundsKept(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
	function f(x) { var t = 0; for (var k = 0; k < 4; k++) t += x; return t + probe() }
	function rec(d, x) { return d > 0 ? rec(d - 1, x) : f(x) }
	function mid(x) { with ({}) { return f(x) } }
	function viaIn(n) { var s = 0; for (var i = 0; i < n; i++) s += mid(i) + rec(i % 5, i); return s }
	function caller(n) { var s = 0; for (var i = 0; i < n; i++) s += rec(i % 7, i) + f(i); return s }`
	// Each f(x) is 4x+1.
	want := func(n int) string { return fmt.Sprint(2 * (4*n*(n-1)/2 + n)) }
	for _, marking := range jitMarkingModes() {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			nativeMarking(t, marking)
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
			r.SetJITWarmUp(1, 1)
			r.SetJITBackground(false)
			r.jitStress = jitStressConfig{}
			keys := map[[2]int64]bool{}
			r.objSetOwnRaw(r.global, r.atoms.intern("probe"), r.NewFunction("probe", 0, func(_ *Runtime, _ Value, _ []Value) (Value, error) {
				if s := r.jit; s != nil && s.boundsKey[0] >= 0 {
					keys[s.boundsKey] = true
				}
				return Int(1), nil
			}), propDefault)
			if _, err := r.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
			jitClosureOfForTest(t, r, "caller").closureCode.jitRegRefused = true
			jitClosureOfForTest(t, r, "rec").closureCode.jitRegRefused = true
			for _, src := range []struct{ call, want string }{
				{"caller(200)", want(200)},
				{"viaIn(200)", want(200)},
				{"caller(50)", want(50)},
			} {
				v, err := r.Run(compileForTest(t, "String("+src.call+")"))
				if err != nil {
					t.Fatalf("%s: %v", src.call, err)
				}
				if r.strGo(v.String()) != src.want {
					t.Fatalf("%s = %v, want %s", src.call, v, src.want)
				}
			}
			depths, tops := map[int64]bool{}, map[int64]bool{}
			for k := range keys {
				tops[k[0]], depths[k[1]] = true, true
			}
			if len(depths) < 3 {
				countErrorf(t, "the bridge kept bounds at %d frame depths, want several: %v", len(depths), keys)
			}
			if len(tops) < 2 {
				countErrorf(t, "the bridge kept bounds at %d levels, want two at least: %v", len(tops), keys)
			}
		})
	}
}

// TestJITEntryWordLeafInPlace has a leaf -- a function the handlers answer
// in place, here one that appends to a string it captures -- compiled as
// any is, its code installed for its template: no link given it, so that
// the handlers' calls of it run in place, as before its code had a word,
// none entered by the bridge nor taken over at its call of Go.
func TestJITEntryWordLeafInPlace(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
	var h = (function () { var g = ""; return { push: function (a) { null !== a && (g += a); return !0 }, len: function () { return g.length } } })()
	function caller(n) { var s = 0; for (var i = 0; i < n; i++) if (h.push(i & 1 ? "x" : null)) s++; return s + ":" + h.len() }`
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITWarmUp(1, 1)
	r.SetJITBackground(false)
	r.jitStress = jitStressConfig{}
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	jitClosureOfForTest(t, r, "caller").closureCode.jitRegRefused = true
	push := jitClosureOfForTest(t, r, "h.push")
	if push.reg == nil {
		r.regOf(push)
	}
	if push.reg.leaf == regLeafNone {
		t.Skip("h.push is not a leaf")
	}
	ins, _, _ := r.JITBridgeCounts()
	for k := 1; k <= 3; k++ {
		v, err := r.Run(compileForTest(t, "caller(1000)"))
		if got, want := regNativeShow(r, v, err), fmt.Sprintf("1000:%d", 500*k); got != want {
			t.Fatalf("caller(1000) = %s, want %s", got, want)
		}
	}
	if e := push.closureCode.jitReg; e != nil && (e.in != nil || e.bridgeWord != 0) {
		t.Errorf("the leaf's code was given a link (word %#x)", e.bridgeWord)
	}
	if after, _, _ := r.JITBridgeCounts(); after != ins {
		t.Errorf("%d calls of the leaf entered its code by the bridge", after-ins)
	}
}

// TestJITBridgeSharedRealm has the bridge enter closures of one code in
// two realms, from a caller of the first the optimizing tier is kept from,
// each reading a global its realm has its own of: a callee's scope is the
// contexts' only where its realm is the one they share it of (jitShared's
// realm), so that no entry runs one realm's callee with the other's scope
// -- the calls of the first's callee the bridge's, then the other's,
// once Go has shared its scope. Then the first realm is made a context of
// an object (Contextify), between two of its callee's bridged calls: its
// scope the object's from then on, which the next call reads a name of.
// Each answer the interpreter's, idle and marking.
func TestJITBridgeSharedRealm(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const callee = `
	var G = 1
	function f(x) { var t = 0; for (var k = 0; k < 4; k++) t += x; return t + G + (typeof H === "number" ? H : 0) }`
	const caller = `
	function caller(n) { var s = 0, i; for (i = 0; i < n; i++) s += f(i); for (i = 0; i < n; i++) s += fb(i); return s }`
	// setUp runs the steps in r: the callee in both realms, the other's G
	// 100, its f the first's fb, and the caller; contextify makes the
	// first realm a context of an object whose H is 1000.
	setUp := func(r *Runtime) (contextify func()) {
		fn := compileForTest(t, callee)
		if _, err := r.Run(fn); err != nil {
			t.Fatal(err)
		}
		other := keepRealm(t, r)
		if _, err := r.RunIn(other, fn); err != nil {
			t.Fatal(err)
		}
		if _, err := r.RunIn(other, compileForTest(t, "G = 100")); err != nil {
			t.Fatal(err)
		}
		fb, err := r.RunIn(other, compileForTest(t, "f"))
		if err != nil {
			t.Fatal(err)
		}
		r.objSetOwnRaw(r.global, r.atoms.intern("fb"), fb, propDefault)
		if _, err := r.Run(compileForTest(t, caller)); err != nil {
			t.Fatal(err)
		}
		return func() {
			sandbox := r.NewObject()
			r.objSetOwnRaw(sandbox, r.atoms.intern("H"), Int(1000), propDefault)
			// Between two bridged calls of the realm's callee, on
			// purpose: the shared scope let go of as the context is made.
			r.contextifyAfterRunning(r.Realm, sandbox)
		}
	}
	steps := []int{50, 200, -1, 200, 200}
	var want []string
	{
		r := newTestRuntime(t, Config{})
		defer r.Close()
		contextify := setUp(r)
		for _, n := range steps {
			if n < 0 {
				contextify()
				continue
			}
			v, err := r.Run(compileForTest(t, fmt.Sprintf("String(caller(%d))", n)))
			want = append(want, regNativeShow(r, v, err))
		}
	}
	for _, marking := range jitMarkingModes() {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			// Serial: the cases use the test's t (setUp compiles
			// and fails on it).
			nativeMarking(t, marking)
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
			r.SetJITWarmUp(1, 1)
			r.SetJITBackground(false)
			r.jitStress = jitStressConfig{}
			contextify := setUp(r)
			jitClosureOfForTest(t, r, "caller").closureCode.jitRegRefused = true
			k := 0
			var bridged uint64
			for i, n := range steps {
				if n < 0 {
					contextify()
					continue
				}
				ins, _, _ := r.JITBridgeCounts()
				v, err := r.Run(compileForTest(t, fmt.Sprintf("String(caller(%d))", n)))
				if got := regNativeShow(r, v, err); got != want[k] {
					t.Fatalf("step %d: caller(%d) = %s, want %s", i, n, got, want[k])
				}
				k++
				after, _, _ := r.JITBridgeCounts()
				bridged += after - ins
			}
			if bridged == 0 {
				t.Error("no call entered a callee's code by the bridge")
			}
		})
	}
}
