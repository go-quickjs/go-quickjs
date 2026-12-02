package quickjs_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// A host extends the runtime by putting things in it: a global, or a module a
// script has to import. These cover what a host can build with.

func TestSetModule(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()

	if err := rt.SetModule("greet", map[string]any{
		"hello":   func(name string) string { return "hello " + name },
		"answer":  42,
		"default": func() string { return "the default" },
	}); err != nil {
		t.Fatal(err)
	}

	cases := []struct{ src, want string }{
		{`import {hello} from "greet"; export const out = hello("world")`, "hello world"},
		{`import {answer} from "greet"; export const out = answer + ""`, "42"},
		{`import d from "greet"; export const out = d()`, "the default"},
		{`import d, {hello} from "greet"; export const out = d() + "/" + hello("x")`,
			"the default/hello x"},
		{`import * as m from "greet"; export const out = Object.keys(m).join()`,
			"answer,default,hello"},
		// The import is live in the sense that matters: the same module object
		// answers every importer.
		{`import * as a from "greet"
		  import * as b from "greet"
		  export const out = (a === b) + ""`, "true"},
		// A namespace is a module namespace, whatever else it looks like.
		{`import * as m from "greet"
		  export const out = Object.prototype.toString.call(m)`, "[object Module]"},
	}
	for _, tc := range cases {
		ns, err := rt.EvalModule("main.js", tc.src)
		if err != nil {
			t.Fatalf("%s: %v", tc.src, err)
		}
		out, err := ns.Get("out")
		if err != nil {
			t.Fatal(err)
		}
		if got := out.String(); got != tc.want {
			t.Errorf("%s = %q, want %q", tc.src, got, tc.want)
		}
		// Each case is its own entry point, so the module cache must not make
		// the second one see the first.
		rt.Close()
		rt = quickjs.New()
		if err := rt.SetModule("greet", map[string]any{
			"hello":   func(name string) string { return "hello " + name },
			"answer":  42,
			"default": func() string { return "the default" },
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// A host module is reached by its own name even when a loader is installed,
// and a script importing something else still goes to the loader.
func TestSetModuleBeatsTheLoader(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()

	rt.SetModuleLoader(func(specifier, referrer string) (string, string, error) {
		if specifier == "fs" {
			return `export const readFile = () => "from the loader"`, "fs.js", nil
		}
		return `export const where = "loaded"`, specifier, nil
	})
	if err := rt.SetModule("fs", map[string]any{
		"readFile": func() string { return "from the host" },
	}); err != nil {
		t.Fatal(err)
	}

	ns, err := rt.EvalModule("main.js", `
		import {readFile} from "fs"
		import {where} from "./other.js"
		export const out = readFile() + "/" + where
	`)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := ns.Get("out")
	if got, want := out.String(), "from the host/loaded"; got != want {
		t.Errorf("out = %q, want %q", got, want)
	}
}

// A runtime with no loader at all can still import what the host registered,
// and still refuses everything else.
func TestSetModuleWithoutALoader(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()

	if err := rt.SetModule("host", map[string]any{"n": 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.EvalModule("main.js", `import {n} from "host"; if (n !== 1) throw 1`); err != nil {
		t.Fatal(err)
	}
	_, err := rt.EvalModule("other.js", `import "./elsewhere.js"`)
	if err == nil {
		t.Fatal("an import with no loader should have failed")
	}
	if !strings.Contains(err.Error(), "module loader") {
		t.Errorf("error = %v, want it to mention the missing loader", err)
	}
}

// A dynamic import reaches a host module too, since that is how a script asks
// for one it may not have.
func TestSetModuleThroughDynamicImport(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()

	if err := rt.SetModule("host", map[string]any{"n": 7}); err != nil {
		t.Fatal(err)
	}
	v, err := rt.Eval(`
		var out = "pending"
		import("host").then(m => { out = m.n + "" })
		out
	`)
	if err != nil {
		t.Fatal(err)
	}
	// The import settles in a job, which Eval drains before returning, so the
	// value is there by the time the next evaluation reads it.
	_ = v
	got, err := rt.Eval(`out`)
	if err != nil {
		t.Fatal(err)
	}
	if got.String() != "7" {
		t.Errorf("out = %q, want 7", got.String())
	}
}

// A promise the host settles is an ordinary promise: script may await it, and
// its reactions run when the queue is drained rather than at once.
func TestHostPromise(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()

	var pending []*quickjs.Promise
	rt.Set("later", func() quickjs.Value {
		p := rt.NewPromise()
		pending = append(pending, p)
		return p.Value()
	})

	if _, err := rt.Eval(`
		var log = []
		var p = later()
		p.then(v => log.push("got " + v))
		log.push("after")
	`); err != nil {
		t.Fatal(err)
	}
	if v, _ := rt.Eval(`log.join()`); v.String() != "after" {
		t.Errorf("before settling, log = %q", v.String())
	}

	if err := pending[0].Resolve("it"); err != nil {
		t.Fatal(err)
	}
	if err := rt.RunJobs(); err != nil {
		t.Fatal(err)
	}
	if v, _ := rt.Eval(`log.join()`); v.String() != "after,got it" {
		t.Errorf("after settling, log = %q, want %q", v.String(), "after,got it")
	}
}

func TestHostPromiseRejection(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()

	var p *quickjs.Promise
	rt.Set("later", func() quickjs.Value {
		p = rt.NewPromise()
		return p.Value()
	})
	if _, err := rt.Eval(`
		var out = "pending"
		later().catch(e => { out = e.message })
	`); err != nil {
		t.Fatal(err)
	}
	p.RejectError(errors.New("it broke"))
	if err := rt.RunJobs(); err != nil {
		t.Fatal(err)
	}
	if v, _ := rt.Eval(`out`); v.String() != "it broke" {
		t.Errorf("out = %q, want %q", v.String(), "it broke")
	}
}

// RejectError rejects with what returning the error would throw: the error a
// Throw*Error method made, the value a script threw, or an Error carrying a Go
// error's message that unwraps to it -- a cancellation included, which rejects
// and stops nothing.
func TestHostPromiseRejectErrorKinds(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()

	var p *quickjs.Promise
	rt.Set("later", func() quickjs.Value {
		p = rt.NewPromise()
		return p.Value()
	})
	reject := func(err error) string {
		t.Helper()
		if _, err := rt.Eval(`
			var out = "pending", reason
			later().catch(e => {
				reason = e
				out = e instanceof Error ? [e.constructor.name, e.message].join("|") : "code " + e.code
			})
		`); err != nil {
			t.Fatal(err)
		}
		p.RejectError(err)
		if err := rt.RunJobs(); err != nil {
			t.Fatal(err)
		}
		v, err := rt.Eval(`out`)
		if err != nil {
			t.Fatal(err)
		}
		return v.String()
	}

	if got, want := reject(rt.ThrowTypeError("bad port %d", 70000)), "TypeError|bad port 70000"; got != want {
		t.Errorf("a TypeError: %q, want %q", got, want)
	}
	_, thrown := rt.Eval(`throw { code: 42 }`)
	if got, want := reject(thrown), "code 42"; got != want {
		t.Errorf("a script's exception: %q, want %q", got, want)
	}
	if got, want := reject(context.Canceled), "Error|context canceled"; got != want {
		t.Errorf("a cancellation: %q, want %q", got, want)
	}
	// The reason unwraps to the Go error it was made from, thrown on.
	if _, err := rt.Eval(`throw reason`); !errors.Is(err, context.Canceled) {
		t.Errorf("the reason thrown on: %v, want it to unwrap to context.Canceled", err)
	}
	if v, err := rt.Eval(`1 + 1`); err != nil || v.String() != "2" {
		t.Errorf("after a cancellation: %v, %v; the runtime should run on", v, err)
	}
}

// An async function may await what the host settles, which is the shape every
// asynchronous host API takes.
func TestHostPromiseAwaited(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()

	var p *quickjs.Promise
	rt.Set("later", func() quickjs.Value {
		p = rt.NewPromise()
		return p.Value()
	})
	if _, err := rt.Eval(`
		var out = "pending"
		;(async function () { out = "got " + await later() })()
	`); err != nil {
		t.Fatal(err)
	}
	if err := p.Resolve(42); err != nil {
		t.Fatal(err)
	}
	if err := rt.RunJobs(); err != nil {
		t.Fatal(err)
	}
	if v, _ := rt.Eval(`out`); v.String() != "got 42" {
		t.Errorf("out = %q, want %q", v.String(), "got 42")
	}
}

// The pieces a host assembles a value out of.
func TestHostValueConstruction(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()

	o := rt.NewObject()
	if err := o.Set("n", 1); err != nil {
		t.Fatal(err)
	}
	arr, err := rt.NewArray(1, "two", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Set("items", arr); err != nil {
		t.Fatal(err)
	}
	if err := rt.Set("host", o); err != nil {
		t.Fatal(err)
	}

	v, err := rt.Eval(`[typeof host, host.n, Array.isArray(host.items), host.items.join("|")].join()`)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := v.String(), "object,1,true,1|two|true"; got != want {
		t.Errorf("= %q, want %q", got, want)
	}
}

// A host function that has to throw something other than a plain Error can say
// which, and a script sees an ordinary exception either way.
func TestHostThrow(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()

	rt.Set("refuse", func() error {
		return rt.Throw(rt.NewError("TypeError", "not that"))
	})
	rt.Set("fail", func() error { return errors.New("plain") })

	v, err := rt.Eval(`
		var out = []
		try { refuse() } catch (e) { out.push(e.constructor.name + ":" + e.message) }
		try { fail() } catch (e) { out.push(e.constructor.name + ":" + e.message) }
		out.join("|")
	`)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := v.String(), "TypeError:not that|Error:plain"; got != want {
		t.Errorf("= %q, want %q", got, want)
	}
}

// Each Throw*Error method throws a new error of its kind, with its message
// formatted, which a script catches as the kind it is, with a stack that
// shows the script's frame that made the call.
func TestHostThrowKinds(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()

	throwers := map[string]func(format string, args ...any) error{
		"Error":          rt.ThrowError,
		"TypeError":      rt.ThrowTypeError,
		"RangeError":     rt.ThrowRangeError,
		"ReferenceError": rt.ThrowReferenceError,
		"SyntaxError":    rt.ThrowSyntaxError,
		"EvalError":      rt.ThrowEvalError,
		"URIError":       rt.ThrowURIError,
	}
	for kind, throw := range throwers {
		rt.Set("fail", func(n int) error { return throw("%s number %d, at 100%%", kind, n) })
		v, err := rt.Eval(`
			function caller() { fail(7) }
			try { caller() } catch (e) {
				[e.constructor.name, e instanceof ` + kind + `, e instanceof Error, e.message,
				 /at caller /.test(e.stack)].join("|")
			}
		`)
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		if got, want := v.String(), kind+"|true|true|"+kind+" number 7, at 100%|true"; got != want {
			t.Errorf("%s: = %q, want %q", kind, got, want)
		}
	}

	// Uncaught, it reaches the Go caller as the error it is.
	rt.Set("refuse", func() error { return rt.ThrowRangeError("out of range: %d", 300) })
	_, err := rt.Eval(`refuse()`)
	var jsErr *quickjs.Error
	if !errors.As(err, &jsErr) {
		t.Fatalf("uncaught: %v, want a *quickjs.Error", err)
	}
	if got, want := jsErr.Error(), "RangeError: out of range: 300"; !strings.Contains(got, want) {
		t.Errorf("uncaught: %q, want it to contain %q", got, want)
	}

	closed := quickjs.New()
	closed.Close()
	if err := closed.ThrowTypeError("late"); !errors.Is(err, quickjs.ErrClosed) {
		t.Errorf("on a closed runtime: %v, want ErrClosed", err)
	}
}

// A Go function may hand back a promise directly, which is the shape of every
// host API that finishes later.
func TestHostFunctionReturningPromise(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()

	var pending *quickjs.Promise
	rt.Set("readLater", func(name string) *quickjs.Promise {
		p := rt.NewPromise()
		pending = p
		return p
	})
	if _, err := rt.Eval(`
		var out = "pending"
		;(async () => { out = await readLater("x") })()
	`); err != nil {
		t.Fatal(err)
	}
	if err := pending.Resolve("contents"); err != nil {
		t.Fatal(err)
	}
	if err := rt.RunJobs(); err != nil {
		t.Fatal(err)
	}
	if v, _ := rt.Eval(`out`); v.String() != "contents" {
		t.Errorf("out = %q, want %q", v.String(), "contents")
	}
}

// A module may export values the host built rather than Go functions.
func TestSetModuleValues(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()

	o := rt.NewObject()
	if err := o.Set("version", "1.2.3"); err != nil {
		t.Fatal(err)
	}
	if err := rt.SetModuleValues("host", map[string]quickjs.Value{
		"info":    o,
		"default": o,
	}); err != nil {
		t.Fatal(err)
	}
	ns, err := rt.EvalModule("main.js", `
		import info, {info as named} from "host"
		export const out = [info.version, info === named].join()
	`)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := ns.Get("out")
	if got, want := out.String(), "1.2.3,true"; got != want {
		t.Errorf("out = %q, want %q", got, want)
	}
}

// A promise rejected with nothing waiting for it is reported at the end of the
// turn -- and one that something takes later in the same turn is not.
func TestUnhandledRejection(t *testing.T) {
	t.Parallel()
	cases := []struct{ src, want string }{
		{`Promise.reject(new Error("nobody wants me"))`, "nobody wants me"},
		{`new Promise((_, reject) => reject(new Error("from an executor")))`, "from an executor"},
		{`(async () => { throw new Error("from an async function") })()`, "from an async function"},
		// Taken in the same turn, so nothing to report.
		{`const p = Promise.reject(new Error("taken")); p.catch(() => {})`, ""},
		{`Promise.reject(new Error("caught")).catch(() => {})`, ""},
		// A rejection that a chain passes along is reported once, by its end.
		{`Promise.reject(new Error("through a chain")).then(() => {})`, "through a chain"},
		{`Promise.resolve().then(() => { throw new Error("thrown in a reaction") })`,
			"thrown in a reaction"},
	}
	for _, tc := range cases {
		rt := quickjs.New()
		var seen []string
		rt.OnUnhandledRejection(func(reason quickjs.Value) {
			msg, err := reason.Get("message")
			if err == nil {
				seen = append(seen, msg.String())
			} else {
				seen = append(seen, reason.String())
			}
		})
		if _, err := rt.Eval(tc.src); err != nil {
			t.Errorf("%s: %v", tc.src, err)
			rt.Close()
			continue
		}
		got := strings.Join(seen, ",")
		if got != tc.want {
			t.Errorf("%s reported %q, want %q", tc.src, got, tc.want)
		}
		rt.Close()
	}
}

// A handler attached in a later turn is too late, and the rejection has
// already been reported -- once.
func TestUnhandledRejectionIsReportedOnce(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	n := 0
	rt.OnUnhandledRejection(func(quickjs.Value) { n++ })
	if _, err := rt.Eval(`globalThis.p = Promise.reject(new Error("late"))`); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("reported %d times, want 1", n)
	}
	if _, err := rt.Eval(`p.catch(() => {})`); err != nil {
		t.Fatal(err)
	}
	if err := rt.RunJobs(); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("reported %d times after a late handler, want 1", n)
	}
}

// TestEvalModuleNameTaken pins that EvalModule under a specifier the runtime
// has a module under already is ErrModuleExists, parsing nothing -- not an
// import to load, not a syntax error -- and changing nothing of the module the
// name has (KI-93): it compiled the new source, dropped it, and answered with
// the module the name had -- `export const x = 2` a namespace whose x was 1,
// and a corrected module the first one's error. A source that did not compile
// took no name.
func TestEvalModuleNameTaken(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	asked := map[string]int{}
	rt.SetModuleLoader(func(specifier, referrer string) (string, string, error) {
		asked[specifier]++
		switch specifier {
		case "spy.js":
			return `export const s = 1`, specifier, nil
		case "b.js":
			return "", specifier, nil
		case "dep.js":
			return `export const y = 1`, specifier, nil
		case "a.js":
			// Resolved to the module the runtime has under it.
			return "", specifier, nil
		}
		return "", "", fmt.Errorf("no module %q", specifier)
	})
	if err := rt.SetModule("host", map[string]any{"z": 1}); err != nil {
		t.Fatal(err)
	}
	ns, err := rt.EvalModule("a.js", `export const x = 1`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.EvalModule("b.js", `throw new Error("first")`); err == nil {
		t.Fatal("b.js did not throw")
	}
	if _, err := rt.EvalModule("c.js", `export const x = (`); err == nil {
		t.Fatal("c.js compiled")
	}
	if _, err := rt.EvalModule("d.js", `import { y } from "dep.js"; export { y }`); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"a.js",   // evaluated
		"b.js",   // threw
		"dep.js", // imported
		"host",   // set by the host
	} {
		// Each source would be noticed if it were looked at: one imports
		// what the loader counts, the other does not parse.
		for _, src := range []string{`import "spy.js"; export const x = 2`, `export const x = (`} {
			_, err := rt.EvalModule(name, src)
			if !errors.Is(err, quickjs.ErrModuleExists) || !strings.Contains(err.Error(), `"`+name+`"`) {
				t.Errorf("EvalModule(%q, %q) again = %v, want ErrModuleExists naming it", name, src, err)
			}
		}
	}
	if asked["spy.js"] != 0 {
		t.Error("a refused source's import was loaded")
	}
	if x, _ := ns.Get("x"); x.Int() != 1 {
		t.Errorf("a.js's x = %v, want 1 still", x)
	}
	// b.js's error is still its own: an import of it throws it.
	if _, err := rt.EvalModule("f.js", `import "b.js"`); err == nil || err.Error() != "Error: first" {
		t.Errorf("an import of b.js = %v, want its first error", err)
	}
	// c.js's source did not compile, so the name is free.
	ns, err = rt.EvalModule("c.js", `export const x = 3`)
	if err != nil {
		t.Fatal(err)
	}
	if x, _ := ns.Get("x"); x.Int() != 3 {
		t.Errorf("c.js's x = %v, want 3", x)
	}
	// What imports a.js gets the module the name has.
	ns, err = rt.EvalModule("e.js", `import { x } from "a.js"; export { x }`)
	if err != nil {
		t.Fatal(err)
	}
	if x, _ := ns.Get("x"); x.Int() != 1 {
		t.Errorf("an import of a.js has x = %v, want 1", x)
	}
}

// TestModuleFailureIsNotAlsoUnhandled pins that a module that throws while
// EvalModule waits for it is EvalModule's error alone, not an unhandled
// rejection too (KI-96): its evaluation's promise was reported at the end of
// the turn in which it rejected, before EvalModule took it, so that qjs
// printed the error twice. One that fails after EvalModule has returned, as
// it waits on something, is reported, once; and so is none that a deferred
// namespace's read throws, which the read's caller catches.
func TestModuleFailureIsNotAlsoUnhandled(t *testing.T) {
	t.Parallel()
	newRuntime := func(t *testing.T) (*quickjs.Runtime, *[]string) {
		rt := quickjs.New()
		t.Cleanup(func() { rt.Close() })
		var seen []string
		rt.OnUnhandledRejection(func(reason quickjs.Value) {
			seen = append(seen, reason.String())
		})
		rt.SetModuleLoader(func(specifier, referrer string) (string, string, error) {
			if specifier == "dep.js" {
				return `export const x = 1; throw new Error("from a dependency")`, specifier, nil
			}
			return "", "", fmt.Errorf("no module %q", specifier)
		})
		return rt, &seen
	}
	for _, c := range []struct{ name, src, want string }{
		{"throws", `throw new Error("boom")`, "Error: boom"},
		{"throws after an await", `await 1; throw new Error("late")`, "Error: late"},
		{"its import throws", `import "dep.js"`, "Error: from a dependency"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rt, seen := newRuntime(t)
			_, err := rt.EvalModule("main.js", c.src)
			var jsErr *quickjs.Error
			if !errors.As(err, &jsErr) || jsErr.Error() != c.want {
				t.Errorf("EvalModule = %v, want %s", err, c.want)
			}
			if len(*seen) != 0 {
				t.Errorf("also reported as unhandled: %q", *seen)
			}
		})
	}
	t.Run("deferred", func(t *testing.T) {
		rt, seen := newRuntime(t)
		ns, err := rt.EvalModule("main.js", `import defer * as ns from "dep.js"
			let caught = ""
			try { ns.x } catch (e) { caught = e.message }
			export { caught }`)
		if err != nil {
			t.Fatal(err)
		}
		if caught, _ := ns.Get("caught"); caught.String() != "from a dependency" {
			t.Errorf("caught = %q", caught.String())
		}
		if len(*seen) != 0 {
			t.Errorf("also reported as unhandled: %q", *seen)
		}
	})
	t.Run("after returning", func(t *testing.T) {
		rt, seen := newRuntime(t)
		if _, err := rt.Eval(`let reject
			globalThis.p = new Promise((_, r) => { reject = r })
			globalThis.fail = () => reject(new Error("later"))`); err != nil {
			t.Fatal(err)
		}
		if _, err := rt.EvalModule("main.js", `await p`); err != nil {
			t.Fatal(err)
		}
		if len(*seen) != 0 {
			t.Fatalf("reported before it failed: %q", *seen)
		}
		if _, err := rt.Eval(`fail()`); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(*seen, ","); got != "Error: later" {
			t.Errorf("reported %q, want the module's failure once", got)
		}
	})
}

// What a module is told about itself is the host's to decide, and it is told
// once, the first time it asks.
func TestImportMetaFromTheHost(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()

	asked := 0
	rt.OnImportMeta(func(specifier string, meta quickjs.Value) {
		asked++
		meta.Set("url", "https://example.com/"+specifier)
		meta.Set("count", asked)
	})
	ns, err := rt.EvalModule("main.js", `
		export const url = import.meta.url
		export const same = import.meta === import.meta
		export const count = import.meta.count
	`)
	if err != nil {
		t.Fatal(err)
	}
	url, _ := ns.Get("url")
	same, _ := ns.Get("same")
	count, _ := ns.Get("count")
	if got, want := url.String(), "https://example.com/main.js"; got != want {
		t.Errorf("url = %q, want %q", got, want)
	}
	if !same.Bool() {
		t.Error("import.meta gave two different objects")
	}
	if count.Int() != 1 || asked != 1 {
		t.Errorf("filled in %d times, want 1", asked)
	}
}

// Without a host to fill it in, import.meta is an empty object rather than an
// error: the specification puts nothing there.
func TestImportMetaIsEmptyWithoutAHost(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	ns, err := rt.EvalModule("main.js", `export const keys = Object.keys(import.meta).length`)
	if err != nil {
		t.Fatal(err)
	}
	keys, _ := ns.Get("keys")
	if keys.Int() != 0 {
		t.Errorf("import.meta had %d keys, want none", keys.Int())
	}
}

// A host that will not have its runtime suspended (an event loop's thread,
// as a browser's main thread) refuses Atomics.wait with a TypeError,
// [[CanBlock]] false; Atomics.waitAsync, which suspends nothing, is still
// there, and allowing blocking again lets a wait that times out return.
func TestSetCanBlock(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	const wait = `(() => {
		const i32 = new Int32Array(new SharedArrayBuffer(8))
		let r
		try { r = Atomics.wait(i32, 0, 0, 0) } catch (e) { r = e.constructor.name }
		return r + "," + typeof Atomics.waitAsync(i32, 0, 0, 0).async
	})()`
	rt.SetCanBlock(false)
	if got := evalString(t, rt, wait); got != "TypeError,boolean" {
		t.Errorf("unable to block: %s, want TypeError,boolean", got)
	}
	rt.SetCanBlock(true)
	if got := evalString(t, rt, wait); got != "timed-out,boolean" {
		t.Errorf("able to block: %s, want timed-out,boolean", got)
	}
}

func TestRejectionHandlerClearsItself(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	var reasons []string
	rt.OnUnhandledPromiseRejection(func(reason, promise quickjs.Value) {
		reasons = append(reasons, reason.String())
		rt.OnUnhandledRejection(nil)
	})
	if _, err := rt.Eval(`Promise.reject("first"); Promise.reject("second")`); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(reasons, ","); got != "first" {
		t.Fatalf("reported %q, want first", got)
	}
}

func TestRejectionHandlerQueuesRejection(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	var reasons []string
	rt.OnUnhandledRejection(func(reason quickjs.Value) {
		reasons = append(reasons, reason.String())
		if reason.String() == "first" {
			if _, err := rt.Eval(`Promise.resolve().then(() => { throw "second" })`); err != nil {
				t.Error(err)
			}
		}
	})
	if _, err := rt.Eval(`Promise.reject("first")`); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(reasons, ","); got != "first,second" {
		t.Fatalf("reported %q, want first,second", got)
	}
}
