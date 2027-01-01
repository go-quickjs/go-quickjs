//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"testing"
)

// jitSwitchSrc has switches of string, number and mixed literal cases, and
// strict equalities with constants, in loops over keys of every kind.
const jitSwitchSrc = `
	function strs(keys, n) {
		let s = 0
		for (let i = 0; i < n; i++) {
			switch (keys[i % keys.length]) {
			case 'a': s += 1; break
			case 'div': s += 2; break
			case 'p': s += 3; break
			case 'span': s += 4; break
			case 'button': s += 5; break
			case 'tr': s += 6; break
			case 'td': s += 7
			case 'li': s += 8; break
			case '': s += 9; break
			case 'section': s += 10; break
			case 'a': s += 1000; break
			case 'todos/todosLoaded': s += 11; break
			case 'filters/colorFilterChanged': s += 12; break
			case 'xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxyyyyyyyyyyyyyyyyyyyyyyyy': s += 13; break
			default: s += 100
			}
		}
		return s
	}
	function nums(keys, n) {
		let s = 0
		for (let i = 0; i < n; i++) {
			switch (keys[i % keys.length]) {
			case 1: s += 1; break
			case 2: s += 2
			case 0: s += 3; break
			case -0: s += 1000; break
			case 1.5: s += 4; break
			case 16: s += 5; break
			case true: s += 6; break
			case null: s += 7; break
			case undefined: s += 8; break
			default: s += 100
			}
		}
		return s
	}
	function eqs(keys, n) {
		let s = 0
		for (let i = 0; i < n; i++) {
			const x = keys[i % keys.length]
			if (x === 'section') s += 1
			if (x !== 'a') s += 2
			if ('td' === x) s += 4
			if (x === 1.5) s += 8
			if (x === 0) s += 16
			if (x !== true) s += 32
			if (x === NaN) s += 64
			if (x === '') s += 128
		}
		return s
	}
	var plain = ['a', 'div', 'td', 'section', 'nope', '', 'todos/todosLoaded', 'filters/colorFilterChanged',
		'section?'.slice(0, 7), ['t', 'd'].join(''), 'été', 'sectioN', 'todos/todosLoadeD',
		1, 2, 0, -0, 1.5, 16, NaN, '1', true, false, null, undefined, {}, [], 1n]
	var ropes = ['x'.repeat(40) + 'y'.repeat(24), 'x'.repeat(40) + 'y'.repeat(23) + 'z', 'sec' + 'tion'.repeat(20), 'a']
`

// A switch's cases and a strict equality with a constant compare natively
// without a call of Go: a number, a boolean, null or undefined by its
// word (+0 and -0 alike, NaN never), an ASCII string constant by the
// string's length and then its bytes as immediates (mir's strictConst).
// A rope of a constant's length is Go's (ssa.GoEqual). Each answer is the
// interpreter's, the collector idle and marking.
func TestJITSwitchCompares(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			runtime.GC()
			defer holdCollectorNow(t)()
			want := newTestRuntime(t, Config{})
			defer func() { want.Close(); want.ReleaseClosed() }()
			r := jitRuntimeForTest(t, Config{JIT: true})
			jitDefaultsForTest(r)
			for _, rt := range []*Runtime{want, r} {
				if _, err := rt.Run(compileForTest(t, jitSwitchSrc)); err != nil {
					t.Fatal(err)
				}
			}
			calls := 0
			run := func(call string) {
				t.Helper()
				wv, err := want.Run(compileForTest(t, call))
				if err != nil {
					t.Fatal(err)
				}
				jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = func() { calls++ } })
				gv, err := r.Run(compileForTest(t, call))
				jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = nil })
				if err != nil {
					t.Fatal(err)
				}
				if got, want := r.strGo(gv.String()), want.strGo(wv.String()); got != want {
					t.Fatalf("%s: got %q, interpreter %q", call, got, want)
				}
			}
			const all = `[strs(plain, 2800), nums(plain, 2800), eqs(plain, 2800)].join()`
			for range 3 {
				run(all)
			}
			hosts, interpreted, entries := r.jit.hosts, r.jit.interpreted, r.jit.ssaEntries
			// The calls of Go a run makes are the loops' polls at their back
			// edges, a few a thousand steps, and its result's join: none of
			// the 28,000 steps' comparisons calls Go.
			calls = 0
			run(all)
			once := calls
			calls = 0
			run(`[strs(plain, 28000), nums(plain, 28000), eqs(plain, 28000)].join()`)
			if h, i := r.jit.hosts-hosts, r.jit.interpreted-interpreted; h != 0 || i != 0 || calls-once > 3*280 {
				countFatalf(t, "switches and equalities: %d exits to Go, %d finished in the interpreter, %d calls of Go for ten times %d",
					h, i, calls, once)
			}
			if r.jit.ssaEntries == entries {
				t.Fatal("strs, nums and eqs never ran natively")
			}
			for range 3 {
				run(`[strs(ropes, 40), eqs(ropes, 40)].join()`)
			}
			run(all)
		})
	}
}

// TestJITSwitchStringForms switches natively on strings of each form of the
// lengths of the constants: flat, ropes, ropes made flat, parts of a longer
// string, and text of as many code units that is not all ASCII, whose bytes
// are more. Each finds the interpreter's case.
func TestJITSwitchStringForms(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const long = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" // 64 bytes, a rope's least
	src := `
		function pick(s) {
			switch (s) {
			case "": return 1;
			case "a": return 2;
			case "section": return 3;
			case "` + long + `": return 4;
			default: return s === "sectiom" ? 5 : 0;
			}
		}
		var long = "` + long + `", two = "xy" + long + long, half = long.length / 2;
		function forms() {
			var rope = long.slice(0, half) + long.slice(half), flat = long.slice(0, half) + long.slice(half);
			flat.charCodeAt(3);
			var wide = long.slice(0, half) + "é" + long.slice(half + 1), wideFlat = wide + "";
			wideFlat.charCodeAt(3);
			var other = long.slice(0, 63) + String.fromCharCode(103);
			return ["", "a", "b", "é", "sec" + "tion".slice(0), "sectiom", "sectiön", "ﬀection", rope, flat,
				two.slice(2, 66), two.slice(1, 65), two.slice(66), wide, wideFlat, other, long, long + "!",
				0, 7, -0, NaN, null, undefined, true, {}, Symbol.iterator, 7n];
		}
		function all(n) {
			var out = "";
			for (var i = 0; i < n; i++) {
				var f = forms();
				out = "";
				for (var j = 0; j < f.length; j++) out += pick(f[j]);
			}
			return out;
		}
		`
	var got [2]string
	for i, cfg := range []Config{{}, {JIT: true}} {
		r := newTestRuntime(t, cfg)
		if cfg.JIT {
			jitDefaultsForTest(r)
		}
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			v, err := r.Run(compileForTest(t, `all(3000)`))
			if err != nil {
				t.Fatal(err)
			}
			got[i] = r.strGo(v.String())
		}
		if cfg.JIT {
			jitNativeForTest(t, r, "all") // pick is inlined
		}
	}
	if want := "1200350044404000400000000000"; got[0] != want || got[1] != want {
		t.Errorf("the interpreter finds %s, native code %s, want %s", got[0], got[1], want)
	}
}
