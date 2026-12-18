package regcomp

import (
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/ast"
)

// ident is an identifier named name of number id, at position start.
func ident(name string, id uint32, start int32) *ast.Ident {
	n := &ast.Ident{Name: name, Start: start}
	n.SetID(id)
	return n
}

// TestRecordSlots pins what the record keeps of each identifier wherever
// it is kept: in its slot, in more where its slot is another's or out of
// range or it has no number, a read's literal apart from the write of the
// same name, a resolution dropped and set again, and Bail on a name noted
// two ways.
func TestRecordSlots(t *testing.T) {
	r := NewRecord(3)
	lit := &ast.NumberLit{Value: 1}
	a := ident("a", 1, 10)
	b := ident("b", 1, 20) // a's number: an arrow's parameter
	c := ident("c", 9, 30) // past the record's numbers
	d := ident("d", 0, 40) // made by the compiler
	e := ident("e", 3, 50) // in its slot
	r.NoteRead(a, Res{Kind: ResLiteral, Lit: lit})
	r.NoteWrite(a, Res{Kind: ResConstAssign})
	r.NoteRead(b, Res{Kind: ResLocal, Index: 4})
	r.NoteWrite(c, Res{Kind: ResUpval, Index: 2})
	r.NoteRead(d, Res{Kind: ResGlobal})
	r.NoteRead(e, Res{Kind: ResLocalCheck, Index: 7})
	for _, tc := range []struct {
		id          *ast.Ident
		read, write Res
		hasR, hasW  bool
	}{
		{a, Res{Kind: ResLiteral, Lit: lit}, Res{Kind: ResConstAssign}, true, true},
		{b, Res{Kind: ResLocal, Index: 4}, Res{}, true, false},
		{c, Res{}, Res{Kind: ResUpval, Index: 2}, false, true},
		{d, Res{Kind: ResGlobal}, Res{}, true, false},
		{e, Res{Kind: ResLocalCheck, Index: 7}, Res{}, true, false},
		{ident("f", 2, 60), Res{}, Res{}, false, false},
	} {
		if res, ok := r.ReadOf(tc.id); res != tc.read || ok != tc.hasR {
			t.Errorf("ReadOf(%s) = %v, %v; want %v, %v", tc.id.Name, res, ok, tc.read, tc.hasR)
		}
		if res, ok := r.WriteOf(tc.id); res != tc.write || ok != tc.hasW {
			t.Errorf("WriteOf(%s) = %v, %v; want %v, %v", tc.id.Name, res, ok, tc.write, tc.hasW)
		}
	}
	n := 0
	for range r.Reads() {
		n++
	}
	if n != 4 {
		t.Errorf("Reads has %d, want 4", n)
	}
	r.setRead(a, Res{}, false)
	if _, ok := r.ReadOf(a); ok {
		t.Error("a dropped read is still there")
	}
	r.setRead(a, Res{Kind: ResLiteral, Lit: lit}, true)
	if res, _ := r.ReadOf(a); res.Lit != lit {
		t.Errorf("a read set again is %v", res)
	}
	if r.Bail {
		t.Fatal("Bail with no name noted two ways")
	}
	r.NoteRead(b, Res{Kind: ResLocal, Index: 4})
	if r.Bail {
		t.Fatal("Bail on a name noted the same way twice")
	}
	r.NoteRead(b, Res{Kind: ResLocal, Index: 5})
	if !r.Bail {
		t.Error("no Bail on a name noted two ways")
	}
}

// TestRecordKeysArePositions: the record keeps no node of the AST, and
// finds each by its position, which a parse of the same text gives again:
// an identifier made anew at a's position, with a's number and name, is a
// (and a name the compiler made there, of no number, is not); a call by
// its opening parenthesis, so that f()()'s two calls, which start at f,
// stay apart; a tagged template by its backtick.
func TestRecordKeysArePositions(t *testing.T) {
	t.Parallel()
	r := NewRecord(2)
	r.NoteRead(ident("a", 1, 10), Res{Kind: ResLocal, Index: 3})
	r.NoteRead(ident("undefined", 0, 10), Res{Kind: ResGlobal})
	if res, ok := r.ReadOf(ident("a", 1, 10)); !ok || res != (Res{Kind: ResLocal, Index: 3}) {
		t.Errorf("a parsed again reads %v, %v", res, ok)
	}
	if res, ok := r.ReadOf(ident("undefined", 0, 10)); !ok || res.Kind != ResGlobal {
		t.Errorf("the name made at a's position reads %v, %v", res, ok)
	}
	if _, ok := r.ReadOf(ident("a", 1, 11)); ok {
		t.Error("an identifier of a's number at another position reads as a")
	}
	inner := &ast.Call{Callee: ident("f", 2, 0), Start: 0, Open: 1}
	outer := &ast.Call{Callee: inner, Start: 0, Open: 3}
	r.NoteTail(outer)
	if !r.Tail(&ast.Call{Start: 0, Open: 3}) || r.Tail(&ast.Call{Start: 0, Open: 1}) {
		t.Error("f()(): the tail call is not told from the call it calls")
	}
	q := &ast.TemplateLit{Start: 5}
	r.NoteTail(&ast.TaggedTemplate{Tag: ident("g", 0, 4), Quasi: q, Start: 4})
	if !r.Tail(&ast.TaggedTemplate{Quasi: &ast.TemplateLit{Start: 5}, Start: 4}) {
		t.Error("a tagged template parsed again is not the tail call it was")
	}
}

// TestRecordCheckFindsSharedKeys: with the check on (QJS_RECORDCHECK), two
// nodes of one function noted under one key panic, and one node noted
// again, as the walk notes a finally clause's copies, does not.
func TestRecordCheckFindsSharedKeys(t *testing.T) {
	t.Parallel()
	r := NewRecord(1)
	r.checked = map[checkKey]unsafe.Pointer{}
	c := &ast.CatchClause{Start: 7}
	r.NoteCatch(c, 1)
	r.NoteCatch(c, 1)
	defer func() {
		if recover() == nil {
			t.Error("two catch clauses at one position did not panic")
		}
	}()
	r.NoteCatch(&ast.CatchClause{Start: 7}, 2)
}
