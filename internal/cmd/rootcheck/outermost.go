package main

import (
	"go/types"
	"maps"
	"sort"
)

// hostEntries are the functions by which the public API enters a runtime for the host.
// The outermost of these entries ends what a collection reads of the goroutine's stack.
var hostEntries = set("quickjs.Runtime.enterHost", "quickjs.Value.enterHost")

// entersNot are functions from which no entry of the host's begins that is the outermost,
// though they come to code of the host's, each with the reason.
var entersNot = map[string]string{
	"Runtime.releaseClosed": "the runtime is closed: the public API enters it no more",
	"Runtime.FailLeft$1":    "a test's, which panics with a text",
}

// overOutermost lists what is in variables alone over an entry of the host's that may be
// the outermost: over one of entries, or code of the host's, which may enter, where nobody
// has the runtime and no frame runs. A collection within such an entry does not read the
// variables of the functions that called it.
func overOutermost(p *pkgInfo, r rules, entries, framed map[string]bool) (out []unread) {
	r.words, r.open, r.taken = false, true, true
	r.sinks = entries
	cut := map[string]bool{}
	for n := range entersNot {
		cut[n] = true
	}
	maps.Copy(cut, r.cut)
	maps.Copy(cut, framed)
	r.cut = cut
	c, vars, done := checked(p, r)
	defer done()
	open := c.untaken(func(f *fn) bool { return c.outside(f) && !nativeSig(f.sig) })
	way := func(f *fn) string {
		s := f.name
		for ; open[f].from != f; s = f.name + " > " + s {
			f = open[f].from
		}
		return s
	}
	for f := range open {
		for v, x := range vars[f] {
			param := isParam(f, v)
			if _, ok := p.notes[p.at(v.Pos())]; ok {
				continue
			}
			own, far := c.kept(v.Type())
			if !own && !far || x.pinned || !param && (v.Pos() < f.body().Pos() || v.Pos() > f.body().End() || c.litAt(f, v.Pos()) != f) {
				continue
			}
			// What a caller passes in a word has no other keeper here: the caller may have
			// it nowhere else.
			if !(param && own) && c.safeVar(f, vars[f], v) {
				continue
			}
			if s := c.over(f, x, param); s != nil {
				out = append(out, unread{name: f.name + ": " + v.Name(), at: p.fset.Position(v.Pos()).String(),
					over: p.at(s.expr.Pos()) + ": " + s.reach(), way: way(f)})
			}
		}
		for _, g := range c.givenOver(f, vars[f]) {
			out = append(out, unread{name: f.name + ": result " + types.ExprString(g.e), at: p.fset.Position(g.e.Pos()).String(),
				over: p.at(g.s.expr.Pos()) + ": " + g.s.reach(), way: way(f)})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].at < out[j].at })
	return out
}
