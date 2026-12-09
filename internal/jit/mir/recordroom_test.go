package mir

import (
	"testing"

	jscompile "github.com/go-quickjs/go-quickjs/internal/compiler"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

// A native call's frame record writes a pointer word, the caller's window,
// in the frame's last slot, so the record may not lie in a slot the
// pointer word of an object is read from while a value read from the
// object's cell is in the call's state: the object, the cell's holder,
// would be the collector's to free. shadowReads, which recordRoomOf asks
// of every value of a native call's state, finds the slot through the
// value's cell, the object's holder's cell, and so on up, as it finds the
// value's own slot, and no slot nothing reads.
func TestRecordRoomHolders(t *testing.T) {
	t.Parallel()
	a, err := parser.Parse(`function f(o, g, n) { var s; for (var i = 0; i < n; i++) { var x = o.p.q; var y = g().r; g(x, y); s = x } return s }`, parser.Options{})
	if err != nil {
		t.Fatal(err)
	}
	fn, err := jscompile.Compile(a, jscompile.Options{})
	if err != nil {
		t.Fatal(err)
	}
	fn = fn.Constants[0].Fn
	p, err := jitcompile.LowerReg(fn.RegCode(), fn)
	if err != nil {
		t.Fatal(err)
	}
	f, err := ssa.BuildWith(p, recordProps{p})
	if err != nil {
		t.Fatal(err)
	}
	c := &core{f: f, origin: ssa.Origins(f)}
	// Each walk anew: recordRoomOf's walks share what they have been
	// through, for the one record they ask about.
	reads := func(cell *ssa.Value, rec [2]int) bool {
		var walked []bool
		return c.shadowReads(cell, rec, &walked)
	}
	// The cells whose objects are read from a slot, one cell or two
	// away.
	var bySlot, twoAway int
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			cell := v.Shadow
			if cell == nil {
				continue
			}
			h := cell.Holder()
			if h == nil {
				continue
			}
			slot, ok := c.origin.Of(h)
			if ok && slot >= 0 {
				bySlot++
				if !reads(cell, [2]int{slot, slot}) {
					t.Errorf("v%d, read from a cell of v%d, read from slot %d: the slot not found", v.ID, h.ID, slot)
				}
				if reads(cell, [2]int{slot + 100, slot + 101}) {
					t.Errorf("v%d: slots %d and %d found, which nothing reads", v.ID, slot+100, slot+101)
				}
				continue
			}
			if up := h.Shadow; up != nil {
				if hh := up.Holder(); hh != nil {
					if slot, ok := c.origin.Of(hh); ok && slot >= 0 {
						twoAway++
						if !reads(cell, [2]int{slot, slot}) {
							t.Errorf("v%d, read two objects from slot %d: the slot not found", v.ID, slot)
						}
					}
				}
			}
		}
	}
	if bySlot == 0 || twoAway == 0 {
		t.Fatalf("cells read: %d from a slot's object, %d two objects from a slot; want some of each", bySlot, twoAway)
	}
}

// recordProps is feedback whose property reads have each met objects of
// one shape, with the property at an index by its key, so that values are
// read from their objects' cells.
type recordProps struct{ p *ir.Program }

func (f recordProps) Property(pc int) (ssa.PropertySite, bool) {
	key := f.p.Code[pc].Key
	return ssa.PropertySite{Key: key, Shape: 0x20000, Index: int32(key % 4)}, true
}
func (recordProps) Global(int) (ssa.GlobalSite, bool) { return ssa.GlobalSite{}, false }
func (recordProps) Generic(int) bool                  { return false }
func (recordProps) EntryGeneric(int) bool             { return false }
func (recordProps) Inline(int) (ssa.InlineSite, bool) { return ssa.InlineSite{}, false }
func (recordProps) NativeCalls(int) []ssa.CallSite    { return nil }
