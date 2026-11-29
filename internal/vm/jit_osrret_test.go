//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// TestJITOSRReturnsCaptured checks that a function called once whose
// loop calls a closure capturing a local it returns is entered at its
// loop by on-stack replacement: its register code has a ret of a
// register no closure captures past its end (regcomp's trailingRet), where
// the interpreter ends the frame the code returned from. Every ret of the
// function returning a captured register, the code compiled for its loop
// had been refused at every check, the loop run by the interpreter to the
// end.
func TestJITOSRReturnsCaptured(t *testing.T) {
	t.Parallel()
	const src = `
function sum(n) { var s = 0; var f = function (x) { s += x }; for (var i = 0; i < n; i++) f(i); return s }
function sumTry(n) { var s = 0; var f = function (x) { s += x }; for (var i = 0; i < n; i++) { try { f(i) } catch (e) { s = -1 } } return s }
function sumLet(n) { let s = 0; const f = (x) => { s += x }; for (let i = 0; i < n; i++) f(i); if (n < 0) return -s; return s }
`
	test := func(t *testing.T) {
		for _, name := range []string{"sum", "sumTry", "sumLet"} {
			t.Run(name, func(t *testing.T) {
				regNoInline(t)
				rts := regNativeRuntimes(t, src)
				r := rts[0]
				before := r.RegNativeStats().Entries
				got, _ := tailGiveRun(t, rts, name, Float(300000))
				if got != "44999850000" {
					t.Fatalf("%s(300000) = %s", name, got)
				}
				if n := r.RegNativeStats().Entries - before; n == 0 {
					t.Errorf("the loop's code never entered")
				}
			})
		}
	}
	t.Run("native", func(t *testing.T) { regBothMarking(t, test) })
	t.Run("nonative", func(t *testing.T) {
		nativeForTest(t, false)
		regBothMarking(t, test)
	})
}
