package quickjs_test

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// TestRecoveredPanicUnderScript checks that a Go function the script
// called, which called into the runtime and recovered for itself the panic
// that call ended in, does not return to the script, which would go on in
// the frames the panic left: the script's caller ends with ErrInternal
// naming the first panic, and the runtime is closed. The function calls
// in by Value.Call and by Eval, and is called as a plain function, a
// getter and a setter, a built-in's callback (sort's and map's), from a
// constructor's body and from an async function after an await; with the
// JIT and without. The native cases have it called many times first, by
// functions the JIT has compiled by then, and recover a panic of the last
// call: the frames left are under native code's.
func TestRecoveredPanicUnderScript(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, src string
		// quiet is how many calls of hide end normally before the one
		// that recovers a panic.
		quiet int
	}{
		{name: "plain", src: `hide()`},
		{name: "getter", src: `var o = {}; Object.defineProperty(o, "g", { get: hide }); o.g`},
		{name: "setter", src: `var o = {}; Object.defineProperty(o, "s", { set: hide }); o.s = 1`},
		{name: "sort", src: `[3, 1, 2].sort(hide)`},
		{name: "map", src: `[1, 2].map(hide)`},
		{name: "constructor", src: `function C() { this.v = hide() } new C()`},
		{name: "async", src: `(async function () { await 0; hide() })()`},
		{"native", `function leaf(i) { return hide() + i }
			function run(n) { var s = 0; for (var i = 0; i < n; i++) s += leaf(i); return s }
			run(400)`, 399},
		{"native map", `function each(a) { return a.map(function (x) { return hide() + x }) }
			for (var i = 0; i < 200; i++) each([1, 2])`, 399},
	}
	for _, jit := range []bool{false, true} {
		for _, via := range []string{"Call", "Eval"} {
			for _, tc := range cases {
				t.Run(fmtName(jit, via, tc.name), func(t *testing.T) {
					t.Parallel()
					var opts []quickjs.Option
					if jit {
						opts = jitOnTheSpot
					}
					rt := quickjs.New(opts...)
					t.Cleanup(func() { rt.Close() })
					hostaccess.VM(rt).SetJITWarmUp(8, 8)
					rt.Set("boom", func() { panic(errors.New("boom under a Go function")) })
					inner, err := rt.Eval(`(function () { boom() })`)
					if err != nil {
						t.Fatal(err)
					}
					quiet := tc.quiet
					rt.Set("hide", func(r *quickjs.Runtime) int {
						if quiet > 0 {
							quiet--
							return 1
						}
						if st := hostaccess.VM(r).JITStats(); jit && tc.quiet > 0 && st.Budget != 0 && st.Entries == 0 {
							t.Errorf("no native code ran: %+v", st)
						}
						defer func() { recover() }()
						if via == "Call" {
							inner.Call()
						} else {
							r.Eval(`boom()`)
						}
						return 1
					})
					_, err = rt.Eval(tc.src + `; globalThis.out = "ran on"`)
					if err == nil {
						err = rt.RunJobs()
					}
					if !errors.Is(err, quickjs.ErrInternal) || !strings.Contains(err.Error(), "boom under a Go function") {
						t.Errorf("got %v; want ErrInternal naming the first panic", err)
					}
					if _, err := rt.Eval("1"); !errors.Is(err, quickjs.ErrClosed) {
						t.Errorf("the runtime after: %v; want ErrClosed", err)
					}
				})
			}
		}
	}
}

func fmtName(jit bool, via, name string) string {
	s := "interpreter"
	if jit {
		s = "jit"
	}
	return s + "/" + via + "/" + name
}

// panicsHere is the Go code that panics in TestUnwoundUnderEveryCall, whose
// name a host's recover looks for on the stack.
//
//go:noinline
func panicsHere() { panic(errSentinel) }

// TestUnwoundUnderEveryCall checks that however a call into the runtime
// that runs script ends abnormally -- a Go function's panic, a panic of
// the engine's own, a goroutine's exit (runtime.Goexit, as testing's
// FailNow does), which no recover sees -- the runtime is closed as the
// call ends, and its Context cancelled, whichever call it was, one with a
// boundary (ErrInternal) or none. Under a call with none, a panic reaches
// the host's recover with its own value, ==, on its own stack: the function
// that panicked is still on it. In the nested cases a Go function the
// script called makes the call and recovers the panic, which goes on from
// its return. With the JIT and without.
func TestUnwoundUnderEveryCall(t *testing.T) {
	t.Parallel()
	type env struct {
		rt *quickjs.Runtime
		// o's every property and conversion runs the code that ends, and
		// hit is a function that does.
		o, hit quickjs.Value
		ctx    context.Context
	}
	// async leaves a job that runs hit, and returns its promise.
	async := func(e env) quickjs.Value {
		fn, err := e.rt.Eval(`(async () => { await 0; hit() })`)
		if err != nil {
			panic(err)
		}
		p, err := fn.Call()
		if err != nil {
			panic(err)
		}
		return p
	}
	calls := []struct {
		name string
		do   func(e env) error
		// bounded says the call makes an error of a panic (ErrInternal).
		bounded bool
	}{
		{name: "Call", do: func(e env) error { _, err := e.hit.Call(); return err }},
		{name: "CallContext", do: func(e env) error { _, err := e.hit.CallContext(e.ctx); return err }},
		{name: "New", do: func(e env) error { _, err := e.hit.New(); return err }},
		{name: "Get", do: func(e env) error { _, err := e.o.Get("x"); return err }},
		{name: "Get of a proxy", do: func(e env) error {
			p, err := e.o.Get("proxy")
			if err != nil {
				return err
			}
			_, err = p.Get("x")
			return err
		}},
		{name: "Set", do: func(e env) error { return e.o.Set("x", 1) }},
		{name: "String", do: func(e env) error { _ = e.o.String(); return nil }},
		{name: "Float", do: func(e env) error { e.o.Float(); return nil }},
		{name: "Equal", do: func(e env) error {
			one, err := e.rt.Encode(1)
			if err != nil {
				return err
			}
			_, err = e.o.Equal(one)
			return err
		}},
		{name: "Decode", do: func(e env) error { var m map[string]any; return e.o.Decode(&m) }},
		{name: "Await", bounded: true, do: func(e env) error { _, err := async(e).Await(e.ctx); return err }},
		{name: "Await of a thenable", do: func(e env) error {
			th, err := e.o.Get("thenable")
			if err != nil {
				return err
			}
			_, err = th.Await(e.ctx)
			return err
		}},
		{name: "RunJobsContext", bounded: true, do: func(e env) error { async(e); return e.rt.RunJobsContext(e.ctx) }},
		{name: "RunJobs", bounded: true, do: func(e env) error { async(e); return e.rt.RunJobs() }},
		{name: "Eval", bounded: true, do: func(e env) error { _, err := e.rt.Eval("hit()"); return err }},
		{name: "EvalModule", bounded: true, do: func(e env) error { _, err := e.rt.EvalModule("m.mjs", "hit()"); return err }},
		{name: "RunProgram", bounded: true, do: func(e env) error {
			p, err := quickjs.Compile("p.js", "hit()")
			if err != nil {
				return err
			}
			_, err = e.rt.RunProgram(p)
			return err
		}},
		{name: "nested Call", do: func(e env) error {
			fn, err := e.rt.Encode(func() { defer func() { recover() }(); e.hit.Call() })
			if err != nil {
				return err
			}
			_, err = fn.Call()
			return err
		}},
		{name: "nested Get", do: func(e env) error {
			fn, err := e.rt.Encode(func() { defer func() { recover() }(); e.o.Get("x") })
			if err != nil {
				return err
			}
			_, err = fn.Call()
			return err
		}},
	}
	const returned, exited = "returned", "exited"
	for _, jit := range []bool{false, true} {
		for _, kind := range []string{"panic", "engine", "exit"} {
			for _, tc := range calls {
				t.Run(fmtName(jit, kind, tc.name), func(t *testing.T) {
					t.Parallel()
					var opts []quickjs.Option
					if jit {
						opts = jitOnTheSpot
					}
					rt := quickjs.New(opts...)
					t.Cleanup(func() { rt.Close() })
					rtCtx := rt.Context()
					rt.Set("panic", panicsHere)
					rt.Set("exit", func() { runtime.Goexit() })
					r := hostaccess.VM(rt)
					r.BeginUse()
					rt.Global().Set("engine", hostaccess.Wrap(rt, r.NewFunction("engine", 0,
						func(*vm.Runtime, vm.Value, []vm.Value) (vm.Value, error) { panicsHere(); return vm.Undefined, nil })))
					r.EndUse()
					o, err := rt.Eval(`function hit() { ` + kind + `() }
						({ get x() { hit() }, set x(v) { hit() }, toString() { hit() }, valueOf() { hit() },
							proxy: new Proxy({}, { get() { hit() } }), thenable: { get then() { hit() } } })`)
					if err != nil {
						t.Fatal(err)
					}
					hit, err := rt.Get("hit")
					if err != nil {
						t.Fatal(err)
					}
					var end any = exited
					var stack string
					var callErr error
					done := make(chan struct{})
					go func() {
						defer close(done)
						defer func() {
							if p := recover(); p != nil {
								end, stack = p, string(debug.Stack())
							}
						}()
						callErr = tc.do(env{rt, o, hit, t.Context()})
						end = returned
					}()
					<-done
					switch {
					case kind == "exit":
						if end != exited {
							t.Errorf("the goroutine's exit ended as %v, %v", end, callErr)
						}
					case tc.bounded:
						if end != returned || !errors.Is(callErr, quickjs.ErrInternal) || !strings.Contains(callErr.Error(), errSentinel.Error()) ||
							!strings.Contains(callErr.Error(), "panicsHere") {
							t.Errorf("ended as %v, %v; want ErrInternal naming the panic and its stack", end, callErr)
						}
					default:
						if end != errSentinel {
							t.Errorf("ended as %#v, %v; want the sentinel itself", end, callErr)
						} else if !strings.HasPrefix(tc.name, "nested") && !strings.Contains(stack, "panicsHere") {
							t.Errorf("the function that panicked is not on the stack the host recovers on:\n%s", stack)
						}
					}
					if _, err := rt.Eval("1"); !errors.Is(err, quickjs.ErrClosed) {
						t.Errorf("the runtime after: %v; want ErrClosed", err)
					}
					if rtCtx.Err() == nil {
						t.Error("the runtime's Context is not cancelled")
					}
				})
			}
		}
	}
}

// errSentinel is what the Go functions of the tests below panic with,
// which a host recovering the panic compares.
var errSentinel = errors.New("the host's own panic")

// recoverCall calls fn as a host does with no boundary above (Value.Call),
// recovering what it panics with.
func recoverCall(fn quickjs.Value) (p any) {
	defer func() { p = recover() }()
	fn.Call()
	return nil
}

// TestPanicGoesOnWithItsValue checks that a Go function's panic under a
// call with no boundary (Value.Call) reaches the host's recover as it was
// panicked -- the same value, ==, not one of the engine's -- when the
// function is called directly, through sort's callback, and through a
// Go function that calls back in by Eval; and that the runtime is closed
// then, whatever the host does next: Eval, Value.Get and Value.Call
// return ErrClosed, and String and Float run none of its script.
func TestPanicGoesOnWithItsValue(t *testing.T) {
	t.Parallel()
	for _, jit := range []bool{false, true} {
		for _, tc := range []struct{ name, src string }{
			{"direct", `(function () { boom() })`},
			{"sort", `(function () { [2, 1, 3].sort(function (a, b) { boom(); return a - b }) })`},
			{"eval", `(function () { evalBoom() })`},
		} {
			t.Run(fmtName(jit, "Call", tc.name), func(t *testing.T) {
				t.Parallel()
				var opts []quickjs.Option
				if jit {
					opts = append(opts, quickjs.WithJIT())
				}
				rt := quickjs.New(opts...)
				t.Cleanup(func() { rt.Close() })
				ran := 0
				rt.Set("boom", func() { panic(errSentinel) })
				rt.Set("evalBoom", func(r *quickjs.Runtime) { r.Eval(`boom()`) })
				rt.Set("count", func() string { ran++; return "ran" })
				obj, err := rt.Eval(`({ toString() { return count() }, valueOf() { count(); return 5 }, get g() { return count() } })`)
				if err != nil {
					t.Fatal(err)
				}
				fn, err := rt.Eval(tc.src)
				if err != nil {
					t.Fatal(err)
				}
				if p := recoverCall(fn); p != errSentinel {
					t.Errorf("recovered %#v; want the sentinel itself", p)
				}
				if _, err := rt.Eval("1"); !errors.Is(err, quickjs.ErrClosed) {
					t.Errorf("Eval after: %v; want ErrClosed", err)
				}
				if _, err := obj.Get("g"); !errors.Is(err, quickjs.ErrClosed) {
					t.Errorf("Value.Get after: %v; want ErrClosed", err)
				}
				if _, err := fn.Call(); !errors.Is(err, quickjs.ErrClosed) {
					t.Errorf("Value.Call after: %v; want ErrClosed", err)
				}
				if s, f := obj.String(), obj.Float(); s != "<object>" || f == f || ran != 0 {
					t.Errorf("String and Float after: %q, %v, script ran %d times; want the placeholder, NaN and none", s, f, ran)
				}
			})
		}
	}
}

// TestPanickedErrorKeepsItsText checks the text of a script's exception a Go
// function panics with, its call's *Error, once the panic has closed the
// runtime, which runs nothing to make it, and after Close: the error's name
// and message, its own or its class's, and its stack, in a host's recover
// and in ErrInternal's text; and that nothing of the script's runs for one
// whose name or message is a getter, or that is no error object.
func TestPanickedErrorKeepsItsText(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ throw, want string }{
		{`new TypeError("mine")`, "TypeError: mine"},
		{`new Error`, "Error"},
		{`new (class Mine extends RangeError { constructor() { super("sub"); this.name = "Mine" } })`, "Mine: sub"},
		{`Object.assign(new Error("m"), { name: "" })`, "m"},
		{`Object.assign(new Error("m"), { name: 7 })`, "7: m"},
		{`Object.assign(new Error("m"), { toString() { ran(); return "script's" } })`, "Error: m"},
		{`Object.defineProperty(new Error, "message", { get() { ran(); return "got" } })`, "<object>"},
		{`Object.assign(new Error, { message: { toString() { ran(); return "made" } } })`, "<object>"},
		{`({ toString() { ran(); return "an object's" } })`, "<object>"},
		{`"a string"`, "a string"},
	} {
		t.Run(tc.throw, func(t *testing.T) {
			t.Parallel()
			rt := quickjs.New()
			t.Cleanup(func() { rt.Close() })
			armed, runs := false, 0
			rt.Set("ran", func() {
				if armed {
					runs++
				}
			})
			rt.Set("boom", func(r *quickjs.Runtime) {
				_, err := r.Eval(`throw ` + tc.throw)
				armed = true
				panic(err)
			})
			fn, err := rt.Eval(`(function () { boom() })`)
			if err != nil {
				t.Fatal(err)
			}
			p, ok := recoverCall(fn).(*quickjs.Error)
			if !ok {
				t.Fatalf("recovered %#v; want the *Error", p)
			}
			for _, when := range []string{"recovered", "closed"} {
				if got := p.Error(); got != tc.want {
					t.Errorf("%s: %q; want %q", when, got, tc.want)
				}
				if strings.HasPrefix(tc.throw, "new TypeError") && !strings.HasPrefix(p.Stack(), tc.want) && !strings.Contains(p.Stack(), " at ") {
					t.Errorf("%s: stack %q", when, p.Stack())
				}
				rt.Close()
			}
			if runs != 0 {
				t.Errorf("the text ran %d functions of the script's", runs)
			}
		})
	}
	// ErrInternal's text, made after the runtime was closed.
	rt := quickjs.New()
	defer rt.Close()
	rt.Set("boom", func(r *quickjs.Runtime) {
		_, err := r.Eval(`throw new TypeError("mine")`)
		panic(err)
	})
	if _, err := rt.Eval(`boom()`); !errors.Is(err, quickjs.ErrInternal) || !strings.Contains(err.Error(), "internal error: TypeError: mine\n") {
		t.Errorf("Eval: %v; want ErrInternal naming the exception", err)
	}
}

// TestPanicOfTheClock checks that collections are not left held off when the
// host's clock or random source panics. Each is called with them held off,
// and nothing beside that call lets them go on: the end of the entry into the
// runtime that the panic leaves does. The function panics under a script the
// host started, and under one that a Go function runs, which recovers the
// panic and returns. Either way the script's caller ends with ErrInternal
// naming the panic, and the runtime is closed.
func TestPanicOfTheClock(t *testing.T) {
	t.Parallel()
	for _, jit := range []bool{false, true} {
		for _, of := range []struct {
			name, src string
			set       func(rt *quickjs.Runtime, f func())
		}{
			{"clock", `Date.now()`, func(rt *quickjs.Runtime, f func()) { rt.SetClock(func() time.Time { f(); return time.Time{} }) }},
			{"clock, for a Date", `new Date().getTime()`, func(rt *quickjs.Runtime, f func()) { rt.SetClock(func() time.Time { f(); return time.Time{} }) }},
			{"random source", `Math.random()`, func(rt *quickjs.Runtime, f func()) { rt.SetRandomSource(sourceFunc(func() uint64 { f(); return 1 })) }},
		} {
			for _, nested := range []bool{false, true} {
				t.Run(fmtName(jit, of.name, fmt.Sprintf("nested %v", nested)), func(t *testing.T) {
					t.Parallel()
					var opts []quickjs.Option
					if jit {
						opts = jitOnTheSpot
					}
					rt := quickjs.New(opts...)
					t.Cleanup(func() { rt.Close() })
					h := apitest.Heap(rt)
					panics, heldThere, heldAfter := false, 0, -1
					of.set(rt, func() {
						if panics {
							heldThere = h.NoGC()
							panicsHere()
						}
					})
					if _, err := rt.Eval(`function ask() { return ` + of.src + ` } for (let i = 0; i < 300; i++) ask()`); err != nil {
						t.Fatal(err)
					}
					if n := h.NoGC(); n != 0 {
						t.Fatalf("collections are held off %d times before", n)
					}
					src := `ask()`
					if nested {
						src = `hide()`
						rt.Set("hide", func(r *quickjs.Runtime) {
							ask, err := r.Get("ask")
							if err != nil {
								t.Error(err)
							}
							panics = true
							if p := recoverCall(ask); p != errSentinel {
								t.Errorf("the Go function recovers %v, want the sentinel", p)
							}
							heldAfter = h.NoGC()
						})
					}
					panics = !nested
					_, err := rt.Eval(src)
					if !errors.Is(err, quickjs.ErrInternal) || !strings.Contains(err.Error(), errSentinel.Error()) {
						t.Errorf("the script ends with %v, want ErrInternal naming the panic", err)
					}
					if heldThere != 1 {
						t.Errorf("collections are held off %d times under the host's function, want once", heldThere)
					}
					if n := h.NoGC(); n != 0 || nested && heldAfter != 0 {
						t.Errorf("collections are held off %d times after the panic, %d as it was recovered", n, heldAfter)
					}
					if _, err := rt.Eval("1"); !errors.Is(err, quickjs.ErrClosed) {
						t.Errorf("the runtime after: %v; want ErrClosed", err)
					}
				})
			}
		}
	}
}

// sourceFunc is a random source of one function.
type sourceFunc func() uint64

func (f sourceFunc) Uint64() uint64 { return f() }
