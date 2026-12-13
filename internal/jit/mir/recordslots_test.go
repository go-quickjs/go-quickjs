package mir

import (
	"errors"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// TestRecordSlotsApartFromSpills holds the allocation's check of the
// native calls' record slots (checkRecordSlots) to what it must find: a
// record in a spill or save slot or a keep cell, a ref record among the
// number-only records' slots or past its own, a number-only record among
// the ref records' -- each would leave a pointer word in a slot something
// writes the number word of alone -- and two records of a call in one
// slot. Colorings that keep them apart pass.
func TestRecordSlotsApartFromSpills(t *testing.T) {
	t.Parallel()
	// Two calls, v0 and v1; spill and save slots 0 and 1, keep cell 2;
	// the ref records' slot 3, the number-only records' 4 and 5.
	mk := func(recs [2][]int32) *core {
		v0 := &ssa.Value{ID: 0, Op: ssa.OpCall}
		v1 := &ssa.Value{ID: 1, Op: ssa.OpCall}
		cs := new(callScratch)
		c := &core{order: []*ssa.Block{{Values: []*ssa.Value{v0, v1}}}, cs: cs,
			spillAt: 1, spills: 2, keeps: 1, recRefs: 1, recNums: 2}
		for i, v := range []*ssa.Value{v0, v1} {
			rg := recRange{v: v, wlo: int32(len(cs.out))}
			for _, s := range recs[i] {
				at, ref := int(s), s < 0
				if ref {
					at = int(^s)
				}
				cs.out = append(cs.out, callRecord{at: at, ref: ref, num: true})
			}
			rg.whi, rg.hi = int32(len(cs.out)), int32(len(cs.out))
			cs.ranges = append(cs.ranges, rg)
		}
		return c
	}
	check := func(c *core) (msg string) {
		defer func() {
			if v := recover(); v != nil {
				var e *AllocationError
				if err, ok := v.(error); !ok || !errors.As(err, &e) {
					panic(v)
				}
				msg = e.Msg
			}
		}()
		c.checkRecordSlots()
		return ""
	}
	for _, tc := range []struct {
		name string
		recs [2][]int32
		want string
	}{
		{"apart", [2][]int32{{^int32(3), 4}, {^int32(3), 5}}, ""},
		{"record in a spill slot", [2][]int32{{1}, nil}, "spill or save slot 1"},
		{"ref record in a spill slot", [2][]int32{nil, {^int32(0)}}, "spill or save slot 0"},
		{"record in a keep cell", [2][]int32{{2}, nil}, "keep cell 0"},
		{"ref record past the ref records", [2][]int32{nil, {^int32(4)}}, "ref record in slot 4"},
		{"number-only record among the ref records", [2][]int32{{3}, nil}, "number-only record in slot 3"},
		{"number-only record past its own", [2][]int32{{6}, nil}, "number-only record in slot 6"},
		{"two records in a slot", [2][]int32{{4, 4}, nil}, "twice in slot 4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := check(mk(tc.recs))
			if tc.want == "" && got != "" || tc.want != "" && !strings.Contains(got, tc.want) {
				t.Errorf("check found %q, want %q", got, tc.want)
			}
		})
	}
}
