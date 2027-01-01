//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit"
)

// TestJITFunctionsAlikeShareASnapshot holds a compile's snapshot to one for
// the functions of a template whose captured bindings answer what is asked of
// them alike, and to one for each that they answer otherwise: two functions of
// one template inlined in f, a and b, and how many snapshots its gathers make
// of them. Alike is the value each binding asked of gives -- the same
// constructor, receiver or function, not one of its layout -- and the kind of
// typed array it holds, or none; what no gather asked of may differ.
func TestJITFunctionsAlikeShareASnapshot(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const f = `
		function f(n) { let s = 0; for (let i = 0; i < n; i++) s += a(o, i, false) + b(o, i, false); return s }`
	for _, c := range []struct {
		name, src string
		want      int
	}{
		{"what they capture not asked", `
			function make(k) { return function (o, i) { return k + i } }
			const o = {}, a = make(1), b = make(2.5)`, 1},
		{"one constructor", `
			class P {}
			function make(K, k) { return function (o) { return o instanceof K ? k : 0 } }
			const o = new P(), a = make(P, 1), b = make(P, 2)`, 1},
		{"two constructors", `
			class P {}
			class Q {}
			function make(K) { return function (o) { return o instanceof K ? 1 : 0 } }
			const o = new P(), a = make(P), b = make(Q)`, 2},
		{"arrays of one type", `
			function make(t) { return function (o, i, on) { return on ? t[i] : i } }
			const o = {}, a = make(new Int8Array(4)), b = make(new Int8Array(8))`, 1},
		{"arrays of two types", `
			function make(t) { return function (o, i, on) { return on ? t[i] : i } }
			const o = {}, a = make(new Int8Array(4)), b = make(new Float64Array(4))`, 2},
		{"a receiver of two layouts", `
			function make(g) { return function (o, i, on) { return on ? g.x : i } }
			const o = {}, a = make({x: 1}), b = make({y: 1, x: 2})`, 2},
		{"two receivers of one layout", `
			function make(g) { return function (o, i, on) { return on ? g.x : i } }
			const o = {}, a = make({x: 1}), b = make({x: 2})`, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true})
			jitDefaultsForTest(r)
			jitRunForTest(t, r, c.src+f+`
				for (let i = 0; i < 20; i++) f(300)`)
			if n := jitBuildsSameForTest(t, r, "f"); n != 2 {
				t.Errorf("%d callees inlined, want 2", n)
			}
			j := jitRegJobForTest(t, r, jitGlobalClosureForTest(r, "f"))
			defer jit.PutWorkspace(j.w)
			a, err := r.Run(compileForTest(t, "a"))
			if err != nil {
				t.Fatal(err)
			}
			nodes, functions := 0, 0
			for _, n := range j.snap.s.walk.order {
				if n.cl != r.objFn(a.Object()).closure {
					continue
				}
				n.callees(func(x *jitWalkCallee) {
					functions++
					if x.s != nil && !x.shares {
						nodes++
					}
				})
			}
			if functions != 2 || nodes != c.want {
				t.Errorf("%d snapshots of %d functions, want %d of 2", nodes, functions, c.want)
			}
		})
	}
}

// TestJITTargetsOfOneTemplateApart holds what a compile's snapshot took of a
// call's target to the function called, not to its template: of two arrows one
// place of a derived constructor makes, sharing their closure and register
// code, late, whose this is bound, has a native call, and early, whose super()
// never ran, has none, whichever f calls first.
func TestJITTargetsOfOneTemplateApart(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
		let early, late
		class B {}
		class D extends B {
			constructor(whole) {
				const a = () => this
				if (!whole) { early = a; return {} }
				super()
				late = a
			}
		}
		const o = new D(true)
		new D(false)
		function threw() { try { early() } catch (e) { return e instanceof ReferenceError } }
	`
	for _, c := range []struct{ name, f string }{
		{"early first", `function f(n) { let s = 0; for (let i = 0; i < n; i++) { try { early() } catch { s++ }; if (late() === o) s++ } return s }`},
		{"late first", `function f(n) { let s = 0; for (let i = 0; i < n; i++) { if (late() === o) s++; try { early() } catch { s++ } } return s }`},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true})
			jitDefaultsForTest(r)
			jitRunForTest(t, r, src+c.f+`
				for (let i = 0; i < 20; i++) if (f(300) !== 600) throw new Error('f: ' + f(300))
				if (!threw()) throw new Error('early() bound its this')`)
			object := func(name string) Object {
				v, err := r.Run(compileForTest(t, name))
				if err != nil {
					t.Fatal(err)
				}
				return v.Object()
			}
			early, late := object("early"), object("late")
			if a, b := r.objFn(early).closure, r.objFn(late).closure; a != b {
				t.Fatal("the two arrows do not share their closure")
			}
			j := jitRegJobForTest(t, r, jitGlobalClosureForTest(r, "f"))
			defer jit.PutWorkspace(j.w)
			s := j.snap.s
			tg := &s.d.calls.tg
			if !tg.gathered {
				t.Fatalf("the calls' targets were asked at the gather (eager %d), not derived", tg.eagerWhy)
			}
			native := map[Object]int{}
			for pc, op := range s.ops {
				if jitSnapAsks[op]&(1<<snapNativeCalls) != 0 {
					for _, site := range j.snap.NativeCalls(pc) {
						native[Object(site.Callee)]++
					}
				}
			}
			if native[late] != 1 || native[early] != 0 {
				t.Errorf("%d native calls of late and %d of early, want 1 and none", native[late], native[early])
			}
		})
	}
}

// TestJITLearnedClosureOfDeadCellLetGo holds the sweep of a function's learned
// calls to each call's own closure: of two of one template, learned without
// their objects (as jitRegInlined learns a closure the code makes), the one
// whose captured cell a collection found dead is let go of while Go still
// holds the closure, for a compile that asked it would read the cell; the
// other stays, and so does the list a snapshot has taken.
func TestJITLearnedClosureOfDeadCellLetGo(t *testing.T) {
	t.Parallel()
	const deadCell, liveCell = 16, 17
	code := &closureCode{}
	gone, stays := &closure{closureCode: code, upvalues: []upvalue{deadCell}}, &closure{closureCode: code, upvalues: []upvalue{liveCell}}
	list := []jitInline{{pc: 1, cl: jitWeakClosureOf(stays)}, {pc: 2, cl: jitWeakClosureOf(gone)}, {pc: 3, forEach: true, cb: jitWeakClosureOf(gone)}}
	all := func(uint32) bool { return true }
	if got := sweepJITLearnedCalls(list, all, nil); unsafe.SliceData(got) != unsafe.SliceData(list) {
		t.Error("nothing dead, but a list of its own")
	}
	got := sweepJITLearnedCalls(list, func(id uint32) bool { return id != deadCell }, nil)
	if got[0].cl.get() != stays || got[1].cl.get() != nil || got[2].cb.get() != nil {
		t.Errorf("kept %v, %v and %v, want the first's closure alone", got[0].cl.get(), got[1].cl.get(), got[2].cb.get())
	}
	if !got[1].cl.dead() || !got[1].cl.sameCode(stays) || !got[2].cb.dead() {
		t.Error("a closure let go of is not known by its code any more")
	}
	if list[1].cl.get() != gone || list[2].cb.get() != gone {
		t.Error("the sweep changed the list it was given")
	}
	runtime.KeepAlive(gone)
	runtime.KeepAlive(stays)
}
