package mir

import (
	"errors"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// TestRecordSlotsApartFromSpills holds the allocation's check of the
// native calls' record slots (checkRecordSlots) to what it must find: a
// ref record's slot that a save takes at another call, or a number-only
// record at another, would leave a pointer word in a slot a spill writes
// the number word of; and a record in an allocator's spill slot or in its
// own call's save. Colorings that keep them apart pass.
func TestRecordSlotsApartFromSpills(t *testing.T) {
	t.Parallel()
	// Two calls, v0 and v1, and the allocator's spill slots below 2.
	mk := func(saves [2][]saved, recs [2][]int32) *core {
		v0 := &ssa.Value{ID: 0, Op: ssa.OpCall}
		v1 := &ssa.Value{ID: 1, Op: ssa.OpCall}
		c := &core{order: []*ssa.Block{{Values: []*ssa.Value{v0, v1}}}, saveAt: make([]int, 4), recAt: make([]int32, 4)}
		for i := range 2 {
			c.saveAt[2*i] = len(c.saves)
			c.saves = append(c.saves, saves[i]...)
			c.saveAt[2*i+1] = len(c.saves)
			c.recAt[2*i] = int32(len(c.recSlots))
			c.recSlots = append(c.recSlots, recs[i]...)
			c.recAt[2*i+1] = int32(len(c.recSlots))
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
		c.checkRecordSlots(2)
		return ""
	}
	for _, tc := range []struct {
		name  string
		saves [2][]saved
		recs  [2][]int32
		want  string
	}{
		{"apart", [2][]saved{{{reg: 1, slot: 2}}, {{reg: 1, slot: 3}}}, [2][]int32{{^int32(4), 3}, {^int32(4), 2}}, ""},
		{"ref record in a save's slot", [2][]saved{{{reg: 1, slot: 2}}, nil}, [2][]int32{nil, {^int32(2)}}, "holds a ref record"},
		{"ref record in a number record's slot", [2][]saved{}, [2][]int32{{3}, {^int32(3)}}, "holds a ref record"},
		{"record in a spill slot", [2][]saved{}, [2][]int32{{1}, nil}, "in spill slot 1"},
		{"record in its save's slot", [2][]saved{{{reg: 1, slot: 2}}, nil}, [2][]int32{{2}, nil}, "its save's slot 2"},
		{"two records in a slot", [2][]saved{}, [2][]int32{{3, 3}, nil}, "twice in slot 3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := check(mk(tc.saves, tc.recs))
			if tc.want == "" && got != "" || tc.want != "" && !strings.Contains(got, tc.want) {
				t.Errorf("check found %q, want %q", got, tc.want)
			}
		})
	}
}
