//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
)

// jitGenViaScript is TestJITGenericCallThrough's: G.call(x, a) at one site
// of four functions, two sloppy and two strict, and five receivers -- an
// object, a number, undefined, null and a string -- each function telling
// the receiver it was given.
const jitGenViaScript = `
	function sl0(a) { return (this === globalThis ? "g" : typeof this) + a; }
	function sl1(a) { return (this === globalThis ? "G" : typeof this) + (a + 1); }
	function st0(a) { "use strict"; return (this === undefined ? "u" : this === null ? "n" : typeof this) + a; }
	function st1(a) { "use strict"; return (this === undefined ? "U" : this === null ? "N" : typeof this) + (a + 1); }
	var fs = [sl0, st0, sl1, st1];
	var xs = [{}, 7, undefined, null, "s"];
	function run(n) {
		var out = "";
		for (var i = 0; i < n; i++) out += fs[i % 4].call(xs[i % 5], i % 3) + ",";
		return out;
	}
	function count(n) {
		var k = 0;
		for (var i = 0; i < n; i++) k += fs[i % 4].call(xs[i % 5], i % 3).length;
		return k;
	}`

// jitGenViaWant is run(n) of jitGenViaScript, worked out as the language
// says: a sloppy function's this an object -- a primitive boxed, undefined
// and null the global object -- and a strict one's the receiver as it is.
func jitGenViaWant(n int) string {
	var b strings.Builder
	for i := range n {
		f, x, a := i%4, i%5, i%3
		sloppy := f == 0 || f == 2
		if f >= 2 {
			a++
		}
		var this string
		switch {
		case sloppy && (x == 2 || x == 3):
			this = "g"
			if f == 2 {
				this = "G"
			}
		case sloppy:
			this = "object"
		case x == 0:
			this = "object"
		case x == 1:
			this = "number"
		case x == 2:
			this = "u"
			if f == 3 {
				this = "U"
			}
		case x == 3:
			this = "n"
			if f == 3 {
				this = "N"
			}
		default:
			this = "string"
		}
		b.WriteString(this + strconv.Itoa(a) + ",")
	}
	return b.String()
}

// TestJITGenericCallThrough checks that G.call(x, ...) at a site that has
// met several functions G is made natively through G's link (mir's
// genericViaCallee and genericCheck), x the callee's receiver, rather than
// by Go at every call, and that every receiver is the one the language
// gives: a strict function's x as it is, a sloppy one's an object, a
// primitive boxed and undefined or null the global object -- which Go
// makes, at the call the generic check leaves to it. Such a site had been
// compiled as a call of Go: Web Tooling's acorn made 155,000 a run.
func TestJITGenericCallThrough(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitAgreesForTest(t, jitGenViaScript, "run(40)", "count(3000)", "run(40)", "count(3000)", "run(40)", "count(3000)", "run(400)")
	for _, n := range []int{20, 400} {
		v, err := r.Run(compileForTest(t, "run("+strconv.Itoa(n)+")"))
		if err != nil {
			t.Fatal(err)
		}
		if got, want := r.strGo(v.String()), jitGenViaWant(n); got != want {
			t.Fatalf("run(%d) = %q, want %q", n, got, want)
		}
	}
	r.SetJITReport(true)
	before := r.RegNativeStats().GoCallOps["call_method_w->call"]
	const calls = 4 * 3000
	for range 4 {
		if _, err := r.Run(compileForTest(t, "count(3000)")); err != nil {
			t.Fatal(err)
		}
	}
	// The strict functions' calls, half of them, and the sloppy ones' of
	// an object receiver, a tenth, natively: Go's are the sloppy ones' of
	// a primitive, undefined or null, which it coerces -- 4,800 of the
	// 12,000, where the base had made 10,278.
	st := r.RegNativeStats()
	t.Logf("entries %d, calls of Go %v, host exits %v", st.Entries, st.GoCallOps, st.HostOps)
	if d, most := st.GoCallOps["call_method_w->call"]-before, uint64(calls*2/5+calls/20); d > most {
		t.Errorf("G.call(x, a): %d calls of Go over %d calls, want at most %d", d, calls, most)
	}
}

// tailGiveRingSrc is TestJITTailGivesRunFrameGeneric's: eight functions
// calling each other in tail position through one table, behind a
// recursion of the interpreter's (a with statement's), as tailGiveSrc's --
// two of them while the code learns its calls (wide), all eight after.
const tailGiveRingSrc = `
var wide = 2;
function r0(n) { "use strict"; return n === 0 ? 0 : ring[(n * 5 + 0) % wide](n - 1) }
function r1(n) { "use strict"; return n === 0 ? 1 : ring[(n * 5 + 1) % wide](n - 1) }
function r2(n) { "use strict"; return n === 0 ? 2 : ring[(n * 5 + 2) % wide](n - 1) }
function r3(n) { "use strict"; return n === 0 ? 3 : ring[(n * 5 + 3) % wide](n - 1) }
function r4(n) { "use strict"; return n === 0 ? 4 : ring[(n * 5 + 4) % wide](n - 1) }
function r5(n) { "use strict"; return n === 0 ? 5 : ring[(n * 5 + 5) % wide](n - 1) }
function r6(n) { "use strict"; return n === 0 ? 6 : ring[(n * 5 + 6) % wide](n - 1) }
function r7(n) { "use strict"; return n === 0 ? 7 : ring[(n * 5 + 7) % wide](n - 1) }
var ring = [r0, r1, r2, r3, r4, r5, r6, r7];
function deepG(d, n) { with ({}) { if (d === 0) return r0(n) } var v = deepG(d - 1, n); return v }
function runG(k) { var s = 0; for (var j = 0; j < k; j++) s = (s + deepG(j & 2 ? 40 : 0, 1024 + (j & 1))) | 0; return s }
function warmG() { for (var i = 0; i < 2000; i++) ring[i & 7](0); return 0 }
`

// tailGiveRingWant is runG(k) of tailGiveRingSrc with wide of w, worked
// out as the script does.
func tailGiveRingWant(k, w int) string {
	ring := func(n int) int {
		f := 0
		for n != 0 {
			f, n = (n*5+f)%w, n-1
		}
		return f
	}
	s := int32(0)
	for j := range k {
		s += int32(ring(1024 + j&1))
	}
	return strconv.Itoa(int(s))
}

// TestJITTailGivesRunFrameGeneric checks that a call in tail position past
// tailCallDepth, in the frame Go entered the code with, of a function with
// code past those its site learned gives the frame to that code natively
// too (mir's genericWindowTailJump through jitRegTailTo), not only a
// function the site learned (windowTailJump): the ring's functions, once
// all eight are called, leave native code at no such call, though no exit
// teaches the calls them (jitTestConfig's callUnlearned). Before, every
// call past the two learned left for Go there, and the chain it sent into
// a frame Go entered left at each call after.
func TestJITTailGivesRunFrameGeneric(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	test := func(t *testing.T) {
		rts := regNativeRuntimes(t, tailGiveRingSrc)
		tailGiveHosts(t, rts, "runG", 8, 20, tailGiveRingWant(8, 2))
		tailGiveHosts(t, rts, "warmG", 0, 4, "0")
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.callUnlearned = func() bool { return true }
		})
		for _, rt := range rts {
			if _, err := rt.Run(compileForTest(t, "wide = 8")); err != nil {
				t.Fatal(err)
			}
		}
		want := tailGiveRingWant(8, 8)
		tailGiveHosts(t, rts, "runG", 8, 2, want)
		exits, entries := tailGiveHosts(t, rts, "runG", 8, 10, want)
		t.Logf("exits at calls in tail position %d, entries %d", exits, entries)
		// 40 of the 80 recursions deep, each past tailCallDepth a call in
		// tail position at every level. What still leaves -- 450 to 489 on
		// amd64 and arm64, against 12,551 to 18,794 before -- is one in
		// interruptCheckInterval, for Go to check the runtime's interrupt,
		// and, by the runs' ends, where r0 or r1, learned while wide was 2
		// and inlined in a ring function's code, leaves at its return.
		if calls := 40 * (1024 - tailCallDepth); exits > uint64(calls/40) {
			countErrorf(t, "10 runs of 8 recursions 1,024 deep left native code at %d calls in tail position, want at most %d of %d", exits, calls/40, calls)
		}
	}
	t.Run("native", func(t *testing.T) {
		t.Parallel()
		regBothMarking(t, test)
	})
	t.Run("nonative", func(t *testing.T) {
		t.Parallel()
		nativeForTest(t, false)
		regBothMarking(t, test)
	})
}

// TestJITDeepTailCallThroughCall checks that G.call(x, ...) in tail position
// deep in the stack, at a site that has met more than one G, of a G with
// code takes the frame's place through G's link, x its receiver and the
// rest its arguments (mir's genericWindowTailJump of a generic call through
// call, genericVia), with the interpreter's answers -- x as this,
// undefined past the arguments -- where Go had made every such call at a
// host exit.
func TestJITDeepTailCallThroughCall(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var b strings.Builder
	b.WriteString(`"use strict";
		var fs = [], wide = 2;
	`)
	for k := range 8 {
		fmt.Fprintf(&b, "function g%d(n, a, c) { return n === 0 ? a * 10 + this.k + (c === undefined ? 1 : 2) : hop.call(this, n - 1, a + %d); }\nfs.push(g%d);\n", k, k+1, k)
	}
	b.WriteString(`
		var self = { k: 5 };
		function hop(n, a) { return fs[(n + a) % wide].call(this, n, a); }
		function deep(d, n, a) { return d === 0 ? hop.call(self, n, a) : deep(d - 1, n, a) + 0; }
		function drive(k, n) { var s = 0; for (var i = 0; i < k; i++) s += deep(40, n, i % 11); return s; }`)
	var rounds []string
	for range 8 {
		rounds = append(rounds, `drive(30, 50)`)
	}
	r := jitAgreesForTest(t, b.String(), rounds...)
	for range 4 {
		if _, err := r.Run(compileForTest(t, `wide = 8; for (var i = 0; i < 8000; i++) fs[i % 8].call(self, 0, 1); wide = 2; drive(30, 50)`)); err != nil {
			t.Fatal(err)
		}
	}
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.callUnlearned = func() bool { return true }
	})
	if _, err := r.Run(compileForTest(t, `wide = 8`)); err != nil {
		t.Fatal(err)
	}
	want := newTestRuntime(t, Config{})
	defer want.Close()
	if _, err := want.Run(compileForTest(t, b.String()+"; wide = 8")); err != nil {
		t.Fatal(err)
	}
	wv, err := want.Run(compileForTest(t, `drive(30, 50)`))
	if err != nil {
		t.Fatal(err)
	}
	before := r.RegNativeStats().HostOps
	for range 4 {
		v, err := r.Run(compileForTest(t, `drive(30, 50)`))
		if err != nil {
			t.Fatal(err)
		}
		if v.Number() != wv.Number() {
			t.Fatalf("drive(30, 50) = %v, the interpreter's %v", v.Number(), wv.Number())
		}
	}
	d := r.RegNativeStats().HostOps["tail_call_method_w"] - before["tail_call_method_w"]
	t.Logf("tail_call_method_w: %d host exits", d)
	if d > 40 {
		countErrorf(t, "tail_call_method_w: %d host exits over some 6,000 deep calls through call, want few", d)
	}
}
