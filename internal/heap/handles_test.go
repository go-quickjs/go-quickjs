package heap

import (
	"fmt"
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
