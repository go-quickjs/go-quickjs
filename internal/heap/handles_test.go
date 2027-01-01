package heap

import (
	"fmt"
	"runtime"
	"testing"
)

// TestHandlesAreSeenOnce: a minor collection is given the handles pinned or set
// since the last collection, those too that lie where others lay that are gone, and
// no other.
func TestHandlesAreSeenOnce(t *testing.T) {
	t.Parallel()
	for _, major := range []bool{false, true} {
		h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{Poison: true, VerifyMinor: true, Remembered: 1}})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		h.TraceRoots = func(*Visitor) {}
		collect := h.CollectMinor
		if major {
			collect = h.CollectMajor
		}
		pin := func(text string) Handle {
			ref, err := h.AllocFlatASCIIString(text)
			if err != nil {
				t.Fatal(err)
			}
			return h.PinRef(ref)
		}
		fill := func() (l []Handle) {
			for i := range 10 {
				l = append(l, pin(fmt.Sprint("handle ", i)))
			}
			return l
		}
		check := func(what string, visits int, l []Handle) {
			t.Helper()
			if n := h.MinorVisits(); n != visits {
				t.Errorf("major %v, %s: %d handles are given to a minor collection, want %d", major, what, n, visits)
			}
			h.CollectMinor()
			for i, hdl := range l {
				if got, want := h.CopyGo(hdl.Ref(h)), fmt.Sprint("handle ", i); got != want {
					t.Errorf("major %v, %s: handle %d is %q", major, what, i, got)
				}
			}
			if n := h.MinorVisits(); n != 0 {
				t.Errorf("major %v, %s: %d handles are given to the next one", major, what, n)
			}
		}
		check("pinned", 10, fill())
		collect()

		vals, atoms := h.HandleMarks()
		fill()
		collect()
		h.RestoreHandleMarks(vals, atoms)
		check("pinned where others were restored from", 10, fill())

		sc := h.OpenHandleScope()
		fill()
		collect()
		h.CloseHandleScope(sc)
		l := fill()
		check("pinned where a scope was closed", 10, l)

		ref, err := h.AllocFlatASCIIString("handle 7")
		if err != nil {
			t.Fatal(err)
		}
		l[7].Set(h, ObjectValue(ref))
		check("set", 3, l)
	}
}

// TestHostRootsAreSeenOnce: a minor collection is given the values that the host was given
// since the last collection of its kind, those that took a slot let go of among them, and no
// other; a major one is given all. The numbers they go by are as good where their low 32 bits
// come round.
func TestHostRootsAreSeenOnce(t *testing.T) {
	t.Parallel()
	for _, major := range []bool{false, true} {
		h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{Poison: true, VerifyMinor: true, Remembered: 1}})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		h.TraceRoots = func(*Visitor) {}
		const n = 4*rootSlots + rootSlots/2
		text := func(i int) string { return fmt.Sprint("value ", i) }
		give := func(i int) *RootCell {
			ref, err := h.AllocFlatASCIIString(text(i))
			if err != nil {
				t.Fatal(err)
			}
			return h.NewHostRoot(StringValue(ref))
		}
		h.hostRoots.made = 1 << 20
		cells := make([]*RootCell, n)
		for i := range cells {
			cells[i] = give(i)
		}
		check := func(what string, want int) {
			t.Helper()
			if got := h.MinorVisits(); got != want {
				t.Errorf("major %v, %s: %d values are given to a minor collection, want %d", major, what, got, want)
			}
			if got := h.MajorVisits(); got != n {
				t.Errorf("major %v, %s: %d values are given to a major collection, want %d", major, what, got, n)
			}
		}
		check("given", n)
		h.CollectMinor()
		check("collected", 0)
		h.ReleaseHostRoot(cells[2*rootSlots])
		cells[2*rootSlots] = give(2 * rootSlots)
		check("one slot given anew", 1)
		again := func(what string) {
			t.Helper()
			if major {
				h.CollectMajor()
			}
			h.CollectMinor()
			check(what, 0)
			for i, c := range cells {
				if got := h.CopyGo(h.hostRoots.at(c.slot).val.Ref()); got != text(i) {
					t.Fatalf("major %v, %s: value %d is %q", major, what, i, got)
				}
			}
		}
		again("collected again")
		h.hostRoots.made, h.hostRoots.visited = 1<<32-2, 1<<32-2
		for _, i := range []int{1, rootSlots, 3 * rootSlots, n - 1} {
			h.ReleaseHostRoot(cells[i])
			cells[i] = give(i)
		}
		check("given as the numbers come round", 4)
		again("collected after that")
		runtime.KeepAlive(cells)
	}
}
