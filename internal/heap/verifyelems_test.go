package heap

import (
	"fmt"
	"strings"
	"testing"
)

// The heap's check of itself finds an object that counts elements it does not
// have: native code reads those below the count without another question.
func TestVerifyFindsMissingElements(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, want string
		breaks     func(ah *ArrayHeader, va *ValueArrayHeader)
	}{
		{"as made", "", func(*ArrayHeader, *ValueArrayHeader) {}},
		{"no store", "counts 3 elements and has no store", func(ah *ArrayHeader, _ *ValueArrayHeader) { ah.Elems = RefNull }},
		{"a store of fewer", "counts 3 elements, of a store of 2", func(_ *ArrayHeader, va *ValueArrayHeader) { va.InitLen = 2 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, err := New(Config{})
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			arr, err := h.AllocArrayWithFlags(0, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			h.PinValue(ObjectValue(arr))
			store, err := h.AllocValueArray(KindValueArray, 4)
			if err != nil {
				t.Fatal(err)
			}
			for i := range 3 {
				h.PushValueArray(store, FloatValue(float64(i)))
			}
			h.ObjSetElems(arr, store)
			h.CollectMajor()
			tc.breaks(h.ArrayHeader(arr), h.ValueArrayHeader(store))
			got := ""
			func() {
				defer func() {
					if e := recover(); e != nil {
						got = fmt.Sprint(e)
					}
				}()
				h.VerifyHeap()
			}()
			if tc.want == "" && got != "" || !strings.Contains(got, tc.want) {
				t.Errorf("VerifyHeap says %q, want %q", got, tc.want)
			}
		})
	}
}
