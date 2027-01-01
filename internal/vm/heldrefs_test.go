package vm

import "fmt"

// Every entry that ends well in any test leaves the handles and what is held
// as it found them: a scope someone forgot to close keeps its values for
// good, and in a loop without end.
func init() {
	checkEntryExit = func(g *EntryGuard) {
		vals, atoms := g.r.heap.HandleMarks()
		if vals != g.prevHandleValMark || atoms != g.prevHandleAtomMark || len(g.r.held) != g.prevHeld {
			panic(fmt.Sprintf("an entry left %d values, %d atoms and %d lists held",
				vals-g.prevHandleValMark, atoms-g.prevHandleAtomMark, len(g.r.held)-g.prevHeld))
		}
	}
}
