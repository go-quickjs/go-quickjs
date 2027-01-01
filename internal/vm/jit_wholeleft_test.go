//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// wholeLeftSetup is what wholeLeftForms' instructions run: act, which does
// what the test is of once, at the turn left counts down to.
const wholeLeftSetup = `
var left = Infinity, acted = 0;
var K0 = 3, K1 = 3, K2 = 3, K3 = 3, K4 = 3, K5 = 3, K6 = 3, K7 = 3;
function act() {
	if (--left !== 0) return;
	left = 1 + acted * 5 % 11;
	acted++;
	ACT
}
function add(a, b) { act(); return a + b }
function Sum(a, b) { act(); this.sum = a + b }
function values() {
	var i = 0;
	return { next() { if (i === 1) act(); return i < 2 ? { value: ++i, done: false } : { value: undefined, done: true } } };
}
var first = { first: true };
var others = {
	started: { [Symbol.iterator]() { act(); return [1, 2].values() } },
	stepped: { [Symbol.iterator]: values },
	keys: new Proxy({ a: 1, b: 2 }, { ownKeys(t) { act(); return Reflect.ownKeys(t) } }),
	getter: { a: 1, get b() { act(); return 2 } },
	key: { toString() { act(); return "k" } },
	string: "12",
	length: { get length() { act(); return 2 } },
	used: { [Symbol.dispose]() { act() } },
};
var plain = String.prototype[Symbol.iterator];
String.prototype[Symbol.iterator] = function () { act(); return plain.call(this) };
class Base { static get k() { act(); return 2 } static set k(v) { act() } }
class Run extends Base {
	get #g() { act(); return 2 }
	set #g(v) { act() }
	static run(x, other, n) {
		var r = 0;
		for (var i = 0; i < n; i++) {
			var y = x;
			x = other;
			try { FORM } catch (e) { r += e.message.length }
			r += K0 + K1 + K2 + K3 + K4 + K5 + K6 + K7;
			if (y !== first) return "turn " + i + ": another " + typeof y;
			x = first;
		}
		return r;
	}
}
// Of more layouts than a site holds, so that the accessor is Go's to call.
others.privates = { at: 0, all: [] };
for (var i = 0; i < 24; i++) { others.privates.all[i] = new Run(); others.privates.all[i]["p" + i] = i }
`

// wholeLeftForms are the instructions Go runs whole on the frame of native
// code (jitRegWhole) that run script: each of x, a parameter given a new
// value once its first was copied, and those whose result goes to x again.
// The compiler gives some of them (object_rest, iter_next, to_property_key,
// super's) x in a register of its own: those leave x's as it was, and show
// what they are to in the build with the tag quickjs_verify, which checks
// every register of the frame (checkWholeSlots). Of the spread calls, Go
// makes f(...x) of the operands native code passed, touching no register
// (jitRegSpreadCall), and new F(...x) on the frame.
var wholeLeftForms = []struct{ op, other, form string }{
	{"array_spread", "started", "var q = [...x]; r += q.length"},
	{"array_spread", "stepped", "x = [...x]; r += x.length"},
	{"array_spread", "string", "var q = [...x]; r += q.length"},
	{"array_spread", "string", "x = [...x]; r += x.length"},
	{"call_spread", "started", "r += add(...x)"},
	{"call_spread", "started", "x = add(...x)"},
	{"call_spread", "string", "r += add(...x).length"},
	{"call_spread", "string", "x = add(...x); r += x.length"},
	{"call_spread", "started", "r += new Sum(...x).sum"},
	{"call_spread", "started", "x = new Sum(...x); r += x.sum"},
	{"call_spread", "string", "r += new Sum(...x).sum.length"},
	{"call_spread", "string", "x = new Sum(...x); r += x.sum.length"},
	{"object_rest", "getter", "var { a, ...q } = x; r += q.b"},
	{"object_rest", "getter", "var a; ({ a, ...x } = x); r += x.b"},
	{"for_of_start", "started", "for (var k of x) r += k"},
	{"for_of_start", "started", "for (x of x) r += x"},
	{"for_of_start", "string", "for (var k of x) r += k.length"},
	{"for_of_start", "string", "for (x of x) r += x.length"},
	{"iter_next", "stepped", "for (var k of x) r += k"},
	{"iter_next", "stepped", "for (x of x) r += x"},
	{"for_in_start", "keys", "for (var k in x) r += k.length"},
	{"for_in_start", "keys", "for (x in x) r += x.length"},
	{"to_property_key", "key", "var q = { [x]: 1 }; r += q.k"},
	{"to_property_key", "key", "x = { [x]: 1 }; r += x.k"},
	{"get_private", "privates", "x = other.all[other.at++ % 24]; r += x.#g"},
	{"get_private", "privates", "x = other.all[other.at++ % 24]; x = x.#g; r += x"},
	{"set_private", "privates", "x = other.all[other.at++ % 24]; x.#g = 1"},
	{"super_get_index", "key", "r += super[x]"},
	{"super_get_index", "key", "x = super[x]; r += x"},
	{"super_set_index", "key", "super[x] = 1"},
	{"get_length", "length", "r += x.length"},
	{"get_length", "length", "x = x.length; r += x"},
	{"dispose", "used", "{ using u = x; r++ }"},
}

// A value native code was entered with, copied, is itself after an
// instruction Go runs whole on the frame's registers, of the register the
// value was in, has the code leave: the instruction's script made the code
// invalid, threw, or both. The register held the instruction's operand or its
// result as the exit read the copy's reference there, and the copy was that
// object or string, or, for a number, an object with no reference, whose use
// was a fault.
func TestJITWholeLeavesRegisters(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const invalid = `globalThis["K" + acted % 8]++`
	const throws = `throw new Error("thrown")`
	for _, act := range []struct{ name, js string }{{"invalid", invalid}, {"throws", throws}, {"both", invalid + "; " + throws}} {
		for i, f := range wholeLeftForms {
			t.Run(fmt.Sprintf("%s/%s%d", act.name, f.op, i), func(t *testing.T) {
				t.Parallel()
				rts := regNativeRuntimes(t, strings.NewReplacer("ACT", act.js, "FORM", f.form).Replace(wholeLeftSetup))
				rts[0].SetJITWarmUp(1, 1)
				rts[0].jitState().reporting = true
				for round := range 12 {
					call := "Run.run(first, others." + f.other + ", 40)"
					if round >= 6 {
						// From the first turn on, where x is what the code
						// was entered with.
						call = "left = 1; " + call
					}
					var got [2]string
					for i, r := range rts {
						v, err := r.Run(compileForTest(t, call))
						got[i] = regNativeShow(r, v, err)
					}
					if got[0] != got[1] {
						t.Fatalf("round %d: with the JIT %q, without %q", round, got[0], got[1])
					}
				}
				st := rts[0].RegNativeStats()
				made := st.GoCallOps["whole "+f.op] + st.GoCallOps[f.op]
				if strings.HasPrefix(f.form, "r += add(") || strings.HasPrefix(f.form, "x = add(") {
					// Counted by what it calls.
					made = 0
					for k, n := range st.GoCallOps {
						if strings.HasPrefix(k, "call_spread->") {
							made += n
						}
					}
				}
				called := uint64(0)
				if f.op == "iter_next" || f.op == "for_of_start" {
					// Those whose method is the script's, which the call of Go
					// calls (jitRegStepMade, jitRegIterCallMade).
					for k, n := range st.GoCallOps {
						if strings.HasPrefix(k, f.op+"->") {
							called += n
						}
					}
				}
				if made+called == 0 {
					t.Errorf("no %s run whole by Go for native code: this tests nothing: %v", f.op, st.GoCallOps)
				}
				if act.name != "throws" && f.op != "iter_next" && st.WholeLeft == 0 {
					// What only throws goes on natively at the handler, and
					// a step's next is called for native code, not whole.
					t.Errorf("no %s left native code: this tests nothing: %v", f.op, st.GoCallOps)
				}
			})
		}
	}
}
