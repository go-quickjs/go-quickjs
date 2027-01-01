//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// jitPolyWholeSetup is RayTrace's testIntersection in small: run's
// shapes[i & 1].f(r) calls two functions, fs and fp, of about 330 and 360
// bytes as inlining counts them (ssa's inlineSize), each with code of its
// own that inlines its helpers add and dot, as V8's code of RayTrace's
// Sphere and Plane intersect had inlined 110 bytes each. warm, which the
// JIT does not compile (with), calls them until each has its code.
func jitPolyWholeSetup() string {
	return `
		function V(x, y, z) { this.x = x; this.y = y; this.z = z }
		V.prototype.add = function add(o) { return new V(this.x + o.x, this.y + o.y, this.z + o.z) }
		V.prototype.dot = function dot(o) { return this.x * o.x + this.y * o.y + this.z * o.z }
		function S(k) { this.k = k } S.prototype.f = function fs(r) {
			let x = r.x | 0; ` + jitPolyBodyForTest("x", 3, 255) + `
			const v = r.add(r); return (x + v.x + r.dot(v) + this.k) | 0 }
		function P(k) { this.k = k } P.prototype.f = function fp(r) {
			let y = r.y | 0; ` + jitPolyBodyForTest("y", 5, 285) + `
			const v = r.add(r); return (y + v.y + r.dot(v) - this.k) | 0 }
		const shapes = [new S(1), new P(2)], ray = new V(1, 2, 3)
		function warm(n) { with ({}) {} let s = 0; for (let i = 0; i < n; i++) s = (s + shapes[i & 1].f(ray)) | 0; return s }
		function run(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + shapes[i & 1].f(ray)) | 0; return s }
		function drive(n) { with ({}) {} let s = 0; for (let i = 0; i < n; i++) s = (s + run(4)) | 0; return s }`
}

// A call of several functions is inlined only where the budget holds all
// of them together, each priced by its size and its code's inlined bytes,
// with a fifth to spare -- as V8's Finalize turns a polymorphic candidate
// away as a whole on its total_size (js-inlining-heuristic.cc 266-276,
// 364-375) -- and only then is each judged alone: run's call of fs and fp,
// whose code inlined add and dot, is over the 920 bytes with them, and
// inlines neither, though the budget holds each alone after the other
// (inlinePoly); fs and fp run their own code, which keeps add and dot
// inlined. Judged target by target, run had inlined both, and what they
// call competed for what they left of the budget, as RayTrace's helpers
// did. Each answer is the interpreter's.
func TestJITPolyCandidateJudgedWhole(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitNativeCountsForTest(t)
	inlined := jitInlinedForTest(t)
	both := jitFreqBothForTest(t, jitPolyWholeSetup())
	both.agree(t, `warm(4000)`)
	r := both.jit
	fs, fp := jitClosureOfForTest(t, r, `S.prototype.f`), jitClosureOfForTest(t, r, `P.prototype.f`)
	sizes := [2][2]int{}
	for i, cl := range []*closure{fs, fp} {
		sizes[i] = [2]int{jitInlineSizeForTest(r, cl), r.jitRegInlinedOf(cl)}
		if sizes[i][1] == 0 {
			t.Fatalf("%s has no code of its own that inlines (size %d)", cl.fn.Name, sizes[i][0])
		}
	}
	// The shape the test is about: the two over the budget together, with
	// a fifth to spare, and each within it after the other's own size.
	whole := (sizes[0][0] + sizes[0][1] + sizes[1][0] + sizes[1][1]) * 12
	first, second := (sizes[0][0]+sizes[0][1])*12, sizes[0][0]*10+(sizes[1][0]+sizes[1][1])*12
	if whole <= 9200 || first > 9200 || second > 9200 || sizes[0][0] > 460 || sizes[1][0] > 460 {
		t.Fatalf("fs and fp are %v (size, inlined), not two the budget holds one after the other and not together", sizes)
	}
	t.Logf("fs and fp (size, inlined): %v", sizes)
	both.agree(t, `drive(3000)`, `run(500)`)
	if ok, _ := jitCountedForTest(r, "run"); !ok {
		t.Fatal("run has no code")
	}
	if got := jitInlinesForTest(t, r, inlined, "run", `S.prototype.f`, `P.prototype.f`); !slices.Equal(got, []int{0, 0}) {
		t.Errorf("run inlines fs and fp %v times, want [0 0]: sizes %v", got, sizes)
	}
	for _, name := range []string{"fs", "fp"} {
		if got := jitInlinesForTest(t, r, inlined, name, `V.prototype.add`, `V.prototype.dot`); !slices.Equal(got, []int{1, 1}) {
			t.Errorf("%s inlines add and dot %v times, want [1 1]", name, got)
		}
	}
}

// jitPolyBodyForTest is a body of about n bytes as inlining counts them
// (jitLongRepeatsForTest), x the variable it steps by k.
func jitPolyBodyForTest(x string, k, n int) string {
	return strings.Repeat(fmt.Sprintf("%s = (%s * %d + 1) | 0; ", x, x, k), jitLongRepeatsForTest(n))
}

// jitClosureOfForTest is the closure the script's global expression src
// gives.
func jitClosureOfForTest(t *testing.T, r *Runtime, src string) *closure {
	t.Helper()
	v, err := r.Run(compileForTest(t, src))
	if err != nil || !v.IsObject() || r.objFn(v.Object()) == nil {
		t.Fatalf("%s: %v %v", src, v, err)
	}
	return r.objFn(v.Object()).closure
}

// The loop can inline both targets before either has code of its own.
// Compile both between the loop and the next call, as when they run
// while the loop compiles in the background. Their inlining of add and
// dot must not now price them out of sparse.
func TestJITFrameInlinePrices(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// Call each target once in sixteen turns, so the loop is hot first.
	setup := jitPolyWholeSetup() + `
		function sparse(n) {
			let s = 0
			for (let i = 0; i < n; i++) {
				if ((i & 14) === 0) s = (s + shapes[i & 1].f(ray)) | 0
			}
			return s
		}`
	both := jitBothForTest(t, setup)
	jitDefaultsForTest(both.jit)
	both.agree(t, "sparse(50000)")
	r := both.jit
	_, loop := jitNamedForTest(r, "sparse")
	if loop == nil || !loop.frameOnly || len(loop.framePrices) == 0 {
		t.Fatalf("no inlining at the loop: %+v", loop)
	}
	both.agree(t, "warm(4000)")
	root := jitGlobalClosure(r, "sparse")
	for _, target := range []string{"S.prototype.f", "P.prototype.f"} {
		cl := jitClosureOfForTest(t, r, target)
		if size, price := r.jitRegInlinedOf(cl), r.jitRegInlinePrice(root, cl); size == 0 || price != 0 {
			t.Fatalf("%s inlined %d bytes, priced at %d for sparse, want nonzero and zero", target, size, price)
		}
	}
	both.agree(t, "sparse(500)")
	_, next := jitNamedForTest(r, "sparse")
	if next == nil || next.frameOnly || next.inlined != loop.inlined || len(next.framePrices) != 0 {
		t.Fatalf("want the loop's %d bytes inlined at function entry, got %+v", loop.inlined, next)
	}
}
