//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// awaitResumeSrc has async functions whose loops await at every turn, run
// once each: each awaits a number, which the interpreter goes on past in
// place from its second turn on; caught awaits a promise that rejects, and
// throws after an await it went on past, both caught by a handler of the
// frame's; escapes throws after such an await, no handler taking it.
const awaitResumeSrc = `
var res;
async function each(n) { var s = 0; for (var i = 0; i < n; i++) s += await i; return s }
async function caught(n) {
	var s = 0
	for (var i = 0; i < n; i++) {
		try {
			s += await (i === n - 3 ? Promise.reject(new Error("r" + i)) : i)
			if (i === n - 2) throw new RangeError("t" + i)
		} catch (e) { s += e.message.length * 1000 }
	}
	return s
}
async function escapes(n) { var s = 0; for (var i = 0; i < n; i++) { s += await i; if (i === n - 1) throw new TypeError("e" + s) } return s }
function run(name, n) { res = undefined; globalThis[name](n).then(function (v) { res = v }, function (e) { res = "rejected " + e }) }
`

// TestJITAwaitResumesInCode checks that an await the interpreter goes on
// past in place resumes the frame in its function's code where that has
// an entry after the await (jitAwaitResume), as a resumption regGenRun
// makes would: an async function called once, whose loop awaits a number
// at every turn, goes on natively from the first await after its code is
// compiled at its loop's check, and has no code compiled for its loop
// apart. Before, its frame never resumed through regGenRun -- each await
// went on in place in the interpreter -- and ran there until a later
// check's urgency compiled code for the loop (the micro-benchmark
// async_await's `again+osr`, a second compile in a round of 1 ms). A
// rejected await, a throw after an await gone on past, both caught in the
// frame, and one that escapes it answer as the interpreter does. Native
// and with the Go table, the collector idle and marking.
func TestJITAwaitResumesInCode(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	test := func(t *testing.T) {
		rts := regNativeRuntimes(t, awaitResumeSrc)
		run := func(name string, n int) [2]string {
			var got [2]string
			for i, rt := range rts {
				fn, _ := rt.GetProp(Obj(rt.Global()), rt.Intern("run"))
				if _, err := rt.Call(fn, Undefined, []Value{Str(rt.newString(name)), Float(float64(n))}); err != nil {
					t.Fatal(err)
				}
				if err := rt.DrainJobs(); err != nil {
					t.Fatal(err)
				}
				v, _ := rt.GetProp(Obj(rt.Global()), rt.Intern("res"))
				got[i] = regNativeShow(rt, v, nil)
			}
			if got[0] != got[1] {
				t.Fatalf("%s(%d): with the JIT %q, without %q", name, n, got[0], got[1])
			}
			return got
		}
		r := rts[0]
		run("each", 40000)
		e := jitRegEntryNamedForTest(r, "each")
		if e == nil || e.code == nil {
			t.Fatal("each has no code")
		}
		if len(e.loopCodes()) != 0 || e.frameOnly {
			t.Errorf("each has code for %d loops compiled apart (frameOnly %v), want none: its frame resumes in its code", len(e.loopCodes()), e.frameOnly)
		}
		if e.life.ssaStats.entries == 0 {
			t.Errorf("each's code never entered")
		}
		for _, name := range []string{"caught", "escapes"} {
			got := run(name, 40000)
			if name == "escapes" && got[0] != "rejected TypeError: e799980000" {
				t.Errorf("escapes gave %q", got[0])
			}
			if c := jitRegEntryNamedForTest(r, name); c == nil || c.code == nil || c.life.ssaStats.entries == 0 {
				t.Errorf("%s's code not compiled or never entered", name)
			}
		}
	}
	t.Run("native", func(t *testing.T) { regBothMarking(t, test) })
	t.Run("nonative", func(t *testing.T) {
		nativeForTest(t, false)
		regBothMarking(t, test)
	})
}
