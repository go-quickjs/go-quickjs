//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// A function that has given out its keep cells leaves what Go would make for
// it to an exit instead, a call with no callee: an inlined callee's as well,
// whose frame such a call names. in, comparisons of objects and an addition of
// BigInts, each in a callee of its own.
func TestJITInlinedPastKeeps(t *testing.T) {
	t.Parallel()
	for name, c := range map[string][2]string{
		"in":      {"b in a", "'x', {x:1}, 'y', [1]"},
		"compare": {"a < b", "{valueOf(){return 1}}, {valueOf(){return 2}}, 'a', 'b'"},
		"bigint":  {"a + b", "2n**70n, 2n**71n, 3n, 4n"},
		"loose":   {"a == b", "{}, 'x', [1], '1'"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			jitTestSwitch(t, func(jc *jitTestConfig) { jc.keepLimit = 1 })
			both := jitBothForTest(t, `var vals = [`+c[1]+`];
				function f(a, b) { return `+c[0]+` }
				function run(n) { let s = ''; for (let i = 0; i < n; i++) { const p = { at: i & 2 }; try { s += f(vals[p.at + 1], vals[p.at]) } catch (e) { s += e.name } if (s.length > 200) s = '' } return s }`)
			for range 6 {
				both.agree(t, `run(5000)`)
			}
		})
	}
}
