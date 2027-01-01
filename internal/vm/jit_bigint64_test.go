//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// BigInt arithmetic and comparisons whose operands, BigInts in the int64
// range, a site has met (jitRegBigIntSeen): native code makes them unboxed,
// each result boxed in a keep cell, until a speculation fails -- a result
// outside the range, a BigInt on the heap, a number -- and the site is
// Go's. BigInt literals are not compiled, so the constants are globals.
const bigInt64Setup = `
	var zero = BigInt(0), one = BigInt(1), two = BigInt(2), m = BigInt(1000003)
	var start = BigInt(1) << BigInt(20), near = BigInt(1) << BigInt(31)
	var max = (BigInt(1) << BigInt(63)) - one, min = -(BigInt(1) << BigInt(63)), huge = BigInt(1) << BigInt(80)
	function squares(n, a) {
		let s = zero
		for (let i = 0; i < n; i++) { s += a * a; a += one }
		return Number(s % m)
	}
	function down(n, x, step) {
		let lo = -x, mid = zero, c = 0
		for (let i = 0; i < n && x > lo; i++) {
			x -= step
			if (x < mid) c++
			if (x >= mid) c += 2
			if (x <= lo) c += 3
		}
		return c + Number(x % m)
	}
	function edges(n, a, b) {
		let c = 0, x
		for (let i = 0; i < n; i++) {
			x = a * b
			c += Number(x % m)
			x = a - b
			c += Number(x % m)
		}
		return c
	}
	function stores(n, a) {
		const o = { v: zero }, arr = [], fs = []
		let s = zero
		for (let i = 0; i < n; i++) {
			const b = a * two
			o.v = a + b
			arr[i & 15] = a - b
			if (i % 100 == 0) fs.push(() => b)
			s += id(o.v) + arr[i & 15]
			a += one
		}
		for (const f of fs) s += f()
		return Number(s % m)
	}
	function id(x) { return x }
	function changes(n, k, odd) {
		let s = zero, a = one
		for (let i = 0; i < n; i++) {
			s += i == k ? odd : a
			a += one
		}
		return Number(s % m)
	}
	function mixed(n, k) {
		try { return changes(n, k, 1) } catch (e) { return e instanceof TypeError ? -1 : -2 }
	}
	function over(n, a) {
		// Across 2^63: native code meets BigInts past int64 held in their
		// Values, which its unboxing exits at.
		let s = a, c = 0
		for (let i = 0; i < n; i++) {
			s = s + one
			if (s > a) c++
			if (s < max) c += 2
			c += Number((s - a) % m)
		}
		return c
	}
	function past(n, a, b) {
		// Compiled for BigInts in the int64 range, then given one past it,
		// held in its Value: its unboxing exits.
		let c = 0
		for (let i = 0; i < n; i++) {
			if (a < b) c++
			if (a >= b) c += 2
			c += Number((a - b) % m)
		}
		return c
	}
	function all(n, k) {
		return squares(n, start) + squares(n, near) * 3 + down(n, max, start) * 5 + down(n, min + one, -start) * 7 +
			edges(n, max, one) + edges(n, min, -one) * 11 + edges(n, near, near) * 13 + stores(n, start) * 17 +
			changes(n, k, huge) * 19 + mixed(n, k) * 23 + over(n, max - 1000n) * 29 +
			past(n, k == 1000 ? max + 5n : max - 5n, max - 7n) * 31
	}
`

func TestJITBigInt64(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// Go's collector marks now and then, so that what is stored of Go's
	// pointers as boxes are made goes through Go's write barrier too.
	var stop atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for !stop.Load() {
			runtime.GC()
		}
	}()
	defer func() { stop.Store(true); <-done }()
	var srcs []string
	for range 40 {
		srcs = append(srcs, `all(2000, 5000)`)
	}
	for _, k := range []string{"5", "700", "1999", "1000"} {
		srcs = append(srcs, `all(2000, `+k+`)`)
	}
	r := jitDefaultRuns(t, bigInt64Setup, srcs...)
	// Native BigInt sites that held: some of each function's are learned
	// and none failed since.
	for _, name := range []string{"squares", "down", "stores"} {
		cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern(name)).value().Object()).closure
		e := jitCodeForTest(r, name)
		if e == nil {
			t.Fatalf("%s has no code", name)
		}
		// Learned at a guard that failed, or from the register
		// interpreter's marks.
		held := 0
		re := r.jit.regCache[r.jitRegKeyOf(cl)]
		rf := r.jitRegFeedbackFor(cl, re.p)
		for pc := range re.p.Code {
			if rf.BigInt(pc) && !rf.Generic(pc) {
				held++
			}
		}
		if held == 0 {
			t.Errorf("%s: no native BigInt site held (learned %v, failed %v)", name, e.bigints, e.failed)
		}
	}
}

// A BigInt division, remainder or product of Int64s in a native callee's
// level -- one a native caller called, or the handlers' bridge entered
// from the interpreter -- before the level's first call of Go: on amd64,
// DIV, IDIV and MUL take RDX, the register that holds the level's
// operands' first, which the code had read back from the context, where
// only a call of Go leaves the level's own (mir's frameOut). Another
// level's there, the callee had gone on with its operands, and its next
// call of Go's state, past another level's frame. Each call of Go in the
// package's tests checks that the calling level's frame ends at the
// stack's top (jitTopEndCheck).
const bigIntCalleeSetup = `
	var big = BigInt(1) << BigInt(40), seven = BigInt(7), eleven = BigInt(11), m = BigInt(997), k = BigInt(1000)
	function rem(a, b) {
		const q = a / b, r = a % b, p = a * b
		return Number(q % k) + Number(r) * 3 + Number(p % m) * 5
	}
	function caller(n) {
		let s = 0
		for (let i = 0; i < n; i++) s += rem(big + BigInt(i), seven)
		return s
	}
`

func TestJITBigIntDivideInCallee(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			t.Parallel()
			nativeForTest(t, native)
			// rem a level of its own, not inlined into caller's.
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "rem" }
			})
			var srcs []string
			for i := range 30 {
				// A native caller's calls of rem, then the interpreter's,
				// which the handlers' bridge enters rem's code from, in
				// the run's context the caller's stretch left.
				srcs = append(srcs, `caller(500)`, fmt.Sprintf(`rem(big + BigInt(%d), eleven) + rem(big, seven)`, i))
			}
			r := jitDefaultRuns(t, bigIntCalleeSetup, srcs...)
			if jitCodeForTest(r, "rem") == nil {
				t.Fatal("rem has no code")
			}
			if native && r.jit.bridgeIns == 0 {
				countFatalf(t, "the bridge entered no code")
			}
			for _, c := range []struct {
				src  string
				want float64
			}{{"caller(500)", 1620960}, {"rem(big + BigInt(29), eleven)", 4346}} {
				v, err := r.Run(compileForTest(t, c.src))
				if err != nil {
					t.Fatal(err)
				}
				if v.Number() != c.want {
					t.Errorf("%s = %v, want %v", c.src, v.Number(), c.want)
				}
			}
		})
	}
}

// A loop's BigInt that only the values after the loop take is not boxed at
// each turn: the phi where the ways out of the loop meet takes the unboxed
// value (ssa's unboxBigPhis). Past the 50 bits a value holds, a box is an
// allocation: thousands of turns had made thousands.
func TestJITBigIntBoxedAfterItsLoop(t *testing.T) {
	// Serial: it holds the collector, to count what the heap gives.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `var out;
		function sum(n) { let s = 0n, a = 1n << 24n; for (let i = 0; i < n; i++) { s += a * a; a += 1n } out = s; return n }
		function hash(n) { let h = 0xcbf29ce484222325n; for (let i = 0; i < n; i++) h = BigInt.asUintN(64, (h ^ BigInt(i & 127)) * 0x100000001b3n); out = h; return n }
		function neg(n, k) { let s = -(1n << 60n); for (let i = 0; i < n; i++) s -= 3n; if (k) s = 1n << 55n; out = s; return n }
		function read(f, n, k) { f(n, k); return Number(out % 1000003n) }`
	r := jitDefaultRuns(t, setup, slices.Repeat([]string{`read(sum, 3000)`, `read(hash, 3000)`, `read(neg, 3000, false)`, `read(neg, 0, true)`}, 20)...)
	r.jitDrain()
	defer holdCollectorNow(t)()
	for _, call := range []string{`sum(%d)`, `hash(%d)`, `neg(%d, false)`} {
		grew := func(n int) (made uint64) {
			src := compileForTest(t, fmt.Sprintf(call, n))
			uncollected(t, r, fmt.Sprintf(call, n), func() {
				was := r.heap.TotalAllocatedBytes()
				if _, err := r.Run(src); err != nil {
					t.Fatal(err)
				}
				made = r.heap.TotalAllocatedBytes() - was
			})
			return made
		}
		grew(3000)
		if few, many := grew(300), grew(9000); many > few+8700*24/10 {
			countErrorf(t, "%s: %d bytes for 300 turns, %d for 9000: a box at each turn", call, few, many)
		}
	}
}
