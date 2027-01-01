package quickjs_test

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"
	"testing"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
)

// callback is a way for the runtime to call Go code of the host's.
type callback struct {
	// of is the call that takes the code, or the field it is given in, as
	// hostCode has it but for the parameter's name, and what of it where one
	// place has several.
	of string
	// install installs cb, and src is script that has it called, on() after
	// it in the same turn where the script goes on from it.
	install func(rt *quickjs.Runtime, cb func()) error
	src     string
	// direct is a call of the host's own that has cb called, in place of src.
	direct func(rt *quickjs.Runtime, cb func()) error
	// ends are the ways the code may end that end the script, nil for all.
	ends []string
	// job is code the runtime calls with nothing below but the queue of its
	// jobs, or a promise's rejection, which queues them: a runtime unwound
	// runs none of them, and a panic the code recovers itself is not raised
	// again.
	job bool
}

var callbacks = []callback{
	{of: "Runtime.Set", install: func(rt *quickjs.Runtime, cb func()) error { return rt.Set("f", cb) }, src: `f(); on()`},
	{of: "Runtime.Set of an error's text", install: func(rt *quickjs.Runtime, cb func()) error {
		return rt.Set("f", func() error { return hostError{cb} })
	}, src: `try { f() } catch { on() }`},
	{of: "Runtime.Set of a map's key's text", install: func(rt *quickjs.Runtime, cb func()) error {
		return rt.Set("f", func() any { return map[any]int{hostKey{&cb}: 1} })
	}, src: `f(); on()`, ends: []string{"recovered", "exit"}}, // package fmt makes text of the key's own panic
	{of: "Runtime.Set of a sequence", install: func(rt *quickjs.Runtime, cb func()) error {
		return rt.Set("s", iter.Seq[int](func(yield func(int) bool) { cb(); yield(1) }))
	}, src: `s.next(); on()`},
	{of: "Runtime.Set of a sequence, ending it", install: func(rt *quickjs.Runtime, cb func()) error {
		return rt.Set("s", iter.Seq[int](func(yield func(int) bool) { yield(1); cb() }))
	}, src: `s.next(); s.return(); on()`},
	{of: "Runtime.SetClock", install: func(rt *quickjs.Runtime, cb func()) error {
		rt.SetClock(func() time.Time { cb(); return time.Unix(0, 0) })
		return nil
	}, src: `Date.now(); on()`},
	{of: "Runtime.SetClock, for Temporal", install: func(rt *quickjs.Runtime, cb func()) error {
		rt.SetClock(func() time.Time { cb(); return time.Unix(0, 0) })
		return nil
	}, src: `Temporal.Now.instant(); on()`},
	{of: "Runtime.SetRandomSource", install: func(rt *quickjs.Runtime, cb func()) error {
		rt.SetRandomSource(hostRandom{cb})
		return nil
	}, src: `Math.random(); on()`},
	{of: "Runtime.EvalContext, its context's Err", direct: func(rt *quickjs.Runtime, cb func()) error {
		ctx, cancel := context.WithCancel(context.Background())
		if err := rt.Set("cancel", func() { cancel() }); err != nil {
			return err
		}
		_, err := rt.EvalContext(hostContext{ctx, cb}, `try { cancel(); for (;;); } finally { on() }`)
		if errors.Is(err, context.Canceled) {
			_, err = rt.Eval("on()") // the context's own end, after which the runtime goes on
		}
		return err
	}},
	{of: "Runtime.EvalContext, its context's error's text", direct: func(rt *quickjs.Runtime, cb func()) error {
		ctx := &endedContext{context.Background(), make(chan struct{}), hostStop{hostError{cb}}}
		if err := rt.Set("cancel", func() { close(ctx.done) }); err != nil {
			return err
		}
		_, err := rt.EvalContext(ctx, `new Promise(() => { cancel(); for (;;); }); on()`)
		if errors.Is(err, context.Canceled) {
			_, err = rt.Eval("on()") // as above
		}
		return err
	}, ends: []string{"panic", "exit"}}, // a call made while the script stops runs nothing
	{of: "Runtime.SetModuleLoader", install: func(rt *quickjs.Runtime, cb func()) error {
		rt.SetModuleLoader(func(s, _ string) (string, string, error) { cb(); return "on()", s, nil })
		return nil
	}, src: `import("m"); 1`},
	{of: "Runtime.SetModuleLoader, its error", install: func(rt *quickjs.Runtime, cb func()) error {
		rt.SetModuleLoader(func(s, _ string) (string, string, error) { return "", s, hostError{cb} })
		return nil
	}, src: `import("m").catch(on); 1`},
	{of: "Runtime.SetAsyncModuleLoader", install: func(rt *quickjs.Runtime, cb func()) error {
		rt.SetAsyncModuleLoader(func(_ context.Context, _ quickjs.ModuleRequest, done func(quickjs.LoadedModule, error)) {
			cb()
			done(quickjs.LoadedModule{Source: "on()"}, nil)
		})
		return nil
	}, src: `import("m"); 1`},
	{of: "Runtime.DefineSyntheticModule", install: func(rt *quickjs.Runtime, cb func()) error {
		rt.SetModuleLoader(func(s, _ string) (string, string, error) { return "", s, nil })
		return rt.DefineSyntheticModule("m", []string{"x"}, func() (map[string]any, error) {
			cb()
			return map[string]any{"x": 1}, nil
		})
	}, src: `import("m").then(on)`},
	{of: "Runtime.OnImportMeta", install: func(rt *quickjs.Runtime, cb func()) error {
		rt.SetModuleLoader(func(s, _ string) (string, string, error) { return "import.meta; on()", s, nil })
		rt.OnImportMeta(func(string, quickjs.Value) { cb() })
		return nil
	}, src: `import("m"); 1`},
	{of: "Runtime.OnUncaughtException", install: func(rt *quickjs.Runtime, cb func()) error {
		rt.OnUncaughtException(func(error) { cb() })
		return nil
	}, src: `queueMicrotask(() => { throw 1 }); Promise.resolve().then(on)`, job: true},
	{of: "Runtime.OnUnhandledRejection", install: func(rt *quickjs.Runtime, cb func()) error {
		rt.OnUnhandledRejection(func(quickjs.Value) { cb(); rt.EnqueueJob(func() { rt.Eval("on()") }) })
		return nil
	}, src: `Promise.reject(1); 1`, job: true},
	{of: "Runtime.OnUnhandledPromiseRejection", install: func(rt *quickjs.Runtime, cb func()) error {
		rt.OnUnhandledPromiseRejection(func(_, _ quickjs.Value) { cb(); rt.EnqueueJob(func() { rt.Eval("on()") }) })
		return nil
	}, src: `Promise.reject(1); 1`, job: true},
	{of: "Runtime.EnqueueJob", install: func(rt *quickjs.Runtime, cb func()) error {
		rt.EnqueueJob(cb)
		return nil
	}, src: `Promise.resolve().then(on); 1`, job: true},
	{of: "AsyncWork.Post", install: func(rt *quickjs.Runtime, cb func()) error {
		w := rt.StartAsyncWork()
		w.Post(func(error) { cb() })
		w.Complete(func(err error) {
			if err == nil {
				rt.Eval("on()")
			}
		})
		return nil
	}, src: `1`, job: true},
	{of: "AsyncWork.Complete", install: func(rt *quickjs.Runtime, cb func()) error {
		rt.StartAsyncWork().Complete(func(error) { cb(); rt.EnqueueJob(func() { rt.Eval("on()") }) })
		return nil
	}, src: `1`, job: true},
	{of: "WithSourceMaps", src: `try { throw new Error("x") } catch (e) { e.stack }; on()
//# sourceMappingURL=x.map`},
	{of: "CloneCodec.Serialize", direct: func(rt *quickjs.Runtime, cb func()) error {
		v, err := rt.Eval(`class C {}; [new C, { get on() { on() } }]`)
		if err != nil {
			return err
		}
		_, err = rt.Serialize(v, &quickjs.CloneOptions{Codec: &quickjs.CloneCodec{
			Serialize: func(quickjs.Value) (any, bool, error) { cb(); return 1, true, nil },
		}})
		return err
	}, ends: []string{"recovered"}}, // the host's own call, with no frames for a panic to leave
	{of: "CloneCodec.Transfer", direct: func(rt *quickjs.Runtime, cb func()) error {
		v, err := rt.Eval(`class C {}; const c = new C; [c, { get on() { on() } }]`)
		if err != nil {
			return err
		}
		c, err := v.Index(0)
		if err != nil {
			return err
		}
		_, err = rt.Serialize(v, &quickjs.CloneOptions{Transfer: []quickjs.Value{c}, Codec: &quickjs.CloneCodec{
			Transfer: func(quickjs.Value) (any, bool, error) { cb(); return 1, true, nil },
		}})
		return err
	}, ends: []string{"recovered"}}, // the host's own call, with no frames for a panic to leave
	{of: "CloneCodec.Revive", direct: func(rt *quickjs.Runtime, cb func()) error {
		v, err := rt.Eval(`new (class C {})`)
		if err != nil {
			return err
		}
		codec := &quickjs.CloneCodec{
			Serialize: func(quickjs.Value) (any, bool, error) { return 1, true, nil },
			Revive:    func(any) (quickjs.Value, error) { cb(); return quickjs.Value{}, nil },
		}
		s, err := rt.Serialize(v, &quickjs.CloneOptions{Codec: codec})
		if err != nil {
			return err
		}
		_, err = rt.Deserialize(s, codec)
		return err
	}, ends: []string{"recovered"}}, // the host's own call, with no frames for a panic to leave
}

// hostError, hostStop, hostKey, hostRandom and hostContext are host types whose
// methods the engine calls.
type (
	hostContext struct {
		context.Context
		cb func()
	}
	hostError  struct{ cb func() }
	hostStop   struct{ hostError }
	hostKey    struct{ cb *func() }
	hostRandom struct{ cb func() }
)

func (c hostContext) Err() error { c.cb(); return c.Context.Err() }

func (e hostError) Error() string   { e.cb(); return "an error" }
func (e hostStop) Unwrap() error    { return context.Canceled }
func (k hostKey) String() string    { (*k.cb)(); return "a key" }
func (r hostRandom) Uint64() uint64 { r.cb(); return 1 }

// The reasons hostCode gives for places whose code no script goes on from
// in frames that a call under the code left.
const (
	goValue = "a Go value, converted: a function or a sequence in it is Runtime.Set's, and the text of an error or a key " +
		"in it is taken by the host's own call, after which a runtime unwound runs nothing"
	ownCall  = "used by the host's own call, with no script to go on"
	aContext = "a context's methods, of which Done is asked as a run begins and Err as the script ends (EvalContext's)"
	fromGo   = "called by a Go function that script called, which asks as it returns (Runtime.Set)"
	between  = "called between jobs, as AsyncWork.Post's is"
	outside  = "called on a goroutine that is not the runtime's"
	setUp    = "called before the runtime it is for runs script"
)

// hostCode is every place where the host can give the runtime code of its
// own, by package (apitest.HostCode), and why script never goes on from it
// in frames that a call under it left: "" where callbacks has it, whose
// test shows that.
var hostCode = map[string]map[string]string{
	".": {
		"Runtime.Set(v)": "", "Runtime.SetClock(fn)": "", "Runtime.SetRandomSource(src)": "", "Runtime.SetModuleLoader(fn)": "",
		"Runtime.SetAsyncModuleLoader(fn)": "", "Runtime.DefineSyntheticModule(evaluate)": "", "Runtime.OnImportMeta(fn)": "",
		"Runtime.OnUncaughtException(fn)": "", "Runtime.OnUnhandledRejection(fn)": "", "Runtime.OnUnhandledPromiseRejection(fn)": "",
		"Runtime.EnqueueJob(fn)": "", "AsyncWork.Post(fn)": "", "AsyncWork.Complete(fn)": "", "WithSourceMaps(load)": "",
		"CloneCodec.Serialize": "", "CloneCodec.Transfer": "", "CloneCodec.Revive": "",

		"Runtime.OnClose(fn)": "Close runs them, after the script has stopped",
		"Runtime.Go(fn)":      outside,

		"Realm.Set(v)": goValue, "Value.Set(val)": goValue, "Runtime.SetModule(exports)": goValue, "Runtime.Encode(v)": goValue,
		"Runtime.NewArray(items)": goValue, "Runtime.NewHTMLDDA(call)": goValue, "Promise.Resolve(v)": goValue, "Promise.Reject(v)": goValue,
		"Value.Call(args)": goValue, "Value.CallContext(args)": goValue, "Value.CallWithThis(args)": goValue, "Value.CallWithThisContext(args)": goValue,
		"Value.New(args)": goValue,

		"Promise.RejectError(err)": ownCall, "Runtime.ReportUncaught(err)": fromGo, "Value.Decode(dst)": ownCall, "Runtime.Try(fn)": ownCall,
		"Runtime.WriteHeapProfile(w)": ownCall,
		"Runtime.ThrowError(args)":    ownCall, "Runtime.ThrowEvalError(args)": ownCall, "Runtime.ThrowRangeError(args)": ownCall,
		"Runtime.ThrowReferenceError(args)": ownCall, "Runtime.ThrowSyntaxError(args)": ownCall, "Runtime.ThrowTypeError(args)": ownCall,
		"Runtime.ThrowURIError(args)": ownCall,

		"Realm.EvalFileContext(ctx)": aContext, "Realm.RunProgramContext(ctx)": aContext, "Runtime.EvalContext(ctx)": "",
		"Runtime.EvalFileContext(ctx)": aContext, "Runtime.EvalModuleContext(ctx)": aContext, "Runtime.RunJobsContext(ctx)": aContext,
		"Runtime.RunProgramContext(ctx)": aContext, "Value.Await(ctx)": aContext, "Value.CallContext(ctx)": aContext, "Value.CallWithThisContext(ctx)": aContext,
	},
	"stdlib": {
		"Config.Random": fromGo, "Config.Stdout": fromGo, "Config.Stderr": fromGo, "Console(out)": fromGo, "Console(errOut)": fromGo, "Crypto(random)": fromGo,
		"WebAPIs(random)": fromGo, "Process.Stdin": fromGo, "Process.Stdout": fromGo, "Process.Stderr": fromGo,
		"Process.Exit": fromGo, "DNS.Allow": fromGo, "Run.Allow": fromGo, "Serve.Allow": fromGo, "WebSockets.Allow": fromGo,

		"DNS.Resolver": outside, "WebSockets.DialContext": outside, "WebSockets.HandshakeHeader": outside,
		"WebSockets.TLS": outside,
		"Fetch.Allow":    outside + ", or without a loop " + fromGo,
		"Fetch.Client":   outside + ", or without a loop " + fromGo,

		"Loop.Post(fn)": between, "Process.Unhandled": between,
		"Loop.Run(ctx)": aContext, "Loop.RunUntil(ctx)": aContext,
		"Workers.New": setUp, "Workers.Installed": setUp, "Workers.Load": setUp,
	},
	"inspector": {
		"Options.ScriptURL":           "asks: TestInspectorScriptURLEndsTheScript",
		"Target.WaitForDebugger(ctx)": aContext,
	},
	"wasm/wasmjs": {
		"WithModuleURL(url)": "called as a module is compiled, by what the engine calls a module loader by, which asks",
	},
}

// notCode are the types of other packages that hold no code of a host's.
var notCode = []string{"time.Duration", "time.Time", "time.Location", "quickjs.Runtime", "quickjs.Value",
	"vm.DebugLocation", "vm.DebugPause", "vm.DebugScript"}

// TestHostCodeIsListed holds hostCode to be every place there is, and each
// it says callbacks has to be there.
func TestHostCodeIsListed(t *testing.T) {
	t.Parallel()
	tested := map[string]bool{}
	for _, c := range callbacks {
		of, _, _ := strings.Cut(c.of, " of ")
		of, _, _ = strings.Cut(of, ",")
		tested[of] = true
	}
	for dir, listed := range hostCode {
		places := apitest.HostCode(t, dir, notCode...)
		for place, typ := range places {
			why, ok := listed[place]
			call, _, _ := strings.Cut(place, "(")
			switch {
			case !ok:
				t.Errorf("%s: %s takes code of the host's (%s): give it a row in callbacks, or say in hostCode why script never goes on from it", dir, place, typ)
			case why == "" && !(dir == "." && tested[call]):
				t.Errorf("%s: %s is said to be in callbacks, and is not", dir, place)
			}
		}
		for place := range listed {
			if places[place] == "" {
				t.Errorf("%s: %s is listed, and takes no code of the host's", dir, place)
			}
		}
	}
}

// TestCallbackEndsTheScript checks that where Go code the runtime calls ends
// abnormally, or recovers a panic of a call it made into the runtime itself
// and returns, the script it was called for runs no further, and the
// runtime is closed.
func TestCallbackEndsTheScript(t *testing.T) {
	t.Parallel()
	for _, c := range callbacks {
		ways := []string{"Eval", "EvalModule", "RunProgram", "Call"}
		if c.direct != nil {
			ways = []string{"the host"}
		}
		ends := []string{"recovered", "panic", "exit"}
		if c.ends != nil {
			ends = c.ends
		}
		for _, end := range ends {
			for _, from := range ways {
				t.Run(fmt.Sprintf("%s/%s/%s", c.of, end, from), func(t *testing.T) {
					t.Parallel()
					testCallback(t, c, end, from)
				})
			}
		}
	}
}

func testCallback(t *testing.T, c callback, end, from string) {
	var inner quickjs.Value
	called := false
	cb := func() {
		called = true
		switch end {
		case "panic":
			panics.end()
		case "exit":
			exits.end()
		}
		defer func() { recover() }()
		inner.Call()
	}
	rt := quickjs.New(quickjs.WithJIT(), quickjs.WithSourceMaps(func(string, string) ([]byte, string, error) {
		if inner.IsFunction() {
			cb()
		}
		return nil, "", errors.New("no map")
	}))
	defer rt.Close()
	ranOn := false
	rt.Set("on", func() { ranOn = true })
	rt.Set("boom", func() { panics.end() })
	var err error
	if inner, err = rt.Eval(`(function () { boom() })`); err != nil {
		t.Fatal(err)
	}
	if c.install != nil {
		if err := c.install(rt, cb); err != nil {
			t.Fatal(err)
		}
	}
	p := onGoroutine(func() {
		switch from {
		case "the host":
			err = c.direct(rt, cb)
		case "Eval":
			_, err = rt.Eval(c.src)
		case "EvalModule":
			_, err = rt.EvalModule("the module", c.src)
		case "RunProgram":
			var prog *quickjs.Program
			if prog, err = quickjs.Compile("the program", c.src); err == nil {
				_, err = rt.RunProgram(prog)
			}
		case "Call":
			var fn quickjs.Value
			if fn, err = rt.Eval("(function () { " + c.src + "\n})"); err != nil {
				return
			}
			if _, err = fn.Call(); err == nil {
				err = rt.RunJobs()
			}
		}
	})
	if !called {
		t.Fatalf("the callback was not called: %v, %v", p, err)
	}
	if _, err := rt.Eval("1"); err != quickjs.ErrClosed {
		t.Errorf("the runtime after: %v; want ErrClosed", err)
	}
	if ranOn {
		t.Error("the script ran on")
	}
	// The panic goes on from where the callback returned to script, which
	// a job's does not.
	if (end == "panic" || end == "recovered" && !c.job) && p != any(errSentinel) && !(errors.Is(err, quickjs.ErrInternal) &&
		strings.Contains(err.Error(), errSentinel.Error())) {
		t.Errorf("panicked with %v and returned %v; want the panic's value, or ErrInternal naming it", p, err)
	}
}
