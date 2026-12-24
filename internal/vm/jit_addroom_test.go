//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// A write that adds its property along its transition to an object with
// no room left for it has Go give the object room and add it
// (ssa.GoAddProp), the code going on after the write: objects new Object()
// makes, with the room an empty literal's have however many properties
// each is given, outgrow it at the same writes in every one, where the
// code had left, invalidated, and been compiled again, a few times at each
// write before its site was taken for a megamorphic one. A write after
// which a reference read from a property table is live, which the call
// would move, makes no call: it leaves as before, the reference's value
// the property's still.
func TestJITAddRoom(t *testing.T) {
	// Serial: its subtests hold the collector.
	if !regNativeDefault {
		t.Skip("no native code: the Go table adds every property")
	}
	const setup = `
		const K = []
		function fill(o, i) {
			o.p0 = i; o.p1 = i; o.p2 = i; o.p3 = i; o.p4 = i; o.p5 = i
			o.p6 = i; o.p7 = i; o.p8 = i; o.p9 = i; o.p10 = i; o.p11 = i
			return o.p11 + o.p0
		}
		function other(o, p, i) { const r = p.ref; o.p0 = i; o.p1 = i; o.p2 = i; o.p3 = i; o.p4 = i; o.p5 = i; o.p6 = i; o.p7 = i; o.p8 = i; return r.v + o.p8 }
		function own(o, i) { const r = o.ref; o.q0 = i; o.q1 = i; o.q2 = i; o.q3 = i; o.q4 = i; o.q5 = i; o.q6 = i; o.q7 = i; return r.v + o.q7 }
	`
	for _, c := range []struct {
		name, run    string
		left, reopts uint64
	}{
		// Every addition natively, or by Go's call that gives room: the
		// code never leaves.
		{"fill", "fill(K[r & 7] = new Object(), r)", 0, 0},
		// The reference read from p, a literal the code makes itself, not
		// from a table: never.
		{"other", "other(K[r & 7] = new Object(), { ref: { v: r } }, r)", 0, 0},
		// The reference read from o's values: the writes leave as before.
		{"own", "own(K[r & 7] = Object.assign(new Object(), { ref: { v: r } }), r)", 8, 8},
	} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/marking=%v", c.name, marking), func(t *testing.T) {
				// Serial: the collector is held.
				holdCollector(t)
				if marking {
					jitMarkingForTest(t)
				}
				src := fmt.Sprintf(`%s function drive(n) { let out = 0; for (let r = 0; r < n; r++) out += %s; return out }
					let out = 0; for (let k = 0; k < 40; k++) out += drive(200); String(out)`, setup, c.run)
				want, err := newTestRuntime(t, Config{}).Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				left := uint64(0)
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.leftNote = func(*Runtime, *jitRegEntry, int, int) { left++ }
				})
				r := newTestRuntime(t, Config{JIT: true})
				jitDefaultsForTest(r)
				got, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				if got.String().Go() != want.String().Go() {
					t.Errorf("%s, the interpreter %s", got.String().Go(), want.String().Go())
				}
				if r.jit.compiled == 0 {
					t.Fatal("nothing compiled")
				}
				if left != c.left || r.jit.reoptimized != c.reopts || r.jit.topDeopts != 0 {
					t.Errorf("left native code %d times, compiled again %d, want %d and %d", left, r.jit.reoptimized, c.left, c.reopts)
				}
			})
		}
	}
}
