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

// TestFreedIsTold: what a major collection has freed on Go's heap Go's pace is told, once
// the dead are swept: not as a mark in steps is opened, when all they keep would be alive
// to a cycle asked for.
func TestFreedIsTold(t *testing.T) {
	t.Parallel()
	const kept = 20 << 20
	for _, tc := range []struct {
		name         string
		steps, ended bool // it is marked in steps, and CollectMajor ends it
	}{
		{"at a stroke", false, false},
		{"in steps", true, false},
		{"in steps, ended", true, true},
	} {
		var told []uint64
		h, err := New(Config{GoDropped: func(n uint64) { told = append(told, n) }, Steps: StepMode{On: tc.steps, Small: true}})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		h.CollectMajor()
		h.RegisterRecord(RecordShape, &sideRecord{h, kept})
		h.RecordKept(kept)
		told = nil
		if tc.steps {
			if h.minorOnly(); !h.steps.on { // whose first step might end it
				t.Fatalf("%s: no mark is open", tc.name)
			}
			if s := h.MemoryStats(); len(told) != 0 || s.RecordSideBytes != kept {
				t.Errorf("%s: as the mark is opened %d are told and %d bytes kept, want none and %d", tc.name, told, s.RecordSideBytes, uint64(kept))
			}
			for i := 0; h.steps.on && !tc.ended; i++ {
				if i == 100 {
					t.Fatalf("%s: the mark does not end", tc.name)
				}
				h.CollectMinor()
			}
			if tc.ended {
				h.CollectMajor()
			}
		} else {
			h.CollectMinor()
		}
		if s := h.MemoryStats(); len(told) != 1 || told[0] != kept || s.RecordSideBytes != 0 {
			t.Errorf("%s: %d are told and %d bytes kept, want %d told once and none kept", tc.name, told, s.RecordSideBytes, uint64(kept))
		}
		if h.CollectMajor(); len(told) != 1 {
			t.Errorf("%s: one that frees nothing tells %d", tc.name, told[1:])
		}
	}
}

// TestGoGrownIsWhatIsNotCounted: a cycle of Go's calls for a major collection where it
// finds much more alive that the heap does not count, as what a host's object holds, and
// not for what the heap has counted there itself, nor for what it has let go of since
// the cycle marked.
func TestGoGrownIsWhatIsNotCounted(t *testing.T) {
	t.Parallel()
	const mb = 1 << 20
	type cycle struct {
		live, onGo uint64 // what it finds, and what the heap counts of that
		major      uint64 // what it counts once a major collection has run after it, if one has; no less than 1
		want       bool
	}
	for name, cycles := range map[string][]cycle{
		"nothing":                     {{100, 0, 0, false}, {100, 0, 0, false}},
		"counted":                     {{100, 10, 0, false}, {500, 410, 0, false}, {5000, 4910, 0, false}},
		"not counted":                 {{100, 10, 0, false}, {180, 10, 0, false}, {240, 10, 0, true}},
		"beside what is counted":      {{100, 10, 0, false}, {600, 480, 0, false}, {900, 480, 0, true}},
		"let go of after the cycle":   {{500, 410, 0, false}, {500, 410, 5, false}, {95, 5, 0, false}, {95, 5, 0, false}},
		"let go of before it":         {{500, 410, 0, false}, {95, 410, 5, false}, {95, 5, 0, false}, {95, 5, 0, false}},
		"grown after what was let go": {{500, 410, 5, false}, {95, 5, 0, false}, {300, 5, 0, true}},
		"more is counted than found":  {{100, 400, 0, false}, {100, 500, 0, false}, {10, 500, 0, false}},
		"little":                      {{1, 0, 0, false}, {3, 0, 0, false}, {5, 0, 0, false}, {17, 0, 0, true}},
	} {
		h, err := New(Config{GoDropped: func(uint64) {}})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		h.CollectMajor()
		h.countedBefore = 0
		for i, c := range cycles {
			h.recordSide = c.onGo * mb
			if c.major != 0 {
				h.countedBefore, h.goRestLow = h.onGo(), 0
				h.recordSide = c.major * mb
				h.lastMajorOnGo = h.onGo()
			}
			if got := h.goGrown(c.live * mb); got != c.want {
				t.Errorf("%s: at the cycle %d Go's heap is said to have grown: %v, want %v", name, i+1, got, c.want)
			}
		}
		h.recordSide = 0
	}
}
