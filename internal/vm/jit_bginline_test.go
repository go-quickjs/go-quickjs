//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// jitForwarderPrograms have constructors that hand their arguments on, each
// program's functions made of one template: a function f of a count of turns,
// and want, what it returns for 100.
var jitForwarderPrograms = []struct {
	name, src string
	want      float64
}{
	{"classes of other counts", `
		function create() { return function () { this.initialize.apply(this, arguments) } }
		const One = create(), Two = create(), Three = create()
		One.prototype.initialize = function (a) { this.x = a; this.y = 1; this.z = 1 }
		Two.prototype.initialize = function (a, b) { this.x = b; this.y = a; this.z = 2 }
		Three.prototype.initialize = function (a, b, c) { this.x = c; this.y = b; this.z = a }
		function f(n) {
			let s = 0
			for (let i = 0; i < n; i++) {
				const a = new One(i), b = new Two(i, 3), c = new Three(i, 5, 7)
				s += a.x + a.y * 2 + a.z * 3 + b.x * 5 + b.y * 7 + b.z * 11 + c.x * 13 + c.y * 17 + c.z * 19
			}
			return s
		}`, 100*(2+3+15+22+91+85) + 4950*(1+7+19)},
	{"classes of one count", `
		function create() { return function () { this.initialize.apply(this, arguments) } }
		const A = create(), B = create(), C = create()
		A.prototype.initialize = function (a, b) { this.x = a; this.y = b }
		B.prototype.initialize = function (a, b) { this.x = b; this.y = a }
		C.prototype.initialize = function (a, b) { this.y = a - b; this.x = 7 }
		function f(n) {
			let s = 0
			for (let i = 0; i < n; i++) {
				const a = new A(i, 1), b = new B(i, 1), c = new C(i, 1)
				s += a.x + a.y * 2 + b.x * 3 + b.y * 5 + c.x * 7 + c.y * 11
			}
			return s
		}`, 100*(2+3+49-11) + 4950*(1+5+11)},
	{"a class of two counts", `
		function K() { this.initialize.apply(this, arguments) }
		K.prototype.initialize = function (a, b, c) { this.x = a; this.y = b; this.z = c }
		function f(n) {
			let s = 0
			for (let i = 0; i < n; i++) {
				const a = new K(i, 1), b = new K(i, 2, 3)
				s += a.x + a.y * 2 + (a.z === undefined ? 1 : 1000) + b.x * 3 + b.y * 5 + b.z * 7
			}
			return s
		}`, 100*(2+1+10+21) + 4950*(1+3)},
	{"classes that construct", `
		function create() { return function () { this.initialize.apply(this, arguments) } }
		const In = create(), Out = create()
		In.prototype.initialize = function (a, b) { this.a = a; this.b = b }
		Out.prototype.initialize = function (a, b, c) { this.p = new In(a, b); this.q = new In(b, c) }
		function f(n) {
			let s = 0
			for (let i = 0; i < n; i++) {
				const o = new Out(i, 1, 2)
				s += o.p.a + o.p.b * 2 + o.q.a * 3 + o.q.b * 5
			}
			return s
		}`, 100*(2+3+10) + 4950},
}

// jitInlineAnswersForTest is what j's function, built from fb, inlines, the
// callees' closures in the order they were decided, and refuses, each call by
// its place and why; and its listing, or a snapshot's miss.
func jitInlineAnswersForTest(t *testing.T, j *jitRegJob, fb ssa.Feedback) (inlined []uintptr, refused []ssa.InlineRefusal, listing string) {
	t.Helper()
	listing = jitSnapBuildForTest(t, j, fb)
	w := jit.GetWorkspace()
	defer jit.PutWorkspace(w)
	w.SSA.RecordRefusals = true
	defer func() { w.SSA.RecordRefusals = false }()
	f, err := ssa.BuildIn(&w.SSA, j.p, fb)
	if err != nil {
		t.Fatal(err)
	}
	// The build lists what it refused in no order.
	refused = slices.SortedFunc(slices.Values(f.InlineRefusals), func(a, b ssa.InlineRefusal) int {
		return cmp.Or(cmp.Compare(a.Nest, b.Nest), cmp.Compare(a.PC, b.PC), cmp.Compare(a.Callee, b.Callee), cmp.Compare(a.Why, b.Why))
	})
	return slices.Clone(f.Inlined), refused, listing
}

// TestJITBackgroundInlinesAsOnTheSpot holds a compile in the background to
// inline and to refuse what one on the spot does, for one state of the
// program and over a run. A callee's answers are asked once a compile and kept
// by what they depend on (jitSnapCallee), of which a compile on the spot,
// which asks each call's callee anew, knows nothing: kept by the closure,
// which all the functions of a template share, the constructions of
// jitForwarderPrograms' classes had one another's answers, and of the callees
// of the V8 suite's RayTrace the background inlined 85 of 134.
func TestJITBackgroundInlinesAsOnTheSpot(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.bgDone = true })
	for _, p := range jitForwarderPrograms {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			type ran struct {
				refused        map[string]uint64
				guards, exits  uint64
				inlined, again uint64
			}
			run := func(background bool) (*Runtime, ran) {
				r := newTestRuntime(t, Config{JIT: true})
				jitDefaultsForTest(r)
				r.SetJITBackground(background)
				r.SetJITReport(true)
				jitRunForTest(t, r, p.src)
				for range 40 {
					jitCallForTest(t, r, `f(2000), f(100)`, p.want)
				}
				st, rs := r.JITStats(), r.RegNativeStats()
				return r, ran{rs.InlineRefused, rs.Guards, rs.Hosts, st.Inlined, st.Reoptimized}
			}
			r, spot := run(false)
			// One state, its compile both ways.
			cl := jitGlobalClosureForTest(r, "f")
			j := jitRegJobForTest(t, r, cl)
			defer jit.PutWorkspace(j.w)
			in, no, listing := jitInlineAnswersForTest(t, j, j.snap)
			liveIn, liveNo, live := jitInlineAnswersForTest(t, j, r.jitRegFeedbackFor(cl, j.p))
			if len(liveIn) == 0 {
				t.Error("nothing inlined on the spot: the program shows nothing")
			}
			if !slices.Equal(in, liveIn) || !slices.Equal(no, liveNo) {
				t.Errorf("from the snapshot %d callees inlined, refused %v; from the feedback %d, refused %v", len(in), no, len(liveIn), liveNo)
			} else if listing != live {
				t.Errorf("built from the snapshot:\n%s\nfrom the feedback:\n%s", listing, live)
			}
			// And whole runs, which compile at other times.
			_, bg := run(true)
			t.Logf("on the spot %+v, in the background %+v", spot, bg)
			if bg.inlined == 0 {
				t.Error("nothing inlined in the background")
			}
			for _, why := range slices.Sorted(maps.Keys(bg.refused)) {
				if spot.refused[why] == 0 {
					t.Errorf("%q refused %d calls in the background and none on the spot", why, bg.refused[why])
				}
			}
			if bg.exits > spot.exits+20 || bg.guards > spot.guards+5 {
				t.Errorf("%d exits, %d failed guards in the background; %d and %d on the spot", bg.exits, bg.guards, spot.exits, spot.guards)
			}
		})
	}
}

// jitRunForTest runs src in r.
func jitRunForTest(t *testing.T, r *Runtime, src string) {
	t.Helper()
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(fmt.Errorf("%s: %w", src, err))
	}
}
