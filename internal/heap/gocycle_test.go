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
