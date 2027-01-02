package quickjs_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
)

// The exported calls that may run script are the runtime's entries: a panic
// or a goroutine's exit that leaves one closes the runtime (ErrClosed). The
// tests below find the entries by calling every exported method with values
// whose every use runs script, so that a new method is held to it too.

// runScript are the methods whose call may run script. TestEveryEntry finds
// them by calling, and fails where the list is not what it found.
var runScript = []string{
	"Error.Error", "Error.Stack",
	"Promise.Resolve",
	"Realm.Eval", "Realm.EvalFileContext", "Realm.RunProgram", "Realm.RunProgramContext",
	"Runtime.Eval", "Runtime.EvalContext", "Runtime.EvalFile", "Runtime.EvalFileContext",
	"Runtime.EvalModule", "Runtime.EvalModuleContext", "Runtime.Get", "Runtime.RequireModule",
	"Runtime.RunJobs", "Runtime.RunJobsContext", "Runtime.RunProgram", "Runtime.RunProgramContext",
	"Runtime.Serialize",
	"Runtime.ThrowError", "Runtime.ThrowEvalError", "Runtime.ThrowRangeError", "Runtime.ThrowReferenceError",
	"Runtime.ThrowSyntaxError", "Runtime.ThrowTypeError", "Runtime.ThrowURIError", "Runtime.Try",
	"Value.AppendString", "Value.Await", "Value.Call", "Value.CallContext", "Value.CallWithThis", "Value.CallWithThisContext",
	"Value.Decode", "Value.Equal", "Value.Float", "Value.Get", "Value.Index", "Value.Int", "Value.Keys",
	"Value.Len", "Value.New", "Value.Set", "Value.String",
}

// notCalled are the methods and functions TestEveryEntry does not call, and
// why none of them can run script.
var notCalled = map[string]string{
	"AsyncWork.Complete": "hands a function to the runtime's jobs, which RunJobs runs",
	"AsyncWork.Post":     "hands a function to the runtime's jobs, which RunJobs runs",
	"Runtime.Close":      "ends the runtime",
	"Runtime.Go":         "runs its function on another goroutine, and settles the promise as a job",
	// Generic: no reflection sees it, nor the method a newer Go adds
	// (buffers_go127_test.go).
	"NewTypedArray": "makes a view of Go memory",

	"CommonJSExports": "reads source",
	"Compile":         "compiles only",
	"New":             "makes the runtime",
	"ReadSourceMap":   "reads a file",

	"WithDebugger": "an option", "WithGCYield": "an option", "WithHeapProfileRate": "an option", "WithJIT": "an option",
	"WithJITBackground": "an option", "WithJITBaseline": "an option", "WithJITMemoryLimit": "an option",
	"WithLocale": "an option", "WithMaxCallDepth": "an option", "WithMemoryLimit": "an option",
	"WithModuleFetchLimit": "an option", "WithNodeQuirks": "an option", "WithOffset": "an option",
	"WithRandomSeed": "an option", "WithSandbox": "an option", "WithSourceMaps": "an option",
	"WithStackSize": "an option", "WithStrict": "an option", "WithoutCodeGeneration": "an option",
	"WithoutDebugger": "an option",
}

// hostileJS makes the values every use of which calls boom: a proxy, an
// object of getters and conversions, a function.
const hostileJS = `(function () {
	const traps = {}
	for (const k of ["get", "set", "has", "deleteProperty", "ownKeys", "getOwnPropertyDescriptor", "defineProperty",
		"getPrototypeOf", "setPrototypeOf", "isExtensible", "preventExtensions", "apply", "construct"])
		traps[k] = function () { boom() }
	const object = {
		get a() { boom() }, set a(v) { boom() }, get 0() { boom() }, get length() { boom() },
		get then() { boom() }, get stack() { boom() }, toString() { boom() }, valueOf() { boom() },
	}
	const f = function () { boom() }
	Object.defineProperty(globalThis, "a", { get() { boom() }, configurable: true })
	return [new Proxy(f, traps), object, f, [object]]
})()`

const hostiles = 4

// hostedJS makes the same values, with boom itself, a function of the host's, for each
// function of a script's: what uses one calls the host with no script between.
const hostedJS = `(function () {
	const traps = {}
	for (const k of ["get", "set", "has", "deleteProperty", "ownKeys", "getOwnPropertyDescriptor", "defineProperty",
		"getPrototypeOf", "setPrototypeOf", "isExtensible", "preventExtensions", "apply", "construct"])
		traps[k] = boom
	const object = { toString: boom, valueOf: boom }
	for (const k of ["a", "0", "length", "then", "stack"])
		Object.defineProperty(object, k, { get: boom, set: boom, enumerable: true })
	Object.defineProperty(globalThis, "a", { get: boom, configurable: true })
	return [new Proxy(boom, traps), object, boom, [object]]
})()`

// ending is how a call from script to Go ends: errSentinel panicked, or the
// goroutine's exit, or neither.
type ending int

const (
	panics ending = iota
	exits
	returns // it does not end so, but returns
)

func (e ending) String() string { return [...]string{"panic", "exit", "return"}[e] }

func (e ending) end() {
	switch e {
	case exits:
		runtime.Goexit()
	case panics:
		panic(errSentinel)
	}
}

// entryHost is a runtime whose hostile value i is v.
type entryHost struct {
	rt   *quickjs.Runtime
	v    quickjs.Value
	re   *quickjs.Realm
	boom int // how often boom, or a callback, ran once armed
	// armed has boom, or a callback, end as the test asks.
	armed   bool
	modules int // how many it has been given (calls)
}

func newEntryHost(t *testing.T, i int, end ending) *entryHost {
	return newHostOf(t, hostileJS, i, end)
}

func newHostOf(t *testing.T, values string, i int, end ending) *entryHost {
	h := &entryHost{rt: quickjs.New(quickjs.WithJIT())}
	must := func(err error) {
		if err != nil {
			t.Helper()
			t.Fatal(err)
		}
	}
	must(h.rt.Set("boom", func() {
		if h.armed {
			h.boom++
			end.end()
		}
	}))
	h.rt.SetModuleLoader(func(specifier, referrer string) (string, string, error) {
		return "export let e = 1; a", specifier, nil
	})
	all, err := h.rt.Eval(values)
	must(err)
	h.v, err = all.Index(i)
	must(err)
	h.re, err = h.rt.NewRealm(quickjs.WithSandbox(h.v))
	must(err)
	h.armed = true
	return h
}

// receivers are the values of each exported type with methods, by the
// type's name.
func (h *entryHost) receivers(t *testing.T) map[string]reflect.Value {
	thrower, err := h.rt.Eval("(function (v) { throw v })")
	if err != nil {
		t.Fatal(err)
	}
	_, err = thrower.Call(h.v)
	var thrown *quickjs.Error
	if !errors.As(err, &thrown) {
		t.Fatalf("a thrown value is %v", err)
	}
	scope := h.rt.NewScope()
	scope.Value(h.v)            // by its own root
	scope.Value(thrown.Value()) // and one in a place of the scope's
	return map[string]reflect.Value{
		"AsyncWork":      reflect.ValueOf(h.rt.StartAsyncWork()),
		"DataCloneError": reflect.ValueOf(&quickjs.DataCloneError{}),
		"Error":          reflect.ValueOf(thrown),
		"Kind":           reflect.ValueOf(quickjs.KindNull),
		"Promise":        reflect.ValueOf(h.rt.NewPromise()),
		"Realm":          reflect.ValueOf(h.re),
		"Runtime":        reflect.ValueOf(h.rt),
		"Scope":          reflect.ValueOf(scope),
		"Serialized":     reflect.ValueOf(h.arg(t, reflect.TypeFor[*quickjs.Serialized]()).Interface()),
		"SyntaxError":    reflect.ValueOf(&quickjs.SyntaxError{}),
		"Value":          reflect.ValueOf(h.v),
	}
}

// arg is an argument of type typ, hostile where the type can be. It fails
// for a type it has none of: a new method's, which needs one here.
func (h *entryHost) arg(t *testing.T, typ reflect.Type) reflect.Value {
	switch typ {
	case reflect.TypeFor[any]():
		return reflect.ValueOf(&h.v).Elem().Convert(typ)
	case reflect.TypeFor[quickjs.Value]():
		return reflect.ValueOf(h.v)
	case reflect.TypeFor[context.Context]():
		return reflect.ValueOf(t.Context())
	case reflect.TypeFor[io.Writer]():
		return reflect.ValueOf(io.Discard)
	case reflect.TypeFor[error]():
		return reflect.ValueOf(errors.New("an error"))
	case reflect.TypeFor[rand.Source]():
		return reflect.ValueOf(rand.NewPCG(1, 2))
	case reflect.TypeFor[*time.Location]():
		return reflect.ValueOf(time.UTC)
	case reflect.TypeFor[*quickjs.Program]():
		p, err := quickjs.Compile("p", "a")
		if err != nil {
			t.Fatal(err)
		}
		return reflect.ValueOf(p)
	case reflect.TypeFor[*quickjs.CloneOptions](), reflect.TypeFor[*quickjs.CloneCodec]():
		return reflect.Zero(typ)
	case reflect.TypeFor[*quickjs.Serialized]():
		s, err := h.rt.Serialize(h.rt.NewObject(), nil)
		if err != nil {
			t.Fatal(err)
		}
		return reflect.ValueOf(s)
	}
	switch typ.Kind() {
	case reflect.String:
		return reflect.ValueOf("a").Convert(typ)
	case reflect.Bool, reflect.Int, reflect.Int64, reflect.Uint8:
		return reflect.Zero(typ)
	case reflect.Chan:
		return reflect.MakeChan(reflect.ChanOf(reflect.BothDir, typ.Elem()), 0).Convert(typ)
	case reflect.Func:
		return reflect.MakeFunc(typ, func([]reflect.Value) []reflect.Value {
			out := make([]reflect.Value, typ.NumOut())
			for i := range out {
				out[i] = reflect.Zero(typ.Out(i))
			}
			return out
		})
	case reflect.Slice:
		s := reflect.MakeSlice(typ, 1, 1)
		s.Index(0).Set(h.arg(t, typ.Elem()))
		return s
	case reflect.Map:
		m := reflect.MakeMap(typ)
		m.SetMapIndex(h.arg(t, typ.Key()), h.arg(t, typ.Elem()))
		return m
	}
	t.Fatalf("no argument of type %v", typ)
	panic("unreachable")
}

// calls are the calls of the method name to make: one of generated
// arguments, but for the methods whose script those would not reach.
func (h *entryHost) calls(t *testing.T, name string, m reflect.Value) []func() []reflect.Value {
	typ := m.Type()
	call := func(args ...reflect.Value) func() []reflect.Value {
		return func() []reflect.Value { return m.Call(args) }
	}
	switch name {
	case "Value.Decode":
		var out []func() []reflect.Value
		for _, dst := range []any{new(any), new(string), new(int), new(uint8), new(float64), new([]any),
			new(map[string]any), new(struct{ A any }), new(quickjs.Value)} {
			out = append(out, call(reflect.ValueOf(dst)))
		}
		return out
	case "Value.Equal":
		one, err := h.rt.Eval("1")
		if err != nil {
			t.Fatal(err)
		}
		return []func() []reflect.Value{call(reflect.ValueOf(one))}
	case "Value.Keys":
		// A module imported deferred runs as its names are asked for.
		h.modules++
		if _, err := h.rt.EvalModule(fmt.Sprint("m", h.modules), fmt.Sprintf(`import defer * as ns from "dep%d"; globalThis.ns = ns`, h.modules)); err != nil {
			t.Fatal(err)
		}
		ns, err := h.rt.Get("ns")
		if err != nil {
			t.Fatal(err)
		}
		return []func() []reflect.Value{func() []reflect.Value {
			ns.Keys()
			return nil
		}}
	case "Runtime.Try":
		return []func() []reflect.Value{call(reflect.ValueOf(func() error {
			_, err := h.v.Call()
			return err
		}))}
	case "Runtime.RunJobs", "Runtime.RunJobsContext":
		h.rt.EnqueueJob(func() { h.v.Call() })
	}
	var args []reflect.Value
	for i := range typ.NumIn() {
		in := typ.In(i)
		if typ.IsVariadic() && i == typ.NumIn()-1 {
			if in.Elem() == reflect.TypeFor[any]() {
				args = append(args, h.arg(t, in.Elem()))
			}
			break
		}
		args = append(args, h.arg(t, in))
	}
	return []func() []reflect.Value{call(args...)}
}

// noEntry are the uses of the methods of runScript that are no entry, though
// others of the same method are, and why: nothing of the script's or the
// host's runs under them.
var noEntry = []struct {
	name, why string
	value     string
	use       func(rt *quickjs.Runtime, v quickjs.Value) (string, error)
	want      string
}{
	{"Value.Set of a data property", "stores a value; nothing outside the engine can make it panic", "({ b: 1 })",
		func(_ *quickjs.Runtime, v quickjs.Value) (string, error) {
			if err := v.Set("b", 2); err != nil {
				return "", err
			}
			err := v.Set("c", 3)
			return fmt.Sprint(v.Keys()), err
		}, "[b c]"},
	{"Value.String of a string joined of pieces", "writes its text apart, and changes the string once it is whole",
		`"x".repeat(100) + "y".repeat(100)`,
		func(_ *quickjs.Runtime, v quickjs.Value) (string, error) { return v.String()[98:102], nil }, "xxyy"},
	{"Value.String of a number", "a primitive's text", "1.5",
		func(_ *quickjs.Runtime, v quickjs.Value) (string, error) { return v.String(), nil }, "1.5"},
	{"Value.AppendString of a string joined of pieces", "writes its text after the host's", `"x".repeat(100) + "y".repeat(100)`,
		func(_ *quickjs.Runtime, v quickjs.Value) (string, error) {
			b, err := v.AppendString(nil)
			return string(b[98:102]), err
		}, "xxyy"},
	{"Value.AppendString of a number", "a primitive's text", "1.5",
		func(_ *quickjs.Runtime, v quickjs.Value) (string, error) {
			b, err := v.AppendString(nil)
			return string(b), err
		}, "1.5"},
	{"Value.Get of a data property", "reads a value", "({ b: 'read' })",
		func(_ *quickjs.Runtime, v quickjs.Value) (string, error) {
			b, err := v.Get("b")
			return b.String(), err
		}, "read"},
	{"Value.Index of an array", "reads an element", "['read']",
		func(_ *quickjs.Runtime, v quickjs.Value) (string, error) {
			b, err := v.Index(0)
			return b.String(), err
		}, "read"},
	{"Value.Len of an array", "reads its length", "[1, 2]",
		func(_ *quickjs.Runtime, v quickjs.Value) (string, error) { return fmt.Sprint(v.Len()), nil }, "2"},
	{"Value.Equal of primitives", "converts neither by script", "1",
		func(rt *quickjs.Runtime, v quickjs.Value) (string, error) {
			s, err := rt.Eval("'1'")
			if err != nil {
				return "", err
			}
			eq, err := v.Equal(s)
			return fmt.Sprint(eq), err
		}, "true"},
	{"Value.Keys of an ordinary object", "asks no trap", "({ b: 1, get c() { boom() } })",
		func(_ *quickjs.Runtime, v quickjs.Value) (string, error) { return fmt.Sprint(v.Keys()), nil }, "[b c]"},
}

// TestNoEntry makes each use noEntry lists, all of whose reasons are that
// no code but the engine's runs: none does, in a runtime where any script
// that ran as hostileJS's does would close it.
func TestNoEntry(t *testing.T) {
	t.Parallel()
	for _, u := range noEntry {
		t.Run(u.name, func(t *testing.T) {
			t.Parallel()
			method, _, _ := strings.Cut(u.name, " ")
			if !slices.Contains(runScript, method) || u.why == "" {
				t.Errorf("%q names no method of runScript, or has no reason", u.name)
			}
			h := newEntryHost(t, 0, panics)
			defer h.rt.Close()
			v, err := h.rt.Eval(u.value)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := u.use(h.rt, v); got != u.want || err != nil {
				t.Errorf("got %q, %v; want %q", got, err, u.want)
			}
			if _, err := h.rt.Eval("1"); h.boom != 0 || err != nil {
				t.Errorf("script ran %d times, and the runtime after: %v; want none, and open", h.boom, err)
			}
		})
	}
}

// TestEveryEntry calls every exported method with values whose use runs
// script that ends abnormally -- a Go function under it panics, or exits
// its goroutine -- from Go and from a Go function script called, which
// recovers the panic. Wherever script ran, the runtime is closed: the panic
// goes on with its own value from the outermost call, or is ErrInternal of
// a call with a boundary, and the script below runs no further. The methods
// that ran script are runScript's.
func TestEveryEntry(t *testing.T) {
	t.Parallel()
	exported := apitest.Calls(t, ".")
	found := make(chan string, 1<<16)
	t.Run("methods", func(t *testing.T) {
		// Serial: its return, once its parallel subtests have ended, is what
		// tells the test that it has all they found.
		probe := newEntryHost(t, 0, panics)
		types := probe.receivers(t)
		probe.rt.Close()
		seen := map[string]bool{}
		for typ, rv := range types {
			for i := range rv.NumMethod() {
				name := typ + "." + rv.Type().Method(i).Name
				seen[name] = true
				if notCalled[name] != "" {
					continue
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					for _, end := range []ending{panics, exits} {
						for v := range hostiles {
							for n, k := 1, 0; k < n; k++ {
								// Where the safepoints collect, a value ends one way called from
								// Go and the other under script: the first and the last one way,
								// the two between them the other, so that a method that runs the
								// script of two values alone has each end from both.
								between := v == 1 || v == 2
								both, fromGo := !apitest.Forced(), (end == panics) != between
								if both || fromGo {
									n = checkEntry(t, name, typ, i, v, k, end, false, found)
								}
								if both || !fromGo {
									n = checkEntry(t, name, typ, i, v, k, end, true, found)
								}
							}
						}
					}
				})
			}
		}
		for _, name := range exported {
			if !seen[name] && notCalled[name] == "" {
				t.Errorf("%s is not called here: give it a receiver, or say in notCalled why it runs no script", name)
			}
		}
		for name := range notCalled {
			if !slices.Contains(exported, name) {
				t.Errorf("notCalled lists %s, which is not exported", name)
			}
		}
	})
	close(found)
	ran := map[string]bool{}
	for name := range found {
		if !ran[name] && !slices.Contains(runScript, name) {
			t.Errorf("%s runs script and is not listed in runScript", name)
		}
		ran[name] = true
	}
	for _, name := range runScript {
		if !ran[name] {
			t.Errorf("runScript lists %s, which ran none", name)
		}
	}
}

// checkEntry makes the k'th call of method i of the type typ on a new
// runtime, from Go or under script, and returns how many calls there are.
func checkEntry(t *testing.T, name, typ string, i, v, k int, end ending, nested bool, found chan<- string) int {
	h := newEntryHost(t, v, end)
	defer h.rt.Close()
	calls := h.calls(t, name, h.receivers(t)[typ].Method(i))
	what := fmt.Sprintf("hostile %d, call %d, %v, under script %v", v, k, end, nested)
	var err error
	call := func() {
		for _, out := range calls[k]() {
			if e, ok := out.Interface().(error); ok && out.Type() == reflect.TypeFor[error]() {
				err = e
			}
		}
	}
	ranOn := false
	run := call
	if nested {
		h.rt.Set("call", func() {
			defer func() { recover() }()
			call()
		})
		h.rt.Set("on", func() { ranOn = true })
		run = func() { _, err = h.rt.Eval("call(); on()") }
	}
	p := onGoroutine(run)
	if h.boom == 0 {
		return len(calls)
	}
	found <- name
	if _, err := h.rt.Eval("1"); err != quickjs.ErrClosed {
		t.Errorf("%s: the runtime after: %v; want ErrClosed", what, err)
	}
	if ranOn {
		t.Errorf("%s: the script ran on", what)
	}
	if !nested && strings.HasPrefix(name, "Runtime.Throw") {
		// They format their arguments, and fmt makes text of a panic of a
		// value's String.
		return len(calls)
	}
	if end == panics && p != any(errSentinel) &&
		!(p == nil && errors.Is(err, quickjs.ErrInternal) && strings.Contains(err.Error(), errSentinel.Error())) {
		t.Errorf("%s: panicked with %v and returned %v; want the panic's value, or ErrInternal naming it", what, p, err)
	}
	return len(calls)
}

// TestEveryEntryOfTheHostsCode calls every exported method as TestEveryEntry does, from a
// Go function that script called, with values whose use calls script, or a Go function with
// no script between, that returns: the host's code has had the runtime alone, and is not
// taken for one that another goroutine calls the runtime beside. A new method is called too.
func TestEveryEntryOfTheHostsCode(t *testing.T) {
	t.Parallel()
	found := make(chan string, 1<<16)
	t.Run("methods", func(t *testing.T) {
		// Serial: its return, once its parallel subtests have ended, is what
		// tells the test that it has all they found.
		probe := newEntryHost(t, 0, returns)
		types := probe.receivers(t)
		probe.rt.Close()
		for typ, rv := range types {
			for i := range rv.NumMethod() {
				name := typ + "." + rv.Type().Method(i).Name
				if notCalled[name] != "" {
					continue
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					for v := range hostiles {
						checkAlone(t, name, typ, i, v, found)
					}
				})
			}
		}
	})
	close(found)
	ran := map[string]bool{}
	for name := range found {
		ran[name] = true
	}
	for _, name := range runScript {
		if refused := name == "Value.Await"; ran[name] == refused { // it does not run the jobs in a script
			t.Errorf("%s called a script or the host: %v", name, ran[name])
		}
	}
}

// checkAlone makes each call there is of method i of the type typ, twice, with value v of
// hostedJS's and then of hostileJS's, all on one runtime and those of a value in one call
// of the script's: where every safepoint collects, a runtime for each takes long. A job
// of the host's then makes them with the first.
func checkAlone(t *testing.T, name, typ string, i, v int, found chan<- string) {
	h := newHostOf(t, hostedJS, v, returns)
	defer h.rt.Close()
	var calls []func() []reflect.Value
	k, ranOn := 0, 0
	all := func() {
		for k = range calls {
			calls[k]()
			calls[k]()
		}
	}
	h.rt.Set("call", all)
	h.rt.Set("on", func() { ranOn++ })
	for _, hosted := range []bool{true, false} {
		if !hosted {
			values, err := h.rt.Eval(hostileJS)
			if err == nil {
				h.v, err = values.Index(v)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		calls = h.calls(t, name, h.receivers(t)[typ].Method(i))
		ranOn = 0
		var err error
		if p := onGoroutine(func() { _, err = h.rt.Eval("on(); call(); on()") }); p != nil || err != nil || ranOn != 2 {
			t.Errorf("hosted %v, value %d, call %d: panicked with %v and returned %v, with %d of the two calls around them made", hosted, v, k, p, err, ranOn)
			return
		}
	}
	if h.boom != 0 {
		found <- name
	}
	if v == 0 { // for a job of the host's ends as its function does, whatever the values
		h.rt.EnqueueJob(all)
		var err error
		if p := onGoroutine(func() { err = h.rt.RunJobs() }); p != nil || err != nil {
			t.Errorf("in a job, call %d: panicked with %v and returned %v", k, p, err)
			return
		}
	}
}

// onGoroutine runs fn on a goroutine of its own, which it may exit, and
// returns what it panics with.
func onGoroutine(fn func()) (p any) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { p = recover() }()
		fn()
	}()
	<-done
	return p
}

// plainJS makes values no use of which runs script, among them those whose
// use throws an error of the engine's own, and an error whose stack nobody
// has read, made in a script that names its source map.
const plainJS = `[Symbol("s"), 1n, null, undefined, 1.5, "text", {}, Object.create(null), new Date(0), new Error("e")]
//# sourceMappingURL=x.map`

const plains = 10

// callBack are the methods that call the host back with a plain value.
// TestCallbackWithNoScriptBetween finds them by calling, and fails where the
// list is not what it found. An error's stack is written as it is read, so
// a method that throws one asks nothing of the source maps' loader.
var callBack = []string{"Error.Stack", "Runtime.RequireModule", "Runtime.Serialize"}

// TestCallbackWithNoScriptBetween calls every exported method from a Go
// function script called, with plain values, in a runtime every callback of
// whose host's ends abnormally: it panics, or exits the goroutine, and the
// Go function recovers. However the method came to call the host, the
// runtime is closed and the script below runs no further.
func TestCallbackWithNoScriptBetween(t *testing.T) {
	t.Parallel()
	found := make(chan string, 1<<16)
	t.Run("methods", func(t *testing.T) {
		// Serial: its return, once its parallel subtests have ended, is what
		// tells the test that it has all they found.
		probe := newPlainHost(t, 0, panics)
		types := probe.receivers(t)
		probe.rt.Close()
		for typ, rv := range types {
			for i := range rv.NumMethod() {
				name := typ + "." + rv.Type().Method(i).Name
				if notCalled[name] != "" {
					continue
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					for e, end := range []ending{panics, exits} {
						for v := range plains {
							// Where the safepoints collect, a value ends one way, and the
							// error, the one that Serialize calls the host back for, both.
							if apitest.Forced() && v%2 != e && v != plains-1 {
								continue
							}
							for n, k := 1, 0; k < n; k++ {
								n = checkCallback(t, name, typ, i, v, k, end, found)
							}
						}
					}
				})
			}
		}
	})
	close(found)
	ran := map[string]bool{}
	for name := range found {
		ran[name] = true
	}
	if got := slices.Sorted(maps.Keys(ran)); !slices.Equal(got, callBack) {
		t.Errorf("the methods that called the host back: %q; callBack lists %q", got, callBack)
	}
}

// newPlainHost is a runtime whose value i of plainJS is v, and whose
// callbacks all end so once it is armed.
func newPlainHost(t *testing.T, i int, end ending) *entryHost {
	h := &entryHost{}
	called := func() {
		if h.armed {
			h.boom++
			end.end()
		}
	}
	h.rt = quickjs.New(quickjs.WithJIT(), quickjs.WithSourceMaps(func(string, string) ([]byte, string, error) {
		called()
		return nil, "", errors.New("no map")
	}))
	h.rt.SetClock(func() time.Time { called(); return time.Unix(0, 0) })
	h.rt.OnImportMeta(func(string, quickjs.Value) { called() })
	h.rt.SetModuleLoader(func(specifier, _ string) (string, string, error) {
		called()
		return "export let e = 1", specifier, nil
	})
	must := func(err error) {
		if err != nil {
			t.Helper()
			t.Fatal(err)
		}
	}
	all, err := h.rt.Eval(plainJS)
	must(err)
	h.v, err = all.Index(i)
	must(err)
	h.re, err = h.rt.NewRealm()
	must(err)
	return h
}

// checkCallback makes the k'th call of method i of the type typ under
// script, and returns how many calls there are.
func checkCallback(t *testing.T, name, typ string, i, v, k int, end ending, found chan<- string) int {
	h := newPlainHost(t, v, end)
	defer h.rt.Close()
	calls := h.calls(t, name, h.receivers(t)[typ].Method(i))
	h.armed = true
	what := fmt.Sprintf("value %d, call %d, %v", v, k, end)
	ranOn := false
	h.rt.Set("call", func() {
		defer func() { recover() }()
		calls[k]()
	})
	h.rt.Set("on", func() { ranOn = true })
	var err error
	p := onGoroutine(func() { _, err = h.rt.Eval("call(); on()\n//# sourceMappingURL=x.map") })
	if h.boom == 0 {
		return len(calls)
	}
	found <- name
	if _, err := h.rt.Eval("1"); err != quickjs.ErrClosed {
		t.Errorf("%s: the runtime after: %v; want ErrClosed", what, err)
	}
	if ranOn {
		t.Errorf("%s: the script ran on", what)
	}
	if end == panics && !(p == nil && errors.Is(err, quickjs.ErrInternal) && strings.Contains(err.Error(), errSentinel.Error())) {
		t.Errorf("%s: panicked with %v and returned %v; want ErrInternal naming the panic's value", what, p, err)
	}
	return len(calls)
}
