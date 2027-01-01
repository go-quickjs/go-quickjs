//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// TestJITParkedCalleeDeepRead compiles callers of a function whose code is
// parked: one that reads a property three prototypes up its receiver's
// chain, past what a cache holds, whose receiver has a property of its own
// at the index the prototype's is found at. The callers inline it, called
// plainly and through a function that hands its arguments on, and deoptimize
// at an object of a new layout at each step, compiled again while the
// callee is parked. Each answer is the prototype's value: the reads the
// caller is compiled from name every prototype (jitDeepRead's whole), the
// callee's code brought back first (jitCalleeLearned), and what a parking
// clears is the parked state's own, so that the callee's site caches lose
// nothing by it, its object alive or not.
func TestJITParkedCalleeDeepRead(t *testing.T) {
	t.Parallel()
	const src = `
		var P3 = { a: 1, k: 1 }, P2 = Object.create(P3), P1 = Object.create(P2), o = Object.create(P1);
		o.x = 5; o.y = 1000;
		function read(o) { return o.k }
		function hand(o) { return read.apply(this, arguments) }
		var zs = [{v: 1}, {b: 1, v: 1}, {c: 1, v: 1}, {d: 1, v: 1}, {e: 1, v: 1}, {f: 1, v: 1}, {g: 1, v: 1}, {h: 1, v: 1}];
	`
	const caller = `function NAME(o, n, z) {
		var s = 0, a;
		for (var i = 0; i < n; i++) { s += CALL(o); a = z.v }
		return s
	}`
	modes := []struct {
		name string
		set  func(r *Runtime)
	}{
		{"spot", func(r *Runtime) { r.SetJITBackground(false) }},
		{"background", func(r *Runtime) { r.SetJITBackground(true) }},
		// Each compile done as it is handed over, installed at the next
		// check.
		{"background at once", func(r *Runtime) {
			r.SetJITBackground(true)
			r.jitTest.bgDone = true
		}},
		// Handed to the workers, none beginning it: taken back
		// (jitRegTakeBack).
		{"taken back", func(r *Runtime) {
			r.SetJITBackground(true)
			r.jitTest.bgUnstarted = true
		}},
		// Gathered for the workers and built on the runtime's goroutine
		// all the same: a snapshot that is of no use, and one whose build
		// misses an answer.
		{"gathered in vain", func(r *Runtime) {
			r.SetJITBackground(true)
			r.jitTest.snapBad = func(*jitSnapshot) bool { return true }
		}},
		{"missed", func(r *Runtime) {
			r.SetJITBackground(true)
			r.jitStress.background, r.jitStress.checks, r.jitStress.miss = true, 1, true
		}},
	}
	for _, m := range modes {
		for _, call := range []string{"read", "hand"} {
			t.Run(m.name+"/"+call, func(t *testing.T) {
				t.Parallel()
				r := jitRuntimeForTest(t, Config{JIT: true})
				m.set(r)
				var apart atomic.Bool // read is called, not inlined
				r.jitTest.noInline = func(fn *bytecode.Function) bool { return apart.Load() && fn.Name == "read" }
				run := func(s string) float64 {
					v, err := r.Run(compileForTest(t, s))
					if err != nil {
						t.Fatal(err)
					}
					r.jitDrain()
					return v.Number()
				}
				run(src)
				// settle ends the compiles under way, which a parking waits
				// for (jitRegParkSome), those no worker was given too.
				settle := func() {
					for len(r.jit.regJobs) != 0 {
						for _, j := range slices.Clone(r.jit.regJobs) {
							if j.unstarted {
								j.unstarted = false
								jitWorkers.submit(j)
							}
							<-j.done
						}
						r.jitDrain()
					}
				}
				warm := func(name string) {
					for range 3 {
						run("for (var i = 0; i < 3000; i++) hand(o)")
						run(name + "(o, 3000, zs[0])")
						settle()
					}
				}
				run("for (var i = 0; i < 3000; i++) hand(o)")
				s := r.jit
				key := r.jitRegKeyOf(jitGlobalClosure(r, "read"))
				parked, shared, wrong := 0, false, 0
				for f := range 6 {
					name := fmt.Sprintf("caller%d", f)
					run(strings.NewReplacer("NAME", name, "CALL", call).Replace(caller))
					if e := s.regCache[key]; e != nil {
						// Its code let go of, it learns its read anew, of
						// its site's cache.
						s.regLetGo(key, e)
					}
					warm(name)
					// A function of host operations alone, as read is, is compiled, and
					// again once its code has failed, for a native caller's call. Where
					// all its callers inline it there is none, and nothing to park: which
					// of the compiles above ended first had decided that.
					apart.Store(true)
					run(fmt.Sprintf("function alone%d(o, n) { var s = 0; for (var i = 0; i < n; i++) s += read(o); return s }", f))
					for i := 0; i < 20 && (s.regCache[key] == nil || s.regCache[key].code == nil); i++ {
						run(fmt.Sprintf("alone%d(o, 3000)", f))
						settle()
					}
					apart.Store(false)
					before := parked
					for z := range 8 * 4 {
						settle()
						if e := s.regCache[key]; e != nil && e.code != nil {
							s.regParkEntry(key, e, s.flushNow(), map[unsafe.Pointer]weak.Pointer[byte]{}, nil)
							parked++
							if bad := s.parkedShared(); bad != "" && !shared {
								shared = true
								t.Errorf("the parking cleared what %s holds", bad)
							}
						}
						if v := run(fmt.Sprintf("%s(o, 3000, zs[%d])", name, z/4)); v != 3000 {
							if wrong++; wrong == 1 {
								t.Errorf("%s's sum with zs[%d] is %v, want 3000", name, z/4, v)
							}
						}
					}
					if parked == before {
						t.Errorf("the callee was never parked while %s ran", name)
					}
				}
				if wrong != 0 {
					t.Errorf("%d wrong sums", wrong)
				}
			})
		}
	}
}

// TestJITDeepReadNotWholeIsNoCase: a read past a cache's prototypes that
// lost one, or a layout, makes no case of its site's (deepCase), nor does a
// getter or setter found so (jitAccessorLive): without holders the case
// would be one of a property the object has itself.
func TestJITDeepReadNotWholeIsNoCase(t *testing.T) {
	// Serial: the count of the reads refused (jitDeepReadsRefused), which
	// every test's end holds at those meant, is the process's.
	r := jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, `
		var P3 = { a: 1, k: 1 }, P2 = Object.create(P3), P1 = Object.create(P2), o = Object.create(P1);
		o.x = 5; o.y = 1000;
	`)); err != nil {
		t.Fatal(err)
	}
	v, _ := r.GetProp(Obj(r.Global()), r.Intern("o"))
	d, ok := r.jitDeepReadOf(v.Object(), r.Intern("k"))
	if !ok || d.n != 3 || !d.whole() {
		t.Fatalf("read of o.k found: %v, %d prototypes, whole %v", ok, d.n, d.whole())
	}
	fb := &jitFeedback{r: r}
	if c, ok := fb.deepCase(&d); !ok || c.Holders[0].Object == 0 {
		t.Fatalf("a whole read's case: %+v, %v", c, ok)
	}
	lost := []func(d *jitDeepRead){func(d *jitDeepRead) { d.shape = nil }}
	for i := range d.n {
		lost = append(lost,
			func(d *jitDeepRead) { d.up[i] = 0 },
			func(d *jitDeepRead) { d.shapes[i] = nil })
	}
	was := jitDeepReadsRefused.Load()
	for i, lose := range lost {
		d := d
		lose(&d)
		if c, ok := fb.deepCase(&d); ok {
			t.Errorf("loss %d: a case %+v of a read that is not whole", i, c)
		}
		a := jitAccessorCase{shape: d.shape, up: d.up[:d.n], shapes: d.shapes[:d.n]}
		if r.jitAccessorLive(&a, false) {
			t.Errorf("loss %d: an accessor's case that is not whole is live", i)
		}
	}
	n := jitDeepReadsRefused.Load() - was
	if n != int64(len(lost)) {
		t.Fatalf("%d reads counted as refused, want %d", n, len(lost))
	}
	jitDeepReadsMeant.Add(n)
}

// TestJITCalleeFeedbackMaker: what a compile inlines a callee from is made
// by jitCalleeFeedback alone, which brings a parked callee back, and by the
// walk's gatherNode, whose nodes are of callees found not parked
// (prepareNode), which jitGatheredCheck holds at each.
func TestJITCalleeFeedbackMaker(t *testing.T) {
	t.Parallel()
	pkgs, err := parser.ParseDir(token.NewFileSet(), ".", func(f fs.FileInfo) bool { return !strings.HasSuffix(f.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	var made []string
	for _, f := range pkgs["vm"].Files {
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok {
					return true
				}
				if id, ok := lit.Type.(*ast.Ident); !ok || id.Name != "jitFeedback" {
					return true
				}
				names := map[string]bool{}
				for _, e := range lit.Elts {
					if kv, ok := e.(*ast.KeyValueExpr); ok {
						names[kv.Key.(*ast.Ident).Name] = true
					}
				}
				if names["root"] && names["cl"] {
					made = append(made, fn.Name.Name)
				}
				return true
			})
		}
	}
	slices.Sort(made)
	if want := []string{"gatherNode", "jitCalleeFeedback"}; !slices.Equal(made, want) {
		t.Fatalf("callees' feedback made in %v, want %v", made, want)
	}
}
