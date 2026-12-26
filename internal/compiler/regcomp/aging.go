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
// again (Later). What else those functions keep until their first calls is
// frozen from then on (freeze.go). Each such function's body keeps the group
// until it is compiled or frozen, and the aging holds it weakly, so that a
// compile none of whose functions waits for its first call any more is not
// kept for the aging's sake.
type ASTGroup struct {
	// fns are the functions, each before the one that makes it.
	fns []*bytecode.Function
	// Whole says none is to be frozen: evaluated code, whose names and
	// strings its evaluator may still have to copy out of its source, and
	// which is seldom large.
	Whole bool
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
	// sentinel is the aging's garbage of the next collection. It reads nil
	// from the collection until the aging it begins has queued its groups
	// to be frozen and has made another (AwaitFreezing).
	sentinel weak.Pointer[agingSentinel]
}

type agingGroup struct {
	born  uint32
	group weak.Pointer[ASTGroup]
}

// AgeASTs starts the aging of g, a compile's group, once its compile is
// done: its functions not called by ASTAge cycles from now let go of their
// ASTs then.
func AgeASTs(g *ASTGroup) {
	if g == nil || len(g.fns) == 0 {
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
	s := &agingSentinel{}
	runtime.SetFinalizer(s, func(*agingSentinel) {
		ageASTs()
		newAgingSentinel()
	})
	astAging.mu.Lock()
	astAging.sentinel = weak.Make(s)
	astAging.mu.Unlock()
}

// ageASTs counts a cycle, and lets go of the ASTs of the groups whose age it
// makes ASTAge, which it then queues to be frozen.
func ageASTs() {
	astAging.mu.Lock()
	astAging.cycle++
	n := 0
	for n < len(astAging.groups) && dueAt(astAging.cycle, astAging.groups[n].born) {
		n++
	}
	due := append([]agingGroup(nil), astAging.groups[:n]...)
	rest := copy(astAging.groups, astAging.groups[n:])
	clear(astAging.groups[rest:])
	astAging.groups = astAging.groups[:rest]
	astAging.mu.Unlock()
	var freeze []weak.Pointer[ASTGroup]
	for _, a := range due {
		if g := a.group.Value(); g != nil {
			g.dropASTs()
			if !g.Whole {
				freeze = append(freeze, a.group)
			}
		}
	}
	freezes.add(freeze)
}

// dueAt reports whether a group whose aging started at cycle born lets go
// of its ASTs at cycle, the count wrapping as it may.
func dueAt(cycle, born uint32) bool { return cycle-born >= ASTAge }

// dropASTs lets go of the ASTs of g's functions not compiled yet.
func (g *ASTGroup) dropASTs() {
	for _, f := range g.fns {
		f.Reg.DropAST()
	}
}
