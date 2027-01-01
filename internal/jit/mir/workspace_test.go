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
		code, err := compileARM64(&w, f, abi.Encoding{ValueSize: 8, StoreRef: 1, CallGo: 1}, Settings())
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
	if _, err := compileARM64(&w, f, abi.Encoding{ValueSize: 8, StoreRef: 1, CallGo: 1}, Settings()); err != nil {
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

// A generator's call at a site that met several functions is laid once for
// each, every one a call of its own state with the records decided once for
// them all: each state, and each of the calls laid after them, keeps its
// whole lists.
func TestFinishCallsSharedLists(t *testing.T) {
	t.Parallel()
	cs := &callScratch{}
	for i := range 12 {
		cs.records = append(cs.records, abi.CallRecord{Slot: int32(i)})
		cs.callees = append(cs.callees, uintptr(100+i))
		cs.goArgs = append(cs.goArgs, abi.GoCallArg{Word: uint64(i)})
	}
	c := &core{cs: cs}
	ranges := [][2]int{{0, 5}, {5, 9}, {5, 9}, {5, 9}, {9, 12}, {12, 12}, {0, 5}}
	for _, r := range ranges {
		c.calls = append(c.calls, &abi.CallState{Safepoint: new(abi.SafepointMap), Records: cs.records[r[0]:r[1]:r[1]], Callees: cs.callees[r[0]:r[1]:r[1]]})
		c.goCalls = append(c.goCalls, &abi.GoCallState{Safepoint: new(abi.SafepointMap), Args: cs.goArgs[r[0]:r[1]:r[1]]})
	}
	c.finishCalls()
	for i, r := range ranges {
		n := r[1] - r[0]
		st, gst := c.calls[i], c.goCalls[i]
		if len(st.Records) != n || len(st.Callees) != n || len(gst.Args) != n {
			t.Fatalf("call %d keeps %d records, %d callees and %d arguments, want %d of each", i, len(st.Records), len(st.Callees), len(gst.Args), n)
		}
		for k := range n {
			if at := r[0] + k; st.Records[k].Slot != int32(at) || st.Callees[k] != uintptr(100+at) || gst.Args[k].Word != uint64(at) {
				t.Errorf("call %d: element %d is %d, %d, %d, want %d's", i, k, st.Records[k].Slot, st.Callees[k], gst.Args[k].Word, at)
			}
		}
	}
	defer func() {
		if recover() == nil {
			t.Error("a list past its room was cut")
		}
	}()
	ownList(make([]uintptr, 1), cs.callees[:2])
}

// The lists of a compile's calls' states are the code's own, an empty one
// nil: none is a slice of the workspace's buffers, which go back to it for
// the next compile, so the code keeps none of them alive. A call with no
// records had kept a slice of length zero at the records buffer's start,
// and with it the buffer, as long as the code lived.
func TestFinishCallsOwnArrays(t *testing.T) {
	t.Parallel()
	for _, filled := range []bool{false, true} {
		cs := &callScratch{
			records: make([]abi.CallRecord, 0, 8),
			callees: make([]uintptr, 0, 8),
			goArgs:  make([]abi.GoCallArg, 0, 8),
		}
		c := &core{cs: cs}
		var st [3]abi.CallState
		var gst [2]abi.GoCallState
		for i := range st {
			st[i].Safepoint = new(abi.SafepointMap)
			from := len(cs.records)
			if filled && i == 1 {
				cs.records = append(cs.records, abi.CallRecord{}, abi.CallRecord{})
				cs.callees = append(cs.callees, 1, 2)
			}
			st[i].Records = cs.records[from:len(cs.records):len(cs.records)]
			st[i].Callees = cs.callees[from:len(cs.callees):len(cs.callees)]
			c.calls = append(c.calls, &st[i])
		}
		for i := range gst {
			gst[i].Safepoint = new(abi.SafepointMap)
			from := len(cs.goArgs)
			if filled && i == 0 {
				cs.goArgs = append(cs.goArgs, abi.GoCallArg{})
			}
			gst[i].Args = cs.goArgs[from:len(cs.goArgs):len(cs.goArgs)]
			c.goCalls = append(c.goCalls, &gst[i])
		}
		c.finishCalls()
		recs, callees, args := cs.records[:cap(cs.records)], cs.callees[:cap(cs.callees)], cs.goArgs[:cap(cs.goArgs)]
		for i, s := range st {
			if len(s.Records) == 0 && s.Records != nil || len(s.Callees) == 0 && s.Callees != nil {
				t.Errorf("filled %v: call %d keeps an empty list that is not nil", filled, i)
			}
			if len(s.Records) != 0 && &s.Records[0] == &recs[0] || len(s.Callees) != 0 && &s.Callees[0] == &callees[0] {
				t.Errorf("filled %v: call %d keeps a list in the workspace's buffer", filled, i)
			}
		}
		for i, s := range gst {
			if len(s.Args) == 0 && s.Args != nil || len(s.Args) != 0 && &s.Args[0] == &args[0] {
				t.Errorf("filled %v: call of Go %d keeps its arguments' list in the workspace", filled, i)
			}
		}
		if filled && (len(st[1].Records) != 2 || len(st[1].Callees) != 2 || st[1].Callees[1] != 2 || len(gst[0].Args) != 1) {
			t.Errorf("the lists lost what they held: %d records, callees %v, %d arguments", len(st[1].Records), st[1].Callees, len(gst[0].Args))
		}
	}
}
