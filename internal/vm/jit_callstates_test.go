//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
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
			let c = 0, last = [x], X = BigInt(x);
`)
	kinds := []struct{ value, read string }{
		{"(x + $) | 0", "v$"},
		{"x * 0.5 + $", "v$"},
		{"[x, $]", "v$[0] + v$[1]"},
		{"'s' + x + $", "v$.length"},
		{"{ a: $, b: x }", "v$.a + v$.b"},
		{"$", "v$"},
		{"x > 3 ? last : [$]", "v$[0]"},
		{"X - $n", "v$"},
		{"BigInt.asUintN(64, X - $n)", "v$"},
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
// caller of more than the 384 the context has room for (abi.MaxRecords)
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
		for _, n := range []int{64, 370, 440, 1200} {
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
					out[i] = rt.strGo(v.String())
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
		if got, want := r.strGo(v.String()), fmt.Sprint(n*(39*40/2+40)+40*n*(n-1)/2); got != want {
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

// A BigInt native code keeps unboxed is in one place while calls are made,
// its spill slot, and each call's description says so: a call that wrote
// the words of every BigInt alive, its box's, had made 5 MB of code of 400
// BigInts over 400 calls, and of 1,200 more than the runtime keeps.
func TestJITCallStatesBigInts(t *testing.T) {
	t.Parallel()
	size := func(value string, n int) (bytes int) {
		var b strings.Builder
		// Its loop is work native code has where nothing taught it the
		// BigInts yet (the Go handlers record no operator's operands).
		b.WriteString("function g(x) { if (x === 1207) throw x; return x + 1 }\nfunction f(x) {\nlet X = BigInt(x), t = 0;\nfor (let i = 0; i < 3; i++) t += i;\ntry {\n")
		for i := range n {
			fmt.Fprintf(&b, "var v%d = %s;\nt += g(x);\n", i, strings.ReplaceAll(value, "$", fmt.Sprint(i)))
		}
		b.WriteString("} catch (e) { t -= e }\nlet s = '' + t;\n")
		for i := range n {
			fmt.Fprintf(&b, "s += v%d;\n", i)
		}
		// A callee that throws has Go make the caller's frame.
		b.WriteString("return s }\nvar q = []; for (var i = 0; i < 40; i++) q.push(f(i)); q.push(f(1207), f(5)); q.join()")
		want, r := newTestRuntime(t, Config{}), jitRuntimeForTest(t, Config{JIT: true})
		r.jitCallThreshold, r.jitICThreshold = jitInvocationsForFeedback, jitInvocationsForFeedback
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.ssaChecked = false
			jc.codeHook = func(fn JITFunction, _ []byte, mc *mir.Code) {
				if fn.Name != "f" {
					return
				}
				bytes = len(mc.Bytes)
				if len(mc.Calls) < n {
					t.Errorf("%s: %d values: %d native calls", value, n, len(mc.Calls))
				}
				for _, st := range mc.Calls {
					for _, rec := range st.Records {
						if rec.At >= 0 {
							t.Fatalf("%s: %d values: a call writes slot %d's words", value, n, rec.Slot)
						}
					}
				}
			}
		})
		var out [2]string
		for i, rt := range []*Runtime{want, r} {
			v, err := rt.Run(compileForTest(t, b.String()))
			if err != nil {
				t.Fatal(err)
			}
			out[i] = rt.strGo(v.String())
		}
		if out[0] != out[1] {
			at := 0
			for at < min(len(out[0]), len(out[1])) && out[0][at] == out[1][at] {
				at++
			}
			from := max(0, at-60)
			t.Fatalf("%s: %d values: at %d of %d and %d: got %.120s, interpreter %.120s", value, n, at, len(out[1]), len(out[0]), out[1][from:], out[0][from:])
		}
		if e := jitRegOfForTest(r, jitGlobalClosureForTest(r, "f")); e == nil || e.code == nil {
			t.Fatalf("%s: %d values: not compiled", value, n)
		}
		return bytes
	}
	// The code grows with the values, not with the values times the calls:
	// of three times as many on amd64, where that would be nine times the
	// code. On arm64 an unsigned offset reaches 32,760 bytes for a load of 64
	// bits: a frame slot past them takes its offset in one move, past 65,535
	// in two, and an addition besides. A conditional branch reaches 1 MB, past
	// which it goes by a B. Code that long is longer a value than code of
	// fewer, so it is compared from 1,000 values on, where both begin, with
	// that of 2,000, which would be four times it.
	few, many, most := 400, 1200, 3.2
	if runtime.GOARCH == "arm64" {
		few, many, most = 1000, 2000, 2.4
	}
	for _, value := range []string{"X + $n", "BigInt.asUintN(64, X - $n)"} {
		a, b := size(value, few), size(value, many)
		t.Logf("%s: %d values and calls: %d bytes; %d: %d, %.2f times", value, few, a, many, b, float64(b)/float64(a))
		if float64(b) > most*float64(a) {
			t.Errorf("%s: %d bytes of code with %d values and calls, %d with %d, more than %v times", value, b, many, a, few, most)
		}
	}
}
