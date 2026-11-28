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
				if gv.String().Go() != wv.String().Go() {
					t.Fatalf("round %d: got %s, interpreter %s", i, gv.String().Go(), wv.String().Go())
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
