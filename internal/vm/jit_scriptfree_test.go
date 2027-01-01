//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// TestJITScriptFreeOpEntersScript has each of native code's calls of Go
// run a script function first (goCallWork), as a Go operation wrongly
// taken to run no script would: in the verifier's build, the first such
// operation that is neither a call nor an instruction of the frame's
// panics (jitHostCallScriptFree, verifyScriptEntered).
func TestJITScriptFreeOpEntersScript(t *testing.T) {
	t.Parallel()
	if !verifyWindows {
		t.Skip("the check is the verifier's build's (quickjs_verify)")
	}
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true})
	defer r.Close()
	r.jitCallThreshold, r.jitICThreshold = 1, 1
	r.jitStress = jitStressConfig{threshold: true}
	if _, err := r.Run(compileForTest(t, "var x = 0\nfunction bump() { x++ }\nfunction f(n) { let s = ''; for (let i = 0; i < n; i++) s = s + i; return s.length + x }")); err != nil {
		t.Fatal(err)
	}
	bump := jitGlobalClosureForTest(r, "bump")
	if bump == nil {
		t.Fatal("no bump")
	}
	fn, _ := r.GetProp(Obj(r.Global()), r.Intern("bump"))
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.goCallWork = func() { r.callObject(fn.Object(), Undefined, nil, Undefined) }
	})
	msg := func() (msg string) {
		defer func() {
			if v := recover(); v != nil {
				msg = fmt.Sprint(v)
			}
		}()
		if _, err := r.Run(compileForTest(t, "f(300)")); err != nil {
			return err.Error()
		}
		return ""
	}()
	if !strings.Contains(msg, "script entered under Go operation") {
		t.Fatalf("script entered under a Go operation taken to run none: %q", msg)
	}
}

// TestJITHostFunctionNoLeaf pins why the script-free check need not reach
// a host's functions: of the operations taken to run no script only a
// leaf's call (GoLeaf) calls a function, and jitLeafOf refuses one with no
// leaf op (elemOp), which NewFunction's (newNativeFunc) never has. A host's
// function put in the place of String.prototype.charCodeAt, a leaf, after
// a site that called it was compiled, is called as itself: its answer,
// with the JIT and without.
func TestJITHostFunctionNoLeaf(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	both := jitBothForTest(t, `function f(s, n) { let t = 0; for (let i = 0; i < n; i++) t += s.charCodeAt(i % s.length); return t }`)
	for range 3 {
		both.agree(t, "f('abc', 300)")
	}
	if e := regEntryNamedForTest(both.jit, "f"); e == nil || e.life == nil || e.life.ssaStats.entries == 0 {
		t.Fatalf("f has no code it runs: %+v", e)
	}
	calls := map[*Runtime]int{}
	for _, r := range []*Runtime{both.want, both.jit} {
		builtin, _ := r.GetProp(Obj(r.proto.str), r.Intern("charCodeAt"))
		if fd := r.objFn(builtin.Object()); fd == nil || fd.elemOp == 0 {
			t.Fatalf("String.prototype.charCodeAt has no leaf op")
		}
		h := r.NewFunction("charCodeAt", 1, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
			calls[rt]++
			return Int(42), nil
		})
		if fd := r.objFn(h.Object()); fd == nil || fd.elemOp != 0 {
			t.Fatalf("a host's function has a leaf op: %+v", fd)
		}
		if _, ok := r.jitLeafOf(&abi.Context{}, uint64(ssa.GoLeaf), h.Object()); ok {
			t.Fatalf("jitLeafOf made a host's function's call")
		}
		if err := r.SetProp(Obj(r.proto.str), r.Intern("charCodeAt"), h); err != nil {
			t.Fatal(err)
		}
	}
	// Each run of f('abc', 300) calls it 300 times, in each runtime: agree
	// runs the program once in each.
	for range 3 {
		want, jit := calls[both.want], calls[both.jit]
		both.agree(t, "f('abc', 300)")
		if w, j := calls[both.want]-want, calls[both.jit]-jit; w != 300 || j != 300 {
			t.Errorf("a run of f('abc', 300) called the host's function %d times without the JIT, %d with it; want 300", w, j)
		}
	}
	jit := calls[both.jit]
	v, err := both.jit.Run(compileForTest(t, "'' + f('abc', 300)"))
	if err != nil || both.jit.strGo(v.String()) != "12600" || calls[both.jit]-jit != 300 {
		t.Fatalf("f with the host's charCodeAt: %v %v, its function called %d times; want 12600, 300", v, err, calls[both.jit]-jit)
	}
}
