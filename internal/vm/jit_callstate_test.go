//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// TestJITCallStateMetadataUnwind exercises native calls whose caller frame
// state carries kept call results, kept property loads, stable slots, and
// loop-carried shadow phis across calls that throw, deoptimize, or unwind
// through inlined frames (ExpandCall and CallSlots), with the collector
// both idle and marking.
func TestJITCallStateMetadataUnwind(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
function makeNode(v, next) {
	return { v: v, next: next };
}
function step(x, boom) {
	if (boom) throw new RangeError("boom:" + x.v);
	return { v: x.v + 1, next: x.next };
}
function inner(a, b, boom) {
	var c = makeNode(a.v + b.v, b);
	var d = step(c, boom);
	return c.v + d.v + a.v;
}
function outer(n, boomAt) {
	var head = makeNode(1, null);
	for (var i = 0; i < 4; i++) {
		head = makeNode(i + 2, head);
	}
	var sum = 0;
	var cur = head;
	var kept = makeNode(100, null);
	try {
		for (var j = 0; j < n; j++) {
			var p = cur.next;
			if (p === null) {
				cur = head;
				p = cur.next;
			}
			// Mutate a property before calling so cur/p are kept across stores/calls.
			kept.v = j;
			var r = inner(cur, p, j === boomAt);
			sum += r + kept.v;
			cur = p;
		}
	} catch (e) {
		return e.name + ":" + e.message + ":" + sum + ":" + cur.v + ":" + kept.v;
	}
	return "ok:" + sum + ":" + cur.v + ":" + kept.v;
}
`
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			// Serial: the write-barrier flag (jitMarkingForTest).
			if marking {
				jitMarkingForTest(t)
			}
			rts := regNativeRuntimes(t, src)
			rts[0].jitStress = jitStressConfig{}
			var got [2]string
			for i, r := range rts {
				fn, _ := r.GetProp(Obj(r.Global()), r.Intern("outer"))
				for _, args := range [][]Value{
					{Float(600), Float(-1)},
					{Float(600), Float(-1)},
					{Float(600), Float(450)},
					{Float(600), Float(599)},
				} {
					v, err := r.Call(fn, Undefined, args)
					got[i] += regNativeShow(r, v, err) + ";"
				}
			}
			if got[0] != got[1] {
				t.Fatalf("JIT %q != interp %q", got[0], got[1])
			}
		})
	}
}
