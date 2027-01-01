package vm

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// openCallers are the functions from an entry whose caller has said that it holds
// nothing (Runtime.below) to the loops that run the script and to a host's function:
// they have what is said to them stand for what they call. Each has the word why it
// may, and is of those known to hold nothing (holdsNothing).
var openCallers = map[string]string{
	// The entries. What they run is theirs to close or to leave (levelBegin).
	"Runtime.Run":            "the program's closure is its frame's",
	"RunProgram":             "the program's closure is its frame's",
	"Runtime.Call":           "the callee and what it is given have their handles",
	"Runtime.DrainJobs":      "a job that runs is the runtime's (jobNow)",
	"Runtime.EvaluateModule": "modules are the runtime's, by their names",

	// Between an entry and the loop.
	"Runtime.evaluateGraph":         "modules are the runtime's, by their names",
	"Runtime.runProgram":            "the program's closure is its frame's",
	"Runtime.callHost":              "the callee and what it is given are its caller's, and then the frame's",
	"Runtime.regHostDirect":         "the callee and what it is given are in the window it lays out",
	"Runtime.callHostOther":         "the same as callHost",
	"Runtime.callOpen":              "the same as callHost",
	"Runtime.callBoundOpen":         "the target is the bound function's, its caller's, and the list the argument stack's",
	"Runtime.callClosureOpen":       "the same, or the generator's it makes",
	"Runtime.regRunFD":              "the callee and what it is given are in the window it lays out",
	"Runtime.regEnterScoped":        "the callee and what it is given are in the window",
	"Runtime.regScopedLegacy":       "the callee and what it is given are in the window",
	"Runtime.runMicrotasks":         "a job that runs is the runtime's (jobNow)",
	"Runtime.runJobIn":              "a job that runs is the runtime's (jobNow)",
	"Runtime.runJob":                "a job that runs is the runtime's (jobNow)",
	"job.call":                      "the job is the runtime's (jobNow)",
	"Runtime.resumeAwait":           "the generator is its job's, and the frame's then",
	"Runtime.innerModuleEvaluation": "modules are the runtime's, by their names",
	"Runtime.executeModuleBody":     "the module's closure is its frame's",
	"Runtime.asyncModuleFulfilled":  "modules are the runtime's, by their names",
	"Runtime.executeAsyncModule":    "the module's generator is the frame's as it runs",

	// The loops: what they read is in the frame's registers, and a handler that holds
	// more over a call calls none of these.
	"Runtime.runReg":          "the loop",
	"Runtime.runRegTyped":     "the loop of typed code",
	"Runtime.nativeRun":       "the handlers' loop",
	"Runtime.nativeLoop":      "the handlers' loop",
	"Runtime.nativeDrive":     "the handlers' loop",
	"Runtime.nativeRunTyped":  "the handlers' loop of typed code",
	"Runtime.nativeLoopTyped": "the handlers' loop of typed code",
	"nativeTypedExit":         "a handler called for the native ones",
	"nativeTypedSlow":         "a handler called for the native ones",
	"nativeCallMiss":          "a handler called for the native ones",
	"nativeCallMissTyped":     "a handler called for the native ones",
	"nativeJITCall":           "a handler called for the native ones",

	// A get by its site.
	"rsGetProp":                 "the object is in the caller's register",
	"rsGetMethod":               "the object is in the caller's register",
	"rsGetLength":               "the object is in the caller's register",
	"rsArgsLen":                 "the object is in the caller's register",
	"rsGetMethodW":              "the object is in the caller's register, which no script but the caller's own writes",
	"rsGetMethodWPrim":          "the object is in the caller's register",
	"rhCharCodeAt":              "the object is in the caller's register",
	"Runtime.regGetProp":        "the object is in the caller's register",
	"Runtime.regGetMethod":      "the object is in the caller's register",
	"Runtime.regCharCodeAt":     "the object is in the caller's register",
	"Runtime.regCharCodeAtSlow": "the object is in the caller's register",
	"Runtime.cachedGet":         "the object is in the caller's register, and the getter a property's",
	"Runtime.siteGetter":        "the getter is a property's, and then its frame's",
	"Runtime.siteValueProp":     "what is read is in the caller's register",
	"Runtime.siteProp":          "the same, or the global object, and the getter is its frame's",
	"rsGetGlobal":               "the scope is the frame's closure's",
	"rhGetGlobalOpt":            "the scope is the frame's closure's",
	"Runtime.regGetGlobal":      "the scope is the frame's closure's",
	"Runtime.regGlobalOpt":      "the scope is the frame's closure's",
	"Runtime.getGlobalAt":       "the scope is the frame's closure's",

	// A step of a loop over a generator.
	"rhIterNext":          "the cursor is in the caller's register",
	"Runtime.regIterNext": "the cursor, which has the generator, is in the caller's register",

	// Built-ins that ask (calledOpen), named by what they are called by.
	"arrayForEach":     "the array, the callback and its this are pinned",
	"generatorNext":    "the generator is its frame's this",
	"promiseConstruct": "the promise and the function that rejects it are pinned",

	// The calls of a site: callee, this and arguments are in the caller's registers.
	"rhCallW":                "all of the call is in the caller's registers",
	"rhCallWT":               "all of the call is in the caller's registers",
	"rhTCallW":               "all of the call is in the caller's registers",
	"nativeBuiltin":          "all of the call is in the caller's registers",
	"sampledBuiltin":         "all of the call is in the caller's registers",
	"Runtime.regCallMiss":    "all of the call is in the caller's registers",
	"Runtime.regCallSlow":    "all of the call is in the caller's registers",
	"Runtime.regCallThrough": "the function behind the callee, and its arguments, are laid out above them",
	"Runtime.regThroughOpen": "all of the call is in the caller's registers",
	"Runtime.regCallOpen":    "all of the call is in the caller's registers",
	"Runtime.regEnterW":      "the callee and what it is given are in the window",
	"Runtime.regEnterWTyped": "the callee and what it is given are in the window",
	"rsNewW":                 "all of the construction is in the caller's registers",
	"Runtime.regConstruct":   "the object it makes is its frame's this, in the window",
	"Runtime.constructOpen":  "all of the construction is in the caller's registers, and then the frame's",
	"Runtime.regGenCall":     "the generator is the frame's as it runs",
	"Runtime.regAsyncRun":    "the callee and what it is given are in the window",
	"Runtime.regNative":      "all of the call is in the caller's registers",
	"Runtime.regHost":        "all of the call is in the caller's registers, and then the frame's",
}

// belowClosers have the levels closed while what they call runs, by themselves or by
// one that they call for it (closedBy).
var belowClosers = map[string]string{
	"Runtime.runRegHolding":      "for a caller that may hold something",
	"Runtime.regEnterHolding":    "for a caller that may hold something",
	"Runtime.regRunFDHolding":    "for a caller that may hold something",
	"Runtime.callClosure":        "for a caller that may hold something",
	"Runtime.nativeJITExit":      "what goes on where compiled code left",
	"Runtime.jitRegRunHolding":   "compiled code, and what goes on where it left",
	"Runtime.jitRegEnterHolding": "for a caller that may hold something",
	"Runtime.jitRegLoopGoOn":     "compiled code, and what goes on where it left",
	"Runtime.jitNoteCallThrough": "it holds the entry of the site's cache that was, where there was one",
	"Runtime.regGenRun":          "but for a generator that is said to run as a level's own (generator.level)",
	"Runtime.jitLevelEnd":        "what goes on where compiled code left",
	"Runtime.nativeJITInEnd":     "what goes on where compiled code left",
	"Runtime.nativeCallbackRun":  "a callback's, from newRegCallback to end",
	"asyncModuleFulfilledFn":     "it runs what an entry does, from a job",
	"regCallback.call":           "from newRegCallback to end",
	"regCallback.callPure":       "from newRegCallback to end",
	"regCallback.callWith":       "from newRegCallback to end",
}

var closedBy = map[string]string{
	"Runtime.regGenRun":         "Runtime.runRegHolding",
	"Runtime.nativeCallbackRun": "Runtime.regCallbackOf",
	"regCallback.call":          "Runtime.regCallbackOf",
	"regCallback.callPure":      "Runtime.regCallbackOf",
	"regCallback.callWith":      "Runtime.regCallbackOf",
}

// Whoever calls the loops of the interpreter, or a host's function by its site,
// without closing the levels has read what it holds, and so has whoever calls that
// one: a new caller is not known to hold nothing, and closes them (runRegHolding) or
// gets its word above. Compiled code, and the functions of the
// JIT's that it calls, run only where they are closed; jitRegEnter, which has the
// interpreter run the frame where it enters none, holds no reference then.
func TestRunRegCallersHoldNothing(t *testing.T) {
	t.Parallel()
	var tags []string
	if jitBuilt {
		tags = []string{"quickjs_jit"}
	}
	g := readCallGraph(t, tags)
	closes := map[string]bool{}
	for o := range g.closes {
		closes[g.name(o)] = true
	}
	native := true // whether the build has native handlers, which call some of these
	for o, file := range g.files {
		if filepath.Base(file) == "native_other.go" {
			native = false
		}
		if f := filepath.Base(file); f == "jit_disabled.go" || f == "native_nojit.go" {
			continue // of a build that has no such code
		}
		if name := g.name(o); belowClosers[name] != "" && !closes[name] && !closes[closedBy[name]] {
			t.Errorf("%s is said to close the levels, and does not", name)
		}
	}
	callers := map[string]map[string]string{} // of each function, and their files
	add := func(callee, caller, file string) {
		if callers[callee] == nil {
			callers[callee] = map[string]string{}
		}
		callers[callee][caller] = filepath.Base(file)
	}
	for o, file := range g.files {
		name := g.name(o)
		for _, c := range g.calls[o] {
			if callee := g.name(c.fn); belowClosers[callee] == "" {
				add(callee, name, file)
			}
		}
		if g.handlers[o] {
			add("handlers", name, file)
		}
		if g.levels[o] {
			add("generator.level", name, file)
		}
	}
	found := map[string]string{}
	next := []string{"Runtime.sayHost", "handlers", "generator.level", "regCallback.open"}
	for len(next) != 0 {
		callee := next[0]
		next = next[1:]
		for _, caller := range slices.Sorted(maps.Keys(callers[callee])) {
			if _, ok := found[caller]; ok || belowClosers[caller] != "" {
				continue
			}
			if caller == "regColdInit" {
				continue // it writes the handlers' table, and calls none of them
			}
			found[caller] = callee
			// An entry, or a built-in, which asks what was said to it: whoever calls it
			// without a word has it run with the levels closed.
			_, entry := callers["Runtime.levelBegin"][caller]
			if _, asks := callers["Runtime.calledOpen"][caller]; !entry && !asks {
				next = append(next, caller)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(found)) {
		callee := found[name]
		if file := callers[callee][name]; openCallers[name] == "" && !strings.HasPrefix(file, "jit_") {
			way := callee
			for c := found[callee]; c != ""; c = found[c] {
				way += " > " + c
			}
			t.Errorf("%s: %s may hold a reference and calls %s", file, name, way)
		}
	}
	for name := range openCallers {
		if found[name] == "" && native {
			t.Errorf("%s calls none of them any more", name)
		}
		linked := "/internal/vm." + name
		if of, method, ok := strings.Cut(name, "."); ok {
			linked = "/internal/vm.(*" + of + ")." + method
		}
		if !holdsNothing[linked] && !holdsNothing[linked+"[...]"] {
			t.Errorf("%s is not among those known to hold nothing", name)
		}
	}
}

// What the host's code calls without a word that it holds nothing may leave a reference
// in a variable of it: another function of the host's that comes of that call has the
// levels closed, and open where the call is an entry's that says so.
func TestCallOfHostCodeThatSaysNothing(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	var got []bool
	inner := r.NewHostFunction("inner", 0, func(r *Runtime, _ Value, _ []Value, open bool) (Value, error) {
		got = append(got, open)
		return Undefined, nil
	})
	var fn Value
	host := r.NewHostFunction("host", 0, func(r *Runtime, _ Value, _ []Value, open bool) (Value, error) {
		r.HostCode(open)
		defer r.HostBack(open)
		for _, callee := range []Value{inner, fn} {
			if _, err := r.Call(callee, Undefined, nil); err != nil {
				return Undefined, err
			}
		}
		var g EntryGuard
		r.EnterGuard(true, &g, nil)
		defer g.Exit()
		r.SayEntry(&g)
		_, err := r.Call(fn, Undefined, nil)
		g.Complete()
		return Undefined, err
	})
	for name, fn := range map[string]Value{"inner": inner, "host": host} {
		if err := r.SetProp(Obj(r.Global()), r.Intern(name), fn); err != nil {
			t.Fatal(err)
		}
	}
	var err error
	if fn, err = r.Run(compileForTest(t, "var fn = function () { inner(); }; fn")); err != nil {
		t.Fatal(err)
	}
	var g EntryGuard
	r.EnterGuard(true, &g, nil)
	defer g.Exit()
	r.SayEntry(&g)
	if _, err := r.Run(compileForTest(t, "host()")); err != nil {
		t.Fatal(err)
	}
	g.Complete()
	if want := []bool{false, false, true}; !slices.Equal(got, want) {
		t.Errorf("the levels are open %v, want %v", got, want)
	}
}

// The same of a host's function that is reached with no script between: by a constructor of
// the engine's, a getter, a conversion, a callback of a built-in's and a proxy's trap. Those
// that call it may hold a reference, and what it calls is entered as under them, though it
// says that it holds none itself. The host's code around it has the runtime alone after each.
func TestHostCodeReachedWithNoScriptBetween(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	inners, below := 0, 0
	see := r.NewHostFunction("see", 0, func(_ *Runtime, _ Value, _ []Value, open bool) (Value, error) {
		if below++; open {
			t.Error("a function below one that is not entered open is entered open")
		}
		return Undefined, nil
	})
	var script Value
	inner := r.NewHostFunction("inner", 0, func(r *Runtime, _ Value, _ []Value, open bool) (Value, error) {
		if inners++; open {
			t.Error("the function is entered open")
		}
		r.HostCode(open)
		var g EntryGuard
		r.EnterGuard(true, &g, nil)
		defer g.Exit()
		r.SayEntry(&g)
		_, err := r.Call(script, Undefined, nil)
		g.Complete()
		if !r.HostBack(open) {
			t.Error("the function is said not to have had the runtime alone")
		}
		return Int(1), err
	})
	plain := r.NewFunction("plain", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
		return r.Call(inner, Undefined, nil)
	})
	// One of the engine's own kind, that has the host's code called by itself.
	enters := r.NewFunction("enters", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
		inners++
		var g EntryGuard
		r.EnterGuard(true, &g, nil)
		defer g.Exit()
		r.SayEntry(&g)
		v, err := r.Call(script, Undefined, nil)
		g.Complete()
		return v, err
	})
	for name, fn := range map[string]Value{"see": see, "inner": inner, "plain": plain, "enters": enters} {
		if err := r.SetProp(Obj(r.Global()), r.Intern(name), fn); err != nil {
			t.Fatal(err)
		}
	}
	global := func(name string) Value {
		v, err := r.GetProp(Obj(r.Global()), r.Intern(name))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	ways := []struct {
		name string
		call func() error
	}{
		{"new Promise(inner)", func() error { _, err := r.Construct(global("Promise"), []Value{inner}); return err }},
		{"a getter", func() error { _, err := r.GetProp(global("object"), r.Intern("got")); return err }},
		{"a getter of the engine's kind", func() error { _, err := r.GetProp(global("object"), r.Intern("plain")); return err }},
		{"a getter that enters", func() error { _, err := r.GetProp(global("object"), r.Intern("enters")); return err }},
		{"toString", func() error { _, err := r.ToString(global("object")); return err }},
		{"valueOf", func() error { _, err := r.ToNumber(global("object")); return err }},
		{"a proxy's trap", func() error { _, err := r.GetProp(global("proxy"), r.Intern("x")); return err }},
		{"a callback of Array.from", func() error {
			from, err := r.GetProp(global("Array"), r.Intern("from"))
			if err == nil {
				_, err = r.Call(from, global("Array"), []Value{global("one"), inner})
			}
			return err
		}},
		{"a script", func() error { _, err := r.Call(global("calls"), Undefined, nil); return err }},
	}
	host := r.NewHostFunction("host", 0, func(r *Runtime, _ Value, _ []Value, open bool) (Value, error) {
		if !open {
			t.Error("the host's function is not entered open")
		}
		for _, w := range ways {
			was, wasBelow := inners, below
			r.HostCode(open)
			if err := w.call(); err != nil {
				t.Errorf("%s: %v", w.name, err)
			}
			if !r.HostBack(open) {
				t.Errorf("%s: the host's code is said not to have had the runtime alone", w.name)
			}
			if inners != was+1 || below != wasBelow+1 {
				t.Errorf("%s: the function ran %d times, and what it calls %d; want each once", w.name, inners-was, below-wasBelow)
			}
		}
		return Undefined, nil
	})
	if err := r.SetProp(Obj(r.Global()), r.Intern("host"), host); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(compileForTest(t, `var object = { toString: inner, valueOf: inner }, one = [1]
		Object.defineProperty(object, "got", { get: inner })
		Object.defineProperty(object, "plain", { get: plain })
		Object.defineProperty(object, "enters", { get: enters })
		var proxy = new Proxy({}, { get: inner }), calls = function () { inner() }, script = function () { see() }`)); err != nil {
		t.Fatal(err)
	}
	script = global("script")
	var g EntryGuard
	r.EnterGuard(true, &g, nil)
	defer g.Exit()
	r.SayEntry(&g)
	if _, err := r.Run(compileForTest(t, "host()")); err != nil {
		t.Fatal(err)
	}
	g.Complete()
}

// What an entry says of itself is taken once: what it does after the call it said it
// for is not known to hold nothing.
func TestAnEntrySaysItOnce(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	var seen []uint32
	see := r.NewHostFunction("see", 0, func(r *Runtime, _ Value, _ []Value, open bool) (Value, error) {
		if !open {
			t.Error("the host's function is not entered open")
		}
		return Undefined, nil
	})
	if err := r.SetProp(Obj(r.Global()), r.Intern("see"), see); err != nil {
		t.Fatal(err)
	}
	fn := compileForTest(t, "(function () { see() })()")
	var g EntryGuard
	r.EnterGuard(true, &g, nil)
	defer g.Exit()
	arrow, err := r.Run(compileForTest(t, "() => see()"))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.SetProp(Obj(r.Global()), r.Intern("arrow"), arrow); err != nil { // which keeps it
		t.Fatal(err)
	}
	for _, call := range []func() error{
		func() error { _, err := r.Run(fn); return err },
		func() error { _, err := RunProgram[struct{}](r, fn); return err },
		func() error { _, err := r.Call(arrow, Undefined, nil); return err },
		r.DrainJobs,
	} {
		r.SayEntry(&g)
		if err := call(); err != nil {
			t.Fatal(err)
		}
		seen = append(seen, r.below)
	}
	if slices.ContainsFunc(seen, func(b uint32) bool { return b != belowHolds }) {
		t.Errorf("after the calls it is %v, want %d each", seen, belowHolds)
	}
	g.Complete()
}

// The host's code that recovers a panic of a call it made has the runtime alone all
// the same: the panic that is known goes on, and not one of two goroutines.
func TestHostBackAfterARecoveredPanic(t *testing.T) {
	t.Parallel()
	for _, panics := range []bool{false, true} {
		r := newTestRuntime(t, Config{})
		called := r.NewFunction("called", 0, func(*Runtime, Value, []Value) (Value, error) {
			if panics {
				panic("planted")
			}
			return Undefined, nil
		})
		var alone bool
		host := r.NewHostFunction("host", 0, func(r *Runtime, _ Value, _ []Value, open bool) (Value, error) {
			if !open {
				t.Error("the host's function is not entered open")
			}
			depth := r.FrameDepth()
			r.HostCode(open)
			func() {
				defer func() { recover() }()
				r.Call(called, Undefined, nil) // with no guard, which would put the state back
			}()
			alone = r.HostBack(open)
			r.unwoundCheck(depth) // which ends the script here, as whoever runs the host's code does
			return Undefined, nil
		})
		for name, fn := range map[string]Value{"called": called, "host": host} {
			if err := r.SetProp(Obj(r.Global()), r.Intern(name), fn); err != nil {
				t.Fatal(err)
			}
		}
		code := compileForTest(t, "host()")
		func() {
			defer func() {
				if p := recover(); (p != nil) != panics {
					t.Errorf("a panic %v: the call ends with the panic %v", panics, p)
				}
			}()
			var g EntryGuard
			r.EnterGuard(true, &g, nil)
			defer g.Exit()
			r.SayEntry(&g)
			if _, err := r.Run(code); err != nil {
				t.Error(err)
			}
			g.Complete()
		}()
		if !alone {
			t.Errorf("a panic %v: the host's code is said not to have had the runtime alone", panics)
		}
	}
}
