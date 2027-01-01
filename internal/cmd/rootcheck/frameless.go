package main

import (
	"fmt"
	"go/ast"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// framedCalls gives the functions that make a frame before a collection may come in them,
// and come to none once it is gone, as the package's testdata/framed.txt has them. Its own
// tests hold that list to be true of each collection they come to.
func framedCalls(p *pkgInfo) (map[string]bool, error) {
	b, err := os.ReadFile(filepath.Join(p.dir, "testdata", "framed.txt"))
	return set(strings.Fields(string(b))...), err
}

// keptUnread are the variables that overUnread finds, each with what keeps what is in it.
var keptUnread = map[string]string{
	"Runtime.runJob: j":                    "jobNow has the job while it runs",
	"Runtime.runJobIn: j":                  "jobNow has the job while it runs",
	"Runtime.deliverAsyncFetchResult: res": "a loader's answer: text, or its error, of no script's value",
	"Runtime.jitUnlisted$8: x":             "it is given functions of the JIT's own, which collect nothing",
	"quickjs.Runtime.evalModule: done":     "the promise of a module's evaluation, which the module has (topLevel), and the runtime has every module",
}

// overUnread lists what is in variables alone over a collection that does not read the
// goroutine's stack: one that comes where no frame runs, no entry lies within another and
// nobody else uses the runtime (Heap.InFrame). A function is asked where it may run so:
// one by which the host enters, and what it calls with no frame made. An entry that holds
// collections off is asked as well: what is found of it is what would have to be
// rooted for it to let them run.
func overUnread(p *pkgInfo, r rules, framed map[string]bool) (out []unread) {
	r.words, r.open = false, true
	r.sinks = set("Runtime.safepointGC", "Runtime.PollGoGC", "Runtime.GC", "heap.Heap.Safepoint", "heap.Heap.SafepointAfter", "heap.Heap.CollectMajor", "heap.Heap.CollectMinor")
	r.cut = maps.Clone(r.cut)
	maps.Copy(r.cut, framed)
	// What the host's code does with the runtime it does by an entry within this one.
	r.cut[hostsCode] = true
	enters := map[string]bool{}
	for _, file := range p.files {
		for _, d := range file.Decls {
			d, ok := d.(*ast.FuncDecl)
			if !ok || d.Body == nil {
				continue
			}
			ast.Inspect(d.Body, func(n ast.Node) bool {
				if n, ok := n.(*ast.DeferStmt); ok {
					// Between BeginUse and EndUse every collection reads the stack.
					if e, ok := unparen(n.Call.Fun).(*ast.SelectorExpr); ok && e.Sel.Name == "EndUse" {
						r.cut[p.name(p.info.Defs[d.Name], recvName(d)+d.Name.Name)] = true
					}
				}
				if x, ok := n.(*ast.CallExpr); ok {
					if e, ok := unparen(x.Fun).(*ast.SelectorExpr); ok && isEntry(e.Sel.Name) {
						n := p.name(p.info.Defs[d.Name], recvName(d)+d.Name.Name)
						enters[n], r.cut[n] = true, true
					}
				}
				return true
			})
		}
	}
	c, vars, done := checked(p, r)
	defer done()
	from := map[*fn]*fn{}
	var q []*fn
	for _, f := range c.fns {
		if enters[f.name] {
			from[f] = f
			q = append(q, f)
		}
	}
	for len(q) > 0 {
		f := q[0]
		q = q[1:]
		for _, s := range f.calls {
			if s.quiet {
				continue
			}
			for _, t := range s.to {
				if from[t] == nil && !r.cut[t.name] {
					from[t] = f
					q = append(q, t)
				}
			}
		}
	}
	for f := range from {
		if f.body() == nil {
			continue
		}
		for v, x := range vars[f] {
			param := isParam(f, v)
			own, far := c.kept(v.Type())
			if !own && !far || x.pinned || !param && (v.Pos() < f.body().Pos() || v.Pos() > f.body().End() || c.litAt(f, v.Pos()) != f) {
				continue
			}
			if c.safeVar(f, vars[f], v) {
				continue
			}
			if s := c.over(f, x, param); s != nil {
				way := f.name
				for g := f; from[g] != g; {
					g = from[g]
					way = g.name + " > " + way
				}
				out = append(out, unread{name: f.name + ": " + v.Name(), at: p.fset.Position(v.Pos()).String(),
					over: p.at(s.expr.Pos()) + ": " + s.reach(), way: way})
			}
		}
		for _, g := range c.givenOver(f, vars[f]) {
			out = append(out, unread{name: f.name + ": result " + types.ExprString(g.e), at: p.fset.Position(g.e.Pos()).String(),
				over: p.at(g.s.expr.Pos()) + ": " + g.s.reach(), way: f.name})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].at < out[j].at })
	return out
}

// An unread is a variable that overUnread finds, over which call, and by which calls the
// host comes to its function.
type unread struct{ name, at, over, way string }

func (u unread) String() string {
	return fmt.Sprintf("%s: %s is held over %s, where no stack is read (%s)", u.at, u.name, u.over, u.way)
}
