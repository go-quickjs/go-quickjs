//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// TestJITPolyViaNoHostExit runs a call through Function.prototype.call that
// meets six functions -- a call of a method's own call, in tail position --
// against the interpreter: the site, which native code calls natively only
// of one function, is made by Go from native code once it has met more
// than one, rather than leaving native code at each call.
func TestJITPolyViaNoHostExit(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
		"use strict";
		const fns = [
			function f0(a, b) { return this.k + a + b },
			function f1(a, b) { return this.k + a * 2 + b },
			function f2(a, b) { return this.k + a + b * 2 },
			function f3(a, b) { return this.k + a * 3 - b },
			function f4(a, b) { return this.k + a - b * 3 },
			function f5(a, b) { return this.k + (a ^ b) },
		];
		const box = {
			k: 7,
			_call(fn, a, b) { return fn.call(this, a, b) },
			call(fn, a, b) { return this._call(fn, a, b) },
		};
		function run(n) {
			let s = 0;
			for (let i = 0; i < n; i++) s += box.call(fns[i % fns.length], i & 7, (i >> 1) & 7);
			return s;
		}
	`
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			ref := newTestRuntime(t, Config{})
			defer ref.Close()
			if _, err := ref.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
			want, err := ref.Run(compileForTest(t, `run(600)`))
			if err != nil {
				t.Fatal(err)
			}

			r := newTestRuntime(t, Config{JIT: true})
			defer r.Close()
			r.SetJITWarmUp(1, 1)
			if _, err := r.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
			for range 6 {
				got, err := r.Run(compileForTest(t, `run(600)`))
				if err != nil {
					t.Fatal(err)
				}
				if got.Number() != want.Number() {
					t.Fatalf("got %v, want %v", got.Number(), want.Number())
				}
			}
			st0 := r.RegNativeStats()
			got, err := r.Run(compileForTest(t, `run(600)`))
			if err != nil {
				t.Fatal(err)
			}
			if got.Number() != want.Number() {
				t.Fatalf("warm got %v, want %v", got.Number(), want.Number())
			}
			st1 := r.RegNativeStats()
			for _, op := range []string{"call_method_w", "tail_call_method_w"} {
				if n := st1.HostOps[op] - st0.HostOps[op]; n != 0 {
					t.Errorf("warm polymorphic Function.prototype.call made %d %s host exits, want 0", n, op)
				}
			}
			// Over every run: the site leaves native code while it learns its
			// targets, and not after. Compiled for one target, every call of
			// another had left (195 exits over these runs), until the caller
			// was judged slow and left to the interpreter.
			if n := st1.HostOps["call_method_w"] + st1.HostOps["tail_call_method_w"]; n > jitCallTargets {
				t.Errorf("polymorphic Function.prototype.call left native code %d times, want at most %d", n, jitCallTargets)
			}
		})
	}
}
