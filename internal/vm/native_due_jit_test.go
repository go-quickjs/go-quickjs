//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

func init() {
	duePolls = func(r *Runtime) int64 { return int64(r.RegNativeStats().Polls) }
	dueModes = append(dueModes,
		dueMode{"baseline", Config{JIT: true}, func(c *testConfig) {
			c.jit.baselineFirst, c.jit.baselineOnly, c.jit.baselineTier = true, true, true
		}, true},
		dueMode{"jit", Config{JIT: true}, func(c *testConfig) {}, false},
		dueMode{"jit, no inlining", Config{JIT: true}, func(c *testConfig) {
			c.jit.noInline = func(*bytecode.Function) bool { return true }
		}, false})
}

// TestDueCallbacksStayNative: a callback that a built-in's calls enter with a
// frame, a check being due, and so in its own compiled code, which it had not run
// before, ends in code that calls Go for no element and fails no guard still. Its
// first entry fails a guard where the code was compiled for numbers; what that
// taught of a comparison with a captured variable had BigInt64Array's every call
// Go for each element for good (TestJITLearnsScratchOperands).
func TestDueCallbacksStayNative(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
var made = MADE;
function runs(k) {
	var a = made, low = a[0], last = a[a.length - 1], n, s;
	for (var i = 0; i < k; i++) { n = 0; s = CALL }
	return String(s) + n
}`
	arrays := []string{"Array.from({ length: 100 }, (_, i) => i + 1)", "Array.from({ length: 100 }, (_, i) => BigInt(i) - 3n)", "Array.from({ length: 100 }, (_, i) => i + 0.5)",
		`Array.from({ length: 100 }, (_, i) => "s" + (i + 100))`}
	for _, k := range []string{"Int8", "Uint8", "Uint8Clamped", "Int16", "Uint16", "Int32", "Uint32", "Float32", "Float64"} {
		arrays = append(arrays, k+"Array.from({ length: 100 }, (_, i) => i + 1)")
	}
	for _, k := range []string{"BigInt64", "BigUint64"} {
		arrays = append(arrays, k+"Array.from({ length: 100 }, (_, i) => BigInt(i) * 0x123456789abn + 5n)", k+"Array.from({ length: 100 }, (_, i) => BigInt(i) * 0x123456789abcdefn)")
	}
	for i, made := range arrays {
		for j, call := range []string{"a.every(x => x <= last)", "a.some(x => last < x)", "a.find(x => last < x)", "a.findIndex(x => last < x)", "a.findLast(x => x < low)",
			"a.findLastIndex(x => x < low)", "a.filter(x => x < low).length", "a.map(x => x < last ? x : low).length", "a.forEach(x => { if (x <= last) n++ })",
			"a.reduce((m, x) => x <= last ? x : m, low)", "a.reduceRight((m, x) => x <= last ? x : m, low)"} {
			// Where the build checks (builtToCheck) each array has every other
			// built-in, and each built-in every other array.
			if builtToCheck() && (i+j)%2 != 0 {
				continue
			}
			t.Run(fmt.Sprintf("%d/%s", i, call[2:strings.IndexByte(call, '(')]), func(t *testing.T) {
				t.Parallel()
				const runs = 30
				calls, rounds := 0, true
				jitTestSwitch(t, func(c *jitTestConfig) { c.goCallWork = func() { calls++ } })
				src := strings.NewReplacer("MADE", made, "CALL", call).Replace(src)
				of := func(from int) (string, int, uint64) {
					r := newTestRuntime(t, Config{JIT: true})
					t.Cleanup(r.Close)
					jitDefaultsForTest(r)
					r.SetJITBackground(false)
					dueRun(t, r, src)
					run := compileForTest(t, "runs(100)")
					for k := range runs {
						r.interruptCounter = dueFar
						if k == 0 {
							r.interruptCounter = from
						}
						if _, err := r.Run(run); err != nil {
							t.Fatal(err)
						}
					}
					calls = 0
					rounds = r.jit.enc.Round
					guards := uint64(r.jit.guards)
					r.interruptCounter = dueFar
					got, err := r.Run(run)
					if err != nil {
						t.Fatal(err)
					}
					return regNativeShow(r, got, nil), calls, uint64(r.jit.guards) - guards
				}
				want := ""
				// Where the build checks, due at the first call and at none.
				due := []int{50, 730, 4096, 1, dueFar}
				if builtToCheck() {
					due = due[3:]
				}
				for _, at := range due {
					got, n, guards := of(at)
					if want == "" {
						want = got
					}
					if got != want {
						t.Errorf("a check due at call %d: %s, want %s", at, got, want)
					}
					if guards != 0 {
						t.Errorf("a check due at call %d: %d guards fail still", at, guards)
					}
					// Strings are compared by Go. Without SSE4.1 amd64's code has Go
					// store each number that map gives a Uint8ClampedArray, which
					// rounds it (typedWriteElem).
					goStores := !rounds && strings.HasPrefix(made, "Uint8Clamped") && strings.HasPrefix(call, "a.map(")
					if n > 2000 && !strings.Contains(made, `"s"`) && !goStores {
						countErrorf(t, "a check due at call %d: %d calls of Go for 10000 elements", at, n)
					}
				}
			})
		}
	}
}
