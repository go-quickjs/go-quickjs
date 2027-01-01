//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// jitAndPlain are a runtime with the JIT at its default thresholds, but
// for a short warm-up, and one without, which have run src.
func jitAndPlain(t *testing.T, src string) [2]*Runtime {
	t.Helper()
	var rts [2]*Runtime
	for i := range rts {
		r := newTestRuntime(t, Config{JIT: i == 0})
		if i == 0 {
			jitDefaultsForTest(r)
			r.SetJITWarmUp(4, 4)
			r.SetJITReport(true)
		}
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		rts[i] = r
	}
	return rts
}

// sameInBoth runs src in both of rts, whose answers are to be the same, and
// returns it.
func sameInBoth(t *testing.T, rts [2]*Runtime, src string) string {
	t.Helper()
	var got [2]string
	for i, r := range rts {
		v, err := r.Run(compileForTest(t, src))
		got[i] = regNativeShow(r, v, err)
	}
	if got[0] != got[1] {
		t.Fatalf("%s: %s with the JIT, %s without", src, got[0], got[1])
	}
	return got[0]
}

// TestJITStepLeftAtItsOperand: code that leaves at a step, for what the
// conversion before it gave, has the interpreter make the step of that. The
// native handlers of inc and dec step the register they write, which holds the
// value that was converted, or one like it; native code took it for dead, and it
// held what a call before had left there: numbers, as fill leaves, which the
// interpreter runs, called too seldom to be compiled.
func TestJITStepLeftAtItsOperand(t *testing.T) {
	t.Parallel()
	const src = `
const big = { [Symbol.toPrimitive]() { return 2n } }, num = { valueOf() { return 3 } }
function fill(a, b, c, d, e, f, g, h) { let i = a + 1, j = b + 1, k = c + 1, l = d + 1; return i + j + k + l + e + f + g + h }
function inc(o, x) { let r; o.k = x; r = o.k++; return String(r) + "," + String(o.k) }
function dec(o, x) { let r; o.k = x; r = o.k--; return String(r) + "," + String(o.k) }
function local(o, x) { let r; r = x++; return String(r) + "," + String(x) }
function run(f, x) { return f({ k: 0 }, x) }
function after(f, x) { const o = { k: 0 }; fill(40, 41, 42, 43, 44, 45, 46, 47); return f(o, x) }
function all(f) {
	let out = []
	for (let i = 0; i < 60; i++) out.push(run(f, i))
	for (let i = 0; i < 60; i++) out.push(run(f, num))
	for (const x of [big, num, 10n, "4", num, big, 5]) out.push(after(f, x))
	return out.slice(-9).join(" ")
}
`
	rts := jitAndPlain(t, src)
	for call, want := range map[string]string{
		`all(inc)`:   "3,4 3,4 2,3 3,4 10,11 4,5 3,4 2,3 5,6",
		`all(dec)`:   "3,2 3,2 2,1 3,2 10,9 4,3 3,2 2,1 5,4",
		`all(local)`: "3,4 3,4 2,3 3,4 10,11 4,5 3,4 2,3 5,6",
	} {
		if got := sameInBoth(t, rts, call); got != want {
			t.Errorf("%s: %s, want %s", call, got, want)
		}
	}
}
