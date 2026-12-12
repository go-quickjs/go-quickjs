//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// regEntryRoomSrc's functions inline leaf, and leaf2 in it, two frames
// deep, at each level: a sum 10,000
// deep; a recursion without end, whose RangeError is the VM's depth
// limit's; and a loop, loopy, called at the bottom of a recursion n deep,
// whose code is entered by on-stack replacement at its loop.
const regEntryRoomSrc = `
function leaf2(n) { return (n ^ 5) | 0 }
function leaf(o, n) { return (o.v * 3 + leaf2(n)) | 0 }
function sum(o, n) { return n == 0 ? 0 : (leaf(o, n) + sum(o, n - 1)) | 0 }
function drive(n) { return sum({ v: 2 }, n) }
var deepest = 0;
function forever(o, n) { deepest = n; return (leaf(o, n) + forever(o, n + 1)) | 0 }
function overflow() {
	try { return "returned " + forever({ v: 1 }, 0) } catch (e) { return e.name + ": " + e.message + " at " + deepest }
}
function loopy(o, n) { let s = 0; for (let i = 0; i < n; i++) s = (s + leaf(o, i)) | 0; return s }
function down(o, n, k) { return n == 0 ? loopy(o, k) : (down(o, n - 1, k) + 1) | 0 }
function bottom(n) { try { return down({ v: 5 }, n, 300) } catch (e) { return e.name + ": " + e.message } }
`

// The room an inlined callee's frame takes past its caller's, and the
// context an exit inside it makes it in, are checked once, at the code's
// start (ssa's roomAtStart), not at each inlined call: sum's code has one
// check, of the two contexts alone, its room kept below the stack's end
// its native callers check theirs against. A recursion 10,000 deep runs
// natively at every level once the contexts have grown past its depth by
// the inlined frames' -- the start's check, failing for want of them, has
// more made -- with the exact sum; one without end throws the
// interpreter's RangeError at the interpreter's depth; and a loop entered
// at the bottom of a recursion as deep as the VM allows, where the
// contexts its inlined frame needs are past the frames the VM allows,
// runs in the interpreter, Go entering its code nowhere it is short of
// them, with the interpreter's answer at every depth up to the limit's
// RangeError. The collector idle and marking.
func TestJITEntryChecksInlinedRoom(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// The contexts past the run's, the views'.
	regViewsForTest(t)
	const depth, frames = 10000, 12000
	rooms := map[string][]string{}
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
			var checks []string
			for _, blk := range f.Blocks {
				for _, v := range blk.Values {
					if v.Op == ssa.OpFrameRoom {
						checks = append(checks, fmt.Sprintf("key %d, %d slots, %d contexts", v.Key, v.Index, v.Const.Bits))
					}
				}
			}
			rooms[fn.Name] = append(checks, fmt.Sprintf("room %d, levels %d, inlined %d", f.FrameRoom, f.FrameLevels, len(f.Inlined)))
		}
	})
	regDeepMarking(t, func(t *testing.T) {
		rts := regNativeRuntimes(t, regEntryRoomSrc)
		for _, r := range rts {
			r.maxFrames = frames
		}
		r := rts[0]
		r.jitStress = jitStressConfig{}
		r.SetJITWarmUp(1, 1)
		r.SetJITReport(true)
		for range 4 {
			regDeepCall(t, rts, "drive", Float(depth))
		}
		if got := rooms["sum"]; len(got) != 2 || got[0] != fmt.Sprintf("key %d, 0 slots, 2 contexts", ssa.FrameRoomLevels) ||
			!strings.HasSuffix(got[1], "levels 2, inlined 2") || strings.HasPrefix(got[1], "room 0,") {
			t.Fatalf("sum's room checks: %q, want one of a context at its start, its room the code's", got)
		}
		if n := len(r.jit.ssaCtxs); n < depth+3 {
			t.Fatalf("%d contexts for a recursion %d deep, each with an inlined frame", n, depth)
		}
		before := r.RegNativeStats()
		for range 3 {
			if got := regDeepCall(t, rts, "drive", Float(depth)); got != "50065000" {
				t.Fatalf("drive(%d) = %s, want 50065000", depth, got)
			}
		}
		after := r.RegNativeStats()
		if n := after.Unwound - before.Unwound; n != 0 {
			t.Errorf("Go finished %d levels of sum", n)
		}
		if n := after.Entries - before.Entries; n > 3*10 {
			t.Errorf("%d entries into native code for 3 sums", n)
		}
		overflow := regDeepCall(t, rts, "overflow")
		if !strings.HasPrefix(overflow, "RangeError: ") {
			t.Fatalf("overflow() = %q, want a RangeError", overflow)
		}
		for range 3 {
			regDeepCall(t, rts, "bottom", Float(10))
		}
		last := ""
		for n := frames - 40; n < frames; n++ {
			last = regDeepCall(t, rts, "bottom", Float(float64(n)))
		}
		if !strings.HasPrefix(last, "RangeError: ") {
			t.Errorf("bottom(%d) = %q, want the depth limit's RangeError", frames-1, last)
		}
	})
}
