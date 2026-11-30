//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strings"
	"testing"
)

// slowCarrySrc has a function whose loop makes a call of Go at every turn
// and does next to nothing else.
const slowCarrySrc = `
var text = '{"a":1,"b":[1,2,3],"c":"x"}';
function parses(n) { var v; for (var j = 0; j < n; j++) v = JSON.parse(text); return v.b.length + n }
`

// TestJITSlowVerdictCarried checks that the function's code compiled
// after its code for a frame's loop alone, from what that code was
// compiled from, keeps the verdict that code's runs reached (jitRegCached's
// sameFed): one speculation, as a deoptimization of either invalidates
// both. parses is called once with a loop of 2,048 turns -- its code asked
// for, the frame going on in code for its loop alone, judged slow there
// for its calls of Go -- and then with one of 100,000, whose call compiles
// its function's code: entered at its start and judged afresh, its run had
// made every call of Go from native code (the micro-benchmark
// json_parse_small's helper, 262,208 a round), where the interpreter's
// call is cheaper; carried, the call is the interpreter's. Code compiled
// from newer learning is judged afresh, and runs natively. Native and with
// the Go table, the collector idle and marking.
func TestJITSlowVerdictCarried(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	test := func(t *testing.T, newer bool) {
		rts := regNativeRuntimes(t, slowCarrySrc)
		r := rts[0]
		r.SetJITReport(true)
		call := func(n int) {
			var got [2]string
			for i, rt := range rts {
				fn, _ := rt.GetProp(Obj(rt.Global()), rt.Intern("parses"))
				v, err := rt.Call(fn, Undefined, []Value{Float(float64(n))})
				got[i] = regNativeShow(rt, v, err)
			}
			if got[0] != got[1] {
				t.Fatalf("parses(%d): with the JIT %q, without %q", n, got[0], got[1])
			}
		}
		call(2048)
		e := jitRegEntryNamedForTest(r, "parses")
		if e == nil || !e.frameOnly || e.code == nil || !e.life.entrySlow {
			t.Fatalf("parses(2048) left no code for its loop judged slow: %+v", e)
		}
		if newer {
			// Something learned since, which the function's code is
			// compiled from: a call no longer to be inlined.
			e.life.notInline = append(e.life.notInline, -1)
		}
		const n = 100000
		before := r.RegNativeStats().GoCallOps
		call(n)
		calls := uint64(0)
		for k, m := range r.RegNativeStats().GoCallOps {
			if strings.HasSuffix(k, "->parse") {
				calls += m - before[k]
			}
		}
		f := jitRegEntryNamedForTest(r, "parses")
		if f == nil || f.frameOnly || f.code == nil {
			t.Fatalf("parses has no function's code: %+v", f)
		}
		switch {
		case !newer && calls > n/10:
			t.Errorf("parses made %d of its %d calls of JSON.parse from native code (judged slow: %v), want the verdict carried", calls, n, f.life.entrySlow)
		case newer && calls < n/2:
			t.Errorf("parses, compiled from newer learning, made %d of its %d calls of JSON.parse from native code, want its code judged afresh", calls, n)
		}
	}
	for _, newer := range []bool{false, true} {
		name := "same"
		if newer {
			name = "newer"
		}
		t.Run(name, func(t *testing.T) {
			f := func(t *testing.T) { test(t, newer) }
			t.Run("native", func(t *testing.T) { regBothMarking(t, f) })
			t.Run("nonative", func(t *testing.T) {
				nativeForTest(t, false)
				regBothMarking(t, f)
			})
		})
	}
}
