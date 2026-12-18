package regcomp

import (
	"runtime"
	"sync"
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// ASTGroup is the functions of one compile whose ASTs are let go of
// together (AgeASTs): those not called by the time the collector has run
// ASTAge times since the compile. A function called later parses its text
// again (Later). Each such function's lazy code keeps the group while it
// is not compiled, and the aging holds it weakly, so that a compile none
// of whose functions waits for its first call any more is not kept for
// the aging's sake.
type ASTGroup struct {
	laters []*bytecode.RegLater
}

// ASTAge is how many of the collector's cycles a function not called
// keeps its AST for: two, long enough that what a load calls at once --
// a server's first render, a program run as it is loaded -- is seldom
// parsed twice, and short enough that what it does not call is let go of
// before the load's ASTs reach their peak.
const ASTAge = 2

// astAging is the process's groups whose aging has started, by the cycle
// each started at, the oldest first, and the cycles the aging has seen.
var astAging struct {
	mu     sync.Mutex
	cycle  uint32
	groups []agingGroup
	start  sync.Once
}

type agingGroup struct {
	born  uint32
	group weak.Pointer[ASTGroup]
}

// AgeASTs starts the aging of g, a compile's group, once its compile is
// done: its functions not called by ASTAge cycles from now let go of their
// ASTs then.
func AgeASTs(g *ASTGroup) {
	if g == nil || len(g.laters) == 0 {
		return
	}
	astAging.start.Do(newAgingSentinel)
	astAging.mu.Lock()
	astAging.groups = append(astAging.groups, agingGroup{born: astAging.cycle, group: weak.Make(g)})
	astAging.mu.Unlock()
}

// agingSentinel is garbage as soon as it is made: its finalizer runs after
// the next collection, ages the groups and makes another.
type agingSentinel struct{ _ *int }

func newAgingSentinel() {
	runtime.SetFinalizer(&agingSentinel{}, func(*agingSentinel) {
		ageASTs()
		newAgingSentinel()
	})
}

// ageASTs counts a cycle, and lets go of the ASTs of the groups whose age
// it makes ASTAge.
func ageASTs() {
	astAging.mu.Lock()
	astAging.cycle++
	n := 0
	for n < len(astAging.groups) && dueAt(astAging.cycle, astAging.groups[n].born) {
		n++
	}
	due := make([]*ASTGroup, 0, n)
	for _, a := range astAging.groups[:n] {
		if g := a.group.Value(); g != nil {
			due = append(due, g)
		}
	}
	rest := copy(astAging.groups, astAging.groups[n:])
	clear(astAging.groups[rest:])
	astAging.groups = astAging.groups[:rest]
	astAging.mu.Unlock()
	for _, g := range due {
		g.dropASTs()
	}
}

// dueAt reports whether a group whose aging started at cycle born lets go
// of its ASTs at cycle, the count wrapping as it may.
func dueAt(cycle, born uint32) bool { return cycle-born >= ASTAge }

// dropASTs lets go of the ASTs of g's functions not compiled yet, and of
// g's hold on them.
func (g *ASTGroup) dropASTs() {
	for _, l := range g.laters {
		l.DropAST()
	}
	g.laters = nil
}
