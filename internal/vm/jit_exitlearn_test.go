//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// TestJITLearnsScratchOperands: an operator of BigInts whose guard failed is made
// of BigInts from the next compile on, wherever its operand came from: a register,
// a captured variable that the comparison itself reads (jle_upval), or the
// property or element that o.k += v reads. The last three lie in scratch slots of
// the program, which no exit writes back; read as undefined, they had the site
// made by Go for good, a call for each comparison.
func TestJITLearnsScratchOperands(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const turns = 4 * 200
	const values = `
var nums = [], bigs = [], below = [], strs = [], far = new BigInt64Array(200), ufar = new BigUint64Array(200);
for (var i = 0; i < 200; i++) { nums.push(i); bigs.push(BigInt(i)); below.push(BigInt(i) - 200n); strs.push("s" + i); far[i] = BigInt(i) * 0x123456789abcdn - (1n << 53n); ufar[i] = (1n << 63n) + BigInt(i) }
nums[0] = null;
var made = function () { var last, o = { k: 0 }, p = [0, 0]; return { set(v) { last = v }, run(a) { BODY } } }();
var given = function () { var o = { k: 0 }, p = [0, 0]; return { run(a, last) { BODY } } }();
function captured(a, v) { made.set(v); var s; for (var i = 0; i < 4; i++) s = made.run(a); return String(s) }
function register(a, v) { var s; for (var i = 0; i < 4; i++) s = given.run(a, v); return String(s) }`
	compares := []string{"a[i] < last", "a[i] <= last", "a[i] > last", "a[i] >= last", "!(a[i] < last)", "!(a[i] <= last)", "last < a[i]", "last <= a[i]"}
	type op struct {
		body string
		// strings says that the operator takes strings too, native the kinds
		// it is native code's for.
		strings bool
		native  []string
	}
	var ops []op
	for _, c := range compares {
		ops = append(ops, op{"var n = 0; for (var i = 0; i < a.length; i++) if (a[i] !== null && (" + c + ")) n++; return n", true, []string{"bigs", "below", "far", "ufar"}})
	}
	for _, c := range []string{"a[i] + last", "a[i] - last"} {
		ops = append(ops, op{"var s; for (var i = 0; i < a.length; i++) if (a[i] !== null) s = " + c + "; return s", c == "a[i] + last", []string{"bigs", "below", "far"}})
	}
	ops = append(ops,
		op{"for (var i = 0; i < a.length; i++) if (a[i] !== null) { o.k = last; o.k += a[i] } return o.k", true, []string{"bigs", "below"}},
		// add_prop and add_index_k, whose addition of BigInts is Go's.
		op{"var x; for (var i = 0; i < a.length; i++) if ((x = a[i]) !== null) { o.k = x; o.k += last } return o.k", true, nil},
		op{"for (var i = 0; i < a.length; i++) if (a[i] !== null) { p[1] = last; p[1] += a[i] } return p[1]", true, []string{"bigs", "below"}},
		op{"var x; for (var i = 0; i < a.length; i++) if ((x = a[i]) !== null) { p[1] = x; p[1] += last } return p[1]", true, nil})
	kinds := []struct{ name, args string }{{"bigs", "bigs, 77n"}, {"below", "below, -77n"}, {"far", "far, far[77]"}, {"ufar", "ufar, ufar[77]"}, {"strs", `strs, "s77"`}}
	for i, o := range ops {
		for _, k := range kinds {
			if k.name == "strs" && !o.strings {
				continue
			}
			for _, before := range []string{"nothing", "numbers"} {
				t.Run(fmt.Sprintf("%d/%s/%s", i, k.name, before), func(t *testing.T) {
					t.Parallel()
					src := strings.ReplaceAll(values, "BODY", o.body)
					want := map[string]string{}
					plain := newTestRuntime(t, Config{})
					t.Cleanup(plain.Close)
					learnRun(t, plain, src)
					calls := 0
					jitTestSwitch(t, func(c *jitTestConfig) { c.goCallWork = func() { calls++ } })
					for j, f := range []string{"captured", "register"} {
						if verifyShapes && (i+j)%2 == 0 != (before == "nothing") {
							continue // As builtToCheck says: each has one of what was before.
						}
						run := fmt.Sprintf("%s(%s)", f, k.args)
						want[f] = learnRun(t, plain, run)
						r := newTestRuntime(t, Config{JIT: true})
						t.Cleanup(r.Close)
						jitDefaultsForTest(r)
						r.SetJITBackground(false)
						learnRun(t, r, src)
						if before != "nothing" {
							for range 100 {
								learnRun(t, r, f+"(nums, 77)")
							}
						}
						for range 150 {
							if got := learnRun(t, r, run); got != want[f] {
								t.Fatalf("%s: %s, want %s", run, got, want[f])
							}
						}
						// The counted run's heap collects nothing and allocates from empty
						// blocks: a collection has a poll, and native code calls Go for a
						// BigInt of far's where the hole of a block that it makes them in is
						// used up, which where every safepoint collects (QJS_GC_STRESS) is
						// one of a few objects.
						r.heap.SetFreshBlocks(true)
						learnRun(t, r, run)
						calls = 0
						guards := r.jit.guards
						r.EnterNoGC()
						learnRun(t, r, run)
						r.LeaveNoGC()
						if r.jit.guards != guards {
							t.Errorf("%s: %d guards fail still", run, r.jit.guards-guards)
						}
						for _, native := range o.native {
							if native == k.name && calls > turns/8 {
								t.Errorf("%s: %d calls of Go in %d turns", run, calls, turns)
							}
						}
					}
				})
			}
		}
	}
}

// TestJITBigIntNote: what a failed guard teaches of an operator's operands, both
// known, one of them, or neither, and the site made generic only once it has
// failed as what it had learned.
func TestJITBigIntNote(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(r.Close)
	jitDefaultsForTest(r)
	small, below, number, large := shortBigConst(5), shortBigConst(-5), Int(5), r.shortBig(1<<62)
	type operand struct {
		v     Value
		known bool
	}
	unknown := operand{Undefined, false}
	for _, c := range []struct {
		name string
		op   ir.Operator
		a, b operand
		// want is what each failure of the site in turn is answered.
		want []bool
	}{
		{"BigInts", ir.Lt, operand{small, true}, operand{small, true}, []bool{true, true, false}},
		{"BigInts, one below 0", ir.Lt, operand{below, true}, operand{small, true}, []bool{true, false}},
		{"one known", ir.Lt, unknown, operand{small, true}, []bool{true, true, false}},
		{"one known, below 0", ir.Lt, operand{below, true}, unknown, []bool{true, false}},
		{"a number", ir.Lt, operand{number, true}, operand{small, true}, []bool{false}},
		{"a number known", ir.Lt, unknown, operand{number, true}, []bool{false}},
		{"a sum past an int64", ir.Add, operand{large, true}, operand{large, true}, []bool{true, false}},
		{"a sum within one", ir.Add, operand{large, true}, operand{small, true}, []bool{true, true, false}},
		{"a difference past an int64", ir.Sub, operand{r.shortBig(-1 << 62), true}, operand{r.shortBig(1<<62 + 1), true}, []bool{false}},
		{"none known", ir.Lt, unknown, unknown, []bool{false}},
	} {
		e := &jitEntry{jitLearned: &jitLearned{reg: true}}
		in := ir.Instruction{Op: ir.Binary, Operator: c.op, Left: ir.Slot(2), Right: ir.Slot(3)}
		for i, want := range c.want {
			got := r.jitBigIntNote(e, 7, in, func(o ir.Operand) (Value, bool) {
				if o.Slot == 2 {
					return c.a.v, c.a.known
				}
				return c.b.v, c.b.known
			})
			if got != want {
				t.Errorf("%s: failure %d answered %v, want %v", c.name, i+1, got, want)
			}
		}
	}
}

// TestJITBigIntSumGrowsPastInt64: a sum of BigInts that has met small ones and
// then grows past 2^63 is made of Uint64s after its first failure, though the
// interpreter had marked it before. Taken for one that had failed as BigInts of
// an int64 and no more, it was Go's for good, 16 times slower (bigint64_arith
// after bigint32_arith).
func TestJITBigIntSumGrowsPastInt64(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(r.Close)
	jitDefaultsForTest(r)
	r.SetJITBackground(false)
	learnRun(t, r, `var res;
function sum(bits) {
	var a0 = 1n << BigInt(Math.floor((bits - 10) * 0.5)), incr = 1n;
	for (var j = 0; j < 20; j++) {
		var s = 0n, a = a0;
		for (var i = 0; i < 1000; i++) { s += a * a; a += incr }
		res = s;
	}
	return String(res);
}`)
	for range 30 {
		learnRun(t, r, "sum(32)")
	}
	const want = "18014532593325089500"
	for range 60 {
		if got := learnRun(t, r, "sum(64)"); got != want {
			t.Fatalf("%s, want %s", got, want)
		}
	}
	e := jitCodeForTest(r, "sum")
	if e == nil || e.invalid {
		t.Fatal("sum has no code")
	}
	// Its sum is of Uint64s, and nothing of it is GoAdd's.
	if len(e.failed) != 0 || len(e.bigwide) == 0 {
		t.Errorf("generic at %v, of Uint64s at %v (BigInts at %v)", e.failed, e.bigwide, e.bigints)
	}
}

func learnRun(t *testing.T, r *Runtime, src string) string {
	t.Helper()
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	return regNativeShow(r, v, nil)
}
