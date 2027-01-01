//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"testing"
)

// dateOperandSetup's operators meet Dates at one site, first of one layout,
// then those that change what answers for them: one with a valueOf of its own,
// a subclass's with its own, one whose prototype holds Date's valueOf itself, so
// that two objects hold the two methods, and one with a Symbol.toPrimitive;
// then Date's own valueOf and Symbol.toPrimitive are replaced and put back.
const dateOperandSetup = `
class Sub extends Date { constructor(t) { super(t); this.extra = t } }
class Own extends Date { valueOf() { return 1000 } }
class Two extends Date { } Two.prototype.first = 1; Two.prototype.valueOf = Date.prototype.valueOf;
class Prim extends Date { [Symbol.toPrimitive](hint) { return hint == "number" ? 2000 : "p" } }
var plain = new Date(50), late = new Date(70), own = new Date(60), chained = new Date(65);
own.valueOf = function () { return 3000 };
Object.setPrototypeOf(chained, Object.create(Object.create(Object.create(Date.prototype))));
var all = { plain, late, own, chained, sub: new Sub(80), over: new Own(90), two: new Two(95), prim: new Prim(99), none: new Date(NaN), obj: { valueOf() { return 5 } } };
var kept = [Date.prototype.valueOf, Object.getOwnPropertyDescriptor(Date.prototype, Symbol.toPrimitive)];
function dates(a, b, n) {
	var s = 0, t = 0;
	for (var i = 0; i < n; i++) { t = b - a; if (a < b) s++; if (a >= b) s += 2 }
	return s + ":" + t;
}
function named(a, b, n) { return dates(all[a], all[b], n) }
function change(k) {
	if (k == 1) Date.prototype.valueOf = function () { return 7 };
	if (k == 2) Date.prototype.valueOf = kept[0];
	if (k == 3) Object.defineProperty(Date.prototype, Symbol.toPrimitive, { value: function (hint) { return hint.length }, configurable: true });
	if (k == 4) Object.defineProperty(Date.prototype, Symbol.toPrimitive, kept[1]);
	return k;
}
`

// TestJITDateOperands: an operator of two Dates is made natively from their time
// values, by one look at the layout and at the object that holds the two methods,
// and one of any other Date, at the same site, is what the interpreter makes it.
func TestJITDateOperands(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	kinds := []string{"late", "own", "sub", "over", "two", "prim", "none", "chained", "obj"}
	for _, marking := range jitMarkingModes() {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			var rounds []string
			for range 8 {
				rounds = append(rounds, `named("plain", "late", 300)`, `named("sub", "sub", 300)`)
			}
			for _, k := range kinds {
				rounds = append(rounds, fmt.Sprintf(`named("plain", %q, 3)`, k), fmt.Sprintf(`named(%q, "plain", 3)`, k),
					fmt.Sprintf(`named("plain", %q, 100)`, k), fmt.Sprintf(`named(%q, "plain", 100)`, k), `named("plain", "late", 100)`)
			}
			for k := 1; k <= 4; k++ {
				rounds = append(rounds, fmt.Sprintf("change(%d)", k), `named("plain", "late", 100)`, `named("sub", "two", 100)`)
			}
			jitAgreesForTest(t, dateOperandSetup, rounds...)

			r := jitAgreesForTest(t, dateOperandSetup, slices.Repeat([]string{`named("plain", "late", 300)`}, 60)...)
			made, _, _ := r.JITCompareCounts()
			t.Logf("%d of 54000 operators of two Dates made natively", made)
			if r.jitInOn() && made == 0 {
				t.Error("no operator of two Dates made natively")
			}
		})
	}
}
