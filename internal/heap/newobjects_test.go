package heap

import (
	"strings"
	"testing"
	"unsafe"
)

// A new object that counts a slot nobody has written stops the collection, whether
// anything leads to it or not, and one that has written all it counts does not.
func TestNewObjectsAreWhole(t *testing.T) {
	t.Parallel()
	// Each makes an object and returns a slot that it counts.
	alloc := func(t *testing.T, ref Ref, err error) Ref {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	for name, slot := range map[string]func(t *testing.T, h *Heap) *Value{
		"an object's property": func(t *testing.T, h *Heap) *Value {
			ref, err := h.AllocObjectWithFlags(0, 2, 0)
			alloc(t, ref, err)
			vals := unsafe.Slice((*Value)(h.cage.ptrAt(h.ObjectHeader(ref).Vals)), 2)
			vals[0], vals[1] = Undefined, Undefined
			h.ObjSetValn(ref, 2)
			return &vals[1]
		},
		"an element": func(t *testing.T, h *Heap) *Value {
			ref, err := h.AllocValueArray(KindValueArray, 3)
			alloc(t, ref, err)
			for i := range uint32(3) {
				*h.ValueArraySlotPtr(ref, i) = Undefined
			}
			h.ValueArrayHeader(ref).InitLen = 3
			return h.ValueArraySlotPtr(ref, 2)
		},
		"a value that a function of Go's captured": func(t *testing.T, h *Heap) *Value {
			ref := h.AllocFunctionWithExtern(0, 0, 3, 0, &testPayload{}, 16, 64)
			return &h.FuncValues(alloc(t, ref, nil))[1]
		},
		"a captured variable": func(t *testing.T, h *Heap) *Value {
			ref, err := h.AllocCell(Undefined)
			return &h.CellHeader(alloc(t, ref, err)).Value
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, major := range []bool{false, true} {
				for _, poison := range []bool{false, true} {
					for _, written := range []bool{false, true} {
						h, err := New(Config{Checks: Checks{Poison: poison, Remembered: 1 << 30}})
						if err != nil {
							t.Fatal(err)
						}
						at := slot(t, h)
						other, err := h.AllocFlatASCIIString("abcdefgh")
						alloc(t, other, err)
						switch {
						case written:
						case poison:
							*at = Value(poisonWord())
						default:
							// What another object's memory had: a reference to where an
							// object is now that does not begin there.
							*at = ObjectValue(other + 1)
						}
						found := ""
						func() {
							defer func() {
								if p := recover(); p != nil {
									found, _ = p.(string)
								}
							}()
							if major {
								h.CollectMajor()
							} else {
								h.CollectMinor()
							}
						}()
						if written && found != "" || !written && !strings.Contains(found, "counts a slot that nobody has written") {
							t.Errorf("major %v, poison %v, written %v: %q", major, poison, written, found)
						}
						h.EndCollections()
					}
				}
			}
		})
	}
}
