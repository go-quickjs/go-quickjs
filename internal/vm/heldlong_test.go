package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// heldLongRuntimes runs f in a runtime of each interpreter and tier, whose heap checks
// nothing, as a host's, or is poisoned, with what set says of it.
func heldLongRuntimes(t *testing.T, set func(c *testConfig), f func(t *testing.T, r *Runtime)) {
	for _, m := range arrayWalkModes {
		if notBuilt(m.cfg) {
			continue
		}
		for name, checks := range map[string]*heap.Checks{"plain": {}, "poisoned": {Poison: true}} {
			t.Run(m.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				cfg, test := m.cfg, testConfig{}
				if cfg.test != nil {
					test = *cfg.test
				}
				test.heapChecks = checks
				if set != nil {
					set(&test)
				}
				cfg.test = &test
				r := newTestRuntime(t, cfg)
				if m.set != nil {
					m.set(r)
				}
				f(t, r)
			})
		}
	}
}

// inEntry runs f in an entry of the host's that ends well.
func inEntry(r *Runtime, f func()) {
	g := r.EnterEntry(true, nil)
	defer g.Exit()
	f()
	g.Complete()
}

// pollsForTest comes to a few checks for an interrupt.
const pollsForTest = `(function polls() { function f(i) { return i } var n = 0; for (var i = 0; i < 20000; i++) n += f(i); return n })()`

// TestLongHoldIsNoFault: a built-in that holds more than heldLong for its own work is noted
// as it runs and nothing comes of it, in an entry that leaves nothing.
func TestLongHoldIsNoFault(t *testing.T) {
	t.Parallel()
	program := compileForTest(t, `
		var args = [], n = 0;
		for (var i = 0; i < 90000; i++) args.push({ toString() { if (++n == 90000) look(); return "a" } });
		"".concat.apply("", args).length`)
	heldLongRuntimes(t, nil, func(t *testing.T, r *Runtime) {
		var seen longHeld
		r.defMethod(r.global, "look", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
			seen = r.longHeld
			return Undefined, nil
		})
		was := r.heldNow()
		inEntry(r, func() {
			if v, err := r.Run(program); err != nil || v != Int(90000) {
				t.Errorf("%v, %v", v, err)
			}
		})
		if seen.n < heldLong || seen.in == "" {
			t.Errorf("a built-in that held 90000 values was noted as %+v", seen)
		}
		if is := r.heldNow(); is != was || r.longHeld != (longHeld{}) || r.atEnd != 0 {
			t.Errorf("held %v after the entry and %v before; noted %+v, %d", is, was, r.longHeld, r.atEnd)
		}
	})
}

// leaks are ways to leave something held, n times.
var leaks = map[string]func(r *Runtime, n int){
	"values": func(r *Runtime, n int) {
		for range n {
			r.heap.PinRef(heap.Ref(r.NewObject()))
		}
	},
	"atoms": func(r *Runtime, n int) {
		k := r.Intern("an atom that is held")
		for range n {
			r.pinKey(k)
		}
	},
	"lists": func(r *Runtime, n int) {
		for range n {
			r.newHeldList()
		}
	},
}

// TestBuiltinThatLeavesMuchHeld: in a heap that checks nothing a built-in that leaves
// something held at each call is noted, by how many there were and what ran, and the end of
// the entry says so in a test.
func TestBuiltinThatLeavesMuchHeld(t *testing.T) {
	t.Parallel()
	if heapChecksDefault.Fences {
		t.Skip("no heap checks nothing there: the first call that leaves something is said")
	}
	program := compileForTest(t, `(function caller() { for (var i = 0; i < 90000; i++) leaves(i) })()`)
	for name, leak := range leaks {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{}}})
			if err := r.SetProp(Obj(r.Global()), r.Intern("leaves"), Obj(r.newNativeFunc("leaves", 1, func(r *Runtime, _ Value, _ []Value) (Value, error) {
				leak(r, 1)
				return Undefined, nil
			}))); err != nil {
				t.Fatal(err)
			}
			said := ""
			func() {
				defer func() { said = fmt.Sprint(recover()) }()
				inEntry(r, func() {
					if _, err := r.Run(program); err != nil {
						t.Error(err)
					}
				})
			}()
			if !strings.Contains(said, "an entry left ") || !strings.Contains(said, "90000 "+name) ||
				!strings.Contains(said, `were held as "caller" ran`) && !strings.Contains(said, `were held as "leaves" ran`) {
				t.Errorf("the entry ended with %q", said)
			}
		})
	}
}

// TestLeftHeldIsLetGoOf: what an entry leaves held, where that is long, goes as the outermost
// one ends, and nothing else does: neither what the host held before it began, nor what the
// entry or a host's function in it holds where one inside it ends, whose end collects as ever.
func TestLeftHeldIsLetGoOf(t *testing.T) {
	t.Parallel()
	polls := compileForTest(t, pollsForTest)
	for name, leak := range leaks {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			heldLongRuntimes(t, func(c *testConfig) { c.leavesHeld = true }, func(t *testing.T, r *Runtime) {
				run := func(f *Runtime) {
					if _, err := f.Run(polls); err != nil {
						t.Error(err)
					}
				}
				made := func(x int) Value {
					o := r.NewObject()
					if err := r.SetProp(Obj(o), r.Intern("x"), Int(x)); err != nil {
						t.Fatal(err)
					}
					return Obj(o)
				}
				is := func(v Value, x int) {
					if got, err := r.GetProp(v, r.Intern("x")); err != nil || got != Int(x) {
						t.Errorf("x is %v, %v, want %d", got, err, x)
					}
				}
				var before, list Value
				outer := r.openHeld()
				inEntry(r, func() {
					before = made(1)
					r.HoldValue(before)
					list = made(2)
					r.HoldValues([]Value{list})
				})
				was := r.heldNow()
				if was == ([3]int{}) {
					t.Fatal("the host holds nothing")
				}
				for turn := range 2 {
					inEntry(r, func() {
						inside := made(3)
						r.HoldValue(inside)
						leak(r, heldLong)
						run(r)
						if r.atEnd != dueHeld || r.longHeld.n < heldLong {
							t.Fatalf("turn %d: %d, %+v", turn, r.atEnd, r.longHeld)
						}
						at := r.heldNow()
						called := false
						fn := r.NewFunction("host", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
							called = true
							own := made(4)
							r.HoldValue(own)
							held := r.heldNow()
							had := r.heap.MemoryStats().MajorGCs
							r.heap.RequestMajorGC()
							inEntry(r, func() {})
							if r.heap.MemoryStats().MajorGCs == had {
								t.Error("an entry within another ended, and the collection that was asked for has not come")
							}
							inEntry(r, func() { run(r) })
							if now := r.heldNow(); now != held {
								t.Errorf("an entry within a host's function left %v of %v held", now, held)
							}
							is(own, 4)
							return Undefined, nil
						})
						if _, err := r.call(fn, Undefined, nil); err != nil || !called {
							t.Error(err, called)
						}
						inEntry(r, func() { run(r) })
						if now := r.heldNow(); now != at {
							t.Errorf("an entry within another left %v of %v held", now, at)
						}
						is(inside, 3)
					})
					if now := r.heldNow(); now != was || r.atEnd != 0 || r.longHeld != (longHeld{}) {
						t.Errorf("turn %d: %v held, %v before; %d, %+v", turn, now, was, r.atEnd, r.longHeld)
					}
				}
				inEntry(r, func() {
					r.heap.CollectMajor()
					is(before, 1)
					is(list, 2)
				})
				r.closeHeld(outer)
			})
		})
	}
}

// TestWaitingFunctionsHoldNothing: generators and async functions that wait as an entry ends
// go on in the next with all they had, though everything held was let go of between, and
// collected.
func TestWaitingFunctionsHoldNothing(t *testing.T) {
	t.Parallel()
	begin := compileForTest(t, `
		var out = [], go, gate = new Promise(r => go = r), made = s => ({ s, toString() { return this.s } });
		function* inner(o) { try { const p = made("p"); for (const x of [made("x"), made("y")]) yield o + x + p } finally { out.push("end" + o) } }
		function* gen(o) { const { a, ...rest } = { a: made("a"), b: made("b") }; yield* inner(o); yield a + rest.b + (yield made("q")) }
		async function wait(o) { const l = made("l"); for await (const x of [gate, made("z")]) out.push(o + x + l); return made("r") }
		async function* agen(o) { const l = made("l"); yield (await gate) + l + o }
		var g = gen(made("g")), h = Iterator.from([made("h"), made("i")]).map(x => made(x + "m")).flatMap(x => [x, made("f")]);
		out.push("" + g.next().value, "" + h.next().value);
		wait(made("w")).then(x => out.push("" + x));
		agen(made("v")).next().then(x => out.push("" + x.value));
		Array.fromAsync([gate, made("n")], x => x + "k").then(x => out.push(x.join("")));
		Promise.all([gate, made("t")]).then(x => out.push(x.join("")))`)
	end := compileForTest(t, `
		out.push("" + g.next().value, "" + g.next().value, "" + g.next(made("j")).value, "" + h.next().value, "" + h.next().value);
		go(made("o"))`)
	polls := compileForTest(t, pollsForTest)
	heldLongRuntimes(t, func(c *testConfig) { c.leavesHeld = true }, func(t *testing.T, r *Runtime) {
		leave := func() {
			for _, leak := range leaks {
				leak(r, heldLong)
			}
			if _, err := r.Run(polls); err != nil {
				t.Error(err)
			}
		}
		was := r.heldNow()
		inEntry(r, func() {
			if _, err := r.Run(begin); err != nil {
				t.Error(err)
			}
			if err := r.DrainJobs(); err != nil {
				t.Error(err)
			}
			leave()
		})
		if now := r.heldNow(); now != was {
			t.Errorf("%v held after the entry, %v before", now, was)
		}
		inEntry(r, func() {
			r.heap.CollectMinor()
			r.heap.CollectMajor()
		})
		got := ""
		inEntry(r, func() {
			if _, err := r.Run(end); err != nil {
				t.Error(err)
			}
			if err := r.DrainJobs(); err != nil {
				t.Error(err)
			}
			v, err := r.Run(compileForTest(t, `out.join()`))
			if err != nil {
				t.Error(err)
				return
			}
			got = r.strGo(v.String())
		})
		const want = "gxp,hm,endg,gyp,q,abj,f,im,wol,ot,olv,wzl,r,oknk"
		if got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
	})
}

// TestLongHoldAsTheRuntimeCloses: an entry that leaves much held and closes its runtime ends
// with both done.
func TestLongHoldAsTheRuntimeCloses(t *testing.T) {
	t.Parallel()
	polls := compileForTest(t, pollsForTest)
	heldLongRuntimes(t, func(c *testConfig) { c.leavesHeld = true }, func(t *testing.T, r *Runtime) {
		inEntry(r, func() {
			leaks["values"](r, heldLong)
			if _, err := r.Run(polls); err != nil {
				t.Error(err)
			}
			r.Close()
			r.ReleaseClosed()
			if r.atEnd != dueHeld|dueRelease || r.heapClosed {
				t.Errorf("within the entry: %d, its heap closed %v", r.atEnd, r.heapClosed)
			}
		})
		if r.atEnd != 0 || !r.heapClosed {
			t.Errorf("after the entry: %d, its heap closed %v", r.atEnd, r.heapClosed)
		}
	})
}
