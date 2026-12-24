//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64)) && !quickjs_nativelayout

package vm

import (
	"reflect"
	"runtime"
	"testing"
)

// typedAndNotSource runs a loop in an asm.js module's function, typed
// code, and one in an ordinary function.
const typedAndNotSource = `
function M(stdlib, foreign, heap) {
	"use asm";
	function f(n) {
		n = n | 0;
		var i = 0, s = 0;
		while ((i | 0) < (n | 0)) {
			s = (s + (i ^ 3)) | 0;
			i = (i + 1) | 0;
		}
		return s | 0;
	}
	return { f: f };
}
function g(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + (i ^ 3)) | 0; return s }
var f = M(globalThis, {}, new ArrayBuffer(0x10000)).f, same = 0;
for (var k = 0; k < 50; k++) same += f(1000) === g(1000) && f(1000) === 499500;
same`

// TestBaselineTemplatesShareNoAddress has two runtimes give the same
// program's functions, each runtime's compiled for it, baseline code, and
// compares the addresses the code is made with, which it reads and writes
// without synchronization: none is the same in both, as a word of the
// process's would be.
func TestBaselineTemplatesShareNoAddress(t *testing.T) {
	t.Parallel()
	if nativeTypedBaselineTable == 0 || !blArch() {
		t.Skip("no typed baseline table in this build")
	}
	var at [2]map[uintptr]string
	var made []blInput // what the addresses are of, kept: none is used again
	for i := range at {
		at[i] = map[uintptr]string{}
		typed, plain := 0, 0
		setTestSwitch(t, func(c *testConfig) {
			c.jit.baselineTier, c.jit.baselineOnly = true, true
			c.jit.blInputs = func(in blInput) {
				made = append(made, in)
				if in.t.Typed {
					typed++
				} else {
					plain++
				}
				v := reflect.ValueOf(in.t)
				for k := range v.NumField() {
					if f := v.Field(k); f.Kind() == reflect.Uintptr && f.Uint() != 0 {
						at[i][uintptr(f.Uint())] = v.Type().Field(k).Name
					}
				}
			}
		})
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		if v, err := r.Run(compileForTest(t, typedAndNotSource)); err != nil || v.Number() != 50 {
			t.Fatalf("%v, %v, want 50", v, err)
		}
		if typed == 0 || plain == 0 {
			t.Fatalf("%d typed and %d ordinary functions given baseline code, want some of both", typed, plain)
		}
	}
	for a, name := range at[0] {
		if other, ok := at[1][a]; ok {
			t.Errorf("two runtimes' baseline code is made with the same address: %s and %s", name, other)
		}
	}
	runtime.KeepAlive(made)
}
