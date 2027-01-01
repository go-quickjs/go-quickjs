package heap

import (
	"fmt"
	"runtime"
	"testing"
	"unsafe"
)

// scopeOfText is a scope that has a string that says i.
func scopeOfText(t *testing.T, h *Heap, i int) *Scope {
	t.Helper()
	s := new(Scope)
	s.Begin()
	keepText(t, h, s, i)
	return s
}

func keepText(t *testing.T, h *Heap, s *Scope, i int) Ref {
	t.Helper()
	ref, err := h.AllocFlatASCIIString(fmt.Sprint("value ", i))
	if err != nil {
		t.Fatal(err)
	}
	h.KeepInScope(s.Cell(), StringValue(ref))
	return ref
}

// TestScopesAreSeenOnce: a minor collection is given what the scopes have got since the last
// collection, with what lies in the same block, and nothing of those that have got nothing; a
// major one is given all. A scope that ends gives its blocks back, and a major collection the
// chunks of which none is used.
func TestScopesAreSeenOnce(t *testing.T) {
	t.Parallel()
	h, err := New(Config{MinorTrigger: 32 << 20, Checks: Checks{Poison: true, VerifyMinor: true, Remembered: 1}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	h.TraceRoots = func(*Visitor) {}
	const n = 10 * scopeChunk
	check := func(what string, minor, major int) {
		t.Helper()
		if got := h.MinorVisits(); got != minor {
			t.Errorf("%s: %d values are given to a minor collection, want %d", what, got, minor)
		}
		if got := h.MajorVisits(); got != major {
			t.Errorf("%s: %d values are given to a major collection, want %d", what, got, major)
		}
	}
	scopes := make([]*Scope, n)
	for i := range scopes {
		scopes[i] = scopeOfText(t, h, i)
	}
	check("given", n, n)
	h.CollectMinor()
	check("after a minor collection", 0, n)
	for i := range 2 * scopeEach {
		keepText(t, h, scopes[7], n+i)
	}
	check("one scope got more", 1+2*scopeEach, n+2*scopeEach)
	h.CollectMajor()
	check("after a major collection", 0, n+2*scopeEach)

	h.CloseScope(scopes[7].Cell())
	h.CloseScope(scopes[7].Cell())
	check("one has ended", 0, n-1)
	scopes[7] = scopeOfText(t, h, 7)
	check("another has its block", 1, n)
	h.CollectMinor()
	text := func(i int) {
		t.Helper()
		if got, want := h.CopyGo(scopes[i].last.vals[0].Ref()), fmt.Sprint("value ", i); got != want {
			t.Errorf("the scope %d has %q", i, got)
		}
	}
	for i := range scopes {
		text(i)
	}

	chunks := func() (has int) {
		for _, c := range h.scopes.chunks {
			if c != nil {
				has++
			}
		}
		return has
	}
	if got := chunks(); got != n/scopeChunk+1 && got != n/scopeChunk {
		t.Errorf("%d chunks for %d blocks", got, n)
	}
	const stays = n / 2
	for i, s := range scopes {
		if i != stays {
			h.CloseScope(s.Cell())
		}
	}
	h.CollectMajor()
	check("one is left", 0, 1)
	if got := chunks(); got > 2 {
		t.Errorf("%d chunks are left for one block", got)
	}
	text(stays)
	if got := h.ScopeBytes(); got != int64(unsafe.Sizeof(scopeBlock{})) {
		t.Errorf("the scopes take %d bytes", got)
	}
	for i := range scopes {
		if i != stays {
			scopes[i] = scopeOfText(t, h, i)
		}
	}
	h.CollectMinor()
	for i := range scopes {
		text(i)
	}
	if n := h.HostRootsLiveCount(); n != 0 {
		t.Errorf("%d slots of the host's values are in use, want none", n)
	}
}

// TestScopesTakeLittle pins what a scope and its blocks take.
func TestScopesTakeLittle(t *testing.T) {
	t.Parallel()
	if s := unsafe.Sizeof(scopeBlock{}); s != 64 {
		t.Errorf("a block takes %d bytes, want 64", s)
	}
	if s := unsafe.Sizeof(Scope{}); unsafe.Sizeof(uintptr(0)) == 8 && s != 40 {
		t.Errorf("a scope takes %d bytes, want 40", s)
	}
	if off := unsafe.Offsetof(Scope{}.cell); off != 0 {
		t.Errorf("the cell lies at %d", off)
	}
}

// TestThrownThatAScopeHas: an error of Go's whose value was released is counted as long as a
// scope has it, and no longer, whether its group is broken up or not; and the slots and cells
// beside it are left as they are.
func TestThrownThatAScopeHas(t *testing.T) {
	t.Parallel()
	for _, broken := range []bool{false, true} {
		g := newGroupedHost(t)
		table := &g.h.hostRoots
		const n = 300
		cells, scopes := cellList(n), []*Scope{}
		for i := range n {
			ref, err := g.h.AllocObject(1, 0)
			if err != nil {
				t.Fatal(err)
			}
			c := g.h.NewHostRoot(ObjectValue(ref))
			g.h.NoteThrown(c)
			cells = append(cells, c)
			if i%3 == 0 {
				for range 2 {
					s := new(Scope)
					s.Begin()
					if !s.Cell().Lend(c) {
						t.Fatal("the scope took no value")
					}
					scopes = append(scopes, s)
				}
			}
		}
		if broken {
			g.h.BreakGroups()
		}
		for i, c := range cells {
			if i%3 != 2 {
				g.h.ReleaseHostRoot(c)
			}
		}
		check := func(when string, want int) {
			t.Helper()
			if table.thrown != want || table.liveCount != want {
				t.Errorf("broken up %t, %s: %d errors are counted and %d values, want %d of each", broken, when, table.thrown, table.liveCount, want)
			}
		}
		check("released", 2*n/3)
		for i, s := range scopes {
			if i%2 == 0 {
				g.h.CloseScope(s.Cell())
			}
		}
		check("one scope of two ended", 2*n/3)
		for _, s := range scopes {
			g.h.CloseScope(s.Cell())
		}
		check("both ended", n/3)
		visited := 0
		g.h.VisitThrown(func(c *RootCell, v Value) {
			visited++
			if c.Released() {
				t.Errorf("broken up %t: one that was released is visited", broken)
			}
		})
		if visited != n/3 {
			t.Errorf("broken up %t: %d are visited, want %d", broken, visited, n/3)
		}
		g.h.Close()
		runtime.KeepAlive(cells)
	}
}
