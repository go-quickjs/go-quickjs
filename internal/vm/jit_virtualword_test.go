//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// The package's tests' runtimes check, wherever Go makes the objects the
// exits and call states it applied named (jitRegMaterialize), that none
// wrote a slot of values with a word that looks like an unmade object's
// that its description did not name so (jit.ExitNotes' Unnamed): a way of
// writing one Go is not told of, whose object Go would leave unmade.
func init() {
	testDefaults = append(testDefaults, func(c *testConfig) {
		c.jit.unmadeCheck = func(r *Runtime, e *jitRegEntry, notes *jit.ExitNotes) {
			if notes.Unnamed != 0 {
				panic(fmt.Sprintf("vm: %d slots of %s's frame written with an unmade object's word no description named", notes.Unnamed, e.key.Value().Name))
			}
		}
	})
}

// virtualWordSetup has an asm.js function keep, in its typed registers, a
// double read from a Float64Array whose bits are what names an unmade
// object (abi.VirtualBase | home | fields): typed code keeps a double raw,
// and where it runs in the interpreter -- the JIT's stress exits sending it
// there -- leaves those words in the VM's stack past its frame. run's code
// is entered at the same depth, two objects it does not make in homes past
// its registers, over those words, and leaves at its poll.
const virtualWordSetup = `
function M(stdlib, foreign, heap) {
    "use asm";
    var F64 = new stdlib.Float64Array(heap);
    var see = foreign.see;
    function fill(p) {
        p = p | 0;
        var a = 0.0, b = 0.0, c = 0.0, d = 0.0, e = 0.0, f = 0.0, g = 0.0, h = 0.0;
        var i = 0.0, j = 0.0, k = 0.0, l = 0.0, m = 0.0, n = 0.0, o = 0.0, q = 0.0;
        var r = 0.0, s = 0.0, t = 0.0, u = 0.0, v = 0.0, w = 0.0, x = 0.0, y = 0.0;
        a = +F64[p >> 3]; b = a; c = a; d = a; e = a; f = a; g = a; h = a;
        i = a; j = a; k = a; l = a; m = a; n = a; o = a; q = a;
        r = a; s = a; t = a; u = a; v = a; w = a; x = a; y = a;
        see();
        return +(a + b + c + d + e + f + g + h + i + j + k + l + m + n + o + q + r + s + t + u + v + w + x + y);
    }
    return { fill: fill };
}
var heap = new ArrayBuffer(0x10000), u32 = new Uint32Array(heap);
u32[0] = 0x00010003; u32[1] = 0xFFF90000;
var m = M(globalThis, {see: function () { return new Error().stack.length; }}, heap);
function h(k) { var o = {a: k, b: 2}; var p = {c: k, d: 3}; var t = o.a + 1; if (k === 7) return p.c + p.d; return t + o.b; }
function run(k) { var s = 0; for (var i = 0; i < 300; i++) s = h(i < 299 ? i : k); return String(s); }
function both(k) { m.fill(0); return run(k); }`

// TestJITVirtualWordInADouble: a double whose bits look like an unmade
// object's word, which typed code left in the VM's stack where a frame's
// homes lie, is not taken for one where Go makes the objects an exit names
// (jitRegMaterialize): Go makes those of the slots the exit's description
// or its call state's records name, not those whose bits match. Under the
// JIT's stress exits, at each rate; every answer the interpreter's. Go had
// made an object of the stale word -- its home 1, its shape the number in
// the frame's register 1 -- and run(1.5) answered NaN for 4.5.
func TestJITVirtualWordInADouble(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regBothMarking(t, func(t *testing.T) {
		for _, deopt := range []uint16{0, 1, 2, 3, 7} {
			want := newTestRuntime(t, Config{})
			r := jitRuntimeForTest(t, Config{JIT: true})
			r.jitStress = jitStressConfig{threshold: true, budget: 3, deopt: deopt}
			for _, rt := range []*Runtime{want, r} {
				if _, err := rt.Run(compileForTest(t, virtualWordSetup)); err != nil {
					t.Fatal(err)
				}
			}
			for k := range 5 {
				src := "''+(both(1) + both(1.5) + both('s') + both(7))"
				wv, werr := want.Run(compileForTest(t, src))
				gv, gerr := r.Run(compileForTest(t, src))
				if werr != nil || gerr != nil || want.strGo(wv.String()) != r.strGo(gv.String()) {
					t.Fatalf("stress deopt=%d, run %d: %q, %v; the interpreter's %q, %v", deopt, k, r.strGo(gv.String()), gerr, want.strGo(wv.String()), werr)
				}
			}
		}
	})
}

// TestJITSnapshotLeftAsItIs: a call of Go's routine leaves the registers
// it saved past the frame's end (mir's savingCall) as they are when the
// call returns, and a frame laid over them later takes no word there for
// an unmade object's, whatever its bits: Go makes the objects the exits
// name (jitRegMaterialize). The VM's stack past its top is filled with
// such words -- each home and count of fields -- before every run of
// run's code, which leaves at its exits with objects unmade; the answers
// are the interpreter's. The routine had cleared the snapshot's number
// words as the call returned, eight stores at every call of Go, for when
// Go took a slot's word for such an object by its bits.
func TestJITSnapshotLeftAsItIs(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regBothMarking(t, func(t *testing.T) {
		want := newTestRuntime(t, Config{})
		r := jitRuntimeForTest(t, Config{JIT: true})
		r.jitStress = jitStressConfig{threshold: true, budget: 3, deopt: 3}
		for _, rt := range []*Runtime{want, r} {
			if _, err := rt.Run(compileForTest(t, virtualWordSetup)); err != nil {
				t.Fatal(err)
			}
		}
		fill := func() {
			end := min(len(r.stack), r.stackTop+4096)
			for i := r.stackTop; i < end; i++ {
				r.stack[i] = Value(abi.VirtualWord(1+i%12, i%5))
			}
			// Written past the stack's top: the high water raised past it,
			// so that the run's end clears it and the stack goes back to the
			// pool clear.
			r.stackWritten(end)
		}
		before := r.RegNativeStats().Materialized
		for k := range 20 {
			src := fmt.Sprintf("run(%v)", []string{"1", "1.5", "'s'", "7"}[k%4])
			fill()
			gv, gerr := r.Run(compileForTest(t, src))
			wv, werr := want.Run(compileForTest(t, src))
			if werr != nil || gerr != nil || want.strGo(wv.String()) != r.strGo(gv.String()) {
				t.Fatalf("%s: %q, %v; the interpreter's %q, %v", src, r.strGo(gv.String()), gerr, want.strGo(wv.String()), werr)
			}
		}
		if r.RegNativeStats().Materialized == before {
			countFatalf(t, "no unmade object made at the exits: the runs did not leave where they hold one")
		}
	})
}
