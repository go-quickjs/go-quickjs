package heap

import (
	"errors"
	"fmt"
	"maps"
	"testing"
)

// TestNoCollectionMakesATable: where addresses have 32 bits, the tables of where objects
// begin have room for every block before there is one, and a major collection notes in the
// one that the last left: none is made within a collection, where Go would end the
// process if there is no piece for it. Where a table can grow no more the heap does not.
func TestNoCollectionMakesATable(t *testing.T) {
	t.Parallel()
	if is64Bit == 1 {
		t.Skip("a table is made for each mark where addresses have 64 bits")
	}
	refused, refuse, asked := errors.New("refused"), false, 0
	h, err := New(Config{Hooks: &ReserveHooks{RoomForGo: func(uint64) error {
		if asked++; refuse {
			return refused
		}
		return nil
	}}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	s := &h.goStack
	if !s.on {
		t.Skip("no stack is read here")
	}
	var roots []Ref
	h.TraceRoots = func(v *Visitor) {
		for _, r := range roots {
			v.VisitRef(r)
		}
	}
	fill := func(n int) error {
		for range n {
			ref, err := h.AllocValueArray(KindValueArray, 500)
			if err != nil {
				return err
			}
			roots = append(roots, ref)
		}
		return nil
	}
	collect := func(what string, run func()) {
		t.Helper()
		words, before, spare := h.cage.numBlocks()*blockStarts, s.starts, s.spare
		if len(before) < words || len(spare) < words {
			t.Fatalf("%s: the tables have %d and %d words before it, want %d", what, len(before), len(spare), words)
		}
		asked = 0
		run()
		if &s.starts[0] != &spare[0] || &s.spare[0] != &before[0] || asked != 0 {
			t.Errorf("%s: the tables have not changed places, or were asked for %d times", what, asked)
		}
	}
	for range 6 {
		if err := fill(2000); err != nil { // 8 MB
			t.Fatal(err)
		}
		collect("a major collection", h.CollectMajor)
		if err := fill(100); err != nil {
			t.Fatal(err)
		}
		collect("another", h.CollectMajor)
	}

	refuse = true
	starts, spare := len(s.starts), len(s.spare)
	if err := fill(20000); !errors.Is(err, ErrMemoryLimit) || h.Refusal() != refused {
		t.Fatalf("with no room for a longer table: %v, as the system said %v", err, h.Refusal())
	}
	if len(s.starts) != starts || len(s.spare) != spare {
		t.Errorf("a refusal leaves tables of %d and %d words, want those of %d and %d there were", len(s.starts), len(s.spare), starts, spare)
	}
	collect("one with no room for a longer table", h.CollectMajor)
	h.VerifyHeap()
	refuse = false
	if err := fill(20000); err != nil {
		t.Fatalf("with room again: %v", err)
	}
	collect("one with room again", h.CollectMajor)

	// All goes: the tables become shorter, and no block is past them.
	roots = nil
	refuse = true
	h.CollectAll()
	long := len(s.starts)
	refuse = false
	h.CollectAll()
	if words := h.cage.numBlocks() * blockStarts; len(s.starts) >= long || len(s.starts) < words || len(s.spare) < words {
		t.Errorf("an empty heap has tables of %d and %d words for blocks of %d, and had %d", len(s.starts), len(s.spare), words, long)
	}
	h.VerifyHeap()
}

// TestStepsAndStrokesHaveTheirOwnTable: a mark in steps notes in a table that is no other's
// until it ends, or is ended by a major collection at a stroke, with chunks mapped
// meanwhile and without: there are two at each step, neither made by it.
func TestStepsAndStrokesHaveTheirOwnTable(t *testing.T) {
	t.Parallel()
	if is64Bit == 1 {
		t.Skip("a table is made for each mark where addresses have 64 bits")
	}
	for _, grows := range []bool{false, true} {
		for _, stroke := range []bool{false, true} {
			t.Run(fmt.Sprintf("chunks are mapped %v, ended at a stroke %v", grows, stroke), func(t *testing.T) {
				t.Parallel()
				h, root := idleHeap(t)
				s, m := &h.goStack, &h.steps
				if !s.on {
					t.Skip("no stack is read here")
				}
				tables := func(when string) map[*uint64]bool {
					has, words := map[*uint64]bool{}, h.cage.numBlocks()*blockStarts
					for _, table := range [][]uint64{s.starts, s.spare, m.starts} {
						if len(table) == 0 {
							continue
						}
						if has[&table[0]] || len(table) < words {
							t.Fatalf("%s: a table of %d words is another's too: %v; want %d", when, len(table), has[&table[0]], words)
						}
						has[&table[0]] = true
					}
					if len(has) != 2 {
						t.Fatalf("%s: there are %d tables, want 2", when, len(has))
					}
					return has
				}
				before, open := tables("before"), 0
				for h.CollectIdle(0) {
					if open++; open > 10000 {
						t.Fatal("it does not end")
					}
					if after := tables("after a step"); !maps.Equal(before, after) {
						t.Fatalf("step %d made a table", open)
					}
					if grows && open < 40 {
						h.StoreElem(root, uint32(open), ObjectValue(stepsArray(t, h, KindValueArray, 8000)))
						for range 100 {
							stepsArray(t, h, KindValueArray, 800)
						}
						before = tables("after chunks were mapped")
					}
					if stroke && open == 3 {
						h.CollectMajor()
						if after := tables("after a stroke"); !maps.Equal(before, after) || h.MarkOpen() {
							t.Fatalf("the stroke made a table, or the mark is open: %v", h.MarkOpen())
						}
						break
					}
				}
				if open == 0 || len(m.starts) != 0 {
					t.Errorf("%d steps, and the mark has %d words of a table at the end", open, len(m.starts))
				}
				tables("at the end")
				h.CollectMajor()
				h.VerifyHeap()
			})
		}
	}
}
