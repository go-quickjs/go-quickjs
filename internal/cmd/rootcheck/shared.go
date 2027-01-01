package main

import (
	"fmt"
	"go/ast"
	"go/types"
	"sync"
)

// known is what is worked out of a package that is read, for whatever asks: most rules ask for
// the same call graph, and most of these for the same variables.
type known struct {
	sync.Mutex
	parents map[ast.Node]ast.Node
	of      map[string]*knownBy // by the rules
}

// knownBy is the part that depends on the rules, but for rules.words, which says what of it is
// listed. Who has it has it alone, until it is let go of: what is asked of a graph or of a
// checker is kept in it for the next.
type knownBy struct {
	sync.Mutex
	g    *graph
	c    *checker
	vars map[*fn]map[*types.Var]*variable
}

func (p *pkgInfo) by(r rules) *knownBy {
	r.words = false
	key := fmt.Sprint(r) // its maps in the order of their keys
	p.known.Lock()
	defer p.known.Unlock()
	k := p.known.of[key]
	if k == nil {
		if k = new(knownBy); p.known.of == nil {
			p.known.of = map[string]*knownBy{}
		}
		p.known.of[key] = k
	}
	return k
}

// linked is p's call graph, with what may collect by r's sinks and cuts. Nobody else has it
// until done is called.
func linked(p *pkgInfo, r rules) (g *graph, done func()) {
	k := p.by(r)
	k.Lock()
	k.link(p, r)
	return k.g, k.Unlock
}

func (k *knownBy) link(p *pkgInfo, r rules) {
	if k.g == nil {
		k.g = newGraph(p)
		k.g.open = r.open
		if r.taken {
			k.g.within = k.g.runtimeTaken
		}
		k.g.link(r.sinks, r.cut)
	}
}

// checked is linked with the checker of r and what each function does with its variables.
func checked(p *pkgInfo, r rules) (c *checker, vars map[*fn]map[*types.Var]*variable, done func()) {
	k := p.by(r)
	k.Lock()
	if k.link(p, r); k.c == nil {
		k.c, k.vars = newChecker(k.g, r)
	}
	k.c.rules = r
	return k.c, k.vars, k.Unlock
}

// parentsOf has of each node of p's files the one that it is in.
func parentsOf(p *pkgInfo) map[ast.Node]ast.Node {
	p.known.Lock()
	defer p.known.Unlock()
	if p.known.parents != nil {
		return p.known.parents
	}
	parents := map[ast.Node]ast.Node{}
	for _, f := range p.files {
		var stack []ast.Node
		ast.Inspect(f, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			if len(stack) > 0 {
				parents[n] = stack[len(stack)-1]
			}
			stack = append(stack, n)
			return true
		})
	}
	p.known.parents = parents
	return parents
}
