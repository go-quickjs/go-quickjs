package vm

import (
	"strings"
	"testing"
)

// TestEarlyResult runs testdata/early_result.js: a binding given an
// expression's value has it once the expression is done, and until then,
// for the code the expression runs, for a handler of the function and for a
// closure after a throw, what it had. TestJITEarlyResult runs it in the
// JIT's tiers.
func TestEarlyResult(t *testing.T) {
	t.Parallel()
	interpreterAnswers(t, "early_result", "earlyResults()")
}

// TestEarlyResultBeforeDisposal is the same where what runs after the throw
// is the disposal of a using or an await using declaration, on its way to a
// handler of the function or out of it.
func TestEarlyResultBeforeDisposal(t *testing.T) {
	t.Parallel()
	const setup = `var seen = [], k = "s", O = { set s(v) { throw new RangeError } }, C = { valueOf() { throw new RangeError }, toString() { throw new RangeError } };
		var disposer = f => ({ [Symbol.dispose]: f, async [Symbol.asyncDispose]() { f() } });`
	for _, value := range []string{"null[k] = 5", "O[k] = 5", "O.s = 5", "O[k] = l + 5", "-C", "`${C}`", "[1, -C]"} {
		for _, tt := range []struct{ src, want string }{
			{"(function() { let l = 0; try { using d = disposer(() => seen.push(l)); l = E } catch { seen.push(l) } seen.push(l) })()", "0,0,0"},
			{"(function() { let l = 0; try { using d = disposer(() => seen.push('d')); l = E } catch { seen.push(l) } seen.push(l) })()", "d,0,0"},
			{"(function(l) { try { using d = disposer(() => seen.push('d')); l = E } finally { seen.push(l); return } })(0)", "d,0"},
			{"(function() { let l = 0; { using d = disposer(() => seen.push(l)); l = E } })()", "0"},
			{"(function() { let l = 0; keep = () => l; { using d = disposer(() => seen.push(l, keep())); l = E } })()", "0,0"},
			{"(function() { let l = 0; for (using d of [disposer(() => seen.push(l))]) { l = E } })()", "0"},
			{"(async function() { let l = 0; try { await using d = disposer(() => seen.push(l)); l = E } catch { seen.push(l) } seen.push(l) })()", "0,0,0"},
			{"(async function() { let l = 0; { await using d = disposer(() => seen.push(l)); l = E } })()", "0"},
		} {
			for _, native := range []bool{true, false} {
				src := strings.ReplaceAll(tt.src, "E ", value+" ")
				r := newTestRuntime(t, Config{}.withNative(native))
				_, err := r.Run(compileForTest(t, setup+"var keep; try { "+src+".catch(() => 0) } catch {}"))
				if err == nil {
					err = r.DrainJobs()
				}
				if err != nil {
					t.Fatalf("%s: %v", src, err)
				}
				v, err := r.Run(compileForTest(t, "seen.join()"))
				if err != nil {
					t.Fatalf("%s: %v", src, err)
				}
				if got := r.strGo(v.String()); got != tt.want {
					t.Errorf("%s: got %s, want %s", src, got, tt.want)
				}
				r.Close()
			}
		}
	}
}
