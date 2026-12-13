//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// TestJITDeepTailCallThroughLink checks that a call in tail position deep
// in the stack, in a native callee's frame, of a function with code the
// call was not compiled for -- past the two it learned -- takes the frame's
// place through the function's link (mir's genericWindowTailJump), not
// leaving native code for Go to make it, and that every result is the
// interpreter's: the window's parameters, undefined past the arguments,
// and a method's this. Each such call had been a host exit, which taught
// the call nothing once the compile it would ask for was not made
// (jitTestConfig's callUnlearned, as a deep call in tail position is one
// the caller's compiles had not learned in Web Tooling's esprima: 96,000
// exits a run).
func TestJITDeepTailCallThroughLink(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var b strings.Builder
	b.WriteString(`"use strict";
		var fs = [], wide = 2;
	`)
	// Twelve functions, each calling on in tail position through the
	// table: the call learns a few, then meets the others.
	for k := range 12 {
		fmt.Fprintf(&b, "function f%d(n, a, b) { return n === 0 ? a * 100 + (b === undefined ? 7 : b) : step(n - 1, a + %d); }\nfs.push(f%d);\n", k, k+1, k)
	}
	b.WriteString(`
		var o = { k: 3, m(n, a) { return n === 0 ? a + this.k : step(n - 1, a + 1); } };
		function step(n, a) {
			if (n % 5 === 4) return o.m(n, a);
			return fs[(n * 7 + a) % wide](n, a);
		}
		function deep(d, n, a) { return d === 0 ? step(n, a) : deep(d - 1, n, a) + 0; }
		function drive(k, n) { var s = 0; for (var i = 0; i < k; i++) s += deep(40, n, i % 13); return s; }`)
	var rounds []string
	for range 8 {
		rounds = append(rounds, `drive(30, 60)`)
	}
	r := jitAgreesForTest(t, b.String(), rounds...)
	// Every function warm, then the call meets all twelve, learning
	// nothing at an exit.
	for range 4 {
		if _, err := r.Run(compileForTest(t, `wide = 12; for (var i = 0; i < 300; i++) fs[i % 12](0, 1); wide = 2; drive(30, 60)`)); err != nil {
			t.Fatal(err)
		}
	}
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.callUnlearned = func() bool { return true }
	})
	if _, err := r.Run(compileForTest(t, `wide = 12`)); err != nil {
		t.Fatal(err)
	}
	before := r.RegNativeStats().HostOps
	for range 4 {
		v, err := r.Run(compileForTest(t, `drive(30, 60)`))
		if err != nil {
			t.Fatal(err)
		}
		if want := jitTailGenericWant(); v.Number() != want {
			t.Fatalf("drive(30, 60) = %v, want %v", v.Number(), want)
		}
	}
	after := r.RegNativeStats().HostOps
	for _, op := range []string{"tail_call_w", "tail_call_method_w"} {
		if d := after[op] - before[op]; d > 40 {
			t.Errorf("%s: %d host exits over 7,200 deep calls in tail position, want few", op, d)
		}
	}
}

// jitTailGenericWant is drive(30, 60) of TestJITDeepTailCallThroughLink's
// script with all twelve functions, worked out as the script does.
func jitTailGenericWant() float64 {
	var step func(n, a int) int
	f := func(k, n, a int) int {
		if n == 0 {
			return a*100 + 7
		}
		return step(n-1, a+k+1)
	}
	m := func(n, a int) int {
		if n == 0 {
			return a + 3
		}
		return step(n-1, a+1)
	}
	step = func(n, a int) int {
		if n%5 == 4 {
			return m(n, a)
		}
		return f((n*7+a)%12, n, a)
	}
	s := 0
	for i := range 30 {
		s += step(60, i%13)
	}
	return float64(s)
}
