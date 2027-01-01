//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strings"
	"testing"
)

// forwardPastSetup's run is a forwarder, as a class library's constructors
// are -- this.initialize.apply(this, arguments) -- which drive calls on
// objects of eight initialize functions, more than a call calls natively
// (jitCallTargets): sloppy and strict, an arrow, one that reads its
// arguments object and one given fewer arguments than it has parameters.
const forwardPastSetup = `
	var log = []
	function run() { return this.initialize.apply(this, arguments) }
	function P(init) { return { initialize: init, run: run } }
	var objs = [
		P(function (a, b) { return a + b }), P(function (a, b) { return a * b }), P(function (a) { return a - 1 }),
		P(function (a, b, c) { return '' + a + b + c }), P(function () { return arguments.length }),
		P(function (a, b) { 'use strict'; return [a, b, typeof this].join('-') }), P((a, b) => { log.push(a); return log.length }),
		P(function (a, b) { return this.initialize === undefined }),
	]
	function drive(n) { var s = ''; for (var i = 0; i < n; i++) s += objs[i % objs.length].run(i, 2) + ','; return s + log.length }
`

// A forwarding call that meets more functions than it calls natively calls
// any other through its link, as a generic call does (mir's
// genWindowForward), its frame's arguments copied to the callee's: once
// the callees have code, no call of Go at the forward, where each of them
// had been Go's (RayTrace's Class.create forwarder, 104 a run). Each answer
// is the interpreter's, with the collector idle and marking.
func TestJITForwardPastItsTargets(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		name := "idle"
		if marking {
			name = "marking"
		}
		t.Run(name, func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			want := newTestRuntime(t, Config{})
			t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
			r := jitRuntimeForTest(t, Config{JIT: true})
			r.SetJITReport(true)
			for _, rt := range []*Runtime{want, r} {
				if _, err := rt.Run(compileForTest(t, forwardPastSetup)); err != nil {
					t.Fatal(err)
				}
			}
			forwards := func() (n uint64) {
				for op, k := range r.RegNativeStats().GoCallOps {
					if strings.HasPrefix(op, "apply_args") {
						n += k
					}
				}
				return n
			}
			var warm uint64
			for i := range 80 {
				if i == 40 {
					warm = forwards()
				}
				src := "''+drive(30)"
				wv, werr := want.Run(compileForTest(t, src))
				gv, gerr := r.Run(compileForTest(t, src))
				if werr != nil || gerr != nil {
					t.Fatalf("round %d: error %v, interpreter's %v", i, gerr, werr)
				}
				if r.strGo(gv.String()) != want.strGo(wv.String()) {
					t.Fatalf("round %d: got %s, interpreter %s", i, r.strGo(gv.String()), want.strGo(wv.String()))
				}
			}
			if n := forwards() - warm; n != 0 {
				t.Errorf("%d calls of Go at the forward once warm; want none", n)
			}
			if e := jitCodeEntryNamedForTest(r, "run"); e == nil || e.ssaStats.entries == 0 && e.ssaStats.goCalls == 0 {
				t.Errorf("run has no native code")
			}
		})
	}
}

// genericArgsSetup has a call and a forwarding call meet eight functions,
// more than either calls natively (jitCallTargets): CALLEE, which keeps
// its arguments -- reads arguments, has a rest parameter, hands them on --
// and seven that read nothing of their arguments past their parameters.
// The forwarding call meets CALLEE first, before it has code, which its
// targets, settled once, had not counted then; the call meets it last,
// past the four it calls natively. Each is given one, two and three
// arguments.
const genericArgsSetup = `
	function run() { return this.initialize.apply(this, arguments) }
	function P(init) { return { initialize: init, run: run } }
	function inner(a, b) { return a + '|' + b }
	var callee = CALLEE
	var fns = [
		function (a, b) { return a + b }, function (a, b) { return a * b }, function (a) { return a - 1 },
		function (a, b, c) { return '' + a + b + c }, function (a, b) { return a - b }, function (a) { return typeof a },
		function (a, b) { 'use strict'; return [a, b].length }, callee,
	]
	var objs = [callee].concat(fns.slice(0, 7)).map(P)
	function fwd(n) { var s = ''; for (var i = 0; i < n; i++) { var o = objs[i % objs.length]; s += o.run(i) + ',' + o.run(i, 2) + ',' + o.run(i, 2, 3) + ';' } return s }
	function call(n) { var s = ''; for (var i = 0; i < n; i++) { var f = fns[i % fns.length]; s += f(i) + ',' + f(i, 2) + ',' + f(i, 2, 3) + ';' } return s }
`

// jitGenericArgsRun runs genericArgsSetup with callee: its forwarding
// call's drive (fwd), its call's (call) and calls of callee itself, each
// answer the interpreter's, with the collector idle and marking; and, where
// native says, no call of Go at either once warm: the generic call and the
// generic forward make the callee natively, its arguments and their count
// in its context.
func jitGenericArgsRun(t *testing.T, callee string, native bool) {
	for _, marking := range []bool{false, true} {
		name := "idle"
		if marking {
			name = "marking"
		}
		t.Run(name, func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			want := newTestRuntime(t, Config{})
			t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
			r := jitRuntimeForTest(t, Config{JIT: true})
			r.SetJITReport(true)
			setup := strings.Replace(genericArgsSetup, "CALLEE", callee, 1)
			for _, rt := range []*Runtime{want, r} {
				if _, err := rt.Run(compileForTest(t, setup)); err != nil {
					t.Fatal(err)
				}
			}
			goCalls := func(prefix string) (n uint64) {
				for op, k := range r.RegNativeStats().GoCallOps {
					if strings.HasPrefix(op, prefix) {
						n += k
					}
				}
				return n
			}
			var forwards, calls uint64
			for i := range 80 {
				if i == 40 {
					forwards, calls = goCalls("apply_args"), goCalls("call_w")
				}
				for _, src := range []string{"''+fwd(30)", "''+call(30)", "''+callee(1)+callee(1,2)+callee(1,2,3)"} {
					wv, werr := want.Run(compileForTest(t, src))
					gv, gerr := r.Run(compileForTest(t, src))
					if werr != nil || gerr != nil {
						t.Fatalf("round %d, %s: error %v, interpreter's %v", i, src, gerr, werr)
					}
					if r.strGo(gv.String()) != want.strGo(wv.String()) {
						t.Fatalf("round %d, %s: got %s, interpreter %s", i, src, r.strGo(gv.String()), want.strGo(wv.String()))
					}
				}
			}
			if !native {
				return
			}
			if n := goCalls("apply_args") - forwards; n != 0 {
				countErrorf(t, "%d calls of Go at the forward once warm; want none", n)
			}
			if n := goCalls("call_w") - calls; n != 0 {
				countErrorf(t, "%d calls of Go at the call once warm; want none", n)
			}
			for _, fn := range []string{"fwd", "call", "run"} {
				if e := jitCodeEntryNamedForTest(r, fn); e == nil || e.ssaStats.entries == 0 && e.ssaStats.goCalls == 0 && e.ssaStats.calleeGoCalls == 0 {
					countErrorf(t, "%s has no native code", fn)
				}
			}
		})
	}
}

// A call and a forwarding call past the functions they call natively make
// a function that keeps its arguments through its link, as any other
// (mir's genericCheck, genWindowSetup and genWindowForward): its arguments
// and their count written to its context, as a call compiled for it gives
// them -- copied from the call's window, or from the forwarding frame's
// own context. Each had been Go's at every call, whichever came first: a
// callee met before it had code was past a forward's settled targets for
// good.
func TestJITGenericCallKeepsArguments(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct{ name, callee string }{
		{"length", "function () { return arguments.length }"},
		{"sum", "function () { var s = 0; for (var i = 0; i < arguments.length; i++) s += arguments[i]; return s }"},
		{"rest", "function (a, ...r) { return a + ':' + r.length + ':' + r[0] }"},
		{"strict", "function () { 'use strict'; return arguments.length + ':' + arguments[0] }"},
		{"mapped", "function (a, b) { return a + ':' + arguments[0] + ':' + arguments.length + ':' + b }"},
		{"forwards", "function () { 'use strict'; return inner.apply(this, arguments) }"},
	} {
		t.Run(c.name, func(t *testing.T) { jitGenericArgsRun(t, c.callee, true) })
	}
}

// What a callee a generic call or a generic forward makes writes to its
// arguments is what the interpreter makes of it: a sloppy function's
// arguments[0] and its first parameter one binding, written either way,
// while an argument not given is no parameter's; a strict function's
// arguments object and its parameters apart; a rest parameter an array of
// its own -- of one, two and three arguments, past and short of the
// parameters. A sloppy function whose arguments object would alias a
// parameter it writes has no code (compile's argumentsOwn), and a strict
// one that writes its arguments object leaves native code there: both are
// Go's at each call, wherever a call meets them, so that only their
// answers are checked; the rest parameter's runs natively.
func TestJITGenericCallWritesArguments(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct {
		name, callee string
		native       bool
		answers      [3]string // of one, two and three arguments
	}{
		{"mapped", `function (a, b) { arguments[0] = 'A'; var x = a; a = 'B'; var y = arguments[0]; arguments[1] = 'C';
			return x + '/' + y + '/' + b + '/' + arguments[1] + '/' + arguments.length + '/' + arguments[2] }`, false,
			[3]string{"A/B/undefined/C/1/undefined", "A/B/C/C/2/undefined", "A/B/C/C/3/3"}},
		{"strict", `function (a, b) { 'use strict'; arguments[0] = 'A'; var x = a; a = 'B';
			return x + '/' + arguments[0] + '/' + b + '/' + arguments.length + '/' + arguments[2] }`, false,
			[3]string{"1/A/undefined/1/undefined", "1/A/2/2/undefined", "1/A/2/3/3"}},
		{"rest", `function (a, ...r) { r[0] = 'Z'; a = 'Q'; return a + '/' + r.length + '/' + r[0] + '/' + r[1] + '/' + arguments.length + '/' + arguments[0] }`, true,
			[3]string{"Q/1/Z/undefined/1/1", "Q/1/Z/undefined/2/1", "Q/2/Z/3/3/1"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			// The semantics the comparison holds both runtimes to.
			want := newTestRuntime(t, Config{})
			t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
			if _, err := want.Run(compileForTest(t, strings.Replace(genericArgsSetup, "CALLEE", c.callee, 1))); err != nil {
				t.Fatal(err)
			}
			for i, src := range []string{"''+callee(1)", "''+callee(1,2)", "''+callee(1,2,3)"} {
				v, err := want.Run(compileForTest(t, src))
				if err != nil || want.strGo(v.String()) != c.answers[i] {
					t.Fatalf("%s: %v, %v; want %s", src, v, err, c.answers[i])
				}
			}
			jitGenericArgsRun(t, c.callee, c.native)
		})
	}
}
