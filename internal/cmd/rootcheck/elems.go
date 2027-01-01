package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"sort"
	"strings"
)

// Storage: the slots of an array's elements, of an object's properties or of a map's
// entries, read where they lie.
//
// A slice or a pointer into them (Runtime.objElems) is right until its object is given
// other storage, or fewer slots in this one. A collection does neither, and an address in a
// variable keeps the storage. So what is read by it after a script ran is no freed memory:
// it is undefined where the script took elements away, or what was there before the script
// wrote it elsewhere; and what is written by it is lost.
//
// checkStorage reports where such a slice is used after a call that may run a script, or
// that may replace storage of its kind. Which calls may, it has by the graph of the calls,
// and what is used after which by the order of the statements, as the check of what is held
// has them (held.go).
//
// It follows a slice through variables, parameters and results. It does not follow one into
// a field, which it reports instead, nor into an interface; it takes a function literal to
// run where it stands. It says nothing of a length kept in a variable of its own, nor of an
// object's header, which stays where it is. That two names are one object it does not know:
// a call that gives new storage to what the function has made itself is in order for a slice
// of another object's.

// The kinds of storage, by their bits.
const (
	inElems uint64 = 1 << iota
	inProps
	inEntries
	kinds      = 3
	anyStorage = 1<<kinds - 1
	ofParam    = 1 << kinds // whatever a parameter leads into, the receiver first: ofParam<<i
)

// An ending says of each kind of storage whose a call may end: anyones, or that of what it
// is given as a parameter, the receiver first: byParam<<i.
type ending [kinds]uint64

const (
	anyones uint64 = 1 << iota
	byParam
	most = 40 // of a function's parameters, those looked at
)

// touches reports whether e may end what l leads into.
func (e ending) touches(l uint64) bool {
	for k, w := range e {
		if w != 0 && (l>>k&1 != 0 || l&^anyStorage != 0) {
			return true
		}
	}
	return false
}

// endingOf is the ending of the kinds of storage, whose as it says.
func endingOf(kind, whose uint64) (e ending) {
	for k := range e {
		if kind>>k&1 != 0 {
			e[k] = whose
		}
	}
	return e
}

// A storageRules is what checkStorage asks of a package. Its functions are named as
// funcName has them.
type storageRules struct {
	// sources give a slice or a pointer into storage of a kind.
	sources map[string]uint64
	// addresses give the address of an object, where a storage of a kind may lie.
	addresses map[string]uint64
	// replaces give their first argument other storage of a kind, or fewer slots; to write
	// one of the fields in sets does so too.
	replaces, sets map[string]uint64
	// same give the slice they are given, names the object, its value or its header.
	same, names map[string]bool
	// makes are those that make an object, by what their names begin with.
	makes map[string]bool
	// script are the functions that run one, and cut those that run none though their code
	// leads to one.
	script, cut map[string]bool
}

func vmStorageRules() storageRules {
	return storageRules{
		sources: map[string]uint64{
			"heap.Refs.Elems": inElems, "heap.Refs.ElemsWords": inElems, "heap.Refs.ElemsRoom": inElems,
			"heap.Refs.Props": inProps, "Runtime.headSlot": inProps,
			"heap.Refs.Slot": inEntries, "heap.Refs.Slots": inEntries, "jsMap.entriesHdrSlots": inEntries,
			"heap.RecordWordObj.Vals": inEntries,
			// Of any array of values.
			"heap.Heap.ValueArraySlotPtr": anyStorage, "heap.Heap.ValueArrayHeader": anyStorage,
		},
		addresses: map[string]uint64{"heap.Heap.Ptr": anyStorage, "heap.Refs.Ptr": anyStorage},
		replaces: map[string]uint64{
			"heap.Heap.ObjEnsureElemsCap": inElems, "heap.Heap.ObjSetElems": inElems, "heap.Heap.ObjSetElemsLen": inElems,
			"heap.Heap.OwnArrayElems":   inElems,
			"heap.Heap.ObjReserveProps": inProps, "heap.Heap.ObjShrinkProps": inProps, "heap.Heap.ObjSetValn": inProps,
			"heap.Heap.ObjAppendProp": inProps, "heap.Heap.ObjInsertProp": inProps,
			"Runtime.recPutAt": inEntries, "Runtime.recRemove": inEntries, "Runtime.recordToElems": inEntries,
		},
		sets: map[string]uint64{"ObjectHeader.Vals": inProps, "ArrayHeader.Elems": inElems, "jsMap.entriesRef": inEntries, "weakMap.tbl": inEntries},
		same: set("valuesOf", "heapValues"),
		names: set("Obj", "Value.Object", "Value.object", "Value.HeapValue", "Runtime.head", "heap.Refs.Object",
			"heap.Heap.ObjectHeader", "heap.Heap.ArrayHeader"),
		makes: set("heap.Heap.Alloc"),
		script: set("Runtime.callObject", "Runtime.callDirect", "Runtime.runReg", "Runtime.nativeRun", "Runtime.nativeLoop",
			"Runtime.DrainJobs"),
		cut: vmRules().cut,
	}
}

type storageFinding struct {
	in   *fn
	pos  token.Pos
	name string // the slice
	what string
	call *callSite // the call after which it is used, or nil
	kind uint64
}

type storageChecker struct {
	*checker
	r    storageRules
	vars map[*fn]map[*types.Var]*variable
	// empties are where a variable is given nil.
	empties map[*types.Var][]ast.Node
	does    map[*fn]*deeds
	// leads is what a variable or a field may lead into, gives what a function's results
	// may, by their numbers, and makes those of them that are objects it has made, or none.
	leads map[*types.Var]uint64
	gives map[*fn]map[int]uint64
	makes map[*fn]map[int]bool
	// settling are the variables that whoseVar is at.
	settling map[*types.Var]bool
	// owners is what whose has said, from when what makes has is settled.
	owners map[ownerAt]uint64
	// stale is, by the parameter, the receiver -1, after the end of whose storage a
	// function uses it.
	stale map[*fn]map[int]ending
	// hosts are the parameters of exported functions (fromOutside).
	hosts map[*types.Var]bool
	noted map[string]bool // the lines whose note says something
	found map[string]storageFinding
	grew  bool
}

// deeds are what a call of a function may do, and by which of its own calls.
type deeds struct {
	script   bool
	ends     ending
	byScript *callSite
	by       [kinds]*callSite
}

// checkStorage lists what is used of a storage after it may have ended, in the packages that
// are asked about (asked), and of these the exported functions that give a slice of one. A
// line's note (// elems: reason) says why what is found there is in order; noted are the
// lines of those that are needed.
func checkStorage(p *pkgInfo, r storageRules) (found []storageFinding, noted map[string]bool, c *storageChecker) {
	c = &storageChecker{checker: &checker{graph: newGraph(p), rules: vmRules(), parents: parentsOf(p), memo: map[types.Type][2]bool{}}, r: r,
		vars: map[*fn]map[*types.Var]*variable{}, empties: map[*types.Var][]ast.Node{}, does: map[*fn]*deeds{},
		leads: map[*types.Var]uint64{}, gives: map[*fn]map[int]uint64{}, makes: map[*fn]map[int]bool{},
		settling: map[*types.Var]bool{}, stale: map[*fn]map[int]ending{}, noted: map[string]bool{}, found: map[string]storageFinding{}}
	c.loud = true
	c.link(nil, r.cut)
	c.setArgs()
	for _, f := range c.fns {
		c.does[f] = &deeds{}
		if f.body() == nil {
			continue
		}
		c.vars[f] = c.variables(f)
		for i, v := range f.all() {
			if i < most && c.slots(v.Type()) {
				c.leads[v] |= ofParam << (i + 1)
			}
		}
	}
	c.each(c.makers)
	c.owners = map[ownerAt]uint64{}
	c.reach()
	c.each(c.follow)
	c.unknown()
	c.each(c.look)
	for _, f := range c.fns {
		for i, l := range c.gives[f] {
			if f.decl != nil && f.decl.Name.IsExported() && l&anyStorage != 0 {
				c.report(storageFinding{in: f, pos: f.decl.Pos(), name: fmt.Sprint("result ", i), what: "leads into storage, for whoever calls it from another package"})
			}
		}
	}
	for _, f := range c.found {
		if c.asked(f.in) {
			found = append(found, f)
		}
	}
	sort.Slice(found, func(i, j int) bool {
		if found[i].pos != found[j].pos {
			return found[i].pos < found[j].pos
		}
		return found[i].what < found[j].what
	})
	return found, c.noted, c
}

// each has every function looked at until nothing more is found.
func (c *storageChecker) each(look func(f *fn)) {
	for c.grew = true; c.grew; {
		c.grew = false
		for _, f := range c.fns {
			if f.body() != nil {
				look(f)
			}
		}
	}
}

// own goes through what is in f's body, and not in a literal of its.
func own(f *fn, each func(n ast.Node)) {
	if f.nodes == nil {
		ast.Inspect(f.body(), func(n ast.Node) bool {
			if _, ok := n.(*ast.FuncLit); ok {
				return false
			}
			if n != nil {
				f.nodes = append(f.nodes, n)
			}
			return true
		})
	}
	for _, n := range f.nodes {
		each(n)
	}
}

func (c *storageChecker) typeOf(e ast.Expr) types.Type {
	if t := c.info.TypeOf(e); t != nil {
		return t
	}
	return types.Typ[types.Invalid]
}

// function is the function of a package that x calls by its name, or nil.
func (c *storageChecker) function(x *ast.CallExpr) (*types.Func, string) {
	o, ok := c.object(x.Fun).(*types.Func)
	if !ok {
		return nil, ""
	}
	return o.Origin(), funcName(o.Origin(), c.pkg)
}

// field is x's field, by Type.name.
func (c *storageChecker) field(x *ast.SelectorExpr) string {
	return typeName(c.typeOf(x.X)) + "." + x.Sel.Name
}

// operand is what the call x gives its callee's i-th parameter, the receiver -1, or nil.
func (c *storageChecker) operand(x *ast.CallExpr, i int) ast.Expr {
	if i < 0 {
		return c.receiver(x)
	}
	if i < len(x.Args) {
		return x.Args[i]
	}
	return nil
}

// values goes through the values that f gives to variables, by the variable, the expression,
// and which of its results where that is a call of several.
func (c *storageChecker) values(n ast.Node, each func(to, e ast.Expr, i int)) {
	pairs := func(to, l []ast.Expr) {
		for i, t := range to {
			if len(l) == len(to) {
				each(t, l[i], 0)
			} else if len(l) == 1 {
				each(t, l[0], i)
			}
		}
	}
	switch x := n.(type) {
	case *ast.AssignStmt:
		pairs(x.Lhs, x.Rhs)
	case *ast.ValueSpec:
		var to []ast.Expr
		for _, n := range x.Names {
			to = append(to, n)
		}
		pairs(to, x.Values)
	}
}

// results goes through what f's return statements give, as values does.
func (c *storageChecker) results(f *fn, each func(i int, e ast.Expr, of int, v *types.Var)) {
	n := f.sig.Results().Len()
	own(f, func(m ast.Node) {
		x, ok := m.(*ast.ReturnStmt)
		if !ok {
			return
		}
		for i := range n {
			switch len(x.Results) {
			case 0:
				each(i, nil, 0, f.sig.Results().At(i))
			case n:
				each(i, x.Results[i], 0, nil)
			default:
				each(i, x.Results[0], i, nil)
			}
		}
	})
}

// makers finds which of f's results are objects that it has made.
func (c *storageChecker) makers(f *fn) {
	if f.sig == nil {
		return
	}
	made := map[int]bool{}
	c.results(f, func(i int, e ast.Expr, of int, v *types.Var) {
		if _, ok := made[i]; !ok {
			made[i] = true
		}
		if v != nil {
			made[i] = made[i] && c.whoseVar(f, v) == 0
		} else {
			made[i] = made[i] && c.whose(f, e, of) == 0
		}
	})
	for i, ok := range made {
		if ok && !c.makes[f][i] {
			if c.makes[f] == nil {
				c.makes[f] = map[int]bool{}
			}
			c.makes[f][i], c.grew = true, true
		}
	}
}

// whose is the object that e names, or its i-th result where it is a call of several, as an
// ending has it: a parameter of f's, anyones, or 0 for one that f has made, and for none.
func (c *storageChecker) whose(f *fn, e ast.Expr, i int) uint64 {
	if c.owners == nil || len(c.settling) != 0 {
		return c.whose1(f, e, i)
	}
	at := ownerAt{f, e, i}
	w, ok := c.owners[at]
	if !ok {
		w = c.whose1(f, e, i)
		c.owners[at] = w
	}
	return w
}

type ownerAt struct {
	in *fn
	e  ast.Expr
	i  int
}

func (c *storageChecker) whose1(f *fn, e ast.Expr, i int) uint64 {
	e = c.plain(e)
	if t := c.info.Types[e]; t.Value != nil || t.IsNil() {
		return 0
	}
	switch x := e.(type) {
	case *ast.CallExpr:
		if c.madeBy(x, i) {
			return 0
		}
	case *ast.UnaryExpr:
		if _, ok := unparen(x.X).(*ast.CompositeLit); ok {
			return 0
		}
	case *ast.Ident:
		if v, ok := c.object(x).(*types.Var); ok {
			return c.whoseVar(f, v)
		}
	}
	return anyones
}

// madeBy reports whether the i-th result of the call is an object that the callee has made.
func (c *storageChecker) madeBy(x *ast.CallExpr, i int) bool {
	_, n := c.function(x)
	for m := range c.r.makes {
		if strings.HasPrefix(n, m) {
			return true
		}
	}
	s := c.byCall[x]
	return s != nil && len(s.to) != 0 && !slices.ContainsFunc(s.to, func(t *fn) bool { return !c.makes[t][i] })
}

func (c *storageChecker) whoseVar(f *fn, v *types.Var) (l uint64) {
	x := c.vars[f][v]
	for i, p := range f.all() {
		if p == v {
			if x != nil && len(x.defs) != 0 || i >= most {
				return anyones
			}
			return byParam << (i + 1)
		}
	}
	if x == nil || c.outer(f, v) {
		return anyones
	}
	if c.settling[v] {
		return 0
	}
	c.settling[v] = true
	defer delete(c.settling, v)
	for _, d := range x.defs {
		some := false
		c.values(d, func(to, e ast.Expr, i int) {
			if c.object(to) == types.Object(v) {
				l, some = l|c.whose(f, e, i), true
			}
		})
		if !some {
			return anyones // a loop's, over what others may have
		}
	}
	return l
}

// outer reports whether v is no variable of f's own, nor of a literal's in it.
func (c *storageChecker) outer(f *fn, v *types.Var) bool {
	from := f.body().Pos()
	if f.decl != nil {
		from = f.decl.Pos()
	} else {
		from = f.lit.Pos()
	}
	return v.Pos() < from || v.Pos() > f.body().End()
}

// plain is e without the conversions and calls that give the object itself, its value or
// its header.
func (c *storageChecker) plain(e ast.Expr) ast.Expr {
	for {
		e = unparen(e)
		x, ok := e.(*ast.CallExpr)
		if !ok {
			return e
		}
		_, n := c.function(x)
		if !c.info.Types[x.Fun].IsType() && !c.r.names[n] {
			return e
		}
		if len(x.Args) != 0 {
			e = x.Args[0]
		} else {
			e = c.receiver(x)
		}
	}
}

// reach finds what a call of each function may do.
func (c *storageChecker) reach() {
	callers := map[*fn][]*callSite{}
	var q []*fn
	queued := map[*fn]bool{}
	add := func(f *fn, script bool, e ending, via *callSite) {
		d, more := c.does[f], false
		if c.r.cut[f.name] {
			return
		}
		if script && !d.script {
			d.script, d.byScript, more = true, via, true
		}
		for k, w := range e {
			if d.ends[k]|w != d.ends[k] {
				if d.ends[k] == 0 {
					d.by[k] = via
				}
				d.ends[k], more = d.ends[k]|w, true
			}
		}
		if more && !queued[f] {
			queued[f] = true
			q = append(q, f)
		}
	}
	for _, f := range c.fns {
		add(f, c.r.script[f.name], endingOf(c.r.replaces[f.name], byParam<<1), nil)
		for _, s := range f.calls {
			for _, t := range s.to {
				callers[t] = append(callers[t], s)
			}
			script, e := c.act(s, nil)
			add(f, script, e, s)
		}
		if f.body() == nil {
			continue
		}
		own(f, func(n ast.Node) {
			c.values(n, func(to, _ ast.Expr, _ int) {
				if x, ok := unparen(to).(*ast.SelectorExpr); ok {
					add(f, false, endingOf(c.r.sets[c.field(x)], c.whose(f, x.X, 0)), nil)
				}
			})
		})
	}
	for len(q) > 0 {
		f := q[0]
		q = q[1:]
		queued[f] = false
		for _, s := range callers[f] {
			script, e := c.act(s, nil)
			add(s.in, script, e, s)
		}
	}
}

// act is what the call may do, whose as its own function names them. from is what made the
// slice that is asked about: storage of what the function has made is of no matter to
// it, unless the slice is of that.
func (c *storageChecker) act(s *callSite, from []ast.Expr) (script bool, e ending) {
	script = s.sink != ""
	if v, ok := c.object(s.expr.Fun).(*types.Var); ok && placed[typeString(v.Type())] == "" && c.fromOutside(v) {
		script = true
	}
	if o, n := c.function(s.expr); o != nil && !c.pkgs[o.Pkg()] && c.r.replaces[n] != 0 {
		e = endingOf(c.r.replaces[n], c.given(s, s.expr.Args[0], from))
	}
	for _, t := range s.to {
		d := c.does[t]
		script = script || d.script
		for k, w := range d.ends {
			e[k] |= c.told(s, t, w, from)
		}
	}
	return script, e
}

// fromOutside reports whether v is a function that an exported one is given: it may be any
// of another package's.
func (c *storageChecker) fromOutside(v *types.Var) bool {
	if c.hosts == nil {
		c.hosts = map[*types.Var]bool{}
		for _, f := range c.fns {
			if f.decl != nil && f.decl.Name.IsExported() {
				for _, p := range f.all() {
					c.hosts[p] = true
				}
			}
		}
	}
	return c.hosts[v]
}

// given is whose the operand a of the call is.
func (c *storageChecker) given(s *callSite, a ast.Expr, from []ast.Expr) uint64 {
	w := c.whose(s.in, a, 0)
	if v, ok := c.object(c.plain(a)).(*types.Var); ok && w == 0 && c.named(v, from) {
		return anyones
	}
	return w
}

// told is what w, whose as the callee t names them, is for the caller by the call s.
func (c *storageChecker) told(s *callSite, t *fn, w uint64, from []ast.Expr) (l uint64) {
	l = w & anyones
	if l == w {
		return l
	}
	o, _ := c.function(s.expr)
	for i := range t.all() {
		if i >= most || w&(byParam<<(i+1)) == 0 {
			continue
		}
		a := c.operand(s.expr, i)
		if a == nil || o != nil && c.byObj[o] != t {
			return anyones // what it is given to call, with arguments of the callee's own
		}
		l |= c.given(s, a, from)
	}
	return l
}

// ends is whose storage may have ended with the call, for who has a slice that from made.
func (c *storageChecker) ends(s *callSite, from []ast.Expr) ending {
	script, e := c.act(s, from)
	if script {
		return ending{anyones, anyones, anyones}
	}
	return e
}

// slots reports whether t is a slice of values, the words of one (heap.SliceWords), a pointer
// to some, or to the header that lies before them.
func (c *storageChecker) slots(t types.Type) bool {
	if isWords(t) {
		return true
	}
	var e types.Type
	switch u := t.Underlying().(type) {
	case *types.Slice:
		e = u.Elem()
	case *types.Pointer:
		e = u.Elem()
		if a, ok := e.Underlying().(*types.Array); ok {
			e = a.Elem()
		}
	default:
		return false
	}
	if _, ptr := types.Unalias(e).(*types.Pointer); ptr {
		return false
	}
	switch typeName(e) {
	case "Value", "weakPair", "ValueArrayHeader":
		return true
	}
	return false
}

func isWords(t types.Type) bool { return typeName(t) == "SliceWords" }

// into is what e may lead into, or its i-th result where it is a call of several.
func (c *storageChecker) into(e ast.Expr, i int) uint64 {
	e = unparen(e)
	x, ok := e.(*ast.CallExpr)
	if t, several := c.typeOf(e).(*types.Tuple); several && i < t.Len() {
		if !c.slots(t.At(i).Type()) {
			return 0
		}
	} else if !c.slots(c.typeOf(e)) {
		return 0
	}
	if ok {
		return c.result(x, i)
	}
	switch x := e.(type) {
	case *ast.Ident, *ast.SelectorExpr:
		v, _ := c.object(x).(*types.Var)
		return c.leads[v]
	case *ast.SliceExpr:
		return c.into(x.X, 0)
	case *ast.StarExpr:
		return c.address(x.X) // words read as a slice
	case *ast.UnaryExpr:
		if y, ok := unparen(x.X).(*ast.IndexExpr); ok && x.Op == token.AND {
			return c.into(y.X, 0)
		}
	}
	return 0
}

// result is what the i-th result of the call x may lead into.
func (c *storageChecker) result(x *ast.CallExpr, i int) (l uint64) {
	if c.info.Types[x.Fun].IsType() {
		return c.address(x.Args[0])
	}
	if o, ok := c.object(x.Fun).(*types.Builtin); ok {
		switch o.Name() {
		case "append":
			return c.into(x.Args[0], 0)
		case "Slice", "SliceData", "Add":
			return c.address(x.Args[0])
		}
		return 0
	}
	_, n := c.function(x)
	if l := c.r.sources[n]; l != 0 {
		return l
	}
	if isWords(c.typeOf(x)) {
		l = anyStorage // whoever gives the words of a slice
	}
	if c.r.same[n] {
		return c.into(x.Args[0], 0)
	}
	s := c.byCall[x]
	if s == nil {
		return 0
	}
	for _, t := range s.to {
		g := c.gives[t][i]
		l |= g & anyStorage
		for j := -1; j < len(x.Args); j++ {
			if a := c.operand(x, j); a != nil && j < most && g&(ofParam<<(j+1)) != 0 {
				l |= c.into(a, 0)
			}
		}
	}
	return l
}

// address is what an address that e makes of others may lead into: storage of any kind where
// it is an object's, and nothing says of which.
func (c *storageChecker) address(e ast.Expr) (l uint64) {
	var any uint64
	ast.Inspect(e, func(n ast.Node) bool {
		if x, ok := n.(ast.Expr); ok {
			l |= c.into(x, 0)
		}
		switch x := n.(type) {
		case *ast.SelectorExpr:
			l |= c.r.sets[c.field(x)]
		case *ast.CallExpr:
			_, name := c.function(x)
			any |= c.r.addresses[name]
		}
		return true
	})
	if l == 0 {
		return any
	}
	return l
}

// follow finds what f's variables and results may lead into, and the fields it puts such to.
func (c *storageChecker) follow(f *fn) {
	put := func(v *types.Var, l uint64) {
		if v != nil && c.leads[v]|l != c.leads[v] {
			c.leads[v], c.grew = c.leads[v]|l, true
		}
	}
	// away is where a slice goes to what is not a variable: v, if it is a field, leads into
	// storage from there on, but where a note says that the slice is in order.
	away := func(n ast.Node, l uint64, v *types.Var, to string) {
		if _, ok := c.inStorage[c.at(n.Pos())]; !ok && v != nil && v.IsField() {
			put(v, l&anyStorage)
		}
		c.late(f, l, ending{anyones, anyones, anyones}) // whoever has it there may use it at any time
		if l&anyStorage != 0 {
			c.report(storageFinding{in: f, pos: n.Pos(), kind: l & anyStorage, name: "a slice of storage", what: "goes to " + to + ", where it is not followed"})
		}
	}
	own(f, func(n ast.Node) {
		c.values(n, func(to, e ast.Expr, i int) {
			l := c.into(e, i)
			switch x := unparen(to).(type) {
			case *ast.Ident:
				v, _ := c.object(x).(*types.Var)
				if put(v, l); v != nil && c.global(v) {
					away(n, l, nil, v.Name())
				}
				if v != nil && c.zero(e) && !slices.Contains(c.empties[v], n) {
					c.empties[v] = append(c.empties[v], n)
				}
			default:
				v, _ := c.object(x).(*types.Var)
				away(n, l, v, types.ExprString(x))
			}
		})
		switch x := n.(type) {
		case *ast.CompositeLit:
			for _, e := range x.Elts {
				var v *types.Var
				if kv, ok := e.(*ast.KeyValueExpr); ok {
					v, _ = c.object(kv.Key).(*types.Var)
					e = kv.Value
				}
				away(e, c.into(e, 0), v, "a literal")
			}
		}
	})
	c.results(f, func(i int, e ast.Expr, of int, v *types.Var) {
		l := c.leads[v]
		if v == nil {
			l = c.into(e, of)
		}
		if c.gives[f][i]|l != c.gives[f][i] {
			if c.gives[f] == nil {
				c.gives[f] = map[int]uint64{}
			}
			c.gives[f][i], c.grew = c.gives[f][i]|l, true
		}
	})
}

// report adds a finding, but where a note says that it is in order.
func (c *storageChecker) report(f storageFinding) {
	at := c.at(f.pos)
	if f.call != nil {
		at = c.at(f.call.expr.Pos())
	}
	if _, ok := c.inStorage[at]; ok {
		c.noted[at] = true
		return
	}
	k := fmt.Sprint(at, f.in.name, " ", f.name)
	if g, ok := c.found[k]; !ok || f.pos < g.pos {
		c.found[k] = f
	}
}

// tell is where f uses name, which has l, after the call s, which did e.
func (c *storageChecker) tell(f *fn, l uint64, e ending, name string, use ast.Node, s *callSite, what string) {
	if e.touches(l & anyStorage) {
		c.report(storageFinding{in: f, pos: use.Pos(), kind: l & anyStorage, call: s, name: name,
			what: fmt.Sprintf("%s %s at %s", what, types.ExprString(s.expr.Fun), c.at(s.expr.Pos()))})
	}
	c.late(f, l, e)
}

// late has the parameters that l leads into, f's or those of a function f is in, used after e.
func (c *storageChecker) late(f *fn, l uint64, e ending) {
	for g := f; g != nil; g = g.outer {
		for i := range g.all() {
			if i >= most || l&(ofParam<<(i+1)) == 0 || !c.slots(g.all()[i].Type()) {
				continue
			}
			now := c.stale[g][i]
			for k := range now {
				if now[k] |= e[k]; e[k] != 0 && g != f {
					now[k] = anyones // a literal's names are not g's
				}
			}
			if now != c.stale[g][i] {
				if c.stale[g] == nil {
					c.stale[g] = map[int]ending{}
				}
				c.stale[g][i], c.grew = now, true
			}
		}
	}
}

// look finds what f uses of a storage after it may have ended.
func (c *storageChecker) look(f *fn) {
	for v, x := range c.vars[f] {
		if l := c.leads[v]; l != 0 {
			c.after(f, v, x, l)
		}
	}
	// beside looks at the calls in n, made while e is held, which is no variable's use.
	beside := func(n ast.Node, e ast.Expr, l uint64, what string) {
		ast.Inspect(n, func(m ast.Node) bool {
			if _, ok := m.(*ast.FuncLit); ok {
				return false
			}
			x, ok := m.(*ast.CallExpr)
			if !ok || c.byCall[x] == nil {
				return true
			}
			if w := c.ends(c.byCall[x], c.from(f, e)); w.touches(l) {
				if r, ok := c.parents[e].(*ast.RangeStmt); !ok || !c.leaves(x, r) {
					c.tell(f, l, w, types.ExprString(e), e, c.byCall[x], what)
				}
			}
			return true
		})
	}
	own(f, func(n ast.Node) {
		switch x := n.(type) {
		case *ast.RangeStmt:
			if l := c.into(x.X, 0); l != 0 && !c.sizeOnly(x.X) {
				beside(x.Body, x.X, l, "is ranged over, and the loop's body calls")
			}
		case *ast.IndexExpr:
			if l := c.into(x.X, 0); l != 0 {
				beside(x.Index, x.X, l, "is indexed by what comes of")
			}
		case *ast.AssignStmt:
			c.values(x, func(to, e ast.Expr, _ int) {
				if at, l := c.written(to); l != 0 {
					beside(e, at, l, "is written to, with what comes of")
				}
			})
		case *ast.CallExpr:
			if s := c.byCall[x]; s != nil {
				for i := -1; i < len(x.Args); i++ {
					a := c.operand(x, i)
					if a == nil || c.into(a, 0) == 0 {
						continue
					}
					for _, b := range x.Args[i+1:] {
						beside(b, a, c.into(a, 0), "is an argument, before one that comes of")
					}
					c.handed(f, s, a, i)
				}
			}
		}
	})
}

// from is what made the slice e.
func (c *storageChecker) from(f *fn, e ast.Expr) []ast.Expr {
	l := []ast.Expr{e}
	if x := c.vars[f][c.root(e)]; x != nil {
		l = append(l, x.froms...)
	}
	return l
}

// written is the slice or pointer by which an assignment to e writes, and what it leads into.
func (c *storageChecker) written(e ast.Expr) (ast.Expr, uint64) {
	for {
		switch x := unparen(e).(type) {
		case *ast.IndexExpr:
			e = x.X
		case *ast.StarExpr:
			e = x.X
		case *ast.SelectorExpr:
			e = x.X
		default:
			return nil, 0
		}
		if l := c.into(e, 0); l != 0 {
			return e, l
		}
	}
}

// handed looks at a, the i-th operand of the call s: whether a callee uses it after what it
// calls itself, or, of another package, may call what it is given.
func (c *storageChecker) handed(f *fn, s *callSite, a ast.Expr, i int) {
	l, from := c.into(a, 0), c.from(f, a)
	if o, n := c.function(s.expr); o != nil && !c.pkgs[o.Pkg()] {
		if e := c.ends(s, from); c.r.replaces[n] == 0 && e.touches(l) {
			c.tell(f, l, e, types.ExprString(a), a, s, "is given with a function to")
		}
		return
	}
	for _, t := range s.to {
		if c.pins[t.name] {
			continue // it keeps what the slots name, for the collector to read
		}
		j := i
		if t.sig != nil && t.sig.Variadic() {
			j = min(j, t.sig.Params().Len()-1)
		}
		var e ending
		for k, w := range c.stale[t][j] {
			e[k] = c.told(s, t, w, from)
		}
		if e.touches(l) {
			c.tell(f, l, e, types.ExprString(a), a, s, "is used after a call within "+t.name+", or put away there, given it by")
		}
	}
}

// after finds the uses of the variable x, which has l, past a call that ends it.
func (c *storageChecker) after(f *fn, v *types.Var, x *variable, l uint64) {
	has := c.outer(f, v) || isParam(f, v)
	for _, s := range f.calls {
		e := c.ends(s, x.froms)
		if s.deferred || !e.touches(l) || c.emptied(x, s.expr) {
			continue
		}
		set := has
		for _, d := range x.defs {
			set = set || within(s.expr, d) && c.loops(d, x.decl) || !within(s.expr, d) && c.reaches(d, s.expr, x.decl)
		}
		if !set {
			continue
		}
		for _, u := range x.uses {
			what := ""
			switch {
			case c.sizeOnly(u) || within(s.expr, u) || c.ranged(u, s.expr): // or as look has it
			case !within(u, s.expr):
				if c.reaches(s.expr, u, x.decl) && !c.replaced(x, s.expr, u) {
					what = "is used after"
				}
			case c.literal(u) != c.literal(s.expr):
				if !c.filledFor(x, s, u) {
					what = "is in a function that is given to"
				}
			case c.loops(s.expr, x.decl) && !c.leaves(s.expr, c.loop(s.expr)) && !c.setFirst(x, s.expr):
				what = "is used by the next turn's call, after"
			}
			if what != "" && !c.renewed(x, s.expr, u) {
				c.tell(f, l, e, v.Name(), u, s, what)
			}
		}
	}
}

// ranged reports whether u is what a loop ranges over, whose body has the call.
func (c *storageChecker) ranged(u, call ast.Node) bool {
	r, ok := c.parents[u].(*ast.RangeStmt)
	return ok && r.X == u && within(call, r.Body)
}

// sizeOnly reports whether the use asks only how many slots there are, or whether any.
func (c *storageChecker) sizeOnly(u ast.Node) bool {
	switch p := c.parents[u].(type) {
	case *ast.CallExpr:
		b, ok := c.object(p.Fun).(*types.Builtin)
		return ok && (b.Name() == "len" || b.Name() == "cap")
	case *ast.BinaryExpr:
		return p.Op == token.EQL || p.Op == token.NEQ
	case *ast.RangeStmt:
		id, _ := p.Value.(*ast.Ident)
		return p.X == u && (p.Value == nil || id != nil && id.Name == "_")
	}
	return false
}

// emptied reports whether x is nil at the call: given nil before it, in a block round it,
// and nothing since.
func (c *storageChecker) emptied(x *variable, call ast.Node) bool {
	return slices.ContainsFunc(c.empties[x.v], func(z ast.Node) bool {
		return z.End() <= call.Pos() && within(call, c.parents[z]) && c.literal(z) == c.literal(call) &&
			!slices.ContainsFunc(x.defs, func(d ast.Node) bool { return d.Pos() >= z.End() && d.Pos() < call.Pos() })
	})
}

// renewed reports whether every way from the call to the use leads by a statement that
// gives x a new value: one after the call, in a block round it, with no branch between.
func (c *storageChecker) renewed(x *variable, call, use ast.Node) bool {
	return slices.ContainsFunc(x.defs, func(d ast.Node) bool {
		b, ok := c.parents[d].(*ast.BlockStmt)
		a, set := d.(*ast.AssignStmt)
		if !ok || !set || d.Pos() < call.End() || use.Pos() >= call.Pos() && use.Pos() < d.End() || !within(call, b) || c.literal(d) != c.literal(call) || c.named(x.v, a.Rhs) {
			return false
		}
		branches := false
		ast.Inspect(b, func(n ast.Node) bool {
			j, ok := n.(*ast.BranchStmt)
			branches = branches || ok && j.Pos() > call.Pos() && j.Pos() < d.Pos()
			return true
		})
		return !branches
	})
}

func (f storageFinding) String(c *storageChecker) string {
	s := fmt.Sprintf("%s: %s: %s %s", c.at(f.pos), f.in.name, f.name, f.what)
	if f.call != nil {
		s += ": " + c.way(f.call, f.kind)
	}
	return s
}

// way says by which calls s comes to run a script, or else to replace storage of a kind.
func (c *storageChecker) way(s *callSite, kind uint64) string {
	script, e := c.act(s, nil)
	k := 0
	for k < kinds-1 && (e[k] == 0 || kind>>k&1 == 0) {
		k++
	}
	var l []string
	for s != nil && len(l) < 12 {
		here, next := types.ExprString(s.expr.Fun), (*callSite)(nil)
		for _, t := range s.to {
			if d := c.does[t]; script && d.script {
				here, next = t.name, d.byScript
				break
			} else if !script && d.ends[k] != 0 {
				here, next = t.name, d.by[k]
				break
			}
		}
		l, s = append(l, here), next
	}
	return strings.Join(l, " > ")
}

// unknown reports the slices of values that are made of an address, where it is not known
// what lies there: a slice of an object's storage made in a way that this check does not
// know would be used at any time with no word of it.
func (c *storageChecker) unknown() {
	for _, f := range c.fns {
		if f.body() == nil {
			continue
		}
		own(f, func(n ast.Node) {
			if e, ok := n.(ast.Expr); ok && c.raw(e) && c.into(e, 0) == 0 {
				c.report(storageFinding{in: f, pos: n.Pos(), name: types.ExprString(e), what: "is made of an address, and what lies there is not known"})
			}
		})
	}
}

// raw reports whether e makes a slice of values of an address.
func (c *storageChecker) raw(e ast.Expr) bool {
	if c.info.Types[e].IsType() || !c.slots(c.typeOf(e)) {
		return false
	}
	switch x := e.(type) {
	case *ast.CompositeLit:
		return isWords(c.typeOf(e))
	case *ast.StarExpr: // a slice's words
		y, ok := unparen(x.X).(*ast.CallExpr)
		if _, slice := c.typeOf(e).Underlying().(*types.Slice); !slice {
			return false
		}
		return ok && c.info.Types[y.Fun].IsType()
	case *ast.SliceExpr: // an array's
		y, ok := unparen(x.X).(*ast.CallExpr)
		return ok && c.info.Types[y.Fun].IsType()
	case *ast.CallExpr:
		o, ok := c.object(x.Fun).(*types.Builtin)
		return ok && o.Name() == "Slice"
	}
	return false
}

// reads is how many calls in each package give a slice of an object's elements, or a pointer
// into them.
func (c *storageChecker) reads() map[string]int {
	n := map[string]int{}
	for _, f := range c.fns {
		if f.body() == nil {
			continue
		}
		own(f, func(m ast.Node) {
			if x, ok := m.(*ast.CallExpr); ok && !c.info.Types[x.Fun].IsType() && c.into(x, 0)&inElems != 0 {
				n[f.pkg.Name()]++
			}
		})
	}
	return n
}
