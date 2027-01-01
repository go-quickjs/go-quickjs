//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// TestJITWeakMapSetKeepsKeyValues reads an object's values, makes the object
// a WeakMap's key and uses them after it. A key's first entry adds a
// property to its table, which moves the values where the table has no
// room, and clears the cells they were in, which native code may read them
// from again. The keys have two properties to twenty, in the room of their
// own allocation or in a table of their own, so that each kind is full at
// some of them; and the same is asked of a key another WeakMap has already,
// and of the other weak collections.
func TestJITWeakMapSetKeepsKeyValues(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		const m = new WeakMap(), m2 = new WeakMap(), all = new WeakSet(), reg = new FinalizationRegistry(() => {});
		const w = { v: 1 };
		function key(i, n) { const k = { a: { v: 'a' + i }, b: { v: 'b' + i } }; for (let j = 0; j < n; j++) k['p' + j] = j; return k }
		const fs = {
			set(k) { const x = k.a, y = k.b; m.set(k, w); return x.v + y.v },
			chained(k) { const x = k.a, y = k.b; m.set(k, w).set(x, y); return x.v + y.v + m.get(x).v },
			value(k) { const x = k.a, y = k.b; m.set(k, x); return x.v + y.v + m.get(k).v },
			called(k) { const x = k.a, y = k.b; WeakMap.prototype.set.call(m, k, w); return x.v + y.v },
			another(k) { const x = k.a; m2.set(k, w); const y = k.b; m.set(k, y); return x.v + y.v + m2.get(k).v },
			again(k) { const x = k.a; m.set(k, w); const y = k.b; m.delete(k); m.set(k, x); return x.v + y.v + m.get(k).v },
			loop(k) { const x = k.a, y = k.b; let s = ''; for (let i = 0; i < 3; i++) { m.set(k, w); s += x.v + y.v } return s },
			held(k) { const x = k.a, o = {}; m.set(k, w); o.x = x; return o.x.v },
			element(k) { const e = [k.a, k.b], x = e[0], y = e[1]; m.set(e, w); return x.v + y.v },
			write(k) { const x = k.a; m.set(k, w); k.b = x; return x.v + k.b.v },
			add(k) { const x = k.a, y = k.b; all.add(k); return x.v + y.v },
			ref(k) { const x = k.a, y = k.b; const f = new WeakRef(k); return x.v + y.v + (f.deref() === k) },
			register(k) { const x = k.a, y = k.b; reg.register(k, 1); return x.v + y.v },
		};
		function each(f) { let s = ''; for (let n = 0; n < 19; n++) for (let i = 0; i < 40; i++) s += f(key(i, n)) + "," + f({ ...key(i, n) }) + ","; return s }
	`
	t.Run("keys", func(t *testing.T) {
		t.Parallel()
		r, _ := jitTierRuntimeForTest(t, jitInvocationsForFeedback, setup)
		var inline, own int
		for i := range 19 * 40 * 2 {
			v, err := r.Run(compileForTest(t, fmt.Sprintf([]string{"key(%d, %d)", "({ ...key(%d, %d) })"}[i%2], i/2%40, i/80)))
			if err != nil {
				t.Fatal(err)
			}
			if o := v.Object(); r.objValn(o) == r.objValc(o) && r.objFlags(o)&objInlineProps != 0 {
				inline++
			} else if r.objValn(o) == r.objValc(o) {
				own++
			}
		}
		if inline == 0 || own == 0 {
			t.Errorf("%d keys full in their own allocation, %d in a table of their own: want some of each", inline, own)
		} else {
			t.Logf("%d keys full in their own allocation, %d in a table of their own", inline, own)
		}
	})
	for _, f := range []string{"set", "chained", "value", "called", "another", "again", "loop", "held", "element", "write", "add", "ref", "register"} {
		for _, baseline := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/baseline=%v", f, baseline), func(t *testing.T) {
				t.Parallel()
				jitTestSwitch(t, func(jc *jitTestConfig) { jc.noBaseline = !baseline })
				_, run := jitTierRuntimeForTest(t, jitInvocationsForFeedback, setup)
				for range 3 {
					run("each(fs." + f + ")")
				}
			})
		}
	}
}
