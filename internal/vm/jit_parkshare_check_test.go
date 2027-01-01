//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"reflect"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// The parkings of a runtime its slots are checked after (jitParkedCheck):
// the first jitParkLooksAll and one in jitParkLooksEach after, or every one
// (jitWordChecksLane).
const (
	jitParkLooksAll  = 32
	jitParkLooksEach = 16
)

// jitDeepReadsMeant is how many of the reads refused (jitDeepReadsRefused)
// a test made itself, which adds them once it has counted them.
var jitDeepReadsMeant atomic.Int64

// Every test of the package runs with its parkings checked: no slot a
// parking cleared lies in memory that anything read on reaches -- a
// template's site caches, the learned state of a function not parked, or
// what code the cache keeps holds. A compile that reads such memory while
// the entry is parked finds a record without what it was found by. And no
// compile meets a read past a cache's prototypes that lost one
// (jitDeepReadsRefused), nor gathers what a callee learned while its code is
// parked (jitGatheredCheck).
func init() {
	// By the runtime's weak pointer: a test may drop one and ask that it is
	// collected.
	var parkings sync.Map
	jitParkedCheck = func(s *jitState) {
		if s.rt == nil {
			return
		}
		x, _ := parkings.LoadOrStore(weak.Make(s.rt), new(int))
		n := x.(*int)
		if *n++; !jitWordChecksLane && *n > jitParkLooksAll && *n%jitParkLooksEach != 0 {
			return
		}
		if bad := s.parkedShared(); bad != "" {
			panic("jit: a parking cleared what " + bad + " holds")
		}
	}
	jitGatheredCheck = func(s *jitState, key jitKey) {
		if s.regParked[key] != nil {
			panic("jit: a callee's feedback gathered while its code is parked")
		}
	}
	testRuntimeMade = append(testRuntimeMade, func(tb testing.TB, r *Runtime) {
		at := weak.Make(r)
		tb.Cleanup(func() {
			parkings.Delete(at)
			if n, meant := jitDeepReadsRefused.Load(), jitDeepReadsMeant.Load(); n != meant {
				tb.Errorf("%d deep reads that lost a prototype or a layout met a compile, %d of them meant", n, meant)
			}
		})
	})
}

// parkedShared names the first thing read on that reaches a slot s's parked
// entries cleared, "" where none does.
func (s *jitState) parkedShared() string {
	var slots []uintptr
	for _, e := range s.regParked {
		if e.parked != nil {
			for _, sl := range e.parked.slots {
				slots = append(slots, uintptr(unsafe.Pointer(sl.at)))
			}
		}
	}
	if len(slots) == 0 {
		return ""
	}
	sort.Slice(slots, func(i, j int) bool { return slots[i] < slots[j] })
	w := jitReachWalk{slots: slots, seen: map[unsafe.Pointer]bool{}}
	for _, x := range s.rt.weakMapRegistry().idle.seen {
		if cc := x.cc.Value(); cc != nil {
			w.walk(reflect.ValueOf(&cc.ic).Elem(), "a template's caches")
			w.walk(reflect.ValueOf(&cc.fwd).Elem(), "a template's caches")
		}
	}
	for _, l := range s.regLearned {
		// Of a parked function the copy that holds no object
		// (regForgotten), which what it learns meanwhile is added to.
		if l.jitLearned != nil {
			w.walk(reflect.ValueOf(l.jitLearned).Elem(), "a learned state")
		}
	}
	for _, e := range s.regCache {
		if e.keep != nil {
			w.walk(reflect.ValueOf(e.keep).Elem(), "cached code's keep")
		}
	}
	return w.bad
}

// jitReachWalk walks the memory a structure reaches by its slices and by
// the pointers to structures that are its alone, looking for one of slots,
// sorted; bad says where it found the first.
type jitReachWalk struct {
	slots []uintptr
	seen  map[unsafe.Pointer]bool
	bad   string
}

// jitReachInto are the structures a cache's walk follows besides those a
// parking does (jitParkInto).
var jitReachInto = map[reflect.Type]bool{
	reflect.TypeFor[*propPoly]():           true,
	reflect.TypeFor[*propSeen]():           true,
	reflect.TypeFor[*megaSite]():           true,
	reflect.TypeFor[*[fwdWays]propCache](): true,
}

// memory notes the size bytes at x as reached at path.
func (w *jitReachWalk) memory(x unsafe.Pointer, size uintptr, path string) {
	from := uintptr(x)
	if i := sort.Search(len(w.slots), func(i int) bool { return w.slots[i] >= from }); i < len(w.slots) && w.slots[i] < from+size && w.bad == "" {
		w.bad = fmt.Sprintf("%s (%d bytes in)", path, w.slots[i]-from)
	}
}

func (w *jitReachWalk) walk(v reflect.Value, path string) {
	if !jitReaches(v.Type()) {
		return
	}
	switch v.Kind() {
	case reflect.Pointer:
		x := v.UnsafePointer()
		if x == nil || w.seen[x] {
			return
		}
		w.seen[x] = true
		w.memory(x, v.Type().Elem().Size(), path)
		w.walk(v.Elem(), path)
	case reflect.Struct:
		for i := range v.NumField() {
			if jitReaches(v.Type().Field(i).Type) {
				w.walk(v.Field(i), path+"."+v.Type().Field(i).Name)
			}
		}
	case reflect.Array:
		for i := range v.Len() {
			w.walk(v.Index(i), path)
		}
	case reflect.Slice:
		if v.Cap() == 0 {
			return
		}
		w.memory(v.UnsafePointer(), uintptr(v.Cap())*v.Type().Elem().Size(), path)
		if jitReaches(v.Type().Elem()) {
			for i := range v.Len() {
				w.walk(v.Index(i), path+"[]")
			}
		}
	}
}

// jitReachesOf keeps jitReaches's answers, by type.
var jitReachesOf sync.Map

// jitReaches reports whether a value of type t reaches memory of its own
// past itself: a slice, or a pointer the walk follows, anywhere in it.
func jitReaches(t reflect.Type) bool {
	if x, ok := jitReachesOf.Load(t); ok {
		return x.(bool)
	}
	is := false
	switch t.Kind() {
	case reflect.Slice:
		is = true
	case reflect.Pointer:
		is = jitReachInto[t] || jitParkInto[t]
	case reflect.Array:
		is = jitReaches(t.Elem())
	case reflect.Struct:
		for i := range t.NumField() {
			is = is || jitReaches(t.Field(i).Type)
		}
	}
	jitReachesOf.Store(t, is)
	return is
}
