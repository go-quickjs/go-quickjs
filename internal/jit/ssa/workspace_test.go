package ssa

import (
	"strings"
	"testing"

	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
)

// Arena-backed metadata must not also allocate a heap copy of the input.
// Keep two results live to check that each request owns its storage, with
// and without a workspace, and repeat after rewinding the workspace.
func TestWorkspaceMetadata(t *testing.T) {
	// Serial: counts the process's allocations (testing.AllocsPerRun).
	for _, tc := range []struct {
		name string
		make func(*Func) bool
	}{
		{"holder", func(f *Func) bool {
			a := f.holderChain(HolderChain{Holders: [2]Holder{{Object: 1, Shape: 2}}})
			b := f.holderChain(HolderChain{Holders: [2]Holder{{Object: 3, Shape: 4}}})
			return a != b && a.Holders[0] == (Holder{Object: 1, Shape: 2}) && b.Holders[0] == (Holder{Object: 3, Shape: 4})
		}},
		{"inline", func(f *Func) bool {
			a := f.inlineState(InlineState{Base: 1})
			b := f.inlineState(InlineState{Parent: a, Base: 2})
			return a != b && a.Base == 1 && b.Base == 2 && b.Parent == a
		}},
		{"accessor", func(f *Func) bool {
			a := f.accessorSite(AccessorSite{Function: 1})
			b := f.accessorSite(AccessorSite{Function: 2})
			return a != b && a.Function == 1 && b.Function == 2
		}},
		{"callSite", func(f *Func) bool {
			a := f.callSite(CallSite{Callee: 1})
			b := f.callSite(CallSite{Callee: 2})
			return a != b && a.Callee == 1 && b.Callee == 2
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.make(&Func{}) {
				t.Fatal("metadata without a workspace was lost or aliased")
			}
			var w Workspace
			w.init()
			f := &Func{ws: &w}
			valid := true
			allocs := testing.AllocsPerRun(100, func() {
				valid = tc.make(f) && valid
				w.Rewind()
			})
			if !valid {
				t.Fatal("workspace metadata was lost or aliased")
			}
			if allocs != 0 {
				t.Fatalf("metadata in a reused workspace allocated %g objects", allocs)
			}
		})
	}
}

// A long body with no calls needs loop counts by PC, but no inlining
// candidates or feedback records. Reusing the workspace clears the counts.
func TestInlinePlanScratch(t *testing.T) {
	var w Workspace
	for _, src := range []string{
		`function f(n){let s=0;for(let i=0;i<n;i++){` + strings.Repeat(`s+=i;`, 400) + `}return s}`,
		`function f(n){return n+1}`,
	} {
		fn := compiledFunctionForTest(t, src)
		p, err := jitcompile.LowerReg(fn.RegCode(), fn)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := BuildIn(&w, p, nil); err != nil {
			t.Fatal(err)
		}
		if len(w.scratch.nesting) != len(p.Code) || cap(w.scratch.cands) != 0 {
			t.Fatalf("%d instructions: %d loop records, room for %d candidates", len(p.Code), len(w.scratch.nesting), cap(w.scratch.cands))
		}
		if !looping(p) {
			for pc, n := range w.scratch.nesting {
				if n != (inlineNesting{}) {
					t.Fatalf("PC %d kept a previous compile's nesting: %+v", pc, n)
				}
			}
		}
		w.Rewind()
	}
}

// A workspace outlives its compile in the process's pool, so the tables that
// hold what points into a compile's frames, and through them into its
// runtime, are emptied with the rest. A rewind clears them only as far as
// its compiles wrote them (scratch's frameOfUsed and the rest), which
// holds only if no build writes one past its mark: a big compile, a small
// one in the big one's tables, then a big one of another shape, each
// table zero past its mark after each build and zero whole after each
// rewind.
func TestRewindLeavesNoFrames(t *testing.T) {
	big := `function f(a,n){var s=0,t=0;for(var i=0;i<n;i++){` +
		strings.Repeat(`if(a[i]>s){s=s+a[i];t=t-1}else{t=t+a[i]}`, 60) + `}return s+t}`
	small := `function g(x){return x+1}`
	other := `function h(o,n){var p=0,q=0,r=0,u=0;for(var i=0;i<n;i++){for(var j=0;j<i;j++){` +
		strings.Repeat(`if(o.x>j){p=q+r}else if(o.y<p){q=u-p}else{r=r+1;u=u+p}`, 40) + `}}return p+q+r+u}`
	var w Workspace
	w.init()
	sc := &w.scratch
	tables := func() []struct {
		name string
		used int
		zero func(from int) int
	} {
		return []struct {
			name string
			used int
			zero func(from int) int
		}{
			{"frameOf", sc.frameOfUsed, func(from int) int { return firstSet(sc.frameOf, from) }},
			{"incomplete", sc.incompleteUsed, func(from int) int { return firstSetList(sc.incomplete, from) }},
			{"defEntries", sc.defUsed, func(from int) int { return firstSetDef(sc.defEntries, from) }},
			{"defSpare", sc.defUsed, func(from int) int { return firstSetDef(sc.defSpare, from) }},
			{"phiArgs", sc.phiArgsUsed, func(from int) int { return firstSet(sc.phiArgs, from) }},
		}
	}
	for _, tc := range []struct{ name, src string }{{"big", big}, {"small", small}, {"other", other}, {"small again", small}} {
		fn := compiledFunctionForTest(t, tc.src)
		p, err := jitcompile.LowerReg(fn.RegCode(), fn)
		if err != nil {
			t.Fatal(err)
		}
		f, err := BuildIn(&w, p, nil)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		Optimize(f)
		for _, tb := range tables() {
			if i := tb.zero(tb.used); i >= 0 {
				t.Errorf("%s: %s[%d] is set past its mark %d", tc.name, tb.name, i, tb.used)
			}
		}
		if tc.name != "small" && tc.name != "small again" && (sc.frameOfUsed == 0 || sc.defUsed == 0 || sc.phiArgsUsed == 0) {
			t.Errorf("%s: the build wrote no table (frameOf %d, defs %d, phiArgs %d)", tc.name, sc.frameOfUsed, sc.defUsed, sc.phiArgsUsed)
		}
		w.Rewind()
		if tc.name == "small" && cap(sc.defEntries) == 0 {
			t.Error("the big compile's tables were let go of before the small one")
		}
		for _, tb := range tables() {
			if tb.used != 0 {
				t.Errorf("%s: %s's mark is %d after the rewind", tc.name, tb.name, tb.used)
			}
			if i := tb.zero(0); i >= 0 {
				t.Errorf("%s: %s[%d] is left after the rewind", tc.name, tb.name, i)
			}
		}
	}
}

// firstSet is the index of t's first entry at or past from, within its
// room, that is not zero, or -1.
func firstSet[T comparable](t []T, from int) int {
	var zero T
	t = t[:cap(t)]
	for i := from; i < len(t); i++ {
		if t[i] != zero {
			return i
		}
	}
	return -1
}

// firstSetList is firstSet for a table of lists, an entry set where it is
// not nil.
func firstSetList[T any](t [][]T, from int) int {
	t = t[:cap(t)]
	for i := from; i < len(t); i++ {
		if t[i] != nil {
			return i
		}
	}
	return -1
}

func firstSetDef(t []defEntry, from int) int {
	t = t[:cap(t)]
	for i := from; i < len(t); i++ {
		if t[i].k != 0 || t[i].v != nil {
			return i
		}
	}
	return -1
}

// Tables a block's number grows are made with room to grow in, so the
// bigger of a compile's blocks are not copied a block at a time.
func TestBlockTablesHaveRoom(t *testing.T) {
	var w Workspace
	f := &Func{ws: &w}
	w.init()
	got := f.refLists(blockRoom * 8)[:8]
	if cap(got) != blockRoom*8 {
		t.Errorf("capacity %d", cap(got))
	}
	for _, l := range got[:cap(got)] {
		if l != nil {
			t.Error("room that is not empty")
		}
	}
}

// A rewind clears the holder walks' lists as far as the largest walk since
// the last one wrote them: a walk of five cells, then one of a single
// cell, then a rewind leaves none of the five in the workspace, which
// outlives its compile in the process's pool. Cleared as far as the last
// walk listed, the first walk's cells -- and through them the compile's
// values -- had stayed until a walk as large overwrote them.
func TestRewindClearsHolderWalks(t *testing.T) {
	t.Parallel()
	var w Workspace
	w.init()
	c := newFactsCase(t, 1)
	c.f.ws = &w
	b := c.blocks[0]
	// cells[i] is a property cell of the object whose pointer word is in
	// cells[i+1]: each holds the one before.
	const n = 5
	cells := make([]*Value, n)
	for i := n - 1; i >= 0; i-- {
		h := c.f.newValue(b, OpConst, Tagged)
		if i+1 < n {
			h.Shadow = cells[i+1]
		}
		cells[i] = c.f.newValue(b, OpPropCell, Source, c.f.newValue(b, OpObjectOf, Ptr, h))
	}
	hs := newHolderSets(c.f, cells[:1], false, nil)
	if got := len(hs.Of(cells[0])); got != n-1 {
		t.Fatalf("the first cell has %d holders, want %d", got, n-1)
	}
	newHolderSets(c.f, cells[n-1:], false, nil)
	w.Rewind()
	sc := &w.scratch
	for i, v := range sc.holderVals[:cap(sc.holderVals)] {
		if v != nil {
			t.Errorf("holderVals[%d] is left after the rewind", i)
		}
	}
	for i, l := range sc.holderSets[:cap(sc.holderSets)] {
		for j, r := range l[:cap(l)] {
			if r != (HolderRef{}) {
				t.Errorf("holderSets[%d][%d] is left after the rewind", i, j)
			}
		}
	}
}

func TestDefTableReuseAcrossBuildsWithoutRewind(t *testing.T) {
	t.Parallel()
	var dt defTable
	v1 := &Value{ID: 1}
	v2 := &Value{ID: 2}
	dt.reset(nil, nil, 512)
	for slot := range 400 {
		dt.put(slot/8, slot%8, v1)
	}
	entries, spare := dt.entries, dt.spare

	// Second build without a workspace rewind clears only the smaller initial
	// prefix, then grows back across the previously written backing array.
	dt.reset(entries, spare, 32)
	const wantN = 600
	for i := range wantN {
		dt.put(100+i/8, i%8, v2)
	}
	if len(dt.entries) < 1024 {
		t.Fatalf("len(dt.entries) = %d, want >= 1024", len(dt.entries))
	}
	for slot := range 400 {
		if got := dt.get(slot/8, slot%8); got != nil {
			t.Fatalf("stale v1 entry returned for (%d, %d): %v", slot/8, slot%8, got)
		}
	}
	for i := range wantN {
		if got := dt.get(100+i/8, i%8); got != v2 {
			t.Fatalf("entry (%d, %d) = %v, want v2", 100+i/8, i%8, got)
		}
	}
}
