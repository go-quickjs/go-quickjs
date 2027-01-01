package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"sort"
)

// A keeping is one of the two lists in which a runtime has what Go code has the collector
// keep: who puts something there, and who opens a scope of it.
type keeping struct {
	what  string
	sinks map[string]bool
	opens map[string]bool
}

// scopeRules are the keepings of a package, what closes a scope of theirs, the functions
// that run what they are given in a scope of their own, and what it says of single calls.
type scopeRules struct {
	keeps []keeping
	ends  map[string]bool
	jobs  map[string]bool
	// reasons are calls, each by its function and what it calls, that leave nothing kept
	// though the graph has it that they may.
	reasons map[string]scopeReason
	// always are the functions whose calls of a function they were given are in a scope,
	// whatever that is known to be.
	always map[string]bool
	// unasked are functions which nothing in the builds calls, each with who does.
	unasked map[string]string
}

// A scopeReason is why a call leaves nothing kept. to is the one function for which the
// graph has it that it may, which it does not come to, and "" where it is not known to the
// graph what is called. line is what makes it true, a file of the module and what stands in
// it, and plain says that it is needed without the WebAssembly engine alone.
type scopeReason struct {
	to, why, line string
	plain         bool
}

const nativeEnterLine = "internal/vm/native_run_new_apply.go: func nativeEnter(code uintptr, ctx unsafe.Pointer)"

// vmScopeRules are package vm's: the handles, and what is held (heldRefs). A scope of the
// second is one of the first as well.
func vmScopeRules() scopeRules {
	return scopeRules{
		keeps: []keeping{
			{"pins", set("heap.Heap.PinValue", "heap.Heap.PinRef", "heap.Heap.PinRecord", "heap.Heap.PinAtom", "heap.Heap.PinAtoms"), set("openHeld", "OpenHeld", "OpenHandleScope")},
			{"holds", set("Runtime.newHeld"), set("openHeld", "OpenHeld")},
		},
		// Where a runtime is closed there is nothing left that keeps anything.
		ends: set("closeHeld", "CloseHeld", "CloseHandleScope", "ReleaseClosed"),
		jobs: set("EnqueueJob"),
		reasons: map[string]scopeReason{
			// Native code calls Go by the functions that assembly calls, which are asked
			// themselves, and comes back for all else.
			"Runtime.nativeDrive: nativeEnter":       {why: "native code", line: nativeEnterLine},
			"Runtime.nativeCallbackRun: nativeEnter": {why: "native code", line: nativeEnterLine},
			"Runtime.nativeLoopTyped: nativeEnter":   {why: "native code", line: nativeEnterLine},
			// Without the WebAssembly engine nothing gives these a function or a type; the
			// build that has it is asked what they come to.
			"init$2$3: compile": {why: "the WebAssembly engine's", plain: true,
				line: "wasm/wasmjs/wasmjs.go: vm.HostSetModuleCompiler(r, func(name, source string) (*vm.Module, bool, error) {"},
			"Runtime.initArrayBufferBuiltins$7: b.host.resize": {why: "the WebAssembly engine's", plain: true,
				line: "wasm/wasmjs/memory.go: vm.HostArrayBuffer(a.rt, mem.Bytes(), mem, true, maxBytes, func(n int) error {"},
			"Runtime.initSharedArrayBufferBuiltins$5: h.grow": {why: "the WebAssembly engine's", plain: true,
				line: "wasm/wasmjs/memory.go: vm.HostSharedMemory(mem.Span(), int(mem.Size()), mem, maxBytes, func(r *vm.Runtime, n int) error {"},
			"init$8: c.ModuleSourceClassName": {why: "the WebAssembly engine's", plain: true,
				line: "wasm/wasmjs/module.go: func (md *moduleData) ModuleSourceClassName() string { return "},
			"sorter.lessThan: s.less": {why: "the tests', by stableSort",
				line: "internal/vm/sort.go: return (&sorter{less: less}).run(vals)"},
			// The graph takes a function for any of its type that is made a value.
			"quickjs.Runtime.OnImportMeta$1: fn": {to: "inspector.Target.hookConsole$1", why: "the host's hook: that one is given to the console",
				line: "inspector/console.go: wrap.(quickjs.Value).Call(console, report)"},
			"temporalAddOrSubtract$1: result": {to: "quickjs.init$6", why: "it makes an object of Temporal's: that one is hostaccess.Pinned",
				line: "quickjs.go: hostaccess.Pinned = func(v any) vm.Value {"},
		},
		always: set("hostFunc$1"),
		unasked: map[string]string{
			"stableSort": "the tests, which hold sorter to the library's sort by it",
		},
	}
}

// scopes are the parts of a function's text in which a scope of its own is open, one that a
// function of opens gave: from there to where it is closed in the same block, or to that
// block's end where that is deferred. Where a block within it closes it and leaves, the
// rest of that block is in none; where one closes it and goes on, nothing behind is. left
// has the ways out of the function on which a scope is open still.
func (g *graph) scopes(b *ast.BlockStmt, opens, ends map[string]bool) (l stretches, left []ast.Node) {
	named := func(n ast.Node, names map[string]bool) *ast.CallExpr {
		c, ok := n.(*ast.CallExpr)
		if !ok {
			return nil
		}
		if o := g.object(c.Fun); o == nil || !names[o.Name()] {
			return nil
		}
		return c
	}
	type scope struct {
		from token.Pos
		in   ast.Node     // the block
		v    types.Object // what has it, nil where the close that is deferred has it alone
	}
	type closing struct {
		at       *ast.CallExpr
		in       ast.Node
		deferred bool
	}
	var open []scope
	var closings []closing
	var returns []*ast.ReturnStmt
	var over []ast.Node
	block := func() ast.Node {
		for i := len(over) - 1; i >= 0; i-- {
			switch over[i].(type) {
			case *ast.BlockStmt, *ast.CaseClause, *ast.CommClause:
				return over[i]
			}
		}
		return b
	}
	ast.Inspect(b, func(n ast.Node) bool {
		if n == nil {
			over = over[:len(over)-1]
			return true
		}
		switch x := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			returns = append(returns, x)
		case *ast.DeferStmt:
			if c := named(x.Call, ends); c != nil {
				closings = append(closings, closing{c, block(), true})
				for _, a := range c.Args {
					if named(a, opens) != nil {
						open = append(open, scope{x.End(), block(), nil})
					}
				}
			}
			return false
		case *ast.AssignStmt:
			if len(x.Lhs) == 1 && named(x.Rhs[0], opens) != nil {
				if id, ok := x.Lhs[0].(*ast.Ident); ok {
					v := g.info.Defs[id]
					if v == nil {
						v = g.info.Uses[id]
					}
					open = append(open, scope{x.End(), block(), v})
				}
			}
		case *ast.CallExpr:
			if c := named(x, ends); c != nil {
				closings = append(closings, closing{c, block(), false})
			}
		}
		over = append(over, n)
		return true
	})
	for _, s := range open {
		if s.v == nil {
			l = append(l, stretch{s.from, s.in.End()})
			continue
		}
		to, always := s.in.End(), false
		var outs stretches
		for _, c := range closings {
			if c.at.Pos() < s.from || c.at.Pos() >= to || len(c.at.Args) != 0 && !slices.ContainsFunc(c.at.Args, func(a ast.Expr) bool { return g.object(a) == s.v }) {
				continue
			}
			switch {
			case c.deferred && c.in == s.in:
				to, always = s.in.End(), true
			case c.in != s.in && leaves(c.in):
				outs = append(outs, stretch{c.at.Pos(), c.in.End()})
			default:
				to = c.at.Pos()
			}
			if always {
				break
			}
		}
		from := s.from
		for _, o := range outs {
			if o.from >= from && o.from < to {
				l, from = append(l, stretch{from, o.from}), o.to
			}
		}
		l = append(l, stretch{from, to})
		if always {
			continue
		}
		for _, r := range returns {
			if s.from < r.Pos() && r.Pos() < to && !outs.has(r) {
				left = append(left, r)
			}
		}
	}
	return l, left
}

// leaves reports whether a block's last statement goes out of it, and not on behind it.
func leaves(n ast.Node) bool {
	var l []ast.Stmt
	switch n := n.(type) {
	case *ast.BlockStmt:
		l = n.List
	case *ast.CaseClause:
		l = n.Body
	case *ast.CommClause:
		l = n.Body
	}
	if len(l) == 0 {
		return false
	}
	switch x := l[len(l)-1].(type) {
	case *ast.ReturnStmt, *ast.BranchStmt:
		return true
	case *ast.ExprStmt:
		c, ok := x.X.(*ast.CallExpr)
		if !ok {
			return false
		}
		id, ok := c.Fun.(*ast.Ident)
		return ok && id.Name == "panic"
	}
	return false
}

// A leaver is a function that may leave something kept as it returns, by which call.
type leaver struct {
	f    *fn
	what string
	at   token.Pos
	way  string
}

func (l leaver) String(p *pkgInfo) string {
	return fmt.Sprintf("%s: %s %s in no scope of its own: %s", p.fset.Position(l.at), l.f.name, l.what, l.way)
}

// checkScopes lists the functions that may leave something kept as they return, where
// nobody that calls them closes a scope: the built-ins (nativeSig), whoever calls one; what
// the host calls; and what nothing in Go calls, which native code or the runtime's table
// does. Each of these is asked itself, so that a call of a built-in leads to nothing kept
// by what is asked of it. used has the reasons that were needed.
//
// A call of which it is not known what it calls is one that may keep something, unless
// reasons has it. Code of the host's that a built-in calls with its own arguments may as
// well. Of other code of the host's it is known that it does not: it comes to the lists by
// what a host can call alone.
func checkScopes(p *pkgInfo, r scopeRules) (out []leaver, used map[string]bool) {
	used = map[string]bool{}
	for _, k := range r.keeps {
		g := newGraph(p)
		asked := map[*fn]bool{}
		cut := map[string]bool{hostsCode: true}
		of := map[*ast.BlockStmt]*fn{}
		for _, t := range g.takings {
			asked[t.f] = asked[t.f] || nativeSig(t.sig)
		}
		for _, f := range g.fns {
			asked[f] = asked[f] || f.sig != nil && nativeSig(f.sig)
			if asked[f] {
				cut[f.name] = true
			}
			if b := f.body(); b != nil {
				of[b] = f
			}
		}
		for _, file := range g.files {
			ast.Inspect(file, func(n ast.Node) bool {
				if c, ok := n.(*ast.CallExpr); ok {
					if o := g.object(c.Fun); o != nil && r.jobs[o.Name()] {
						for _, a := range c.Args {
							if l, ok := a.(*ast.FuncLit); ok {
								cut[g.byLit[l].name] = true
							}
						}
					}
				}
				return true
			})
		}
		reason := func(c *callSite, to string) string {
			n := c.in.name + ": " + types.ExprString(c.expr.Fun)
			if why, ok := r.reasons[n]; !ok || why.to != to {
				return ""
			}
			return n
		}
		g.within = func(b *ast.BlockStmt) stretches {
			l, left := g.scopes(b, k.opens, r.ends)
			for _, n := range left {
				out = append(out, leaver{of[b], k.what, n.Pos(), "it returns here with its scope open"})
			}
			return l
		}
		lost := map[token.Pos]bool{}
		g.mayHold = func(c *callSite) bool {
			if len(lost) == 0 {
				lost[token.NoPos] = true
				for _, l := range g.lost {
					lost[l.pos] = true
				}
			}
			may := lost[c.expr.Pos()] || asked[c.in] && !c.own
			if n := reason(c, ""); may && !c.quiet && n != "" {
				used[n] = true
				return false
			}
			return may
		}
		g.reasoned = func(c *callSite, to *fn) bool {
			n := reason(c, to.name)
			if n != "" {
				used[n] = true
			}
			return n != ""
		}
		g.link(k.sinks, cut)
		called := map[*fn]bool{}
		for _, f := range g.fns {
			for _, c := range f.calls {
				for _, t := range c.to {
					called[t] = true
				}
			}
		}
		hosts := (&checker{graph: g}).hostHas()
		for _, f := range g.fns {
			switch {
			case asked[f], r.always[f.name]:
			case f.decl == nil || f.sig == nil:
				continue
			case g.outside(f):
				// What the host is not given to call is called by what has a value of it:
				// a built-in that the host made, which has a scope.
				if !f.decl.Name.IsExported() || !hosts(f) {
					continue
				}
			case called[f] || f.decl.Name.IsExported() && len(g.pkgs) > 1:
				continue // by who calls it, one of the packages around for an exported one
			case r.unasked[f.name] != "":
				if f.mayCollect() {
					used[f.name] = true
				}
				continue
			}
			for _, c := range f.calls {
				if c.quiet {
					continue
				}
				way := c.sink
				for _, t := range c.to {
					if way == "" && t.why != "" && !g.reasoned(c, t) {
						way = path(t)
					}
				}
				if v, ok := g.object(c.expr.Fun).(*types.Var); way == "" && ok && r.always[f.name] {
					way = v.Name() + ", which is always called in a scope"
				}
				if way != "" {
					out = append(out, leaver{f, k.what, c.expr.Pos(), way})
					break
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := p.fset.Position(out[i].at), p.fset.Position(out[j].at)
		if a.Filename != b.Filename {
			return a.Filename < b.Filename
		}
		return a.Offset < b.Offset || a.Offset == b.Offset && out[i].what > out[j].what
	})
	return out, used
}
