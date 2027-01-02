package vm

import (
	"os"
	"reflect"
	"runtime"
	"strings"
)

// Where the check of how Go lays out a goroutine's stack has failed, no
// collection reads it (heap.ScansStack). Go code that waits for script may
// have references in variables that nothing else has, so that one is made only
// while none such waits: the calls under way, which Go lists, are all of
// functions known to have none (holdsNothing). A built-in is not among them,
// nor an operator's slow path; the interpreter's calls of a function are, and
// so a script's own loops collect.
//
// It costs the runtimes that do scan nothing. Those that do not walk the
// goroutine's calls when a collection is due.

// mayCollect reports whether a collection may be made here, as far as what Go
// code may hold goes.
func (r *Runtime) mayCollect() bool {
	return r.heap.NoGC() == 0 && (r.heap.ScansStack() || r.nothingHeld())
}

// noStackScanDefault has every runtime of the process run as where the check has
// failed, for a tool's or a test run's sake; a test says so of a runtime
// (testConfig).
var noStackScanDefault = os.Getenv("QJS_NOSTACKSCAN") == "1"

// nothingHeld reports whether every function of the engine under way, down to
// the outermost entry of the host's (EnterEntry), holds no reference that a
// collection would not find. Below that entry are the host's own functions,
// whose Values have roots; of what waits below those the entry itself has asked
// (Runtime.below).
func (r *Runtime) nothingHeld() bool {
	if !engineNamed {
		return false
	}
	var first [64]uintptr
	for skip, pcs := 2, first[:]; ; {
		n := runtime.Callers(skip, pcs)
		for _, pc := range pcs[:n] {
			if name := r.unlistedAt(pc); name != "" {
				in, ok := strings.CutPrefix(name, r.entered)
				return ok && r.entered != "" && (in == "" || in[0] == '.')
			}
		}
		if n < len(pcs) {
			// An entry not met is another goroutine's.
			return r.entryDepth == 0 || r.entered == ""
		}
		// Go goes through the calls from the top each time, so that a list as long as
		// the last would take the square of their number.
		skip, pcs = skip+n, make([]uintptr, 4*n)
	}
}

// openEntries are the functions of the public API that say of their entries that
// they hold nothing (SayEntry): what they give the script is pinned, and what they
// have of its answer has a root or a pin before anything else runs.
var openEntries = map[string]bool{
	".Value.CallWithThis":    true,
	".(*Runtime).runCode":    true,
	".(*Runtime).runJobs":    true,
	".(*Runtime).evalModule": true,
}

// WhoHolds is the first function of the engine's under way on this goroutine that
// is not known to hold nothing (holdsNothing), and "" where there is none down to
// the innermost entry, whose own caller was asked about as it ran open: what
// Runtime.below says of the calls, read from the calls themselves. Those of the
// public API between an entry and the host's code that makes it have Values, which
// have roots.
func (r *Runtime) WhoHolds() string {
	var pcs [64]uintptr
	public := false
	for skip := 2; ; skip += len(pcs) {
		n := runtime.Callers(skip, pcs[:])
		frames := runtime.CallersFrames(pcs[:n])
		for more := n != 0; more; {
			var f runtime.Frame
			f, more = frames.Next()
			name, ok := strings.CutPrefix(f.Function, enginePath)
			switch {
			case !ok || strings.HasPrefix(name, "_test."):
				if public {
					// The host's code that made the entry, which ran open too, or
					// is the outermost.
					return ""
				}
			case openEntries[name]:
				public = true
			case holdsNothing[name]:
				public = false
			case strings.HasPrefix(name, "/internal/"), strings.HasPrefix(name, "/wasm/"), name[0] == '.' && !public:
				return name
			}
		}
		if n < len(pcs) {
			return ""
		}
	}
}

// enteredBy is the function of the public API that makes an entry
// (EnterEntry), for the outermost of which nothingHeld looks.
func (r *Runtime) enteredBy() string {
	var pcs [16]uintptr
	for _, pc := range pcs[:runtime.Callers(2, pcs[:])] {
		if name := r.unlistedAt(pc); name != "" && !strings.HasSuffix(name, ".enterHost") {
			return name
		}
	}
	return ""
}

const enginePath = "github.com/go-quickjs/go-quickjs"

// engineNamed is false in a program whose functions have been given other names
// (an obfuscator does), where nothing tells the engine's from the host's.
var engineNamed = strings.HasPrefix(goFuncName((*Runtime).InRealm), enginePath)

// goFuncName is the name a list of calls has for the function fn.
func goFuncName(fn any) string { return runtime.FuncForPC(reflect.ValueOf(fn).Pointer()).Name() }

// unlistedAt is the function of the engine, without enginePath, that is under
// way where a call returns to pc, and "" where that is the host's or known to
// hold nothing: asked of Go once for each.
func (r *Runtime) unlistedAt(pc uintptr) string {
	name, known := r.unlisted[pc]
	if !known {
		name = unlistedAt(pc)
		if r.unlisted == nil {
			r.unlisted = map[uintptr]string{}
		}
		r.unlisted[pc] = name
	}
	return name
}

func unlistedAt(pc uintptr) string {
	frames := runtime.CallersFrames([]uintptr{pc})
	for more := true; more; {
		var f runtime.Frame
		f, more = frames.Next()
		if name, ok := strings.CutPrefix(f.Function, enginePath); ok && !holdsNothing[name] {
			return name
		}
	}
	return ""
}

// holdsNothing are the functions that keep, over a call that may run script,
// only what the frames, the value stack or a handle have too. A function that
// is not here holds collections off for as long as it is under way, which is
// always safe: one is added once each of its calls has been read.
var holdsNothing = map[string]bool{
	// A script, its frames and the loop that runs them.
	"/internal/vm.(*Runtime).Run":               true,
	"/internal/vm.(*Runtime).RunIn":             true,
	"/internal/vm.(*Runtime).InRealm":           true,
	".(*Runtime).runCode.func1":                 true, // what runCode gives InRealm
	"/internal/vm.RunProgram[...]":              true,
	"/internal/vm.(*Runtime).Call":              true,
	"/internal/vm.(*Runtime).Construct":         true,
	"/internal/vm.(*Runtime).run":               true,
	"/internal/vm.(*Runtime).runFD":             true,
	"/internal/vm.(*Runtime).regRunFD":          true,
	"/internal/vm.(*Runtime).regEnterScoped":    true,
	"/internal/vm.(*Runtime).regEnterW":         true,
	"/internal/vm.(*Runtime).regRestartRun":     true,
	"/internal/vm.(*Runtime).runReg":            true,
	"/internal/vm.(*Runtime).nativeRun":         true,
	"/internal/vm.(*Runtime).nativeLoop":        true,
	"/internal/vm.(*Runtime).nativeDrive":       true,
	"/internal/vm.(*Runtime).nativeEnd":         true,
	"/internal/vm.(*Runtime).nativeEndFrame":    true,
	"/internal/vm.(*Runtime).nativeRestart":     true,
	"/internal/vm.(*Runtime).nativeRestartDeep": true,
	"/internal/vm.nativeCallH":                  true,
	"/internal/vm.nativeCallMiss":               true,

	// The same of typed code.
	"/internal/vm.(*Runtime).regEnterWTyped":  true,
	"/internal/vm.(*Runtime).runRegTyped":     true,
	"/internal/vm.(*Runtime).nativeRunTyped":  true,
	"/internal/vm.(*Runtime).nativeLoopTyped": true,
	"/internal/vm.nativeTypedExit":            true,
	"/internal/vm.nativeTypedSlow":            true,
	"/internal/vm.nativeCallMissTyped":        true,
	"/internal/vm.rhTCallW":                   true,

	// What a build with the JIT runs a function through, compiled or not: a
	// runtime whose collector cannot read the stack has no compiled code.
	"/internal/vm.(*Runtime).jitRegEnter": true,
	"/internal/vm.(*Runtime).runRegFor":   true,

	// The polls of a back edge.
	"/internal/vm.(*Runtime).regBackEdge": true,
	"/internal/vm.regJumpSlow":            true,
	"/internal/vm.rsJmp":                  true,
	"/internal/vm.rsJump":                 true,
	"/internal/vm.rsTruth":                true,
	"/internal/vm.rsJBool":                true,
	"/internal/vm.rsCompare":              true,
	"/internal/vm.rsStrictEq":             true,
	"/internal/vm.rsJTypeof":              true,
	"/internal/vm.rsNull":                 true,

	// Calls: the callee and what it is given are in its frame.
	"/internal/vm.(*Runtime).regCallMiss":          true,
	"/internal/vm.(*Runtime).regCallSlow":          true,
	"/internal/vm.(*Runtime).regCallThrough":       true,
	"/internal/vm.(*Runtime).regCall":              true,
	"/internal/vm.(*Runtime).regDirect":            true,
	"/internal/vm.(*Runtime).callThrough":          true,
	"/internal/vm.(*Runtime).callDirect":           true,
	"/internal/vm.(*Runtime).call":                 true,
	"/internal/vm.(*Runtime).callObject":           true,
	"/internal/vm.(*Runtime).callClosure":          true,
	"/internal/vm.(*Runtime).callBound":            true,
	"/internal/vm.rhCallW":                         true,
	"/internal/vm.rhCallWT":                        true,
	"/internal/vm.(*Runtime).runRegHolding":        true,
	"/internal/vm.(*Runtime).callClosureOpen":      true,
	"/internal/vm.(*Runtime).regRunFDHolding":      true,
	"/internal/vm.(*Runtime).regEnterHolding":      true,
	"/internal/vm.(*Runtime).regCallOpen":          true,
	"/internal/vm.(*Runtime).callHost":             true,
	"/internal/vm.(*Runtime).callHostOther":        true,
	"/internal/vm.(*Runtime).callOpen":             true,
	"/internal/vm.(*Runtime).constructOpen":        true,
	"/internal/vm.(*Runtime).callBoundOpen":        true,
	"/internal/vm.(*Runtime).regHostDirect":        true,
	"/internal/vm.(*Runtime).regThroughOpen":       true,
	"/internal/vm.(*Runtime).jitNoteCallThrough":   true, // of a site with no entry yet: it closes the levels else
	"/internal/vm.(*Runtime).runProgram":           true,
	"/internal/vm.(*Runtime).regScopedLegacy":      true,
	"/internal/vm.sampledBuiltin":                  true,
	"/internal/vm.nativeJITCall":                   true,
	"/internal/vm.(*Runtime).runJobIn":             true,
	"/internal/vm.(*Runtime).asyncModuleFulfilled": true,

	// A function of the host's: its frame has the callee, its this and what it is
	// given, and what the host's code is given instead has roots.
	"/internal/vm.(*Runtime).CallPinned":            true, // pinned by CallWithThis, all of them
	"/internal/vm.(*Runtime).HostCode":              true,
	"/internal/vm.(*Runtime).regHost":               true,
	"/internal/vm.(*Runtime).regNative":             true,
	"/internal/vm.nativeBuiltin":                    true,
	"/internal/vm.(*Runtime).callNative":            true,
	"/internal/vm.heldWatched.func1":                true,
	"/internal/vm.hostFunc[...].func1":              true,
	"/internal/vm.(*Runtime).NewHostFunction.func1": true,
	".wrapGoFunc.func1":                             true,
	".(*goCall).call":                               true,

	// A get: the object is in a register of its site's, and the getter is a property's.
	"/internal/vm.rsGetProp":                    true,
	"/internal/vm.rsGetMethod":                  true,
	"/internal/vm.rsGetLength":                  true,
	"/internal/vm.rsArgsLen":                    true,
	"/internal/vm.rsGetMethodW":                 true,
	"/internal/vm.rsGetMethodWPrim":             true,
	"/internal/vm.rhCharCodeAt":                 true,
	"/internal/vm.rsGetGlobal":                  true, // of the closure's scope
	"/internal/vm.rhGetGlobalOpt":               true,
	"/internal/vm.nativeBLProp":                 true, // baseline code has every value in the frame's window
	"/internal/vm.(*Runtime).regGetProp":        true,
	"/internal/vm.(*Runtime).regGetMethod":      true,
	"/internal/vm.(*Runtime).regCharCodeAt":     true,
	"/internal/vm.(*Runtime).regCharCodeAtSlow": true,
	"/internal/vm.(*Runtime).regGetGlobal":      true,
	"/internal/vm.(*Runtime).regGlobalOpt":      true,
	"/internal/vm.(*Runtime).getGlobalAt":       true,
	"/internal/vm.(*Runtime).cachedGet":         true,
	"/internal/vm.(*Runtime).siteGetter":        true,
	"/internal/vm.(*Runtime).siteValueProp":     true,
	"/internal/vm.(*Runtime).siteProp":          true,

	// A step of a loop over a generator: the cursor is in a register of its loop's.
	"/internal/vm.rhIterNext":             true,
	"/internal/vm.(*Runtime).regIterNext": true,
	"/internal/vm.(*Runtime).regGenStep":  true,
	"/internal/vm.(*Runtime).regGenNext":  true,

	// Built-ins: what they go on with is their frame's, or in a handle.
	"/internal/vm.arrayForEach":                 true,
	"/internal/vm.(*regCallback).call":          true,
	"/internal/vm.(*Runtime).callSafepoint":     true, // the argument stack has the call it is given
	"/internal/vm.(*Runtime).nativeCallbackRun": true,
	"/internal/vm.generatorNext":                true,
	"/internal/vm.promiseConstruct":             true,

	// Constructors: the object made is in a handle, or its frame's this.
	"/internal/vm.(*Runtime).regConstruct":        true,
	"/internal/vm.(*Runtime).construct":           true,
	"/internal/vm.(*Runtime).constructWithTarget": true,
	"/internal/vm.rsNewW":                         true,

	// Async functions, which the jobs under way have, and the jobs.
	"/internal/vm.(*Runtime).regGenCall":    true,
	"/internal/vm.(*Runtime).regAsyncRun":   true,
	"/internal/vm.(*Runtime).runAsync":      true,
	"/internal/vm.(*Runtime).stepAsync":     true,
	"/internal/vm.(*Runtime).resume":        true,
	"/internal/vm.(*Runtime).resumeFull":    true,
	"/internal/vm.(*Runtime).resumeFrame":   true,
	"/internal/vm.(*Runtime).resumeAwait":   true,
	"/internal/vm.(*Runtime).regGenResume":  true,
	"/internal/vm.(*Runtime).regGenRun":     true,
	"/internal/vm.(*Runtime).DrainJobs":     true,
	"/internal/vm.(*Runtime).runMicrotasks": true,
	"/internal/vm.(*Runtime).runJob":        true,
	"/internal/vm.(*job).call":              true,
	"/internal/vm.(*Runtime).runHostJob":    true,
	"/internal/vm.(*Runtime).hostCall":      true,
	".(*AsyncWork).Post.func1":              true,

	// Modules, which the runtime's list has.
	"/internal/vm.(*Runtime).Link":                  true,
	"/internal/vm.(*Runtime).linkLoaded":            true,
	"/internal/vm.(*Runtime).EvaluateModule":        true,
	"/internal/vm.(*Runtime).evaluateGraph":         true,
	"/internal/vm.(*Runtime).innerModuleEvaluation": true,
	"/internal/vm.(*Runtime).executeModuleBody":     true,
	"/internal/vm.(*Runtime).executeAsyncModule":    true,

	// The question itself, and an entry's.
	"/internal/vm.(*Runtime).EnterEntry":       true,
	"/internal/vm.(*Runtime).EnterGuard":       true,
	"/internal/vm.(*Runtime).enterGoroutine":   true,
	"/internal/vm.(*Runtime).entrySafepoint":   true,
	"/internal/vm.(*Runtime).catchUp":          true,
	"/internal/vm.(*Runtime).nestedSafepoint":  true,
	"/internal/vm.(*EntryGuard).exit":          true,
	"/internal/vm.(*EntryGuard).Exit":          true,
	"/internal/vm.(*EntryGuard).ExitTo":        true,
	"/internal/vm.(*Runtime).enteredBy":        true,
	"/internal/vm.(*Runtime).checkedSafepoint": true,
	"/internal/vm.(*Runtime).safepointGC":      true,
	"/internal/vm.(*Runtime).spaceSpent":       true,
	"/internal/vm.(*Runtime).mayCollect":       true,
	"/internal/vm.(*Runtime).GC":               true,
	"/internal/vm.(*Runtime).PollGoGC":         true,
}

// listHoldsNothing lists a function that is a variable's value, which has a
// name of the compiler's.
func listHoldsNothing(fn any) {
	holdsNothing[strings.TrimPrefix(goFuncName(fn), enginePath)] = true
}
