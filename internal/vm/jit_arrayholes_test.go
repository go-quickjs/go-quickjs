//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// TestJITArrayLiteralHoles makes arrayHolesSetup's literals in a runtime
// that compiles at the first call: a literal with holes is one new_array,
// which native code makes (ir.ArrayLiteral) where it refused a function
// with array_push, and holeLoop, which makes one and asks in of it at each
// turn, runs natively, answering as the interpreter and Node do.
func TestJITArrayLiteralHoles(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var rounds []string
	for range 4 {
		for _, c := range arrayHolesCases {
			rounds = append(rounds, c.src)
		}
	}
	r := jitAgreesForTest(t, arrayHolesSetup, rounds...)
	jitNativeForTest(t, r, "holeLoop")
	for _, c := range arrayHolesCases {
		v, err := r.Run(compileForTest(t, "''+("+c.src+")"))
		if err != nil {
			t.Fatalf("%s: %v", c.src, err)
		}
		if got := r.strGo(v.String()); got != c.want {
			t.Fatalf("%s:\n got %q\nwant %q", c.src, got, c.want)
		}
	}
}

// TestJITHoleAfterSpread makes literals with holes after a spread, which
// array_push appends: natively where the spread left the array room, in a
// loop that compiles at its first turns. Each is a hole to what reads it --
// native code, Go's forEach, in, a spread again -- and never the
// uninitialized marker it is in the register code.
func TestJITHoleAfterSpread(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `function holes(n) {
	var a = [1, 2, 3], out = "";
	for (var i = 0; i < n; i++) {
		var b = [i, ...a, , i, , ,];
		var seen = "";
		b.forEach(function (v, k) { seen += k + "=" + v + " "; });
		out = b.length + "|" + (4 in b) + (5 in b) + (6 in b) + (7 in b) + "|" + b[4] + "|" + b[7] + "|" +
			seen + "|" + Object.keys(b) + "|" + [...b, ,].join("-");
		if (out.indexOf("uninit") >= 0 || b[4] !== undefined || 4 in b || 7 in b) return i + ": " + out;
	}
	return out;
}
`
	src := `holes(400)`
	r := jitAgreesForTest(t, setup, src, src, src)
	jitNativeForTest(t, r, "holes")
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	const want = "8|falsetruefalsefalse|undefined|undefined|0=399 1=1 2=2 3=3 5=399 |0,1,2,3,5|399-1-2-3--399---"
	if got := r.strGo(v.String()); got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}
