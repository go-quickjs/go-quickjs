//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"reflect"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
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
	for n := 0; len(r.jit.look.learned) < 20; n++ {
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
