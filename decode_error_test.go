package quickjs_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// decodeThrows are values whose decoding into a decodeDst or a float64 throws,
// and the text of the error, which is Decode's own and names the place.
var decodeThrows = []struct {
	name, thrown string // what is thrown
	text         string // of the exception alone
}{
	{"error", `new RangeError("no " + "n".repeat(3))`, "RangeError: no nnn"},
	{"named", `Object.assign(new Error("m"), { name: "Mine" })`, "Mine: m"},
	{"string", `"bo" + "om".repeat(2)`, "Uncaught boomom"},
	{"object", `({ code: 7, toString() { return "mine" } })`, "Uncaught object"},
	{"message", `({ message: "plain" })`, "Error: plain"},
	{"number", `42`, "Uncaught number"},
}

type decodeDst struct{ A []any }

// decodeError is what Decode gives where the value's code throws what thrown
// makes: at the value itself, or in a getter with two places before it.
func decodeError(t *testing.T, r *quickjs.Runtime, thrown string, deep bool) error {
	t.Helper()
	var err error
	if deep {
		var dst decodeDst
		err = mustEval(t, r, `({ A: [0, { get b() { throw `+thrown+` } }] })`).Decode(&dst)
	} else {
		var dst float64
		err = mustEval(t, r, `({ valueOf() { throw `+thrown+` } })`).Decode(&dst)
	}
	if err == nil {
		t.Fatal("no error")
	}
	return err
}

// TestDecodeErrorText: the text of what Decode returns is the exception's, with
// the places before it, and stays so when the runtime is closed.
func TestDecodeErrorText(t *testing.T) {
	t.Parallel()
	for _, c := range decodeThrows {
		r := quickjs.New()
		top, deep := decodeError(t, r, c.thrown, false), decodeError(t, r, c.thrown, true)
		for range 2 {
			if got := top.Error(); got != c.text {
				t.Errorf("%s: %q, want %q", c.name, got, c.text)
			}
			if got, want := deep.Error(), "field A: index 1: "+c.text; got != want {
				t.Errorf("%s in a field: %q, want %q", c.name, got, want)
			}
			r.Close()
		}
	}
}

// TestDecodeErrorIsHeld: what a getter or a conversion threw is the host's for as
// long as it keeps the error Decode gave it, and no longer.
func TestDecodeErrorIsHeld(t *testing.T) {
	// Serial: collects Go's memory.
	for _, deep := range []bool{false, true} {
		r := newStressed(t)
		roots := func() int {
			goCollects()
			mustEval(t, r, "churn()")
			return int(apitest.Heap(r).HostRootsLiveCount())
		}
		before := roots()
		func() {
			err := decodeError(t, r, `Object.assign(new RangeError("no"), { more: { code: "c" + 7 } })`, deep)
			mustEval(t, r, "churn(); gogc(); churn()")
			var js *quickjs.Error
			if !errors.As(err, &js) {
				t.Fatalf("deep %t: no *Error in %T", deep, err)
			}
			more, moreErr := js.Value().Get("more")
			if moreErr != nil {
				t.Fatal(moreErr)
			}
			if code, codeErr := more.Get("code"); codeErr != nil || code.String() != "c7" {
				t.Errorf("deep %t: more.code is %v, %v", deep, code, codeErr)
			}
			if got := js.Error(); got != "RangeError: no" {
				t.Errorf("deep %t: the *Error is %q", deep, got)
			}
		}()
		if after := roots(); after != before {
			t.Errorf("deep %t: %d roots with the error dropped, %d before", deep, after, before)
		}
	}
}

// TestDecodeErrorFindsTheHosts: a Go error a host's function gave the script on the way
// is found in what Decode returns.
func TestDecodeErrorFindsTheHosts(t *testing.T) {
	t.Parallel()
	r := newStressed(t)
	mine := errors.New("mine")
	if err := r.Set("fail", func() error { return fmt.Errorf("sent on: %w", mine) }); err != nil {
		t.Fatal(err)
	}
	for _, deep := range []bool{false, true} {
		err := decodeError(t, r, `(() => { try { fail() } catch (e) { return e } })()`, deep)
		var js *quickjs.Error
		if !errors.Is(err, mine) || !errors.As(err, &js) {
			t.Errorf("deep %t: %v: Is the host's %t, As an *Error %t", deep, err, errors.Is(err, mine), errors.As(err, &js))
		}
	}
}

// errorDoors are the ways a Go error becomes an exception of r's: each gives the script
// err and returns what it caught, called what in it.
var errorDoors = map[string]func(t *testing.T, r *quickjs.Runtime, err error){
	"function": func(t *testing.T, r *quickjs.Runtime, err error) {
		if e := r.Set("fail", func() error { return err }); e != nil {
			t.Fatal(e)
		}
		mustEval(t, r, `try { fail() } catch (e) { globalThis.what = e }`)
	},
	"promise": func(t *testing.T, r *quickjs.Runtime, err error) {
		p := r.NewPromise()
		if e := r.Set("p", p.Value()); e != nil {
			t.Fatal(e)
		}
		mustEval(t, r, `p.catch(e => { globalThis.what = e })`)
		p.RejectError(err)
		if e := r.RunJobs(); e != nil {
			t.Fatal(e)
		}
	},
	"module": func(t *testing.T, r *quickjs.Runtime, err error) {
		r.SetModuleLoader(func(name, _ string) (string, string, error) { return "", name, nil })
		if e := r.DefineSyntheticModule("fails", nil, func() (map[string]any, error) { return nil, err }); e != nil {
			t.Fatal(e)
		}
		mustEval(t, r, `import("fails").catch(e => { globalThis.what = e })`)
	},
	"loader": func(t *testing.T, r *quickjs.Runtime, err error) {
		r.SetModuleLoader(func(string, string) (string, string, error) { return "", "", err })
		mustEval(t, r, `import("absent").catch(e => { globalThis.what = e })`)
	},
	"work": func(t *testing.T, r *quickjs.Runtime, err error) {
		if e := r.Set("p", r.Go(func(context.Context) (any, error) { return nil, err })); e != nil {
			t.Fatal(e)
		}
		if _, e := mustEval(t, r, `p.catch(e => { globalThis.what = e })`).Await(context.Background()); e != nil {
			t.Fatal(e)
		}
	},
}

// thrownForDoors is what the errors given back are made of: an object with another in it,
// and an array for its realm to know its own by.
const thrownForDoors = `Object.assign(new RangeError("no"), { more: { code: "c" + 7 }, list: [1] })`

// TestErrorOfAnEarlierCall gives a script an error the host had from an earlier call, of
// Decode's and of Call's, collections later: it is the value thrown then.
func TestErrorOfAnEarlierCall(t *testing.T) {
	t.Parallel()
	for door, give := range errorDoors {
		for from, get := range errorSources {
			t.Run(door+"/"+from, func(t *testing.T) {
				t.Parallel()
				r := newStressed(t)
				err := get(t, r)
				mustEval(t, r, "churn(50)")
				give(t, r, fmt.Errorf("sent on: %w", err))
				mustEval(t, r, "churn(50)")
				if got := mustEval(t, r, `[what instanceof RangeError, what.message, what.more?.code, what.list instanceof Array].join()`).String(); got != "true,no,c7,true" {
					t.Errorf("the script caught %s", got)
				}
			})
		}
	}
}

// errorSources are the ways to such an error.
var errorSources = map[string]func(t *testing.T, r *quickjs.Runtime) error{
	"decode":       func(t *testing.T, r *quickjs.Runtime) error { return decodeError(t, r, thrownForDoors, false) },
	"decode field": func(t *testing.T, r *quickjs.Runtime) error { return decodeError(t, r, thrownForDoors, true) },
	"call": func(t *testing.T, r *quickjs.Runtime) error {
		_, err := mustEval(t, r, `(() => { throw `+thrownForDoors+` })`).Call()
		return err
	},
}

// TestErrorOfAnotherRuntime gives a script an error of another runtime's, which runs or
// is closed: an Error of its own with the message, and nothing of the other's.
func TestErrorOfAnotherRuntime(t *testing.T) {
	t.Parallel()
	for door, give := range errorDoors {
		for from, get := range errorSources {
			for _, closed := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/closed=%t", door, from, closed), func(t *testing.T) {
					t.Parallel()
					other, r := newStressed(t), newStressed(t)
					err := get(t, other)
					if closed {
						other.Close()
					}
					give(t, r, err)
					mustEval(t, r, "churn(50)")
					if got := mustEval(t, r, `[Object.getPrototypeOf(what) === Error.prototype, what.message, Object.getOwnPropertyNames(what).sort()].join()`).String(); got != "true,RangeError: no,message" {
						t.Errorf("the script caught %s", got)
					}
					if !closed {
						mustEval(t, other, "churn(50)")
					}
					var js *quickjs.Error
					if !errors.As(err, &js) || js.Error() != "RangeError: no" {
						t.Errorf("the host's error is %v now", err)
					}
				})
			}
		}
	}
}

// throwing are the exported methods that return what the script threw, as
// TestErrorsOfEveryMethodAreHeld finds them.
var throwing = []string{
	"Realm.Eval", "Realm.EvalFileContext", "Realm.RunProgram", "Realm.RunProgramContext",
	"Runtime.DetachArrayBuffer", "Runtime.Eval", "Runtime.EvalContext", "Runtime.EvalFile",
	"Runtime.EvalFileContext", "Runtime.EvalModule", "Runtime.EvalModuleContext", "Runtime.Get",
	"Runtime.RequireModule", "Runtime.RunProgram", "Runtime.RunProgramContext", "Runtime.Serialize",
	"Runtime.Throw", "Runtime.ThrowError", "Runtime.ThrowEvalError", "Runtime.ThrowRangeError",
	"Runtime.ThrowReferenceError", "Runtime.ThrowSyntaxError", "Runtime.ThrowTypeError",
	"Runtime.ThrowURIError", "Runtime.Try", "Value.AppendString", "Value.Await", "Value.Call", "Value.CallContext",
	"Value.CallWithThis", "Value.CallWithThisContext", "Value.Decode", "Value.Equal", "Value.Get",
	"Value.Index", "Value.New", "Value.Set",
}

// TestErrorsOfEveryMethodAreHeld calls every exported method with values each use of
// which throws, in a runtime that collects at every safepoint and overwrites what is
// dead: an exception in what one returns is an *Error, which holds the value thrown,
// and never the engine's own, which holds nothing.
func TestErrorsOfEveryMethodAreHeld(t *testing.T) {
	// Serial: its end is what tells it that it has all its subtests found.
	probe := newEntryHost(t, 0, panics)
	types := probe.receivers(t)
	probe.rt.Close()
	var mu sync.Mutex
	found := map[string]bool{}
	t.Run("methods", func(t *testing.T) {
		// Serial: as above.
		for typ, rv := range types {
			for i := range rv.NumMethod() {
				name := typ + "." + rv.Type().Method(i).Name
				if notCalled[name] != "" {
					continue
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					for v := range hostiles {
						if errorsAreHeld(t, name, typ, i, v) {
							mu.Lock()
							found[name] = true
							mu.Unlock()
						}
					}
				})
			}
		}
	})
	if got := slices.Sorted(maps.Keys(found)); !slices.Equal(got, throwing) {
		t.Errorf("the methods that returned an exception are %q", got)
	}
}

// errorsAreHeld makes the calls of method i of type typ for hostile value v, and reports
// whether one returned an exception.
func errorsAreHeld(t *testing.T, name, typ string, i, v int) (threw bool) {
	h := newEntryHost(t, v, panics)
	defer h.rt.Close()
	h.armed = false
	apitest.Heap(h.rt).SetChecks(heap.Checks{Stress: heap.StressMajor, Poison: true})
	mustEval(t, h.rt, `boom = () => { throw { more: { code: "c" + 7 }, toString() { return "mine" } } }
		function churn() { let a; for (let i = 0; i < 9; i++) a = [{ i }, "s" + i]; return a.length }`)
	for k, call := range h.calls(t, name, h.receivers(t)[typ].Method(i)) {
		for _, out := range call() {
			err, ok := out.Interface().(error)
			if !ok || err == nil {
				continue
			}
			var raw *vm.Thrown
			if errors.As(err, &raw) {
				t.Errorf("value %d, call %d: an error with the engine's own exception, which nothing holds", v, k)
				continue
			}
			var js *quickjs.Error
			if !errors.As(err, &js) || h.rt.Context().Err() != nil {
				continue
			}
			threw = true
			mustEval(t, h.rt, "churn()")
			more, moreErr := js.Value().Get("more")
			if moreErr != nil || !more.IsObject() {
				continue // an error of the engine's
			}
			if code, codeErr := more.Get("code"); codeErr != nil || code.String() != "c7" {
				t.Errorf("value %d, call %d: more.code is %v, %v", v, k, code, codeErr)
			}
		}
	}
	return threw
}
