package heap

import (
	"fmt"
	"strings"
	"testing"
	"unsafe"
)

// TestPoisonDeadAmongLive holds that an object found dead is overwritten
// where the line it lies on stays, its neighbor being alive, by either kind
// of collection, and that it is overwritten but once: what is allocated
// there later is left alone.
func TestPoisonDeadAmongLive(t *testing.T) {
	t.Parallel()
	for _, major := range []bool{false, true} {
		h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{Poison: true, VerifyHeap: true}})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		collect := h.CollectMinor
		if major {
			collect = h.CollectMajor
		}
		sc := h.OpenHandleScope()
		defer h.CloseHandleScope(sc)
		var refs []Ref
		for i := range 64 {
			ref, err := h.AllocFlatASCIIString("abcdefgh")
			if err != nil {
				t.Fatal(err)
			}
			if i%2 == 0 {
				h.PinRef(ref)
			}
			refs = append(refs, ref)
		}
		for range 3 {
			collect()
			for i, ref := range refs {
				word := *(*uint64)(h.cage.ptrAt(ref))
				if (word == poisonWord()) != (i%2 != 0) {
					t.Fatalf("major %v: string %d begins with %#x", major, i, word)
				}
			}
		}
		for i := 0; i < len(refs); i += 2 {
			if got := h.CopyGo(refs[i]); got != "abcdefgh" {
				t.Fatalf("major %v: string %d is %q", major, i, got)
			}
		}
	}
}

// TestListsCounted holds that what a heap's lists of its objects take of Go's
// heap is counted as they grow (Ran.Lists), for the tests that ask what a
// script has allocated. The count is the process's: other tests may add to it.
func TestListsCounted(t *testing.T) {
	t.Parallel()
	h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{Poison: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	was := Ran.Lists.Load()
	for range 50000 {
		if _, err := h.AllocFlatASCIIString("abcdefgh"); err != nil {
			t.Fatal(err)
		}
	}
	h.settleSpans()
	s := &h.spans
	if len(s.objs) < 40000 {
		t.Fatalf("%d objects listed of 50000", len(s.objs))
	}
	tables := uint64(0)
	for _, l := range s.starts.tables {
		if l != nil {
			tables += uint64(len(l)) * 8
		}
	}
	if got, want := Ran.Lists.Load()-was, uint64(cap(s.objs))*uint64(unsafe.Sizeof(objSpan{}))+tables; got < want {
		t.Errorf("%d bytes counted for lists that have %d", got, want)
	}
}

// TestStressCollects holds what Checks.Stress collects at: every safepoint,
// by the kind it names, and how soon each has the runtime make the next.
func TestStressCollects(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		checks       Checks
		minor, major uint64
		within       int
	}{
		{Checks{}, 0, 0, 0},
		{Checks{Stress: StressMinor}, 12, 0, 1},
		{Checks{Stress: StressMajor}, 0, 12, 1},
		{Checks{Stress: StressMajor, Every: 5}, 0, 12, 5},
	} {
		h, err := New(Config{MinorTrigger: 32 << 20, Checks: c.checks})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		asked, within := 0, 0
		h.OnDue = func(n int) { asked, within = asked+1, n }
		var minor, major uint64
		h.OnAfterMinor = func(MemoryStats) { minor++ }
		h.OnAfterMajor = func(MemoryStats) { major++ }
		for range 12 {
			h.Safepoint()
		}
		if minor != c.minor || major != c.major {
			t.Errorf("%+v: %d minor and %d major collections at 12 safepoints, want %d and %d", c.checks, minor, major, c.minor, c.major)
		}
		if within != c.within || c.within != 0 && asked < 12 {
			t.Errorf("%+v: the next safepoint asked for %d times, the last within %d, want 12, within %d", c.checks, asked, within, c.within)
		}
	}
}

// TestCheckRef: a heap that poisons what dies knows where its objects begin,
// each kind's and size's, and says of any other word that it is no
// reference, of an object's that died among them.
func TestCheckRef(t *testing.T) {
	t.Parallel()
	t.Run("poison", func(t *testing.T) { t.Parallel(); testCheckRef(t, Checks{Poison: true}) })
	t.Run("lists", func(t *testing.T) { t.Parallel(); testCheckRef(t, Checks{Remembered: 1 << 30}) })
}

func testCheckRef(t *testing.T, checks Checks) {
	h, err := New(Config{MinorTrigger: 32 << 20, Checks: checks})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	must := func(ref Ref, err error) Ref {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	small := must(h.AllocFlatASCIIString("abcdefghijkl"))
	dead := must(h.AllocFlatASCIIString("mnopqrstuvwx"))
	large := must(h.AllocRawArray(1 << 20))
	h.TraceRoots = func(v *Visitor) { v.VisitRef(small); v.VisitRef(large) }
	check := func(when string, ref Ref, ok bool) {
		t.Helper()
		if err := h.CheckRef(ref); (err == nil) != ok {
			t.Errorf("%s: CheckRef(%#x) = %v, want an object there: %t", when, ref, err, ok)
		}
	}
	check("made", dead, true)
	for _, collect := range []func(){h.CollectMinor, h.CollectMajor} {
		collect()
		check("collected", small, true)
		check("collected", large, true)
		check("collected", small+1, false)
		check("collected", large+1, false)
		check("collected", dead, false)
	}
	im := h.ImmortalRefs()
	check("immortal", im.EmptyString, true)
	check("immortal", im.AbsentHolder, true)
	check("null", RefNull, true)
	check("past the heap", 0xfffffff8, false)
	defer func() {
		if recover() == nil {
			t.Error("a collection visited a word that is no reference")
		}
	}()
	h.TraceRoots = func(v *Visitor) { v.VisitRef(small + 1) }
	h.CollectMajor()
}

// TestDeadReferenceFoundWithoutPoison holds that a heap that knows its objects one by
// one, and overwrites none that dies, stops as it marks a reference to a dead one, in
// a collection of either kind, given by a root or found in an array. What is
// overwritten is often passed over by what first asks an object's kind, and the
// reference is then never found.
func TestDeadReferenceFoundWithoutPoison(t *testing.T) {
	t.Parallel()
	for _, major := range []bool{false, true} {
		for _, inArray := range []bool{false, true} {
			t.Run(fmt.Sprintf("major=%t,array=%t", major, inArray), func(t *testing.T) {
				t.Parallel()
				h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{Remembered: 1 << 30}})
				if err != nil {
					t.Fatal(err)
				}
				defer h.Close()
				must := func(ref Ref, err error) Ref {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
					return ref
				}
				small := must(h.AllocFlatASCIIString("abcdefghijkl")) // keeps the line both lie on
				dead := must(h.AllocFlatASCIIString("mnopqrstuvwx"))
				given := small
				h.TraceRoots = func(v *Visitor) { v.VisitRef(small); v.VisitRef(given) }
				collect := h.CollectMinor
				if major {
					collect = h.CollectMajor
				}
				collect()
				if kind := h.Header(dead).Kind; kind != h.Header(small).Kind {
					t.Fatalf("the dead object was overwritten: its kind is %v", kind)
				}
				if inArray {
					list := must(h.AllocValueArray(KindValueArray, 4))
					h.ValueArrayHeader(list).InitLen = 1
					*h.ValueArraySlotPtr(list, 0) = StringValue(dead)
					given = list
				} else {
					given = dead
				}
				defer func() {
					if s := fmt.Sprint(recover()); !strings.Contains(s, "at which no object begins") {
						t.Errorf("a collection that met the dead object: %s", s)
					}
				}()
				collect()
			})
		}
	}
}

// TestStressBackoffAcrossEarlySafepoints checks that SafepointAfter honors
// dueIn exponential backoff and fixed Every intervals even when called early,
// while running real due collections immediately, and that Due backs off once
// stressed reaches stressWhole.
func TestStressBackoffAcrossEarlySafepoints(t *testing.T) {
	t.Parallel()

	t.Run("exponential backoff with early polls", func(t *testing.T) {
		t.Parallel()
		h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{Stress: StressMinor}})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		var minor uint64
		h.OnAfterMinor = func(MemoryStats) { minor++ }
		for range 10000 {
			h.SafepointAfter(3)
		}
		// 500 at 1 (3 steps >= 1), 500 at 2 (3 steps >= 2), 500 at 4 (~2 calls),
		// 500 at 8 (~3 calls), 500 at 16 (~6 calls), 500 at 32 (~11 calls)...
		// Total is well under 3000 (vs 10000 without backoff).
		if minor < stressWhole*2 || minor >= 3000 {
			t.Fatalf("minor collections = %d after 10000 SafepointAfter(3), want in [%d, 3000)", minor, stressWhole*2)
		}
	})

	t.Run("fixed Every interval", func(t *testing.T) {
		t.Parallel()
		h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{Stress: StressMinor, Every: 10}})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		var minor uint64
		var lastWithin int
		h.OnDue = func(n int) { lastWithin = n }
		h.OnAfterMinor = func(MemoryStats) { minor++ }
		for range 95 {
			h.SafepointAfter(1)
		}
		if minor != 9 {
			t.Fatalf("minor collections = %d after 95 SafepointAfter(1) with Every=10, want 9", minor)
		}
		if lastWithin != 5 {
			t.Fatalf("last OnDue within = %d, want 5", lastWithin)
		}
	})

	t.Run("real triggers are never delayed", func(t *testing.T) {
		t.Parallel()
		h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{Stress: StressMinor, Every: 1000}})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		var minor, major uint64
		h.OnAfterMinor = func(MemoryStats) { minor++ }
		h.OnAfterMajor = func(MemoryStats) { major++ }

		// Arm stressSteps < need.
		h.SafepointAfter(1)
		if minor != 0 || major != 0 {
			t.Fatalf("unexpected early collection: minor=%d major=%d", minor, major)
		}

		// Real gcDue must collect immediately.
		h.setDue()
		h.SafepointAfter(1)
		if minor != 1 {
			t.Fatalf("gcDue delayed: minor=%d, want 1", minor)
		}

		// RequestMajorGC must collect immediately.
		h.SafepointAfter(1)
		h.RequestMajorGC()
		h.SafepointAfter(1)
		if major != 1 {
			t.Fatalf("RequestMajorGC delayed: major=%d, want 1", major)
		}

		// RequestMark must collect immediately.
		h.SafepointAfter(1)
		h.RequestMark()
		h.SafepointAfter(1)
		if major != 2 {
			t.Fatalf("RequestMark delayed: major=%d, want 2", major)
		}
	})

	t.Run("Due backs off after stressWhole", func(t *testing.T) {
		t.Parallel()
		h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{Stress: StressMinor}})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		var minor uint64
		h.OnAfterMinor = func(MemoryStats) { minor++ }
		for range stressWhole * 2 {
			h.Safepoint()
		}
		if got := h.dueIn(); got != 4 {
			t.Fatalf("dueIn after %d stressed collections = %d, want 4", stressWhole*2, got)
		}
		// Due should return true once every 4 calls, and the immediately
		// following SafepointAfter(1) must perform that collection.
		dueCount := 0
		before := minor
		for range 12 {
			if h.Due() {
				dueCount++
				h.SafepointAfter(1)
			}
		}
		if dueCount != 3 || minor-before != 3 {
			t.Fatalf("Due returned true %d times and collected %d times in 12 calls with dueIn=4, want 3 and 3", dueCount, minor-before)
		}
	})
}

// TestObjectOfAfterPoison verifies that objectOf finds the objects that live by
// their first byte and by one inside, and none that a minor collection found dead
// nor any out of bounds.
func TestObjectOfAfterPoison(t *testing.T) {
	t.Parallel()
	h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{Poison: true, VerifyHeap: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	sc := h.OpenHandleScope()
	defer h.CloseHandleScope(sc)

	var live, dead []Ref
	for round := range 4 {
		for i := range 32 {
			ref, err := h.AllocFlatASCIIString("0123456789abcdef")
			if err != nil {
				t.Fatal(err)
			}
			if (i+round)%2 == 0 {
				h.PinRef(ref)
				live = append(live, ref)
			} else {
				dead = append(dead, ref)
			}
		}
		h.CollectMinor()
		for _, ref := range live {
			if got := h.objectOf(placeOf(ref)); got != ref {
				t.Fatalf("round %d: objectOf(live %#x) = %#x", round, ref, got)
			}
			if got := h.objectOf(placeOf(ref) + 8); got != ref {
				t.Fatalf("round %d: objectOf(live+8 %#x) = %#x", round, ref, got)
			}
		}
		for _, ref := range dead {
			if got := h.objectOf(placeOf(ref)); got != 0 {
				t.Fatalf("round %d: objectOf(dead %#x) = %#x, want 0", round, ref, got)
			}
		}
		if got := h.objectOf(^uintptr(0) &^ 7); got != 0 {
			t.Fatalf("round %d: objectOf(out-of-bounds) = %#x, want 0", round, got)
		}
	}
}

// TestRefSet has a set of references say what a map of the same ones does, and
// find the last up to a reference.
func TestRefSet(t *testing.T) {
	t.Parallel()
	const table = 1 << startsShift
	in := []Ref{1, 63, 64, 200, 4095, table - 1, table, 3*table + 130}
	var s refSet
	want := map[Ref]bool{}
	for _, ref := range in {
		s.add(ref)
		want[ref] = true
	}
	check := func() {
		t.Helper()
		for _, at := range in {
			for ref := at - min(at, 70); ref < at+70; ref++ {
				if got := s.has(ref); got != want[ref] {
					t.Fatalf("has(%d) = %v", ref, got)
				}
				low, last := ref&^4095, RefNull
				for r := low; r <= ref; r++ {
					if want[r] {
						last = r
					}
				}
				if got := s.last(low, ref); got != last {
					t.Fatalf("last(%d, %d) = %d, want %d", low, ref, got, last)
				}
			}
		}
	}
	check()
	for _, ref := range []Ref{64, table, 5 * table} {
		s.remove(ref)
		delete(want, ref)
	}
	check()
}
