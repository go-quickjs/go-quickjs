package heap

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"strings"
	"testing"
	"unsafe"
)

// Memory that an allocation takes from the bump has been something else's: each
// field of a header is written, whatever was there.
func TestAllocationWritesEveryField(t *testing.T) {
	t.Parallel()
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	// One allocation to have a hole to bump in, which is filled ahead of each.
	if _, err := h.AllocObject(0, 0); err != nil {
		t.Fatal(err)
	}
	soil := func() Ref {
		t.Helper()
		if h.limit-h.cursor < 256 {
			t.Fatal("no room left to bump in")
		}
		for i := uintptr(0); i < 256; i += 8 {
			*(*uint64)(h.cage.ptrAt(h.cage.refOf(h.cursor + i))) = ^uint64(0)
		}
		return h.cage.refOf(h.cursor)
	}
	head := func(aux16 uint16, shape uint32, vals Ref, inline uint8, extra uint16) ObjectHeader {
		return ObjectHeader{
			Header: Header{Kind: KindFunction, Flags: ColorYoung | FlagLogged, Aux16: aux16, Aux32: shape},
			Vals:   vals, InlineCap: inline, Extra16: extra,
		}
	}
	words := func(ref Ref, n uintptr) []uint64 { return unsafe.Slice((*uint64)(h.cage.ptrAt(ref)), n/8) }
	same := func(what string, got, want []uint64) {
		t.Helper()
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("%s: word %d is %#x, want %#x", what, i, got[i], want[i])
			}
		}
	}
	bytesOf := func(p unsafe.Pointer, n uintptr) []uint64 { return unsafe.Slice((*uint64)(p), n/8) }

	at := soil()
	fn, err := h.AllocFunction(0, 2, 3)
	if err != nil || fn != at {
		t.Fatalf("AllocFunction gave %v, %v, want the function at %v", fn, err, at)
	}
	want := FunctionHeader{ObjectHeader: head(0, 0, h.cage.refOf(h.cage.addrOf(fn)+FunctionHdrSize+16), 2, 3)}
	same("a function", words(fn, FunctionHdrSize), bytesOf(unsafe.Pointer(&want), FunctionHdrSize))
	same("a function's captures", words(fn, FunctionHdrSize+16)[FunctionHdrSize/8:], []uint64{0, 0})

	at = soil()
	slot := h.externs.alloc(RefNull, nil, 0)
	cl, err := h.AllocClosure(0, 5, 1, true, 7, 9, slot)
	if err != nil || cl != at {
		t.Fatalf("AllocClosure gave %v, %v, want the function at %v", cl, err, at)
	}
	want = FunctionHeader{
		ObjectHeader: head(5, 0, RefNull, 0, 1),
		Extern:       uint64(uintptr(unsafe.Pointer(slot))), Template: 9, FuncFlags: FuncFlagArrow, Realm: 7,
	}
	same("a closure", words(cl, FunctionHdrSize), bytesOf(unsafe.Pointer(&want), FunctionHdrSize))
	same("an arrow's captures", words(cl, FunctionHdrSize+16)[FunctionHdrSize/8:], []uint64{0, uint64(Undefined)})
	// The slot is no payload of a live template's: the heap must not look.
	h.FunctionHeader(cl).Extern = 0

	at = soil()
	gofn := h.AllocFunctionWithExtern(5, 3, 2, 7, &testPayload{}, 16, 64)
	if gofn != at {
		t.Fatalf("AllocFunctionWithExtern gave %v, want the function at %v", gofn, at)
	}
	want = FunctionHeader{ObjectHeader: head(3, 5, RefNull, 0, 2), Extern: h.FunctionHeader(gofn).Extern, FuncFlags: FuncFlagValues, Realm: 7}
	want.Flags |= FlagHasExtern
	same("a function of Go's", words(gofn, FunctionHdrSize), bytesOf(unsafe.Pointer(&want), FunctionHdrSize))
	same("its values", words(gofn, FunctionHdrSize+16)[FunctionHdrSize/8:], []uint64{uint64(Undefined), uint64(Undefined)})

	// A slot given again.
	handle := slot.handle
	h.externs.release(slot)
	slot.Data, slot.bytes, slot.owner = "of the one before", 99, 77
	if s := h.externs.alloc(3, 4, 5); s != slot || s.Data != any(4) || s.bytes != 5 || s.owner != 3 || s.handle != handle || !s.inUse {
		t.Errorf("a slot given again is %+v", s)
	}
	h.externs.release(slot)
}

// The heap stores no struct's literal through a pointer: Go makes it on the
// stack and copies it, and the copy waits for the writes (initYoung), some
// fifteen cycles that no count of instructions shows. A literal of nothing is
// written as zeros where it goes.
func TestNoLiteralStoredThroughAPointer(t *testing.T) {
	t.Parallel()
	set := token.NewFileSet()
	pkgs, err := parser.ParseDir(set, ".", func(f fs.FileInfo) bool { return !strings.HasSuffix(f.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	looked := 0
	for _, p := range pkgs {
		for _, f := range p.Files {
			ast.Inspect(f, func(n ast.Node) bool {
				as, ok := n.(*ast.AssignStmt)
				if !ok || len(as.Lhs) != len(as.Rhs) {
					return true
				}
				for i, l := range as.Lhs {
					if _, ok := l.(*ast.StarExpr); !ok {
						continue
					}
					looked++
					if c, ok := as.Rhs[i].(*ast.CompositeLit); ok && len(c.Elts) != 0 {
						t.Errorf("%s: a literal is stored through a pointer; write its fields where they lie (initYoung)", set.Position(c.Pos()))
					}
				}
				return true
			})
		}
	}
	if looked == 0 {
		t.Error("no store through a pointer found in the package: the test looks at nothing")
	}
}
