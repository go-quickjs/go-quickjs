//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// bigWarmModes runs f with the JIT compiling on the spot and in the
// background, each compile waited for, so that both count alike.
func bigWarmModes(t *testing.T, f func(t *testing.T, setup func(*Runtime))) {
	for _, bg := range []bool{false, true} {
		name := "on the spot"
		if bg {
			name = "in the background"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f(t, func(r *Runtime) {
				r.SetJITBackground(bg)
				r.jitTest.bgDone = bg
				r.SetJITReport(true)
			})
		})
	}
}

// TestJITBigElementsFirstRuns: a loop of ten reads, writes or updates of a
// BigInt typed array's elements is compiled for them at the first, by the
// element type that the interpreter recorded at each site: over the first five
// runs no element leaves the code for Go, no guard fails and nothing is
// compiled again. Each read had been learned where it left the code, one at a
// time: ten deoptimizations, or 640 exits and ten compiles more; and an
// update's loop, compiled in the background, was judged slow and stayed the
// interpreter's.
func TestJITBigElementsFirstRuns(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for name, form := range map[string]string{
		"read":      "s += t[K];",
		"read var":  "s += t[(i + K) % 10];",
		"read post": "s += t[p++];",
		"read pre":  "s += t[--q];",
		"compare":   "if (t[K] < v) s += v;",
		"product":   "s ^= t[K] * v;",
		"kept":      "x = t[K]; s ^= x;",
		"write":     "t[K] = v;",
		"write var": "t[(i + K) % 10] = v;",
		"add":       "t[K] += v;",
		"add var":   "t[(i + K) % 10] += v;",
		"add value": "s = t[K] += v;",
		"inc":       "t[K]++;",
		"inc old":   "s = t[K]++;",
	} {
		for _, array := range []string{"BigInt64Array", "BigUint64Array"} {
			t.Run(name+"/"+array, func(t *testing.T) {
				t.Parallel()
				bigWarmModes(t, func(t *testing.T, setup func(*Runtime)) {
					var body strings.Builder
					for k := range 10 {
						body.WriteString(strings.ReplaceAll(form, "K", fmt.Sprint(k)))
					}
					rts := regNativeRuntimesWith(t, "const t = new "+array+`(10)
function loop(t, s, v, n) { let x; for (let i = 0; i < n; i++) { let p = 0, q = 10; `+body.String()+` } return s }
function f(n) { for (let i = 0; i < 10; i++) t[i] = BigInt(i); return loop(t, 0n, 3n, n) + ":" + t.join() }`, setup)
					r := rts[0]
					if !r.runNative {
						t.Skip("no native handlers, whose feedback dispatcher fills the lattice")
					}
					for range 5 {
						sameInBoth(t, rts, "f(3000)")
					}
					st := r.RegNativeStats()
					if st.Hosts != 0 || st.Guards != 0 || r.JITStats().Reoptimized != 0 {
						countErrorf(t, "%d exits to Go %v, %d guards failed, compiled again %d times, want none; runs ended %v",
							st.Hosts, st.HostOps, st.Guards, r.JITStats().Reoptimized, st.Ended)
					}
					if _, e := regProfitEntry(t, r, "loop"); e.life.entrySlow || e.life.loopSlow || e.life.ssaStats.work == 0 {
						countErrorf(t, "the loop is the interpreter's: slow %v, at its loop %v, work %d", e.life.entrySlow, e.life.loopSlow, e.life.ssaStats.work)
					}
				})
			})
		}
	}
}

// bigMixedSource has a BigInt64Array, a BigUint64Array whose elements but one
// are past the int64 range (-1n and on), an array of numbers, a Float64Array and
// an object of BigInts, and functions that read, keep or update one's elements,
// two of them through a callee they inline.
const bigMixedSource = `const b = new BigInt64Array(8), u = new BigUint64Array(8), d = new Float64Array(8)
const a = [1n, -2n, 3n, 4n, 5n, 6n, 7n, 8n], o = {}
for (let i = 0; i < 8; i++) { b[i] = BigInt(i - 4); u[i] = BigInt(-i); d[i] = i / 4; o[i] = BigInt(i * i) }
function sum(t, n) { let s = typeof t[0] == "bigint" ? 0n : 0; for (let i = 0; i < n; i++) s += t[i & 7]; return String(s) }
function keep(t, n) { let s = ""; for (let i = 0; i < n; i++) { const q = t[i & 7]; if (i > n - 9) s += q + "," } return s }
function get(t, i) { return t[i] }
function in1(t, n) { let s = 0n; for (let i = 0; i < n; i++) s ^= get(t, i & 7); return String(s) }
function in2(t, n) { let s = 0n; for (let i = 0; i < n; i++) s ^= get(t, i & 7); return String(s) }
function add(t, v, n) { for (let i = 0; i < n; i++) t[i & 7] += v; return t.join() }
`

// TestJITBigElementsOfSeveralKinds: a site known of one BigInt type at its first
// compile, or learned of it, that then meets another receiver, in turn or long
// after, gives each element as it is: -1n of a BigInt64Array, and 2n**64n-1n of a
// BigUint64Array with the same bits.
func TestJITBigElementsOfSeveralKinds(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for name, turns := range map[string][]string{
		"int64 and uint64":         {"sum(b, 1000)", "sum(u, 1000)"},
		"uint64 and int64":         {"sum(u, 1000)", "sum(b, 1000)"},
		"int64 and numbers":        {"sum(b, 1000)", "sum(d, 1000)"},
		"numbers and int64":        {"sum(d, 1000)", "sum(b, 1000)"},
		"int64 and an array":       {"sum(b, 1000)", "sum(a, 1000)"},
		"int64 and an object":      {"sum(b, 1000)", "sum(o, 1000)"},
		"int64 kept, and uint64":   {"keep(b, 1000)", "keep(u, 1000)"},
		"int64 kept, and numbers":  {"keep(b, 1000)", "keep(d, 1000)"},
		"int64 and uint64 inlined": {"in1(b, 1000)", "in2(u, 1000)"},
		"int64 inlined twice":      {"in1(b, 1000)", "in2(b, 1000)"},
		"int64 and array inlined":  {"in1(b, 1000)", "in2(a, 1000)"},
		"uint64 after int64":       {"sum(b, 9000)", "sum(b, 9000)", "sum(u, 1000)", "sum(u, 1000)", "sum(u, 1000)"},
		"numbers after int64":      {"sum(b, 9000)", "sum(b, 9000)", "sum(d, 1000)", "sum(d, 1000)", "sum(d, 1000)"},
		"updates of both":          {"add(b, 3n, 1000)", "add(u, 3n, 1000)"},
		"updates of numbers too":   {"add(b, 3n, 1000)", "add(d, 3, 1000)"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bigWarmModes(t, func(t *testing.T, setup func(*Runtime)) {
				rts := regNativeRuntimesWith(t, bigMixedSource, setup)
				if got := sameInBoth(t, rts, "u.join()"); !strings.HasPrefix(got, "0,18446744073709551615,18446744073709551614,") {
					t.Fatalf("the BigUint64Array is %s", got)
				}
				for range 40 {
					for _, turn := range turns {
						sameInBoth(t, rts, turn)
					}
				}
			})
		})
	}
}

// TestJITBigElementOddReceiver: a site known of BigInt64Arrays by its lattice
// byte alone, which then meets one object, still reads the arrays' elements as
// machine words: only one that meets others often is Go's (jitRegOddKeySeen),
// as where its exits taught it the type.
func TestJITBigElementOddReceiver(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	bigWarmModes(t, func(t *testing.T, setup func(*Runtime)) {
		rts := regNativeRuntimesWith(t, bigMixedSource+`function first(t, n) { let s = 0n; for (let i = 0; i < n; i++) s ^= t[0]; return s }`, setup)
		r := rts[0]
		if !r.runNative {
			t.Skip("no native handlers, whose feedback dispatcher fills the lattice")
		}
		for range 3 {
			sameInBoth(t, rts, "first(b, 3000)")
		}
		sameInBoth(t, rts, "first(o, 1)")
		for range 3 {
			sameInBoth(t, rts, "first(b, 3000)")
		}
		cl, e := regProfitEntry(t, r, "first")
		l, read := e.life, -1
		for pc, w := range cl.reg.rc.Code {
			if w.Op() == bytecode.RGetIndexI {
				read = pc
			}
		}
		if read < 0 {
			t.Fatal("no element read")
		}
		if got := jitBigReadAt(l.typedReads, read, &l.hintSteps); got != jitBigRead || jitHintHas(l.keyedReads, int32(read), &l.hintSteps) {
			t.Errorf("the site is learned %#x of a BigInt type, Go's %v, want %#x and native code's", got, jitHintHas(l.keyedReads, int32(read), &l.hintSteps), jitBigRead)
		}
		if st := r.RegNativeStats(); st.Hosts != 1 || st.Guards != 0 {
			countErrorf(t, "%d exits to Go %v and %d guards failed, want one exit, the object's; runs ended %v", st.Hosts, st.HostOps, st.Guards, st.Ended)
		}
	})
}
