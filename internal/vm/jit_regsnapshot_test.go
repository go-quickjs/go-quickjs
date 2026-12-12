//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"
	"time"
)

// regSnapshotSrc writes an element past an Array's length where
// Array.prototype has a setter for it, which each write's call of Go runs
// (the element write's slow path, through the routine that saves every
// register past the frame's end: mir's savingCall); the setter writes
// another such element, four deep, each a call of Go from native code above
// the snapshot of the one below; and recurses to the frame limit with such
// a write at the bottom, past which a RangeError is thrown and caught.
const regSnapshotSrc = `
let depth = 0, calls = 0
Object.defineProperty(Array.prototype, 2, { set(v) { depth++; calls++; if (depth < 5) write([0, 1], v * 2); depth-- }, configurable: true })
function write(a, v) { let k = v + 1; a[2] = v; return a.length + k - v - 1 }
function run(n) { let s = 0; for (let i = 0; i < n; i++) { calls = 0; s += write([0, 1], i + 1) + calls } return s }
function rec(n) { if (n === 0) return write([0, 1], 1); return rec(n - 1) + 1 }
let limit = 'none'
try { rec(1e6) } catch (e) { limit = e.constructor.name }
const out = [run(60), rec(50), limit]
delete Array.prototype[2]
out.join('|')`

// TestJITRegSnapshotNestedCallsOfGo holds the register snapshot a call of
// Go pushes past the frame's end (mir's savingCall) to what each call of
// Go made from script that Go runs stacks above it, and to the frame
// limit, where the room the snapshot takes is kept as a frame's is: every
// answer the interpreter's, every call of Go checked against the stack's
// top (topCheck: the frame's end, the snapshot and its link).
func TestJITRegSnapshotNestedCallsOfGo(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitRegSnapshotNested(t)
}

// TestJITRegSnapshotNestedCallsOfGoMarking is
// TestJITRegSnapshotNestedCallsOfGo while the collector marks.
func TestJITRegSnapshotNestedCallsOfGoMarking(t *testing.T) {
	// Serial: the write-barrier flag (jitMarkingForTest).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitMarkingForTest(t)
	jitRegSnapshotNested(t)
}

func jitRegSnapshotNested(t *testing.T) {
	interp := newTestRuntime(t, Config{})
	want, _ := jitRunWithin(t, interp, regSnapshotSrc, 2*time.Minute)
	if want != "420|52|RangeError" {
		t.Fatalf("interpreter: %q, want %q", want, "420|52|RangeError")
	}
	r := newTestRuntime(t, Config{JIT: true})
	r.jitCallThreshold, r.jitICThreshold = 1, 1
	r.jitStress = jitStressConfig{threshold: true}
	if got, _ := jitRunWithin(t, r, regSnapshotSrc, 2*time.Minute); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if r.JITStats().SSAEntries == 0 {
		t.Fatal("no native entry")
	}
}
