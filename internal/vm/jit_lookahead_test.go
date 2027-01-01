//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// A look ahead writes nothing of the JIT's either: the code, the learning and
// the pools are byte for byte what they were, but for the mark of the look.
func TestLookAheadWritesNothingOfTheJITs(t *testing.T) {
	t.Parallel()
	r := lookRuntime(t, true, heap.StepMode{})
	r.SetJITWarmUp(1, 1)
	stressRun(t, r, "String(sites(5000) + churn(40))")
	r.heap.CollectMinor()
	stressRun(t, r, "String(sites(300) + churn(3))") // what is young is not reached
	s := r.jit

	follow := map[reflect.Type]bool{
		reflect.TypeFor[jitLearned](): true, reflect.TypeFor[jitRegEntry](): true, reflect.TypeFor[abi.ObjectPool](): true,
		reflect.TypeFor[propCache](): true, reflect.TypeFor[propPoly](): true, reflect.TypeFor[propSeen](): true,
		reflect.TypeFor[jitFeedback](): true, reflect.TypeFor[jitPoolSource](): true,
	}
	var state strings.Builder
	var seen map[unsafe.Pointer]bool
	raw := func(p unsafe.Pointer, n uintptr) {
		if n != 0 {
			state.Write(unsafe.Slice((*byte)(p), n))
		}
	}
	var walk func(v reflect.Value)
	walk = func(v reflect.Value) {
		switch v.Kind() {
		case reflect.Struct:
			for i := range v.NumField() {
				walk(v.Field(i))
			}
			if src := v.Addr().UnsafePointer(); v.Type() == reflect.TypeFor[abi.ObjectPool]() {
				if p := (*jitPoolSource)((*abi.ObjectPool)(src).Source); p != nil {
					raw(unsafe.Pointer(p), unsafe.Sizeof(*p))
				}
			}
		case reflect.Slice:
			if v.Len() != 0 {
				raw(v.UnsafePointer(), uintptr(v.Len())*v.Type().Elem().Size())
			}
			fallthrough
		case reflect.Array:
			if k := v.Type().Elem().Kind(); k == reflect.Struct || k == reflect.Slice || k == reflect.Pointer {
				for i := range v.Len() {
					walk(v.Index(i))
				}
			}
		case reflect.Map:
			for _, k := range v.MapKeys() {
				if e := v.MapIndex(k); e.Kind() == reflect.Pointer {
					walk(e)
				}
			}
		case reflect.Pointer:
			if p := v.UnsafePointer(); p != nil && follow[v.Type().Elem()] && !seen[p] {
				seen[p] = true
				raw(p, v.Type().Elem().Size())
				walk(v.Elem())
			}
		}
	}
	entries, learned, asked, clean := []*jitRegEntry{}, []*jitLearned{}, 0, 0
	for _, e := range s.regCache {
		entries = append(entries, e)
	}
	for _, l := range s.regLearned {
		learned = append(learned, l.jitLearned)
	}
	all := func() string {
		state.Reset()
		seen = map[unsafe.Pointer]bool{}
		for _, e := range entries {
			walk(reflect.ValueOf(e))
		}
		for _, l := range learned {
			walk(reflect.ValueOf(l))
		}
		return state.String()
	}
	note := func(dead string) {
		if asked++; dead == "" {
			clean++
		}
	}
	before := all()
	for _, e := range entries {
		note(s.askEntry(e))
	}
	for _, l := range learned {
		note(s.askLearned(l))
	}
	if before != all() {
		t.Error("a look has written something")
	}
	if len(entries) < 5 || clean == 0 || clean == asked {
		t.Errorf("%d codes, %d of %d clean: a test of nothing", len(entries), clean, asked)
	}
}

// A look ahead that a mark was hurried past keeps nothing that a function has
// learned once the mark is over: what it was still to be at holds the functions,
// by whose death on Go's heap the JIT forgets their learning.
func TestLookAheadKeepsNoLearning(t *testing.T) {
	// Serial: forces Go's collections.
	setEpoch := jitFlushForTest(t)
	r := jitRuntimeForTest(t, Config{JIT: true, test: &testConfig{
		heapChecks: &heap.Checks{Poison: true}, heapSteps: &heap.StepMode{On: true, Every: 1, Objects: 20, Hold: 1000}}})
	r.SetJITBackground(false)
	for range 20 {
		if _, err := r.RunIn(r.Realm, compileForTest(t, `(function () {
			function mk(k) {
				function even(n) { try { return n === 0 ? k : odd(n - 1) } catch (e) { return -1 } }
				function odd(n) { try { return n === 0 ? 0 : even(n - 1) } catch (e) { return -1 } }
				return even;
			}
			var s = 0;
			for (var i = 0; i < 80; i++) s += mk(i)(i % 7);
			return s;
		})()`)); err != nil {
			t.Fatal(err)
		}
	}
	had := len(r.jit.regLearned)
	for n := 0; len(r.jit.look.units) < 20; n++ {
		if n == 20_000 {
			t.Fatalf("no look ahead at what %d functions learned: a test of nothing", had)
		}
		r.heap.CollectMinor()
	}
	r.heap.CollectMajor()
	for range 3 {
		jitRealmFlushed(t, r, setEpoch, nil)
		r.heap.CollectMajor()
		runtime.GC()
		runtime.GC()
	}
	if n := len(r.jit.regLearned); n != 0 {
		t.Errorf("the JIT keeps what %d functions of %d learned, all let go of", n, had)
	}
}

// The last step goes over what the look ahead at the JIT's state left and what was
// told of since, not over all there is; and a name of what has died, written with no
// word to anyone, is found once it has swept.
func TestLastStepPassesByTheJITs(t *testing.T) {
	t.Parallel()
	for _, plant := range []bool{false, true} {
		t.Run(fmt.Sprintf("plant %v", plant), func(t *testing.T) {
			t.Parallel()
			r := lookRuntime(t, true, heap.StepMode{On: true, Every: 1, Objects: 100000, Hold: 8})
			noGoCycles(t, r)
			r.SetJITBackground(false)
			r.SetJITWarmUp(1, 1)
			stressRun(t, r, "String(sites(5000) + churn(20))")
			v, err := r.Run(compileForTest(t, "({nobody: 1})"))
			if err != nil {
				t.Fatal(err)
			}
			dead, cell := v.Object(), r.NewHostRoot(v)
			for s := r.heap.Steps(); s.Finished == 0 || s.Opened != s.Finished; s = r.heap.Steps() {
				r.heap.CollectMinor()
			}
			r.heap.ReleaseHostRoot(cell)
			s := r.jit
			for n := 0; s.look.done == 0; n++ {
				if n == 1000 {
					t.Fatal("no look ahead ends")
				}
				r.heap.CollectMinor()
			}
			all := len(s.regCache) + len(s.regParked) + len(s.regLearned)
			if all < 10 || len(s.look.left) > all/2 {
				t.Errorf("the look leaves %d of %d to the last step", len(s.look.left), all)
			}
			if plant {
				planted := false
				for key, e := range s.regCache {
					if left := slices.ContainsFunc(s.look.left, func(l jitLeft) bool { return l.key == key }); !left && len(e.targets) != 0 {
						e.targets[0].obj.obj, e.clean, planted = dead, 0, true
						break
					}
				}
				if !planted {
					t.Skip("no code passed by has a target")
				}
			}
			found := func() (found string) {
				defer func() {
					if p := recover(); p != nil {
						found = fmt.Sprint(p)
						r.heap.EndCollections()
					}
				}()
				for was := r.heap.Steps().Finished; r.heap.Steps().Finished == was; {
					r.heap.CollectMinor()
				}
				return ""
			}()
			if plant != strings.Contains(found, "a major collection leaves the code") {
				t.Errorf("planted %v, found %q", plant, found)
			}
		})
	}
}

// What a function learns after the look ahead is swept by the last step, with what it
// had learned before. A look that swept what is learned by code that the cache does not
// have had the learning pass for swept, and names of layouts that died in the last step
// stayed, for a later compile to read. A program that is run again and again came to
// that, but one time in thousands, so that both layouts are given to the learning here
// as an exit gives them.
func TestLastStepSweepsWhatIsLearnedAfterALook(t *testing.T) {
	t.Parallel()
	r := lookRuntime(t, true, heap.StepMode{On: true, Every: 1, Objects: 1 << 20, Hold: 1 << 20})
	noGoCycles(t, r)
	r.SetJITBackground(false)
	r.SetJITWarmUp(1, 1)
	run := func(src string) Value {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	run(`function f(o) { let s = 0; for (let i = 0; i < 4; i++) s += o.x; return s }
		for (let i = 0; i < 90; i++) f({x: i})`)
	r.heap.CollectMajor() // so that no mark is open
	s, cc := r.jit, r.objFn(globalObject(r, "f")).closure.closureCode
	e := cc.jitReg
	if e == nil || !e.cached || e.life == nil {
		t.Fatal("the cache has no code of f")
	}
	// Each layout is of a program's own constructor and prototype, which are dead then.
	// Of several, for a word of the stack may keep one.
	learn := func() (of []*shape) {
		l := e.life
		for range 8 {
			of = append(of, r.objShape(run(`(function () { function P() { this.x = 1 } return new P() })()`).Object()))
			l.poly = append(l.poly, jitPolySite{pc: 1<<20 + uint32(len(l.poly)), cases: []propCache{{shape: of[len(of)-1]}}})
		}
		l.took()
		return of
	}
	died := func(of []*shape) (n int) {
		for _, sh := range of {
			if sh.recordDead {
				n++
			}
		}
		return n
	}
	before := learn()
	s.dropReg(e.key, e) // as where another takes its place; the template has it still
	for n := 0; s.look.done == 0 || s.look.done != s.majorTraceGen; n++ {
		if n == 1000 {
			t.Fatal("no look ahead ends")
		}
		r.heap.CollectMinor()
	}
	if !cc.jitApart() {
		t.Fatal("the cache has f's code again")
	}
	after := learn()
	r.heap.CollectMinor() // which frees the objects, and no layout
	defer func() {
		if p := recover(); p != nil {
			r.heap.EndCollections()
			t.Errorf("the last step: %v", p)
		}
	}()
	r.heap.CollectMajor() // the last step first, after which all that is left is asked (checkJITSwept)
	if a, b := died(before), died(after); a == 0 || b == 0 {
		t.Errorf("%d of the layouts learned before the look have died, and %d of those after it: a test of nothing", a, b)
	}
	e.life.jitLearned.shapes(func(sh *shape) {
		if sh != nil && sh.recordDead {
			t.Errorf("f's learning names a dead layout, one it was given after the look: %v", slices.Contains(after, sh))
		}
	})
}

// What is compiled and learned after the look goes with its realm all the same: what
// the code names, of which the last step is told, need not keep that. The keys here
// are of a realm that is dead; in what scripts could be made to do, the realm of
// code that has run since was reached.
func TestLastStepAsksForNewRealms(t *testing.T) {
	t.Parallel()
	for _, during := range []bool{false, true} { // the look is still under way
		t.Run(fmt.Sprintf("during %v", during), func(t *testing.T) {
			t.Parallel()
			r := lookRuntime(t, true, heap.StepMode{On: true, Every: 1, Objects: 20, Hold: 100000})
			noGoCycles(t, r)
			r.SetJITBackground(false)
			r.SetJITWarmUp(1, 1)
			stressRun(t, r, "String(sites(200))")
			r.heap.CollectMajor()
			s := r.jit
			for n := 0; during && len(s.look.units) == 0 || !during && (s.look.done == 0 || s.look.done != s.majorTraceGen); n++ {
				if n == 100_000 {
					t.Fatal("no look ahead comes so far")
				}
				r.heap.CollectMinor()
			}
			gen, dead := s.majorTraceGen, &Realm{recordDead: true}
			defer runtime.KeepAlive(dead)
			var of jitKey
			for key := range s.regCache {
				of = jitKey{Pointer: key.Pointer, realm: weak.Make(dead)}
			}
			life := s.regLearnedAdopt(of, &jitEntry{jitLearned: &jitLearned{}})
			r.jitRegCached(nil, of, &jitRegEntry{key: of, life: life, hostOnly: true})
			for n := 0; s.look.done != gen; n++ {
				if n == 100_000 {
					t.Fatal("the look does not end")
				}
				r.heap.CollectMinor()
			}
			if s.regCache[of] == nil || s.regLearned[of] == nil {
				t.Fatal("the code or the learning is gone before the last step: a test of nothing")
			}
			// The last step first, after which all that is left is asked (checkJITSwept).
			r.heap.CollectMajor()
			if s.regCache[of] != nil || s.regLearned[of] != nil {
				t.Error("the code or the learning of a dead realm is left")
			}
		})
	}
}
