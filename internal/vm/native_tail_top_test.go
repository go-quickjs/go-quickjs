//go:build amd64 || arm64

package vm

import (
	"fmt"
	"testing"
)

// nativeTailTopSrc is TestNativeTailCallStackTop's script.
const nativeTailTopSrc = `"use strict";
	function add(x, y) { return x + y }
	var parser = {};
	parser.wide = function wide(a) {
		var r0 = a + 1, r1 = a + 2, r2 = a + 3, r3 = a + 4, r4 = a + 5, r5 = a + 6, r6 = a + 7, r7 = a + 8;
		var res = [r0, r1, r2, r3, r4, r5, r6, r7, add.apply(null, [1000, a])].join();
		return res;
	};
	parser.narrow = function narrow(a) { var b = a + 1; return this.wide(b - 1) };
	var seen = 0;
	function traced(x) { seen = x; return x }
	function low() { var v = traced(1); return v }
	function high(a) {
		var q0 = a, q1 = a, q2 = a, q3 = a, q4 = a, q5 = a, q6 = a, q7 = a, q8 = a, q9 = a;
		var s = parser.narrow(a);
		var res = s + ";" + (q0 + q1 + q2 + q3 + q4 + q5 + q6 + q7 + q8 + q9);
		return res;
	}
	function deep(n, i) {
		if (n > 0) { var x = deep(n - 1, i); return x }
		low();
		var h = high(i);
		return h;
	}
	var out = [];
	for (var i = 0; i < 10; i++) high(i);
	for (var i = 0; i < 50; i++) out.push(deep(40, i));
	out[0] + "|" + out[49]`

// TestNativeTailCallStackTop has a call the native handlers made whose Go
// frame Go has not made -- a plain call's, made only when Go needs it
// (nativeMake) -- give its frame to a callee of more registers in tail
// position, past tailCallDepth, where the handlers give it in place
// (tailTo), the frame's slot left by a frame Go made at a lower window at
// the same depth (traced's, by its exit); the callee then makes a call Go
// places past the stack's top (apply's) while an array literal's elements
// are in its last registers. tailTo had taken the stack's top from the
// slot's stale base, below the callee's last registers, and the call's
// window and frame record went over them: the literal's last two elements
// were the applied function and undefined. The plain interpreter's
// answer, with the native handlers and without, idle and marking.
func TestNativeTailCallStackTop(t *testing.T) {
	t.Parallel()
	want := "1,2,3,4,5,6,7,8,1000;0|50,51,52,53,54,55,56,57,1049;490"
	for _, native := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("native=%v/marking=%v", native, marking), func(t *testing.T) {
				t.Parallel()
				nativeMarking(t, marking)
				r := newTestRuntime(t, Config{}.withNative(native))
				defer r.Close()
				v, err := r.Run(compileForTest(t, nativeTailTopSrc))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.strGo(v.String()); got != want {
					t.Errorf("got %s, want %s", got, want)
				}
			})
		}
	}
}
