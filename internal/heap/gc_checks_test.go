package heap

import "testing"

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
	h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{Poison: true}})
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
