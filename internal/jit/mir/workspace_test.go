package mir

import (
	"testing"
	"unsafe"

	jscompile "github.com/go-quickjs/go-quickjs/internal/compiler"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

func TestWorkspaceARM64GoFails(t *testing.T) {
	ast, err := parser.Parse(`function f(g,n){let s=0;for(let i=0;i<n;i++)s+=i%7+i%5+i%3+i%11;return s}`, parser.Options{})
	if err != nil {
		t.Fatal(err)
	}
	fn, err := jscompile.Compile(ast, jscompile.Options{})
	if err != nil {
		t.Fatal(err)
	}
	p, err := jitcompile.LowerReg(fn.Constants[0].Fn.RegCode(), fn.Constants[0].Fn)
	if err != nil {
		t.Fatal(err)
	}
	f, err := ssa.Build(p)
	if err != nil {
		t.Fatal(err)
	}
	ssa.Optimize(f)
	var w Workspace
	w.init()
	var backing *a64GoFail
	for range 2 {
		code, err := compileARM64(&w, f, abi.Encoding{ValueSize: 16, StoreRef: 1, CallGo: 1}, Settings())
		if err != nil {
			t.Fatal(err)
		}
		if len(w.arm64.goFails) == 0 {
			t.Fatal("compile made no failure patches")
		}
		if backing != nil && backing != &w.arm64.goFails[0] {
			t.Fatal("failure table was not reused")
		}
		backing = &w.arm64.goFails[0]
		for _, g := range w.arm64.goFails {
			if g != (a64GoFail{}) {
				t.Fatal("scratch table retains a call description")
			}
		}
		patched := false
		for _, st := range code.GoCalls {
			patched = patched || st.Fail != 0
		}
		if !patched {
			t.Fatal("scratch cleanup lost the calls' failure offsets")
		}
		w.Rewind()
	}
}

func TestWorkspaceARM64GoFailsTrim(t *testing.T) {
	var w Workspace
	before, used := w.Bytes(), w.scratchUsed()
	w.arm64.goFails = make([]a64GoFail, 1<<16)
	if got, want := w.Bytes()-before, capBytes(w.arm64.goFails); got != want {
		t.Fatalf("counts %d bytes, want %d", got, want)
	}
	w.Rewind()
	w.arm64.goFails = w.arm64.goFails[:1]
	if got, want := w.scratchUsed()-used, int(unsafe.Sizeof(a64GoFail{})); got != want {
		t.Fatalf("counts %d bytes used, want %d", got, want)
	}
	// The compiles of the large one's cycle and of the next keep it; the
	// first of the cycle after lets it go.
	for _, c := range []uint64{0, 1, 1} {
		w.RewindAt(c)
		if w.arm64.goFails == nil {
			t.Fatal("discarded a table a recent compile needed")
		}
	}
	w.RewindAt(2)
	if w.arm64.goFails != nil || w.Bytes() != before {
		t.Fatalf("keeps %d bytes after the large compile aged out", w.Bytes()-before)
	}
}

// The encoded arm64 buffer is scratch memory, counted at its capacity
// while kept, and trimmed once no compile of the collector's cycle or the
// one before needs it.
func TestWorkspaceARM64Code(t *testing.T) {
	var w Workspace
	before, used := w.Bytes(), w.scratchUsed()
	w.arm64.code = make([]byte, 1<<20)
	if got := w.Bytes() - before; got != cap(w.arm64.code) {
		t.Fatalf("counts %d bytes, want %d", got, cap(w.arm64.code))
	}
	w.Rewind()
	if w.arm64.code == nil {
		t.Fatal("discarded the last compile's buffer")
	}
	w.arm64.code = w.arm64.code[:16]
	if got := w.scratchUsed() - used; got != 16 {
		t.Fatalf("counts %d bytes used, want 16", got)
	}
	for _, c := range []uint64{0, 1, 1} {
		w.RewindAt(c)
		if w.arm64.code == nil {
			t.Fatal("discarded a buffer a recent compile needed")
		}
	}
	w.RewindAt(2)
	if w.arm64.code != nil || w.Bytes() != before {
		t.Fatalf("keeps %d bytes after the large compile aged out", w.Bytes()-before)
	}
}

// What the workspace keeps counts every arena that arenaBytes does, the
// exit nodes' and the asks' among them, so that the scratch tables, what
// Bytes holds past the arenas, are what they are: Bytes had left those
// two out while arenaBytes counted them, which took them off the scratch
// tables' bytes and what a compile used of them alike, and a function
// whose exits' nodes took more than the tables held found its tables
// more than twice what it used and dropped at every rewind -- 400 doubles
// live across a loop, its warm compiles' tables made anew each time, 110
// times the record's bytes.
func TestWorkspaceBytesCountsEveryArena(t *testing.T) {
	ast, err := parser.Parse(`function f(a,n){let s=0,t=a*2,u=a*3;for(let i=0;i<n;i++){s+=a.p;s+=t*u}return s+t+u}`, parser.Options{})
	if err != nil {
		t.Fatal(err)
	}
	fn, err := jscompile.Compile(ast, jscompile.Options{})
	if err != nil {
		t.Fatal(err)
	}
	p, err := jitcompile.LowerReg(fn.Constants[0].Fn.RegCode(), fn.Constants[0].Fn)
	if err != nil {
		t.Fatal(err)
	}
	f, err := ssa.Build(p)
	if err != nil {
		t.Fatal(err)
	}
	ssa.Optimize(f)
	var w Workspace
	w.init()
	if _, err := compileARM64(&w, f, abi.Encoding{ValueSize: 16, StoreRef: 1, CallGo: 1}, Settings()); err != nil {
		t.Fatal(err)
	}
	// The arenas grown, the scratch tables are as they were.
	scratch := w.Bytes() - w.arenaBytes()
	w.exitNodes.Make(1 << 12)
	w.asks.Make(1 << 12)
	w.ints.Make(1 << 12)
	if now := w.Bytes() - w.arenaBytes(); now != scratch {
		t.Fatalf("scratch tables %d bytes with the arenas grown, %d before", now, scratch)
	}
}
