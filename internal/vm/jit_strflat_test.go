//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// A string native code cannot read by its code units -- a rope, a flat
// variable-width string whose units Go has not made yet -- is flattened or
// given its units by Go from native code, which hands the unit back
// (ssa.GoCharCode), as V8's runtime flattens a string its code reads:
// charCodeAt and s[i] of a string a loop builds, and of a string made
// anew each call of characters past ASCII, leave native code at no read,
// where each had left at every call. Each answer is the interpreter's, idle and marking.
func TestJITStringFlattened(t *testing.T) {
	t.Parallel()
	const src = `
function rope(n) { var s = "x"; for (var k = 0; k < n; k++) s = s + "ab" + k; return s }
function codes(s) { var t = 0; for (var i = 0; i < s.length; i++) t = (t * 31 + s.charCodeAt(i)) | 0; return t }
function chars(s) { var t = 0; for (var i = 0; i < s.length; i++) if (s[i] === "a" || s[i] === "ü") t++; return t }
function wide(k) { return String.fromCharCode(0xe9, 0x61 + k % 3, 0xfc, 0xe0 + k % 16, 0x61) }
function run(n) { var t = 0; for (var r = 0; r < n; r++) { t = (t + codes(rope(20 + r % 3)) + chars(rope(15)) + codes(wide(r)) + chars(wide(r))) | 0 } return t }
`
	regBothMarking(t, func(t *testing.T) {
		rts := regNativeRuntimes(t, src)
		r := rts[0]
		r.jitStress = jitStressConfig{}
		r.SetJITReport(true)
		f, _ := rts[1].GetProp(Obj(rts[1].Global()), rts[1].Intern("run"))
		v, err := rts[1].Call(f, Undefined, []Value{Float(40)})
		regProfitRun(t, rts, "run", 6, regNativeShow(rts[1], v, err), Float(40))
		st := r.RegNativeStats()
		ops := []string{"char_code_at", "get_index"}
		if !r.runNative {
			// s[i] is read as a string's character from the first compile
			// where the element lattice, the native handlers', says the
			// site met strings; the Go table's runs learn it at an exit.
			ops = ops[:1]
		}
		for _, op := range ops {
			if n := st.HostOps[op]; n != 0 {
				t.Errorf("%d exits at %s: %v; runs ended %v", n, op, st.HostOps, st.Ended)
			}
		}
	})
}

// TestJITCharCodeStub checks that GoStubCharCode (ssa.GoCharCode) returns the
// exact UTF-16 code units for non-ASCII strings with surrogate pairs and ropes
// without falling back to host exits, both while idle and while marking.
func TestJITCharCodeStub(t *testing.T) {
	t.Parallel()
	const src = `
function run(n) {
	var fill = "é😀".repeat(64), sum = 0;
	for (var j = 0; j < n; j++) {
		var s = "x".padStart(3 + (j & 1), fill);
		sum += s.charCodeAt(s.length - 2) + s.charCodeAt(0);
	}
	return sum;
}
`
	regBothMarking(t, func(t *testing.T) {
		rts := regNativeRuntimes(t, src)
		r := rts[0]
		r.jitStress = jitStressConfig{}
		r.SetJITReport(true)
		f, _ := rts[1].GetProp(Obj(rts[1].Global()), rts[1].Intern("run"))
		v, err := rts[1].Call(f, Undefined, []Value{Float(200)})
		regProfitRun(t, rts, "run", 6, regNativeShow(rts[1], v, err), Float(200))
		if r.jit.goStubCharCode == 0 {
			t.Fatalf("expected GoStubCharCode calls, got none of %d calls of routines of their own", r.jit.goStub)
		}
		st := r.RegNativeStats()
		if n := st.HostOps["char_code_at"]; n != 0 {
			t.Errorf("%d exits at char_code_at: %v", n, st.HostOps)
		}
	})
}

// The first and last units exercise the bounds of the native three-byte
// read. The high surrogate before 界 stands alone, even for codePointAt.
func TestJITStringThreeByteUnits(t *testing.T) {
	t.Parallel()
	const src = `
function run(n) {
	var s = "\u0800\ud800界\uffff", sum = 0;
	for (var i = 0; i < n; i++) {
		sum += s.charCodeAt(i & 3) + s.codePointAt(i & 3);
	}
	return sum;
}
`
	regBothMarking(t, func(t *testing.T) {
		rts := regNativeRuntimes(t, src)
		r := rts[0]
		r.jitStress = jitStressConfig{}
		r.SetJITReport(true)
		regProfitRun(t, rts, "run", 6, "305814000", Float(4000))
		if r.jit.goStubCharCode != 0 {
			t.Errorf("fixed-width reads called Go %d times", r.jit.goStubCharCode)
		}
	})
}
