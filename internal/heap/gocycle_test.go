package heap

import "testing"

// sideRecord is a record that keeps n bytes of Go's besides.
type sideRecord struct {
	h *Heap
	n uint64
}

func (r *sideRecord) TraceRecord(*Visitor) {}
func (r *sideRecord) SweepRecordWeak(bool, func(Ref) bool, func(RecordTable, uint32) bool) {
}
func (r *sideRecord) KillRecord() { r.h.RecordLet(r.n) }

// TestMajorBeforeGoCycle has a heap whose dead records keep memory of Go's
// collected before Go's next cycle, where that is near and what they keep
// matters to it: not while it is far, for a little, or for a small part of what
// Go's heap has alive.
func TestMajorBeforeGoCycle(t *testing.T) {
	t.Parallel()
	const mb = 1 << 20
	for _, tc := range []struct {
		name string
		kept uint64
		live uint64
		soon bool
		want uint64
	}{
		{"near", 20 * mb, 100 * mb, true, 1},
		{"far", 20 * mb, 100 * mb, false, 0},
		{"a little", 3 * mb, 10 * mb, true, 0},
		{"of much more", 20 * mb, 1000 * mb, true, 0},
	} {
		h, err := New(Config{GoSoon: func() (uint64, bool) { return tc.live, tc.soon }})
		if err != nil {
			t.Fatal(err)
		}
		h.CollectMajor()
		before := h.MemoryStats()
		h.RegisterRecord(RecordShape, &sideRecord{h, tc.kept})
		h.RecordKept(tc.kept)
		for range 3 {
			h.CollectMinor()
		}
		after := h.MemoryStats()
		if n := after.MajorsForGo - before.MajorsForGo; n != tc.want {
			t.Errorf("%s: %d collections for Go's cycle, want %d", tc.name, n, tc.want)
		}
		if left := after.RecordSideBytes; (left == 0) != (tc.want == 1) {
			t.Errorf("%s: %d bytes are kept after the collections", tc.name, left)
		}
		h.Close()
	}
}

// A mark in steps that is opened for Go's next cycle counts as a collection for
// it, and has it asked for (goCycleDue), once the dead are swept: not as it is
// opened, when all they keep would be alive to the cycle. So does one that
// CollectMajor ends, and one opened for another reason does not.
func TestMarkInStepsBeforeGoCycle(t *testing.T) {
	t.Parallel()
	const kept = 20 << 20
	for _, tc := range []struct {
		name      string
		soon, end bool
		want      uint64
	}{{"near", true, false, 1}, {"near, ended", true, true, 1}, {"far", false, false, 0}} {
		soon := false
		h, err := New(Config{GoSoon: func() (uint64, bool) { return 100 << 20, soon }, Steps: StepMode{On: true, Small: true}})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		h.CollectMajor()
		before := h.MemoryStats().MajorsForGo
		h.RegisterRecord(RecordShape, &sideRecord{h, kept})
		h.RecordKept(kept)
		if soon = tc.soon; !soon {
			h.minorOnly()
			h.openMark()
		} else if h.minorOnly(); !h.steps.on { // whose first step might end it
			t.Fatalf("%s: no mark is open", tc.name)
		}
		if s := h.MemoryStats(); s.MajorsForGo != before || s.RecordSideBytes != kept {
			t.Errorf("%s: as the mark is opened %d collections for Go's cycle and %d bytes kept, want none and %d", tc.name, s.MajorsForGo-before, s.RecordSideBytes, uint64(kept))
		}
		soon = false
		for i := 0; h.steps.on && !tc.end; i++ {
			if i == 100 {
				t.Fatalf("%s: the mark does not end", tc.name)
			}
			h.CollectMinor()
		}
		if tc.end {
			h.CollectMajor()
		}
		if s := h.MemoryStats(); s.MajorsForGo-before != tc.want || s.RecordSideBytes != 0 {
			t.Errorf("%s: after the mark %d collections for Go's cycle and %d bytes kept, want %d and 0", tc.name, s.MajorsForGo-before, s.RecordSideBytes, tc.want)
		}
	}
}
