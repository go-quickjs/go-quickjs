package vm

import (
	"fmt"
	"runtime"
	"strconv"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// TestMakeObjectLeavesToAnEntry: where something waits for the end of an entry, or the
// runtime is not to be used, nothing is made and nothing changed, within another call as
// in an outermost one; but for a look at the runtime at rest, which only that comes to.
func TestMakeObjectLeavesToAnEntry(t *testing.T) {
	t.Parallel()
	r := readRuntime(t)
	enter := func(f func()) {
		g := r.EnterEntry(false, nil)
		defer g.Exit()
		if f != nil {
			f()
		}
		g.Complete()
	}
	made := func() bool {
		roots, bytes := r.heap.HostRootsLiveCount(), r.heap.TotalAllocatedBytes()
		v, root, ok := r.MakeObject()
		if n := r.heap.HostRootsLiveCount() - roots; ok != (n == 1) || ok != v.IsObject() || ok != (root != nil) {
			t.Fatalf("made %t: %v, root %v, %d roots more", ok, v, root, n)
		}
		if n := r.heap.TotalAllocatedBytes() - bytes; !ok && n != 0 {
			t.Fatalf("%d bytes were allocated for an object not made", n)
		}
		if r.entryDepth != 0 && !r.InUse() || r.noGC != 0 && !r.InUse() {
			t.Fatalf("%d entries deep, %d hold collections off", r.entryDepth, r.noGC)
		}
		return ok
	}
	enter(func() { r.NewPlainObject(); r.NewPlainObject() }) // the first look at a new runtime, and the layout
	if !made() {
		t.Fatal("a runtime at rest has its caller enter")
	}
	had := r.heap.MemoryStats().MajorGCs
	r.heap.RequestMajorGC()
	if made() {
		t.Error("an object is made though a collection is due")
	}
	enter(func() {
		r.LeaveNoGC()
		defer r.EnterNoGC()
		if made() {
			t.Error("an object is made within a call though a collection is due")
		}
		enter(nil)
		enter(func() { r.NewPlainObject() }) // which finds room again
		r.heap.WantIdle()
		r.atEnd |= dueHeld
		if !made() {
			t.Error("no object is made within a call though the collection has been made")
		}
	})
	if n := r.heap.MemoryStats().MajorGCs - had; n != 1 {
		t.Errorf("%d collections at the end of the entry, want one", n)
	}
	enter(func() { r.NewPlainObject() }) // which finds room again
	if !made() {
		t.Error("the caller is to enter though the collection has been made")
	}
	r.unwound = &Unwound{Value: "a test"}
	if made() {
		t.Error("an object is made in an unwound runtime")
	}
	r.unwound = nil
	r.BeginUse()
	r.atEnd = dueRelease
	if made() {
		t.Error("an object is made in a runtime that is being closed")
	}
	r.atEnd = 0
	r.EndUse()
	r.atEnd = dueHeld
	if made() {
		t.Error("an object is made by no entry though very much is to be let go of")
	}
	if enter(nil); r.atEnd != 0 || !made() {
		t.Error("the end of the entry has let go of nothing")
	}
}

// TestMadeObjectsAreObjects: an object made without an entry is what a script makes with
// {}, whatever the script has done to Object.prototype, and lives on through collections
// for as long as its value does.
func TestMadeObjectsAreObjects(t *testing.T) {
	t.Parallel()
	r := readRuntime(t)
	same := compileForTest(t, `o => {
		const p = {};
		o.a = 1; p.a = 1; o.b = 'two'; p.b = 'two';
		return Object.getPrototypeOf(o) === Object.prototype && Object.isExtensible(o) &&
			o.late === p.late && JSON.stringify(o) === '{"a":1,"b":"two"}' && JSON.stringify(p) === JSON.stringify(o)
	}`)
	var f Value
	var root *heap.RootCell
	func() {
		g := r.EnterEntry(true, nil)
		defer g.Exit()
		var err error
		if f, err = r.Run(same); err != nil {
			t.Fatal(err)
		}
		root = r.NewHostRoot(f)
		g.Complete()
	}()
	n := 0
	for i, src := range []string{`` /* no object has been made yet */, `` /* some have */, `Object.prototype.late = 5`, `delete Object.prototype.late`, `Object.defineProperty(Object.prototype, 'late', {get() { return 6 }, configurable: true})`, `Object.freeze(Object.prototype)`} {
		if _, err := entryRun(t, r, src); err != nil {
			t.Fatal(err)
		}
		var vals []Value
		var roots []*heap.RootCell
		for range 100 {
			if v, root, ok := r.MakeObject(); ok {
				vals, roots = append(vals, v), append(roots, root)
				continue
			}
			// There is no layout or no room yet, or something waits for the end of an entry,
			// a cycle of Go's that another test had run among others. The caller makes the
			// object in an entry then, after which the next can be made without.
			g := r.EnterEntry(false, nil)
			r.NewPlainObject()
			g.Complete()
			g.Exit()
		}
		n += len(vals)
		func() {
			g := r.EnterEntry(true, nil)
			defer g.Exit()
			r.GC()
			for _, v := range vals {
				if ok, err := r.Call(f, Undefined, []Value{v}); err != nil || ok != True {
					t.Fatalf("after %d, %q: %v, %v", i, src, ok, err)
				}
			}
			g.Complete()
		}()
		for _, c := range roots {
			r.heap.ReleaseHostRoot(c)
		}
	}
	if n < 300 {
		t.Errorf("%d of 600 objects were made without an entry", n)
	}
	r.heap.ReleaseHostRoot(root)
}

// TestMadeWithinOneCall: a host function that a script calls once makes objects by the
// million and keeps none. Whichever way each is made, at every step the heap has made the
// same collections, has allocated as much and holds as many of the values, and has
// committed as much but for a chunk, without a limit of memory and with one that would be
// met on the way, and so it is once the script has gone on; and what is committed does not
// grow with how many there were.
//
// The two runs are alike but for what the collections find on the goroutine's stack, where
// each word that may name an object keeps it, and its line of 128 bytes. What such a line
// may tip is not left to it: the heap hears of the cycle of Go's that ends a step, and of no
// other, where by itself it hears of one as it ends or with the next; and no major collection
// comes for what the heap has grown by, only for those cycles.
func TestMadeWithinOneCall(t *testing.T) {
	// Serial: forces collections, and holds the collector.
	defer holdCollectorNow(t)() // the runtimes hear of no cycle (noGoCycles)
	const step = 220_000        // the values of a step are held until Go's collector has run
	n := 45 * step
	if testing.Short() {
		n = 9 * step
	}
	type state struct {
		made                 int
		minors, majors       uint64
		allocated, committed uint64
		roots                int
		due                  bool
	}
	run := func(limit int64, make func(r *Runtime) *heap.RootCell) (at []state, err error) {
		r := newTestRuntime(t, Config{MemoryLimit: limit, test: &testConfig{heapChecks: &heap.Checks{}, heapSteps: &heap.StepMode{}}})
		r.heap.SetMajorMinBytes(1 << 40)
		note := func(made int) {
			s := r.heap.MemoryStats()
			at = append(at, state{made: made, minors: s.MinorGCs, majors: s.MajorGCs, allocated: r.heap.TotalAllocatedBytes(),
				committed: s.CommittedHeapBytes, roots: r.heap.HostRootsLiveCount(), due: r.heap.Due()})
		}
		idleTestFunc(r, "make", func(r *Runtime, this Value, args []Value) (Value, error) {
			for i := range n {
				make(r)
				if (i+1)%step == 0 {
					// Another is run where one is not counted: what was to count it was
					// made while it marked. The heap hears of them as of one.
					for had := gopace.Passed(); gopace.Passed() == had; {
						runtime.GC()
						runtime.Gosched() // for the goroutine that counts it
					}
					r.goGCCanary = weak.Pointer[[4]uint64]{} // as the cycle leaves it
					note(i + 1)
				}
			}
			return Undefined, nil
		})
		_, err = entryRun(t, r, `make(); let a = []; for (let i = 0; i < 1e5; i++) a.push({i}); a.length`)
		note(n)
		return at, err
	}
	// Where an address has 32 bits the system maps every chunk for itself, and two runs that
	// make each object alike differ by a chunk or two in what they have committed.
	most := uint64(16 << 20)
	if strconv.IntSize == 32 {
		most += 4 * heap.ChunkSize
	}
	if heapChecksDefault.Fences {
		most += 64 << 20 // as much may wait behind fences before it is used again (heap's fenceBytes)
	}
	short := 0
	for _, limit := range []int64{0, 32 << 20} {
		want, wantErr := run(limit, func(r *Runtime) *heap.RootCell {
			g := r.EnterEntry(false, nil)
			defer g.Exit()
			c := r.NewHostRoot(Obj(r.NewPlainObject()))
			g.Complete()
			return c
		})
		got, err := run(limit, func(r *Runtime) *heap.RootCell {
			if _, c, ok := r.MakeObject(); ok {
				short++
				return c
			}
			g := r.EnterEntry(false, nil)
			defer g.Exit()
			c := r.NewHostRoot(Obj(r.NewPlainObject()))
			g.Complete()
			return c
		})
		if fmt.Sprint(err) != fmt.Sprint(wantErr) {
			t.Errorf("limit %d: the script ends with %v, want %v", limit, err, wantErr)
		}
		if n := want[len(want)-1].committed; n > most {
			t.Errorf("limit %d: %d MB of the heap are committed", limit, n>>20)
		}
		for i, w := range want {
			// One for the cycle that ended each step before, heard of as the next value is given.
			if n := uint64(min(i, n/step-1)); w.majors != n {
				t.Errorf("limit %d: %d major collections with %d made, want %d", limit, w.majors, w.made, n)
			}
			if i < len(got) {
				// A line that such a word keeps may be the one for which a chunk stays.
				if d := int64(got[i].committed - w.committed); strconv.IntSize == 32 || max(d, -d) <= heap.ChunkSize {
					w.committed, got[i].committed = 0, 0
				}
			}
			if i >= len(got) || got[i] != w {
				t.Errorf("limit %d: %+v, want %+v", limit, got[min(i, len(got)-1)], w)
			}
		}
	}
	if short < 3*n/2 {
		t.Errorf("%d of %d objects were made without an entry", short, 2*n)
	}
}
