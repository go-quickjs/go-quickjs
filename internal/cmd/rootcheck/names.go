package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// The rule of names (docs/engine-heap-design.md, "What the JIT keeps"): code, what a
// function learned, a pool, a site's cache and call feedback name objects, layouts,
// closures and templates that a collection may free. A minor collection looks at
// those that are listed, and the last step of a mark in steps passes by what a look
// ahead has found clean, so that whoever writes a name into any of these tells the
// collector, in the same function and with nothing that may collect between the two
// (vmRules' sinks, as for the payloads' barriers). One that did not had a freed
// built-in named by what a function had learned.
//
// The rule goes by the types and sees each assignment, append and copy to a field
// that can hold a name. It does not see
//   - a write through a pointer to a plain value or word (*p = v), which has no field;
//   - whether what is told is what was written to, and not another of its kind;
//   - a name left in what died together with the object it names: it was written, and
//     told of, while both lived, and no sweep of the holder comes after. A template so
//     kept a dead function (someFn). A record clears such a field as it dies
//     (templateRecord's KillRecord), and a checked heap panics where a dead template is
//     given a record again (checkRevived);
//   - what native code writes. Of that, what goes into a pool is listed here with how
//     it is told, by the functions that emit it (nativePools, held by
//     TestNativeCodesPools): a routine or a lowering that gives an object back goes
//     there. The rest of its stores go to the interpreter's frames, to tables of the
//     runtime's that each collection goes through, and to a call's cache, which it
//     writes only where the template is listed (regCallsYoung).

// nameHolders are the types of what the JIT keeps.
var nameHolders = set("jitEntry", "jitLearned", "jitRegEntry", "jitParked", "ObjectPool", "jitPoolSource", "propCache", "propPoly", "propSeen", "jitPolySite",
	"jitInline", "jitTarget", "jitLiteral", "jitMadePool", "jitGenStep", "jitStepResult", "jitGenResult", "jitGenMake", "jitCreate", "jitViaLeaf",
	"jitDeepRead", "jitDeepAdd", "jitDeepSeen", "jitAccessorCase", "jitAccessorFn", "jitMissed", "jitCallFeed", "jitCallTarget", "regCallCache", "regCallSeen", "ctorFast", "jitWeakObj", "jitWeakClosure")

// nameNumbers are their fields that name something by a plain number or address.
var nameNumbers = set("ObjectPool.Refs", "ObjectPool.ProtoRef", "ObjectPool.Objects", "ObjectPool.Source", "propCache.shapeID", "propCache.ownShapeID")

// nameElse are the types with names in them that these lead to and that are not for
// the rule, each with the reason.
var nameElse = map[string]string{
	"jitFeedback":  "a compile's own, which every collection visits (regBuilds, or its job's list) until the code is installed, whose list then tells of it",
	"jitRegJob":    "a compile's, in regJobs, which every collection visits",
	"jitYoung":     "the lists themselves",
	"jitCmpCache":  "a collection goes through all of them (sweepJITCmps)",
	"megaSite":     "the turn's tables, which a collection lets go of whole (megaOwnsAway)",
	"jitState":     "whose fields are looked at one by one (nameState)",
	"jitSiteKey":   "a name's number that keeps nothing, and is asked before each use whether it stands for its text still (nameAsked)",
	"jitPruneMark": "the lists of the last prune, compared by their address in Go",
	"regCode":      "a function's program, its template's own",
}

// nameAsked are the fields that hold a name's number and keep nothing, each with the
// functions that may read it: those that ask whether it still stands for its text.
// Another that read it would take another name's number for it (namesUnasked).
var nameAsked = map[string]map[string]bool{
	"jitSiteKey.atom": set("Runtime.siteKey", "Runtime.jitKeyedAccessorSeen"),
}

// namesUnasked lists the reads and writes of the fields of asked in other functions
// than theirs, and the functions that it has in vain.
func namesUnasked(p *pkgInfo, asked map[string]map[string]bool) (l []string) {
	fields, found := map[types.Object]string{}, map[string]bool{}
	for name := range asked {
		t, field, _ := strings.Cut(name, ".")
		if o := p.pkg.Scope().Lookup(t); o != nil {
			if s, ok := o.Type().Underlying().(*types.Struct); ok {
				for v := range s.Fields() {
					if v.Name() == field {
						fields[v] = name
					}
				}
			}
		}
	}
	for _, file := range p.files {
		for _, d := range file.Decls {
			in := ""
			if fd, ok := d.(*ast.FuncDecl); ok {
				in = funcName(p.info.Defs[fd.Name].(*types.Func), p.pkg)
			}
			ast.Inspect(d, func(n ast.Node) bool {
				x, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				name := fields[p.info.Uses[x.Sel]]
				if name == "" {
					return true
				}
				if found[name+" in "+in] = true; !asked[name][in] {
					l = append(l, fmt.Sprintf("%s: %s, a name's number that keeps nothing, is used in %q", p.at(x.Pos()), name, in))
				}
				return true
			})
		}
	}
	for _, name := range fields { // those of a type that the build has
		for in := range asked[name] {
			if !found[name+" in "+in] {
				l = append(l, fmt.Sprintf("nameAsked has %s for %s, which is not used there", in, name))
			}
		}
	}
	sort.Strings(l)
	return l
}

// nameState are the fields of jitState that hold a name and that no collection reads,
// each with the reason.
var nameState = map[string]string{
	"regGoOn":       "a frame, which the frames' own walk visits",
	"regPaused":     "a frame, which the frames' own walk visits",
	"regLeftStart":  "a frame, which the frames' own walk visits",
	"regNestFrames": "frames, which the frames' own walk visits",
	"regLazyFrames": "frames, which the frames' own walk visits",
	"hintsTaken":    "closures compared by their address in Go, while the compiles run that keep them",
	"blPending":     "the codes that wait, compared by their address in Go",
	"blVictimBuf":   "cleared as the look that fills it ends",
	"keptFound":     "room for a walk, of which nothing is read past its end",
	"fbScratch":     "room for a compile, cleared as it ends",
	"unwindPool":    "cleared as they are given back; those in use are in unwinds",
	"unwindNC":      "the native context, which the interpreter's state has",
	"drivesFree":    "cleared as they are given back",
	"cellsSlabs":    "kept for Go's collector alone: a level or a pool names what of them is in use",
	"charCodeAtKey": "a built-in's name, never freed (TestJITCharCodeAtKeyStays)",
	"linkThrow":     "taken by the exit that follows, with no collection between",
	"levelErr":      "ErrClosed, or nothing",
	"inStaged":      "nothing is in it but while a call's frames end, which collects nothing",
}

func vmNameRules() barrierRules {
	const (
		whole  = "every collection goes through all of them (sweepJITCmps)"
		theirs = "it makes a list for its caller, whose store of it the rule sees"
		away   = "it only takes away, and names nothing new"
		listed = "the site has a cache only where the template was listed as it was looked up, ahead of every write, and nothing is run between"
	)
	return barrierRules{
		rules:  vmRules(),
		things: set("shape", "closure", "closureCode", "jitTemplate", "protoCell", "jitWeakObj", "jitWeakClosure", "ObjectPool", "Realm"),
		tellers: set("jitLearned.took", "jitYoung.entry", "jitYoung.pool", "jitState.filled", "jitState.unparkedNow", "jitState.lookAgain",
			"jitPolySiteAt", "Runtime.cacheTook", "Runtime.cacheListed", "Runtime.cacheMoved", "Runtime.regCallsHold", "Runtime.callsListed"),
		lists: set("jitState.fill"),
		keeps: set("slices.Clone", "slices.Clip", "slices.Delete", "slices.DeleteFunc", "jitLearnedLive", "jitInlinedLive"),
		// A pool made where the JIT keeps nothing yet is in no list of its; a
		// template on the list is told of already; and where regCtorThis is given no
		// template, the cache is its caller's own.
		certain:  set("r.jit != nil", "!regCallsYoung", "Runtime.regCtorThis: at != nil"),
		barriers: map[string]bool{},
		roots:    set("Runtime", "jitState"),
		makers:   map[string]bool{},
		writers: set("jitCallFeed.addTarget", "jitNoteSeen", "propCache.refill", "propCache.refillKeyed", "propCache.setSeen", "regCacheCallee", "Runtime.regCallThrough", "Runtime.cacheNativeCtorPlan",
			"Runtime.jitSampleArrays", "regCallSiteNative",
			"Runtime.jitAddAccessorCase", "jitAddReadCase", "jitAddDeepRead", "Runtime.jitAddDeepReadOf", "Runtime.jitFillCache", "Runtime.jitFillKeyed"),
		blanks: set("Undefined", "Null", "noShape", "dictShape"),
		except: map[string]string{
			"Runtime.jitRegSubmit, jitEntry: osrJob":              "the job is in regJobs, which every collection visits",
			"jitLearnedByCode, jitInline: cb":                     theirs,
			"jitLearnedByCode, jitInline: cbObj":                  theirs,
			"jitLearnedByCode, jitInline: cl":                     theirs,
			"jitLearnedByCode, jitInline: obj":                    theirs,
			"jitLearnedByCode, jitInline: tmpl":                   theirs,
			"jitLearnedByCodeAll, jitInline: cl":                  theirs,
			"jitLearnedByCodeAll, jitInline: obj":                 theirs,
			"jitLearnedByCodeAll, jitInline: tmpl":                theirs,
			"Runtime.jitCmpLearn, jitRegEntry: cmps":              whole,
			"Runtime.jitCmpFill, propCache: shape":                whole,
			"jitParked.pool, jitParked: pools":                    "the code being parked is listed as that ends, and the last step goes over everything then (regParkEntry)",
			"jitCopyCaches, propPoly: seen":                       "a compile's copy, nobody's but its snapshot's",
			"jitCopyCaches, propCache: poly":                      "a compile's copy, nobody's but its snapshot's",
			"propCache.jitNotePrimWrite, by the call":             "it marks that a primitive's property was written, and names nothing",
			"Runtime.polyReread, propCache: shape":                away,
			"cacheSweep.prop, propPoly: entries":                  away,
			"cacheSweep.prop, propCache: shape":                   away,
			"cacheSweep.prop, propCache: poly":                    away,
			"Runtime.megaOwnBack, propPoly: mega":                 "the table is the turn's, which a collection lets go of whole",
			"seedSites, propCache: shape":                         "the roots are the realm's, which has them and was told of them (traceKept, seedLiterals)",
			"Runtime.fillSetterCache, propCache: next":            "the fill has told of the site, and what is put back was there before it",
			"Runtime.fillSetterCache, propCache: shape":           "the fill has told of the site, and what is put back was there before it",
			"Runtime.jitNoteCallFeed, by the call, told":          "it lists the template, by the one way or the other",
			"Runtime.jitNoteCallFeed, by the call, told (2)":      "it lists the template, by the one way or the other",
			"Runtime.jitNoteCallFeed, by the call, told (3)":      "it lists the template, by the one way or the other",
			"regForget, jitEntry: jitLearned":                     away,
			"jitState.regOSRAtInstall, jitEntry: osr":             away,
			"Runtime.regCallSlow, regCallCache: callee, told":     listed,
			"Runtime.regCallSlow, regCallCache: callee, told (2)": listed,
			"Runtime.regCallSlow, regCallCache: cl, told":         listed,
			"Runtime.regCallSlow, by the call, told":              listed,
			"Runtime.regCallSlow, by the call, told (2)":          listed,
			"Runtime.regCallSlow, regCallCache: callee, told (3)": listed,
			"Runtime.releaseRegCalls, regCallSeen: callee, told":  "what is kept was in the caches, which a typed twin shares, and was told of as they were filled",
			"shapeTree.siteRoot, propCache: shape":                "the layout has no number yet, and the site is listed as it gets one (flushPendingShapes)",
		},
	}
}

// nameTwice are the calls that tell and without which the rule finds nothing, by the
// function and the call, each with the reason: a call that tells is there for a write,
// and one that is not in this list tells of one that the rule would name.
var nameTwice = map[string]string{
	"Runtime.makeTables, r.cacheMoved":               "it tells of caches copied to a table just made",
	"templateRecord.TraceRecord, rec.rt.cacheListed": "it tells of what gets its number later",
	"shapeTree.flushPendingShapes, r.cacheListed":    "the site was given the layout before, which has its number now",
	"Runtime.jitRegForwardSeen, l.took":              "told of twice",
	"Runtime.jitRegGenSeen, l.took":                  "told of twice",
	"jitState.regParkEntry, s.young.entry":           "told of twice",
	"jitState.regParkEntry, s.lookAgain":             "told of twice",
	"jitState.poolPutBack, s.young.pool":             "what was parked is put back by the addresses kept of its places",
	"jitState.regUnparkFailed, s.young.pool":         "what was parked is put back by the addresses kept of its places",
	"jitRegExpRefill, r.jit.young.pool":              "native code wrote (regexpgen's giveAndReturn)",
	"Runtime.jitFillNumbers, r.jit.filled":           "the heap fills the places (AllocFlatASCIIBatch)",
	"Runtime.jitFillBlank, r.jit.filled":             "the heap fills the places (AllocObjectBatch)",
	"jitFillStrPool, r.jit.filled":                   "the heap fills the places (AllocFlatASCIIBatch)",
	"jitFillRopePool, r.jit.filled":                  "the heap fills the places (AllocStringBatch)",
	"jitFillSlicePool, r.jit.filled":                 "the heap fills the places (AllocStringBatch)",
	"regRemembered, jitPolySiteAt":                   "it sets marks of the site alone",
	"Runtime.jitPolySeenOp, jitPolySiteAt":           "it sets marks of the site alone",
	"Runtime.jitRegSiteTop, jitPolySiteAt":           "it sets marks of the site alone",
	"Runtime.jitRegHostSeen, jitPolySiteAt":          "it sets marks of the site alone",
	"Runtime.jitNoteCallFeed, r.regCallsHold":        "one of the two tells, as the template has call caches or none",
	"Runtime.jitNoteCallFeed, r.callsListed":         "one of the two tells, as the template has call caches or none",
	"jitState.regUnpark, s.unparkedNow":              "of the code and the pools, whose names it puts back by their slots; the learning is told of before",
	"rsNewW, st.r.regCallsHold":                      "the construction it is ahead of tells of its own (regCtorNote)",
}

// nameKinds are the types and fields the rule goes by: the engine's, or a sample's.
type nameKinds struct {
	holders, numbers map[string]bool
	from             []string // the types from which others are met
	other, state     map[string]string
}

var vmNameKinds = nameKinds{nameHolders, nameNumbers, []string{"jitEntry", "jitRegEntry", "propCache", "jitCallFeed", "regCallCache"}, nameElse, nameState}

func checkNames(p *pkgInfo, r barrierRules) (l []unbarred, used map[string]bool) {
	return vmNameKinds.check(p, r)
}
func nameTypes(p *pkgInfo, r barrierRules) (unknown, unread []string) { return vmNameKinds.types(p, r) }
func namesUntold(p *pkgInfo, r barrierRules) (all int, blind map[string]string) {
	return vmNameKinds.untold(p, r)
}

// checker is the checker of r's rule.
func (k nameKinds) checker(p *pkgInfo, r barrierRules) (c *barrierChecker, done func()) {
	g, done := linked(p, r.rules)
	c = &barrierChecker{graph: g, barrierRules: r, traced: map[*types.Var]string{}, each: map[*types.Var]bool{}, numbers: map[*types.Var]bool{}, memo: map[types.Type]bool{}}
	for n := range k.holders {
		o := c.keptType(n)
		if o == nil {
			continue
		}
		s, ok := o.Type().Underlying().(*types.Struct)
		if !ok {
			continue
		}
		for i := range s.NumFields() {
			v := s.Field(i)
			if k.numbers[n+"."+v.Name()] {
				c.traced[v], c.numbers[v] = n, true
			} else if c.holds(v.Type()) {
				c.traced[v] = n
			}
		}
	}
	return c, done
}

// keptType is the type n of the package, or of the JIT's abi, or nil.
func (c *barrierChecker) keptType(n string) *types.TypeName {
	scopes := []*types.Scope{c.pkg.Scope()}
	for _, i := range c.pkg.Imports() {
		if strings.HasSuffix(i.Path(), "/internal/jit/abi") {
			scopes = append(scopes, i.Scope())
		}
	}
	for _, s := range scopes {
		if o, ok := s.Lookup(n).(*types.TypeName); ok {
			return o
		}
	}
	return nil
}

// check lists the writes of names into what the JIT keeps of which nobody is
// told, but those in the functions excepted, and which exceptions something needs.
func (k nameKinds) check(p *pkgInfo, r barrierRules) (l []unbarred, used map[string]bool) {
	c, done := k.checker(p, r)
	defer done()
	used = map[string]bool{}
	for _, f := range c.fns {
		if f.body() == nil || c.inCollection(f) || c.writers[f.name] {
			continue
		}
		l = append(l, c.excused(f, used)...)
	}
	sort.Slice(l, func(i, j int) bool { return l[i].pos < l[j].pos })
	return l, used
}

// untold takes each call that tells for none, one after the other, and gives
// how many there are, with those for which the rule then finds nothing: the write
// is one that it does not see, or is told of twice.
func (k nameKinds) untold(p *pkgInfo, r barrierRules) (all int, blind map[string]string) {
	blind = map[string]string{}
	c, done := k.checker(p, r)
	defer done()
	for _, f := range c.fns {
		if f.body() == nil || c.inCollection(f) || c.writers[f.name] || c.tellers[f.name] || c.lists[f.name] {
			continue
		}
		var calls []*ast.CallExpr
		ast.Inspect(f.body(), func(n ast.Node) bool {
			if _, ok := n.(*ast.FuncLit); ok {
				return false
			}
			if x, ok := n.(*ast.CallExpr); ok && (c.isBarrier(x) || c.among(x, c.lists)) {
				calls = append(calls, x)
				return false // what it is given is its own: filled(fill(pool))
			}
			return true
		})
		for _, x := range calls {
			all++
			if c.without = [2]token.Pos{x.Pos(), x.End()}; len(c.excused(f, map[string]bool{})) == 0 {
				blind[f.name+", "+types.ExprString(x.Fun)] = p.at(x.Pos())
			}
			c.without = [2]token.Pos{}
		}
	}
	return all, blind
}

// nameLine is u's line in the rule's words.
func nameLine(p *pkgInfo, u unbarred) string {
	s := fmt.Sprintf("%s: %s gives what the JIT keeps a name (%s)", p.at(u.pos), u.fn, u.field)
	switch {
	case u.call != "":
		return s + ", and may collect in " + u.call + " before it tells of it"
	case u.cond != "":
		return s + ", and tells of it only where " + u.cond
	}
	return s + " and tells nobody"
}

// types lists what of the JIT's the rule knows nothing of: the types with names
// in them that a function's code, its learning, a pool, a site's cache and call
// feedback come to, which are neither in nameHolders nor in nameElse; and the fields
// of jitState with a name in them that no collection reads, neither traceJITRoots
// nor sweepJITWeak, but those of nameState, with those that nameState names in vain.
func (k nameKinds) types(p *pkgInfo, r barrierRules) (unknown, unread []string) {
	c, done := k.checker(p, r)
	defer done()
	met := map[*types.TypeName]bool{}
	var walk func(t types.Type, from string)
	walk = func(t types.Type, from string) {
		t = types.Unalias(t)
		if n, ok := t.(*types.Named); ok {
			o := n.Obj()
			if met[o] || k.other[o.Name()] != "" || c.things[o.Name()] && !k.holders[o.Name()] || c.refs[o.Name()] || !c.holds(t) {
				return
			}
			met[o] = true
			if s, ok := t.Underlying().(*types.Struct); ok {
				if !k.holders[o.Name()] {
					unknown = append(unknown, o.Name()+", of "+from)
				}
				for i := range s.NumFields() {
					walk(s.Field(i).Type(), o.Name()+"'s "+s.Field(i).Name())
				}
				return
			}
			t = t.Underlying()
		}
		switch u := t.(type) {
		case *types.Pointer:
			walk(u.Elem(), from)
		case *types.Slice:
			walk(u.Elem(), from)
		case *types.Array:
			walk(u.Elem(), from)
		case *types.Map:
			walk(u.Key(), from)
			walk(u.Elem(), from)
		}
	}
	for _, n := range k.from {
		if o := c.keptType(n); o != nil {
			walk(o.Type(), n)
		}
	}
	read, seen := map[*types.Var]bool{}, map[*fn]bool{}
	var visit func(f *fn)
	visit = func(f *fn) {
		if f == nil || seen[f] || f.body() == nil {
			return
		}
		seen[f] = true
		ast.Inspect(f.body(), func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.SelectorExpr:
				if v, ok := p.info.Uses[x.Sel].(*types.Var); ok {
					read[v] = true
				}
			case *ast.CallExpr:
				if o, ok := c.object(x.Fun).(*types.Func); ok {
					visit(c.byObj[o.Origin()])
				}
			}
			return true
		})
	}
	for _, f := range c.fns {
		if f.name == "Runtime.traceJITRoots" || f.name == "Runtime.sweepJITWeak" {
			visit(f)
		}
	}
	if o := c.keptType("jitState"); o != nil {
		s := o.Type().Underlying().(*types.Struct)
		for i := range s.NumFields() {
			v := s.Field(i)
			if needs := (c.holds(v.Type()) || typeName(v.Type()) == "Atom") && !read[v]; needs != (k.state[v.Name()] != "") {
				unread = append(unread, v.Name())
			}
		}
	}
	return unknown, unread
}

// A nativePool says how often a function that emits native code has it store to a
// pool's count or its places, and what the store is.
type nativePool struct {
	stores int
	how    string
}

const (
	taken = "takes" // which nobody has to be told of
	cells = "gives a function's cells back, which each minor collection finds while they are out, by the level that has them, and gives to an open mark (TestJITCellsGivenBackAreReached)"
)

// nativePools are the functions that emit such stores, by package and name. One that
// gives something back says how the collector has it.
var nativePools = map[string]nativePool{
	"mir.compiler.blockTake":                 {1, taken},
	"mir.compiler.cellsClose":                {1, taken},
	"mir.compiler.cellsTake":                 {1, taken},
	"mir.compiler.copyProps":                 {1, taken},
	"mir.compiler.poolPop":                   {1, taken},
	"mir.compiler.sitePoolTop":               {2, taken},
	"mir.a64Compiler.blockTake":              {2, taken},
	"mir.a64Compiler.cellsClose":             {1, taken},
	"mir.a64Compiler.cellsTake":              {1, taken},
	"mir.a64Compiler.copyProps":              {2, taken},
	"mir.a64Compiler.poolPop":                {2, taken},
	"mir.a64Compiler.sitePoolTop":            {2, taken},
	"regexpgen.emitter.emitFillArrAndReturn": {1, taken},
	"stringgen.emitter.emitAcquirePoolRef":   {2, taken},
	"stringgen.emitter.emitPopPoolRef":       {2, taken},
	"mir.compiler.cellsBack":                 {1, cells},
	"mir.a64Compiler.cellsBack":              {1, cells},
	"regexpgen.emitter.emitExecTest":         {3, "takes twice; and gives a RegExp back to its literal's pool (giveAndReturn), which Go lists where it is not (refillListPool), as jitRegExpPoolGive does (TestJITRegExpGivenBackIsTold)"},
}

// poolStores counts the calls by which each function of the directories emits a store
// to an ObjectPool: those whose name begins with Store that name one of its offsets.
// A store to a place whose address was made before names none; who makes it stores the
// count too.
func poolStores(dirs ...string) (map[string]int, error) {
	n := map[string]int{}
	for _, dir := range dirs {
		files, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			if !strings.HasSuffix(f.Name(), ".go") || strings.HasSuffix(f.Name(), "_test.go") {
				continue
			}
			src, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, f.Name()), nil, 0)
			if err != nil {
				return nil, err
			}
			for _, d := range src.Decls {
				d, ok := d.(*ast.FuncDecl)
				if !ok || d.Body == nil {
					continue
				}
				ast.Inspect(d.Body, func(x ast.Node) bool {
					call, ok := x.(*ast.CallExpr)
					if !ok {
						return true
					}
					s, ok := call.Fun.(*ast.SelectorExpr)
					if !ok || !strings.HasPrefix(s.Sel.Name, "Store") {
						return true
					}
					for _, a := range call.Args {
						named := false
						ast.Inspect(a, func(y ast.Node) bool {
							if id, ok := y.(*ast.Ident); ok {
								switch strings.ToLower(id.Name) {
								case "offpoolcount", "offpoolrefs", "offpoolobjects":
									named = true
								}
							}
							return true
						})
						if named {
							n[src.Name.Name+"."+recvName(d)+d.Name.Name]++
							break
						}
					}
					return true
				})
			}
		}
	}
	return n, nil
}
