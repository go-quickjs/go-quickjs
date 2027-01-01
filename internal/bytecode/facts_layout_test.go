package bytecode

import (
	"testing"
	"unsafe"
)

// TestRecordedFactsInPadding holds the facts the compiler records for the
// JIT (Function's FrameCallee and the six like it, UpvalueDesc's
// Assigned) and RegCode's SkipInit and Reach to their padding on every
// architecture.
// Each structure is the size it was, and the fields the interpreter reads did
// not move. Three after Anonymous end where Script, a pointer, begins;
// four after ArrowThisValue, and Assigned after ByValue, end each
// structure.
func TestRecordedFactsInPadding(t *testing.T) {
	var f Function
	var u UpvalueDesc
	var r RegCode
	align := func(n, a uintptr) uintptr { return (n + a - 1) &^ (a - 1) }
	ptr := unsafe.Alignof(f.Script)
	for _, c := range []struct {
		name      string
		got, want uintptr
	}{
		{"AssignsParams", unsafe.Offsetof(f.AssignsParams), unsafe.Offsetof(f.Anonymous) + 1},
		{"MakesArguments", unsafe.Offsetof(f.MakesArguments), unsafe.Offsetof(f.Anonymous) + 2},
		{"SuperForwards", unsafe.Offsetof(f.SuperForwards), unsafe.Offsetof(f.Anonymous) + 3},
		{"Script", unsafe.Offsetof(f.Script), align(unsafe.Offsetof(f.Anonymous)+1, ptr)},
		{"FrameCallee", unsafe.Offsetof(f.FrameCallee), unsafe.Offsetof(f.ArrowThisValue) + 1},
		{"ReadsMaker", unsafe.Offsetof(f.ReadsMaker), unsafe.Offsetof(f.ArrowThisValue) + 2},
		{"HasYieldStar", unsafe.Offsetof(f.HasYieldStar), unsafe.Offsetof(f.ArrowThisValue) + 3},
		{"NeedsScopes", unsafe.Offsetof(f.NeedsScopes), unsafe.Offsetof(f.ArrowThisValue) + 4},
		{"Reg", unsafe.Offsetof(f.Reg), align(unsafe.Offsetof(f.NeedsScopes)+1, ptr)},
		{"Function's size", unsafe.Sizeof(f), unsafe.Offsetof(f.Reg) + ptr},
		{"Assigned", unsafe.Offsetof(u.Assigned), unsafe.Offsetof(u.ByValue) + 1},
		{"UpvalueDesc's size", unsafe.Sizeof(u), align(unsafe.Offsetof(u.ByValue)+1, unsafe.Alignof(u))},
		{"kept", unsafe.Offsetof(r.kept), align(unsafe.Offsetof(r.ForwardsArguments)+1, 4)},
		{"Handlers", unsafe.Offsetof(r.Handlers), unsafe.Offsetof(r.kept) + 4},
		{"SkipInit", unsafe.Offsetof(r.SkipInit), unsafe.Offsetof(r.Typed) + 1},
		{"Kinds", unsafe.Offsetof(r.Kinds), align(unsafe.Offsetof(r.Typed)+1, ptr)},
		{"Reach", unsafe.Offsetof(r.Reach), unsafe.Offsetof(r.PureTail) + 4},
		{"Stores", unsafe.Offsetof(r.Stores), align(unsafe.Offsetof(r.Reach)+4, ptr)},
		{"RegCode's size", unsafe.Sizeof(r), unsafe.Offsetof(r.Asm) + unsafe.Sizeof(r.Asm)},
	} {
		if c.got != c.want {
			t.Errorf("%s at %d, want %d", c.name, c.got, c.want)
		}
	}
}
