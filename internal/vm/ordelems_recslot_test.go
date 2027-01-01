package vm

import (
	"fmt"
	"math"
	"testing"
)

// A layout notes the place of its objects' record of index keys
// (shape.recSlot) where it fits its field, a place of 32,766 at most; past
// it the record is found by its key at each access. Both sides of the
// bound give the same answers, and each notes what it should.
func TestRecordSlotPastItsField(t *testing.T) {
	t.Parallel()
	for _, n := range []int{math.MaxInt16 - 1, math.MaxInt16, math.MaxInt16 + 1} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{})
			defer r.Close()
			v, err := r.Run(compileForTest(t, fmt.Sprintf(`
				var o = {}
				for (var i = 0; i < %d; i++) o["k" + i] = i
				o[5] = "x"; o[70] = "y"; o[3] = "z"
				var keys = Object.keys(o);
				[o[5], o[70], o[3], o[6], 5 in o, 6 in o, o.k0, o["k" + (%d - 1)], keys.length, keys[0], keys[1], keys[2], keys[3], keys[keys.length - 1]].join()`, n, n)))
			if err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("x,y,z,,true,false,0,%d,%d,3,5,70,k0,k%d", n-1, n+3, n-1)
			if got := r.strGo(v.String()); got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
			o := globalObject(r, "o")
			s := r.objShape(o)
			if at := int(r.objFindOwn(o, atomElemsSlot)); at != n {
				t.Fatalf("the record's key at %d, want %d", r.objFindOwn(o, atomElemsSlot), n)
			}
			if fits := n < math.MaxInt16; fits != (s.recSlot != 0) || fits && int(s.recSlot) != n+1 {
				t.Errorf("the record's key at %d: its place noted as %d", n, s.recSlot)
			}
		})
	}
}
