package main

import (
	"fmt"
	"go/types"
	"sort"
)

// heldOff lists where a function of a package outside holds collections off --
// by an entry that is not audited (EnterEntry, false), or itself (EnterNoGC) --
// around what may run a script, by which it would collect. A script that runs there
// may be a program, whose garbage stays until the call has ended. Each is under the
// function's name, with the calls by which it does. noted are the lines whose noscript
// note is of a call that may run one (graph.quietBy).
func heldOff(p *pkgInfo, r rules) (offs map[string][]string, noted map[string]bool) {
	c, _, done := checked(p, r)
	defer done()
	l := map[string][]string{}
	for _, f := range c.fns {
		if !c.outside(f) {
			continue
		}
		for _, s := range f.calls {
			if !s.quiet {
				continue
			}
			s.quiet = false
			if s.collects() {
				l[f.name] = append(l[f.name], fmt.Sprintf("%s: %s: %s", p.at(s.expr.Pos()), types.ExprString(s.expr.Fun), s.reach()))
			}
			s.quiet = true
		}
	}
	for _, at := range l {
		sort.Strings(at)
	}
	return l, c.quietBy
}
