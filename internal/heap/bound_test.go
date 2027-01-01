package heap

import (
	"errors"
	"testing"
)

// A storage longer than the heap can hold is refused, and whoever asked for it without
// having asked MaxElems is told as where no memory is left; one that grows asks for no
// more room than there can be.
func TestHeapStorageBound(t *testing.T) {
	t.Parallel()
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if got := h.MaxElems(); got != MaxValueArrayCap {
		t.Errorf("the most is %d, want %d", got, MaxValueArrayCap)
	}
	if n, _, ok := ValueArraySize(h.MaxElems()); !ok {
		t.Errorf("%d elements, the most, are too many", h.MaxElems())
	} else if n2, _, ok := ValueArraySize(h.MaxElems() + 1); ok {
		t.Errorf("one more than the most, %d, fits, in %d bytes after %d", h.MaxElems(), n2, n)
	}
	told := 0
	h.OnExhausted = func() { told++ }
	refused := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, ErrMemoryLimit) || told != 1 || !h.Exhausted() {
			t.Errorf("%s: %v, told %d times, Exhausted %v", what, err, told, h.Exhausted())
		}
		told, h.exhausted = 0, false
	}
	for _, n := range []uint32{MaxValueArrayCap + 1, 1 << 29, 1<<32 - 1} {
		_, err := h.AllocValueArray(KindValueArray, n)
		refused("the most and more", err)
	}

	const most = 1000
	h.SetMaxElems(most)
	if _, err := h.AllocValueArray(KindValueArray, most); err != nil || told != 0 {
		t.Errorf("the most: %v, told %d times", err, told)
	}
	_, err = h.AllocValueArray(KindValueArray, most+1)
	refused("one more", err)

	a, err := h.AllocArrayWithFlags(0, 0, ObjFlagHasExt)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ need, room uint32 }{{600, 600}, {601, most}, {most, most}} {
		store, err := h.ObjEnsureElemsCap(a, c.need)
		if err != nil || h.ValueArrayHeader(store).AllocCap != c.room {
			t.Fatalf("room for %d: %d, %v, want %d", c.need, h.ValueArrayHeader(store).AllocCap, err, c.room)
		}
	}
	was := h.ObjElemsStore(a)
	_, err = h.ObjEnsureElemsCap(a, most+1)
	refused("an array's one more", err)
	if h.ObjElemsStore(a) != was {
		t.Error("the array has other storage")
	}
}
