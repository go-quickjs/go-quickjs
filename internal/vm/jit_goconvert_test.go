//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// An operator whose operand's valueOf is pure is answered with no frame
// made for it, in the run's own level and in a callee's alike, with the
// interpreter's answer; one whose valueOf stores, or throws, is the
// ordinary path's, each conversion made once and in order.
func TestJITGoConvert(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		class Money { constructor(v) { this.v = v } valueOf() { return this.v } }
		const pure = new Money(7), half = { valueOf() { return 0.5 } }
		let log = ""
		const a = { valueOf() { log += "a"; return 1 } }, b = { valueOf() { log += "b"; return 2 } }
		const bad = { valueOf() { log += "!"; throw new RangeError("bad") } }
		function own(x, y, n) { let s = 0; for (let i = 0; i < n; i++) s = x - y + (s & 1); return s }
		function sub(x, y) { return x - y }
		function callee(x, y, n) { let s = 0; for (let i = 0; i < n; i++) s = sub(x, y) + (s & 1); return s }
		function caught(f, x, y) { log = ""; try { return f(x, y, 3) + log } catch (e) { return e.name + e.message + log } }`
	for _, marking := range jitMarkingModes() {
		for _, fn := range []string{"own", "callee"} {
			t.Run(fmt.Sprintf("%s/marking=%v", fn, marking), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				r, run := jitTierRuntimeForTest(t, 1, setup)
				for range 5 {
					run(fn + "(pure, half, 2000)")
				}
				r.jit.reporting = true
				whole := func() (n uint64) {
					for op, c := range r.RegNativeStats().GoCallOps {
						if strings.Contains(op, "sub") {
							n += c
						}
					}
					return n
				}
				before, calls := whole(), r.jit.goFast
				run(fn + "(pure, half, 2000)")
				if n := whole() - before; n > 1 {
					// One where an interrupt's check is due.
					t.Errorf("%d of 2000 subtractions made on a frame", n)
				}
				if n := r.jit.goFast - calls; n < 1900 {
					t.Errorf("%d calls of Go for 2000 subtractions: not native code's", n)
				}
				run(fmt.Sprintf("caught(%s, a, b)", fn))
				if n := whole() - before; n == 0 {
					t.Error("subtractions whose valueOf stores made on no frame")
				}
				run(fmt.Sprintf("caught(%s, a, bad)", fn))
				run(fmt.Sprintf("caught(%s, bad, b)", fn))
				run(fmt.Sprintf("caught(%s, pure, b)", fn))
				run(fmt.Sprintf("caught(%s, a, 1n)", fn))
			})
		}
	}
}

// A pure valueOf counts as the frame it would have: at the frame limit the
// operator throws where the interpreter's does.
func TestJITGoConvertAtFrameLimit(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
		const o = { valueOf() { return 3 } }
		function sub(x, y) { return x - y }
		function down(k, x) { return k > 0 ? down(k - 1, x) : sub(x, 1) }
		function at(k, x) { try { return "" + down(k, x) } catch (e) { return e.name } }`
	const limit = 40
	answers := func(jit bool) string {
		r := newTestRuntime(t, Config{JIT: jit, MaxCallDepth: limit})
		if jit {
			jitDefaultsForTest(r)
		}
		run := func(src string) string {
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			return v.String().Go()
		}
		run(src + "\n''")
		for range 20 {
			run("for (let i = 0; i < 300; i++) at(5, o); ''")
		}
		if jit && r.RegNativeStats().Entries == 0 {
			t.Error("no native code ran")
		}
		return run(fmt.Sprintf("{ let s = []; for (let k = %d; k < %d; k++) s.push(k + ':' + at(k, o)); s.join(' ') }", limit-8, limit+2))
	}
	want, got := answers(false), answers(true)
	if want != got {
		t.Errorf("with the JIT %s\nthe interpreter's %s", got, want)
	}
	if !strings.Contains(want, ":2 ") || !strings.Contains(want, "RangeError") && !strings.Contains(want, "InternalError") {
		t.Errorf("the depths do not span the limit: %s", want)
	}
}
