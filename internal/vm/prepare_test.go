package vm

import "testing"

// tablesOf says which tables cl's template has: n for names, k for
// constants, c for caches, r for register code.
func tablesOf(cl *closure) string {
	s := ""
	for _, x := range []struct {
		has bool
		as  string
	}{{cl.names != nil, "n"}, {cl.consts != nil, "k"}, {cl.ic != nil, "c"}, {cl.reg != nil, "r"}} {
		if x.has {
			s += x.as
		}
	}
	return s
}

// A runtime makes a function's tables as the function first runs in it, and
// a template of each function it makes with none: loading a program makes
// nothing for the functions inside one that has not run.
func TestTablesMadeAtFirstRun(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	run := func(src string) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	run(`function outer(o) {
		return function mid() { return function inner() { return o.a } }
	}`)
	outer := globalObject(r, "outer").fn().closure
	if got := tablesOf(outer); got != "" {
		t.Fatalf("a function not called has tables %q, want none", got)
	}
	run(`var mid = outer({a: 1}), again = outer({a: 2})`)
	if got := tablesOf(outer); got != "kcr" && got != "nkcr" {
		t.Errorf("a function called has tables %q, want its constants, caches and code", got)
	}
	mid, again := globalObject(r, "mid").fn().closure, globalObject(r, "again").fn().closure
	if got := tablesOf(mid); got != "" {
		t.Errorf("a closure not called has tables %q, want none", got)
	}
	if mid.closureCode != again.closureCode {
		t.Fatal("two closures of a template share no tables")
	}
	v, err := r.Run(compileForTest(t, `mid()()`))
	if err != nil {
		t.Fatal(err)
	}
	if v != Float(1) {
		t.Errorf("mid()() = %v, want 1", v)
	}
	if got := tablesOf(again); got != tablesOf(mid) || got == "" {
		t.Errorf("a closure's template has tables %q once another of it ran, want its %q", got, tablesOf(mid))
	}
}

// A stop that comes due as a function first runs, while its tables are made
// or anywhere after, is met where it is for one that has run before: making
// them is no place of its own to stop at, and neither skips a check nor
// makes one. Armed k checks ahead, an abort and the memory limit stop the
// body at the same count of what it did, with the same error, and the
// runtime goes on: the function then runs whole.
func TestStopsAtAFunctionsFirstRun(t *testing.T) {
	t.Parallel()
	const src = `var did = 0;
		function f(o) {
			did++;
			const g = () => { did++; const h = (x) => { did += x.a; return did }; return h(o) - h(o) };
			const s = g() * g();
			did++;
			return s + (() => { did++; return o.b })()
		}`
	type result struct {
		err error
		did float64
	}
	for _, native := range []bool{true, false} {
		for _, kind := range []string{"abort", "memory"} {
			// stopped is what a call of f comes to with a check due k counts
			// from it, f having run before where ran is true.
			stopped := func(k int, ran bool) result {
				cfg := Config{MemoryLimit: 1 << 30}.withNative(native)
				r := newTestRuntime(t, cfg)
				defer r.Close()
				for _, s := range []string{src, `var o = {a: 1, b: 2}`} {
					if _, err := r.Run(compileForTest(t, s)); err != nil {
						t.Fatal(err)
					}
				}
				f, o := globalObject(r, "f"), globalObject(r, "o")
				if ran {
					if _, err := r.Call(Obj(f), Undefined, []Value{Obj(o)}); err != nil {
						t.Fatal(err)
					}
					if _, err := r.Run(compileForTest(t, `did = 0`)); err != nil {
						t.Fatal(err)
					}
				} else if got := tablesOf(f.fn().closure); got != "" {
					t.Fatalf("f has tables %q before its first run", got)
				}
				var res result
				call := r.newNativeFunc("call", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
					limit := r.meter.limit
					if kind == "abort" {
						done := make(chan struct{})
						close(done)
						r.abort = done
					} else {
						// Over the limit, and enough allocated for the next
						// check to measure it.
						r.meter.limit, r.meter.allocsAt = 1, 0
					}
					r.interruptCounter = k
					_, res.err = r.Call(Obj(f), Undefined, []Value{Obj(o)})
					r.abort, r.meter.limit = nil, limit
					return Undefined, res.err
				})
				if err := r.SetProp(Obj(r.global), r.atoms.intern("call"), Obj(call)); err != nil {
					t.Fatal(err)
				}
				_, err := r.Run(compileForTest(t, `call()`))
				if (err == nil) != (res.err == nil) {
					t.Fatalf("the run ended with %v, the call with %v", err, res.err)
				}
				res.did = globalNumber(r, "did")
				r.EndNestedStop()
				if v, err := r.Run(compileForTest(t, `did = 0; f(o); did`)); err != nil || v != Float(9) {
					t.Fatalf("%s at %d: f run again: %v, %v, want 9", kind, k, v, err)
				}
				return res
			}
			stops := 0
			for k := 1; k <= 24; k++ {
				first, again := stopped(k, false), stopped(k, true)
				if first != again {
					t.Errorf("native %v, %s %d checks ahead: f's first run came to %+v, a later one to %+v", native, kind, k, first, again)
				}
				if first.err != nil {
					stops++
				}
			}
			if stops == 0 {
				t.Errorf("native %v, %s: no check stopped f", native, kind)
			}
		}
	}
}

func globalNumber(r *Runtime, name string) float64 {
	return r.global.getOwn(r.atoms.intern(name)).value().Number()
}

// Code another runtime sharing the program compiled is known as a closure of
// its function is made, which is then given its way in (planCall) and its
// tables with it, before any call of it here.
func TestTablesOfAFunctionAnotherRuntimeRan(t *testing.T) {
	t.Parallel()
	fn := compileForTest(t, `function make() { return function (o) { return o.a } }
		var made = make(); if (globalThis.o) made(o)`)
	for i, want := range []string{"ncr", "ncr"} {
		r := newTestRuntime(t, Config{})
		defer r.Close()
		if i == 0 {
			if _, err := r.Run(compileForTest(t, `var o = {a: 1}`)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := r.Run(fn); err != nil {
			t.Fatal(err)
		}
		if got := tablesOf(globalObject(r, "made").fn().closure); got != want {
			t.Errorf("runtime %d: made has tables %q, want %q", i, got, want)
		}
	}
}
