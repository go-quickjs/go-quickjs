package vm

import (
	"maps"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// A program run again in a realm.
//
// A Program's second run in a realm leaves its templates there, and the runs
// after it run them again, as V8 runs a bound script's one function: nothing
// is prepared, and every cache is as the run before left it. A program of a
// few functions had taken more to prepare than to run, and its templates,
// which only a major collection of the engine heap frees, had been most of
// what a host that runs one again and again held. The realm holds them while
// the program runs: a major collection that finds it has not run since the
// last lets go of them (sweepKept), and with them of its code, which they
// name, so that a program a host has dropped goes. A program run once, as most
// are, leaves nothing but its literals' roots.
//
// Those are for the runs that have no templates to start from. Code prepared
// anew (prepare) has new caches, and so, as each object literal first runs, a
// new root and new shapes grown from it, of which nothing the run before it
// learned knows. V8's literals reach the same map run after run, along the
// transitions out of their function's initial map. Here a literal whose keys
// the compiler says, and {}, starts from the realm's root for them
// (literalkeys.go), which is the same from run to run; any other's objects --
// a literal with a spread or a computed key -- start from a root of its
// site's own, which keeps their room and their transitions apart from every
// other site's, and that it is the same root from run to run is had by
// keeping it.
// A realm keeps a root for each object literal of each Program it runs, and
// each run's caches start with them, as a literal's first run would leave
// them (siteRoot), as do the sites of kept templates that a look for idle code
// emptied: a run after the first makes none of the shapes its literals
// need, keeps the room they learned, and has objects of the layouts what was
// compiled in an earlier run was compiled for.
//
// The roots are made as the program first runs, before anything of it is
// compiled, so that native code never holds one of a run's own, which it would
// go on making its objects of while each run's interpreter made another's. So
// every literal has one, run or not: a program pays a shape for each it never
// runs, and saves the allocation of each it does.
//
// Code compiled for one run -- Eval, a direct eval, new Function -- has nothing
// to keep. The shapes of its literals that say no list of keys -- a spread, a
// computed key -- go with it.
//
// What keeps the roots is the layout of the realm's Object.prototype, which
// keeps the roots of the objects made on it, as any prototype's does
// (protoRoots), and so they go with the realm. Their table's keys are weak, so
// that a program a host has let go goes too. A function of a program is reached
// through its constants, as a run's closures are, so that nothing here holds
// one but the templates kept while it runs.
//
// The roots are kept for as long as the program is. What grows from them is
// held by the objects of its layouts, and by the roots' transitions until a
// sweep makes them weak (sweepShapes), so that what keys a program makes up
// for its objects at each run go with the objects. The roots had been let go
// once 16,384 shapes had grown from them, and the program started again
// with new ones, while the code compiled before went on with the old.

// programTable is the Programs a realm runs, and at how many of them there
// are to be before it looks for those collected, each time twice those left.
type programTable struct {
	byCode map[weak.Pointer[bytecode.Function]]*programSites
	at     int
	// roots is the roots of the realm's literals, by their keys
	// (literalkeys.go), which a realm that runs no Program has too.
	roots *literalRoots
}

// programSites is what a realm keeps of a program it has run: the roots of
// its literals, in one allocation, as a program of many functions of a literal
// or two would have an allocation or three for each.
type programSites struct {
	// at is the literals' caches, each function's after those of the one
	// before it in fns, and roots their roots: the realm's for a literal's
	// keys (literalkeys.go), or one of the program's.
	at    []uint32
	roots []*shape
	// keys is the hash of each literal's keys, 0 where it says none
	// (keysOf); one that says them has the realm's root for them
	// (rootOfKeys).
	keys []uint64
	// rooms is, for each {} (keys noKeysHash), its site's record of the
	// room its objects are made with (literalkeys.go) as the last run left
	// it, which each run's caches start with, so that a run after the
	// first goes on from what the runs before learned rather than learning
	// it anew; nil where the program has no {}.
	rooms []siteRoom
	// fns is the functions with literals, or making functions that do, each
	// before the functions it makes: the program's, then, the first.
	fns []programFn
	// listed says the sites are listed of the code the program's first run
	// compiled (relistSites): a function's register code is compiled at its
	// first call, so a program listed before its first run lists the sites
	// of its own code alone.
	listed bool
	// kept is the record of the program's template, whose constants are
	// those of the functions it makes, from its second run on until a major
	// collection finds that it has not run since the one before, and 0
	// otherwise; ran says that it has.
	kept uint32
	ran  bool
	// dead says that a collection found the program collected and visited
	// nothing of its roots (goneFn).
	dead bool
}

// siteRoom is a {} site's record, its cache entry's idx -- its names'
// room and its record's (emptySiteNames, siteRecord) -- and fills
// (literalkeys.go), a run's to the next; zero before a run has started
// it.
type siteRoom struct {
	idx   int32
	fills uint8
}

// programFn is a function of a program in its programSites.
type programFn struct {
	// constant is where the function that makes it has it, sites how many
	// literals it has, and inner how many functions of fns it makes.
	constant, sites, inner int32
}

// RunProgram is Run for fn, the script of a Program, which a host may run any
// number of times: its literals start from the roots the current realm keeps
// for it. It is generic, as this file's functions are, so that it is laid out
// after every function and closure of the package, and with what the package
// that instantiates it is, which is the one that exports Program.
func RunProgram[_ any](r *Runtime, fn *bytecode.Function) (Value, error) {
	if r.unwound != nil {
		return Undefined, ErrUnwound
	}
	defer r.hostLeave(r.frameDepth)
	if r.frameDepth == 0 && r.noGC == 0 {
		r.PollGoGC()
	}
	cl, p := programTemplate[struct{}](r, fn)
	if r.frameDepth == 0 {
		r.turnStarts()
	}
	v, err := r.run(cl, r.globalThis, nil, Undefined, 0)
	r.endTurn()
	if !p.listed {
		p = relistSites[struct{}](r, p, cl)
	} else if p.kept == 0 {
		p.kept = cl.recordID
		r.keyTold(r.ownLayout(r.proto.object))
	}
	if p.rooms != nil {
		// What the run's {} sites learned, the turn's end having read
		// their samples, for the next run.
		var at, fn int
		keepRooms[struct{}](r, p, cl, &at, &fn)
	}
	return v, err
}

// programTemplate is the template a run of the program fn starts from in the
// current realm, the kept one or one prepared, its literals' sites seeded, and
// what the realm keeps for it.
func programTemplate[_ any](r *Runtime, fn *bytecode.Function) (*closure, *programSites) {
	if ps := sideOf[struct{}](r.ownLayout(r.proto.object)).programs; ps != nil {
		if p := ps.byCode[weak.Make(fn)]; p != nil && p.kept != 0 {
			if cl := r.templateTable[p.kept]; cl.realm == r.Realm {
				if !p.ran {
					// The table holds the template from here on (traceKept).
					p.ran = true
					r.keyTold(r.ownLayout(r.proto.object))
				}
				if len(p.fns) != 0 {
					var at, fn int
					seedSites[struct{}](r, p, cl, &at, &fn)
				}
				return cl, p
			}
		}
	}
	cl := r.prepare(fn)
	p := seedLiterals[struct{}](r, cl)
	p.ran = true
	return cl, p
}

// goneFn reports whether Go has collected fn, as a collection asks for what goes
// with it. While Go marks it asks not and takes fn for alive: the weak pointer read
// would keep fn for that cycle, and with a collection of the engine's in each nothing
// dropped was ever found dead. dead keeps the answer yes, for who visits what goes
// with fn and who sweeps it to agree though Go began to mark between the two: what
// was not visited has to go.
func goneFn(fn weak.Pointer[bytecode.Function], dead *bool) bool {
	if !*dead && !nativeWB.enabled {
		*dead = fn.Value() == nil
	}
	return *dead
}

// traceKept visits the templates kept of the programs that have run since the
// last major collection, and the roots of the literals of each there still is:
// of one for a literal's keys, the realm's table keeps a weak name alone
// (literalRoots).
func traceKept[_ any](t *programTable, v *heap.Visitor) {
	for fn, p := range t.byCode {
		if p.kept != 0 && p.ran {
			v.VisitRecord(heap.RecordTemplate, p.kept)
		}
		if goneFn(fn, &p.dead) {
			continue
		}
		for _, root := range p.roots {
			if root != nil {
				v.VisitRecord(heap.RecordShape, root.recordID)
			}
		}
	}
}

// sweepKept lets go of the templates a major collection did not reach -- one that
// a frame runs is reached by it -- and starts the time a program must run in
// for the next to keep its own. A program Go has collected goes from the table
// here too: the table is looked through for those as programs come
// (seedLiterals), and with none to come it had kept them, their roots' layouts
// with them, for good.
func sweepKept[_ any](t *programTable, isRecordLive func(heap.RecordTable, uint32) bool) {
	for fn, p := range t.byCode {
		if p.kept != 0 && !isRecordLive(heap.RecordTemplate, p.kept) {
			p.kept = 0
		}
		p.ran = false
		if p.kept == 0 && goneFn(fn, &p.dead) {
			delete(t.byCode, fn)
		}
	}
}

// relistSites is p, the sites of cl's program as its first run in the realm
// began, listed again as the run left its code: the functions it called,
// each compiled at its first call, with their sites. A site listed before
// keeps its root; one of a function compiled since, a literal of keys or a
// {}, takes the realm's root for its keys, as its first execution did
// (regLiteralKeyedRoot), and any other is seeded with nothing, its runs'
// objects starting from a root of the run's own, as before.
func relistSites[_ any](r *Runtime, p *programSites, cl *closure) *programSites {
	p.listed = true
	n := &programSites{listed: true}
	listSites[struct{}](n, cl.fn, 0)
	if len(n.at) == len(p.at) {
		return p
	}
	type site struct {
		fn *bytecode.Function
		at uint32
	}
	kept := make(map[site]*shape, len(p.at))
	if len(p.fns) != 0 {
		var at, fn int
		eachSite[struct{}](p, cl.fn, &at, &fn, func(f *bytecode.Function, i int) {
			kept[site{f, p.at[i]}] = p.roots[i]
		})
	}
	roots := make([]*shape, len(n.at))
	var at, fn int
	eachSite[struct{}](n, cl.fn, &at, &fn, func(f *bytecode.Function, i int) {
		if root, ok := kept[site{f, n.at[i]}]; ok {
			roots[i] = root
		} else if keys := n.keys[i]; keys != 0 {
			roots[i] = rootOfKeys[struct{}](r, keys)
		}
		if n.keys[i] == noKeysHash && n.rooms == nil {
			n.rooms = make([]siteRoom, len(n.at))
		}
	})
	n.roots = roots
	own := r.ownLayout(r.proto.object)
	ps := sideOf[struct{}](own).programs
	ps.byCode[weak.Make(cl.fn)] = n
	r.keyTold(own)
	return n
}

// eachSite calls visit with each site of p, by its index, of fn, the
// function at *fn in p's, whose sites are at *at, and of the functions it
// makes, with the function the site is of.
func eachSite[_ any](p *programSites, fn *bytecode.Function, at, idx *int, visit func(*bytecode.Function, int)) {
	f := p.fns[*idx]
	*idx++
	for range f.sites {
		visit(fn, *at)
		*at++
	}
	consts := fn.Pool()
	for range f.inner {
		eachSite[struct{}](p, consts[p.fns[*idx].constant].Fn, at, idx, visit)
	}
}

// seedLiterals starts the caches of cl, a program just prepared, with the
// roots the realm keeps for it, and is what it keeps.
func seedLiterals[_ any](r *Runtime, cl *closure) *programSites {
	own := r.ownLayout(r.proto.object)
	side := sideOf[struct{}](own)
	ps := side.programs
	if ps == nil {
		ps = &programTable{at: 32}
		side.programs = ps
		r.keyTold(own)
	}
	if ps.byCode == nil {
		ps.byCode = map[weak.Pointer[bytecode.Function]]*programSites{}
	}
	key := weak.Make(cl.fn)
	p := ps.byCode[key]
	if p == nil && len(ps.byCode) >= ps.at {
		maps.DeleteFunc(ps.byCode, func(k weak.Pointer[bytecode.Function], _ *programSites) bool { return k.Value() == nil })
		ps.at = max(32, 2*len(ps.byCode))
	}
	if p == nil {
		p = newProgramSites[struct{}](r, cl)
		ps.byCode[key] = p
		r.keyTold(own)
	}
	if len(p.fns) != 0 {
		var at, fn int
		seedSites[struct{}](r, p, cl, &at, &fn)
	}
	return p
}

// newProgramSites is the roots of the literals of cl, a program just prepared,
// in the current realm.
func newProgramSites[_ any](r *Runtime, cl *closure) *programSites {
	t := r.shapes
	r.objAddFlags(r.proto.object, objProtoMet)
	p := &programSites{}
	listSites[struct{}](p, cl.fn, 0)
	p.roots = make([]*shape, len(p.at))
	for _, keys := range p.keys {
		if keys == noKeysHash {
			p.rooms = make([]siteRoom, len(p.at))
			break
		}
	}
	var at, fn int
	if len(p.fns) != 0 {
		keyProgramSites[struct{}](r, p, &at, &fn)
	}
	own := 0
	for _, s := range p.roots {
		if s == nil {
			own++
		}
	}
	roots := make([]shape, own)
	for i, s := range p.roots {
		if s == nil {
			own--
			roots[own] = shape{tree: t, proto: r.proto.object}
			p.roots[i] = &roots[own]
		}
	}
	return p
}

// keyProgramSites finds the realm's roots for the keys of the literals of the
// function at *fn in p's, whose literals are at *at, and of the functions it
// makes.
func keyProgramSites[_ any](r *Runtime, p *programSites, at, fn *int) {
	f := p.fns[*fn]
	*fn++
	for range f.sites {
		if keys := p.keys[*at]; keys != 0 {
			p.roots[*at] = rootOfKeys[struct{}](r, keys)
		}
		*at++
	}
	for range f.inner {
		keyProgramSites[struct{}](r, p, at, fn)
	}
}

// listSites adds fn, the constant of that name of the function that makes it,
// to p, and the functions it makes, reporting whether it did: not for a
// function with no literal in it or in them.
func listSites[_ any](p *programSites, fn *bytecode.Function, constant int) bool {
	if fn.Frozen() {
		// Nothing in it has run: no code, and no site.
		return false
	}
	at, self := len(p.at), len(p.fns)
	if rc := fn.RegCompiled(); rc != nil {
		for pc, w := range rc.Code {
			if op := w.Op(); op == bytecode.RNewObject || op == bytecode.RNewObjectLit {
				p.at = append(p.at, uint32(w.C()))
				p.keys = append(p.keys, keysOf[struct{}](rc, pc))
			}
		}
	}
	p.fns = append(p.fns, programFn{constant: int32(constant), sites: int32(len(p.at) - at)})
	inner := int32(0)
	consts := fn.Pool()
	for i := range consts {
		if c := &consts[i]; c.Kind == bytecode.ConstFunction && listSites[struct{}](p, c.Fn, i) {
			inner++
		}
	}
	if inner == 0 && len(p.at) == at {
		p.fns = p.fns[:self]
		return false
	}
	p.fns[self].inner = inner
	return true
}

// seedSites starts the caches of cl, the closure of the function at *fn in
// p's, whose literals' roots are at *at, and of the functions it makes, but
// those that hold something already, in a template kept from the last run.
//
// Each has its tables made here, for its register code, rather than as it
// first runs (regExtend), which then finds them: p lists the functions with
// literals whose code is compiled, and those that make them, which have run
// in this realm or, sharing the program, in another, and are likely to again.
func seedSites[_ any](r *Runtime, p *programSites, cl *closure, at, fn *int) {
	f := p.fns[*fn]
	*fn++
	if rc := cl.fn.RegCompiled(); rc != nil {
		r.codeTables(cl, rc)
	} else {
		r.makeTables(cl, cl.fn.Names, cl.fn.Constants, cl.fn.PropSites)
	}
	for range f.sites {
		site := int(p.at[*at])
		if p.roots[*at] == nil {
			// One of a function compiled since the program was first
			// listed that says no keys (relistSites).
			*at++
			continue
		}
		if cl.ic[site].shape != noShape {
			*at++
			continue
		}
		cl.ic[site].shape = p.roots[*at]
		if p.rooms != nil && p.keys[*at] == noKeysHash {
			if room := p.rooms[*at]; room.idx != 0 {
				cl.ic[site].idx, cl.ic[site].fills = room.idx, room.fills
			} else {
				siteStart[struct{}](&cl.ic[site])
			}
		}
		*at++
	}
	for range f.inner {
		seedSites[struct{}](r, p, r.templateOf(cl.consts[p.fns[*fn].constant]), at, fn)
	}
}

// keepRooms keeps in p the records of the {} sites of cl, the closure of
// the function at *fn in p's, a run's, whose literals are at *at, and of
// the functions it makes: what they learned, for the next run
// (programSites' rooms). cl is nil for a function whose maker has not run in
// this run, which p lists where another runtime sharing the program ran it.
func keepRooms[_ any](r *Runtime, p *programSites, cl *closure, at, fn *int) {
	f := p.fns[*fn]
	*fn++
	for range f.sites {
		if site := int(p.at[*at]); cl != nil && p.keys[*at] == noKeysHash && site < len(cl.ic) {
			if c := &cl.ic[site]; c.shape == p.roots[*at] && c.idx != 0 {
				p.rooms[*at] = siteRoom{idx: c.idx, fills: c.fills}
			}
		}
		*at++
	}
	for range f.inner {
		var made *closure
		if k := int(p.fns[*fn].constant); cl != nil && k < len(cl.consts) {
			made = r.templateOf(cl.consts[k])
		}
		keepRooms[struct{}](r, p, made, at, fn)
	}
}
