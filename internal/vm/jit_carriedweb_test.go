//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
)

// carriedWebSource is microbench_extra's async_busy: an async function
// whose loop awaits every 256th turn, its code entered at the loop's
// start and at the await's resumption in its body, so that what the frame
// holds unchanged through the loop -- the loads of each entry joined --
// is a web of the loop's phis (mir's carriedWebs).
const carriedWebSource = `
var global_res;
async function extra_busy_async(n) {
	var i, s = 0;
	for (i = 0; i < n; i++) {
		s = (s + i * 3) | 0;
		if ((i & 255) == 0)
			await null;
	}
	return s;
}
async function async_busy(n) {
	global_res = await extra_busy_async(n * 1000);
	return n * 1000;
}
`

// A loop entered at its await's resumption as well as at its start
// carries the values its frame holds unchanged in webs of phis no
// operation of it reads, which stay in their slot, and leaves its
// registers to what its turns compute: its code touches no spill slot in
// the loop. Weighed by the moves between them round the loop, which in
// their shared slot are none, the webs' phis had kept their registers over
// the counter's next value, stored as it was made and loaded back at each
// turn, and half of them went to their slots in the loop's other block,
// three stored and three loaded at its edges every turn.
//
// Its premise is the counter's type as the compile saw it: an int32 with the
// native handlers, whose feedback dispatcher records the operands' kinds
// (jit_lattice.go); a double with the Go table, which records none, the
// builder speculating numbers. A compile that saw otherwise -- one made
// before the feedback, say -- fails the premise rather than passing.
func TestJITCarriedWebInItsSlot(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, native := range []bool{true, false} {
		t.Run(map[bool]string{false: "go", true: "native"}[native], func(t *testing.T) {
			t.Parallel()
			var (
				accesses []string
				listing  string
				entries  []int
				compiled int
			)
			jitTestSwitch(t, func(jc *jitTestConfig) { jc.annotate = switchOn })
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.codeHook = func(f JITFunction, _ []byte, c *mir.Code) {
					if f.Name == "extra_busy_async" {
						compiled++
						accesses, listing = c.LoopSlotAccesses(), c.Listing
						entries = entries[:0]
						for pc := range c.Entries {
							entries = append(entries, pc)
						}
					}
				}
			})
			r := jitRuntimeForTest(t, Config{JIT: true}.withNative(native))
			r.SetJITWarmUp(2, 2)
			if _, err := r.Run(compileForTest(t, carriedWebSource)); err != nil {
				t.Fatal(err)
			}
			busy, _ := r.GetProp(Obj(r.Global()), r.Intern("async_busy"))
			for range 20 {
				if _, err := r.Call(busy, Undefined, []Value{Float(20)}); err != nil {
					t.Fatal(err)
				}
				if err := r.DrainJobs(); err != nil {
					t.Fatal(err)
				}
			}
			res, _ := r.GetProp(Obj(r.Global()), r.Intern("global_res"))
			if got := regNativeShow(r, res, nil); got != "599970000" {
				t.Fatalf("global_res = %s, want 599970000", got)
			}
			if compiled == 0 {
				t.Fatal("extra_busy_async was not compiled")
			}
			slices.Sort(entries)
			if len(entries) < 2 || entries[len(entries)-1] <= 1 {
				t.Fatalf("premise broken: extra_busy_async compiled with entries %v, none in its loop\n%s", entries, listing)
			}
			if want := map[bool]string{true: "addiov i32", false: "addf f64"}[native]; !strings.Contains(listing, want) {
				t.Fatalf("premise broken: the compile saw the counter i as no %s (no %q in it): feedback other than its handlers record\n%s",
					map[bool]string{true: "int32", false: "double"}[native], want, listing)
			}
			if len(accesses) != 0 {
				t.Errorf("extra_busy_async's loop reaches its spill slots:\n%s\n%s", strings.Join(accesses, "\n"), listing)
			}
		})
	}
}
