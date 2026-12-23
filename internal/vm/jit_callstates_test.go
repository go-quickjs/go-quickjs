//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
)

// callStatesSource is a function f(x, o) of n values of each kind alive
// over its calls of a script function, at every kind of place a call's
// description finds a value: numbers in spill slots, objects and strings
// in keep cells, constants, parameters' slots, BigInts the code keeps
// unboxed. g, which it calls, leaves native code where o is another shape
// than it was compiled for, throws where x says so, and allocates.
func callStatesSource(n int) string {
	var b strings.Builder
	b.WriteString(`
		function g(x, o) {
			if (x % 11 === 7) throw x;
			if (x % 13 === 5) junk();
			return o.v + x;
		}
		function h(p, x, o) { const r = { v: p.v + 1 }; if (o.v % 5 === 3) junk(); if (x % 6 === 4) throw x; return r }
		function junk() { const t = []; for (let i = 0; i < 300; i++) t.push({ v: -i, w: 'junk' + i }); return t.length }
		function f(x, o) {
			let c = 0, last = [x];
`)
	kinds := []struct{ value, read string }{
		{"(x + $) | 0", "v$"},
		{"x * 0.5 + $", "v$"},
		{"[x, $]", "v$[0] + v$[1]"},
		{"'s' + x + $", "v$.length"},
		{"{ a: $, b: x }", "v$.a + v$.b"},
		{"$", "v$"},
		{"x > 3 ? last : [$]", "v$[0]"},
	}
	at := func(s string, i int) string { return strings.ReplaceAll(s, "$", fmt.Sprint(i)) }
	for i := range n {
		fmt.Fprintf(&b, "let v%d = %s;\n", i, at(kinds[i%len(kinds)].value, i))
		if i%(n/8) == n/16 {
			// Its result in a cell that held another's before it.
			fmt.Fprintf(&b, "try { c += g(x + %d, o); last = [g(x, o)] } catch (e) { c -= e }\n", i)
		}
	}
	// A loop's: each value given another at its turn, over a call.
	b.WriteString("for (let k = 0; k < 6; k++) {\ntry { c += g(k + x, o); last = [c, last[0]] } catch (e) { c += e * 2 }\n")
	for i := 0; i < n; i += 5 {
		fmt.Fprintf(&b, "if (k === %d) v%d = v%d;\n", i%6, i, (i+len(kinds))%n)
	}
	// Results that go to the next turn's calls, which the handler reads as
	// they were before the call that throws: the call's own cell held each.
	b.WriteString(`}
			let p = o, q = o, s = '' + c + last;
			for (let k = 0; k < 8; k++) {
				try { p = h(p, k + x, o); q = h(q, k * x, o) } catch (e) { s += e + p.v + '/' + q.v }
			}
			s += p.v + '-' + q.v;
`)
	for i := range n {
		// The kinds of the values moved are the same: a kind's length on.
		fmt.Fprintf(&b, "s += %s;\n", strings.ReplaceAll(kinds[i%len(kinds)].read, "$", fmt.Sprint(i)))
	}
	b.WriteString("return s }\n")
	return b.String()
}

// A native call describes every value its caller holds, however many: a
// caller of more than the 320 the context has room for (abi.MaxRecords)
// had been refused, the interpreter running it. Where the callee leaves
// native code or throws, Go makes the caller's frame of the
// description, and each answer is the interpreter's, whether the collector
// marks or not.
func TestJITCallStatesPastRecords(t *testing.T) {
	t.Parallel()
	const run = `
		var out = [];
		for (var k = 0; k < 60; k++) out.push(f(k % 17, k % 9 === 8 ? { w: 1, v: k } : k % 9 === 7 ? { v: 'q' } : { v: k }));
		out.join('\n')`
	for _, marking := range []bool{false, true} {
		for _, n := range []int{64, 310, 400, 1200} {
			t.Run(fmt.Sprintf("%d/marking=%v", n, marking), func(t *testing.T) {
				if marking {
					// Serial: the collector's gate, which marking holds.
					jitMarkingForTest(t)
				} else {
					t.Parallel()
				}
				setup, main := compileForTest(t, callStatesSource(n)), compileForTest(t, run)
				var out [2]string
				want, r := newTestRuntime(t, Config{}), jitRuntimeForTest(t, Config{JIT: true})
				r.jitCallThreshold, r.jitICThreshold = jitInvocationsForFeedback, jitInvocationsForFeedback
				for i, rt := range []*Runtime{want, r} {
					if _, err := rt.Run(setup); err != nil {
						t.Fatal(err)
					}
					v, err := rt.Run(main)
					if err != nil {
						t.Fatal(err)
					}
					out[i] = v.String().Go()
				}
				if out[0] != out[1] {
					a, b := strings.Split(out[1], "\n"), strings.Split(out[0], "\n")
					for i := range a {
						if a[i] != b[i] {
							t.Fatalf("call %d: got %.300s, interpreter %.300s", i, a[i], b[i])
						}
					}
				}
				if e := jitRegOfForTest(r, jitGlobalClosureForTest(r, "f")); e == nil || e.code == nil || e.life.ssaStats.entries == 0 {
					t.Errorf("f never ran natively: %+v", e)
				}
			})
		}
	}
}

// What the calls' descriptions take grows with the function, not with its
// values times its calls: calls with the same values share their records.
func TestJITCallStatesShared(t *testing.T) {
	t.Parallel()
	size := func(n int) (calls, bytes int) {
		var b strings.Builder
		b.WriteString("function g(x) { return x + 1 }\nfunction f(x) {\nlet t = 0;\n")
		for i := range n {
			fmt.Fprintf(&b, "const v%d = [x, %d];\nt += g(x);\n", i, i)
		}
		for i := range n {
			fmt.Fprintf(&b, "t += v%d[1];\n", i)
		}
		b.WriteString("return t }\nvar q = 0; for (var i = 0; i < 40; i++) q += f(i); String(q)")
		r := jitRuntimeForTest(t, Config{JIT: true})
		r.jitCallThreshold, r.jitICThreshold = jitInvocationsForFeedback, jitInvocationsForFeedback
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.ssaChecked = false
			jc.codeHook = func(fn JITFunction, _ []byte, mc *mir.Code) {
				if fn.Name != "f" {
					return
				}
				calls, bytes = len(mc.Calls), 0
				const rec = int(unsafe.Sizeof(abi.CallRecord{}))
				for i, st := range mc.Calls {
					bytes += len(st.Records) * rec
					if i == 0 {
						bytes += len(st.Frame.CallRecs)*rec + 4*len(st.Frame.CallTree)
					}
				}
			}
		})
		v, err := r.Run(compileForTest(t, b.String()))
		if err != nil {
			t.Fatal(err)
		}
		// n calls of g answer i + 1 each, and the arrays their indices.
		if got, want := v.String().Go(), fmt.Sprint(n*(39*40/2+40)+40*n*(n-1)/2); got != want {
			t.Fatalf("%d values: got %s, want %s", n, got, want)
		}
		if calls < n {
			t.Fatalf("%d values: %d native calls", n, calls)
		}
		return calls, bytes
	}
	_, a := size(500)
	_, b := size(2000)
	t.Logf("500 values and calls: %d bytes; 2000: %d", a, b)
	// A record is 40 bytes: 2,000 values each listed by the calls after it
	// were 80 MB.
	if b > 6*a || b > 4<<20 {
		t.Errorf("the calls' records take %d bytes with 2000 values and calls, %d with 500", b, a)
	}
}
