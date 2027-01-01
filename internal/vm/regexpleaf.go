package vm

import (
	"errors"
	"sync"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/regexp"
)

// RegExp.prototype's exec and test as native leaves (leafChecks): a match
// of a primitive, on a RegExp neither global nor sticky, is called without
// a frame by the interpreter and native code where nothing it does can run
// the script's code or
// throw -- as V8 runs a RegExp's exec on its fast path, the prototype as it
// was, without a frame of JavaScript's. An escaper's test of its input for
// anything to escape, /["'&<>]/.exec(s), had been an ordinary built-in's
// call: in the interpreter a frame and a tick; in native code a call of Go
// (jitGoCall, jitRegGoCallNested from a native callee) -- its frame, the
// frames of the levels it is called from, its operands copied and
// cleared, its code pinned -- which made html_escape_plain slower with
// the JIT than without.
//
// The check (regexpLeaf's) passes where the receiver is a RegExp, its
// lastIndex a number, which ToLength converts without calling anything; the
// pattern neither global nor sticky, so that the match leaves lastIndex as
// it is; the argument, if any, a primitive ToString converts without calling
// anything or throwing -- a string, a number, a boolean, undefined or null,
// not a symbol. A match the matcher makes may fail -- run out of its step
// budget, or meet the check's interrupt -- and its error, made without a
// frame, would have run what making one may run (Error.stackTraceLimit's
// getter): a string's match that fails, nothing made yet, errs with nothing
// made (errRegExpLeafAgain), which the interpreter and native code take for
// a leaf's call refused and make again with a frame, which throws -- the
// budget's failure remembered (regexpLeaf's spent), so that the match is not
// made twice. A match that meets a stop errs with the stop (leafAgain),
// nothing made, as the built-in's would leave it; the call made again with
// a frame stops at its first tick. Any other primitive's match is the built-in's own, which
// throws where it fails, and so a leaf's only where its pattern's match is a
// search that never fails (regexp's NeverFails). test calls the RegExp's
// exec, which must be the built-in, read as execIsBuiltin reads it. What the
// match does besides -- the result, the legacy statics -- calls nothing, and
// is the same done twice: a pure body applies a leaf wherever its check
// passes, and an evaluation refused after it is made again with a frame
// (pureInvoke), where a global pattern's match, made twice, had begun the
// second where the first had left lastIndex.
//
// The ops are given without setElemOp, which notes a leaf among those
// native code's calls of Go make without a frame before anything else is
// asked of them (leafFns, jitPlainSet): a RegExp literal's call, whose
// RegExp the call of Go gives back to the literal once it returns
// (regMarkedCall), must go on being made there. A call of exec or test
// whose site's cache holds the built-in at the compile is compiled to a
// leaf's call of Go of its own (ssa.GoLeaf, jitRegFeedback's Leaf), as
// TestJITRegExpLeaves counts in the register code's calls.
//
// The functions are generic, each instantiated with struct{} alone: Go lays a
// generic function's instantiations out after every function and closure of
// the package (docs/optimizing.md, "The layout lock"), and the check is a
// method of a generic type, used as a method value, which is laid out after
// them (see dataview.go). initStringRegExpMethods reaches them through
// regexpLeaves, called where its last call, defMethod's of search, was: its
// code shrinks within the padding that rounds it to 32 bytes, and every
// function and closure of the package stays at its address (go tool nm).

// regexpLeafOnce gives exec and test their checks, and hasOwnProperty,
// isArray and Object.create theirs (objectLeaves).
var regexpLeafOnce sync.Once

// regexpLeaves is initStringRegExpMethods' last call: String.prototype's
// search defined on p, as it was, and then the realm's exec and test given
// their leaves' ops, and Object.prototype's hasOwnProperty its own
// (objectLeaves).
func regexpLeaves[_ any](r *Runtime, p Object, search NativeFunc) {
	o := r.defMethod(p, "search", 1, search)
	r.objFn(o).callOp = callOpStrSearchRegExp
	r.strSearchFn = o
	if v := r.objGetOwn(p, r.atoms.intern("replaceAll")).value(); v.IsObject() {
		r.strReplaceAllFn = v.Object()
	}
	regexpLeafOnce.Do(regexpLeafChecks[struct{}])
	if fd := r.objFn(r.regexpExecFn); fd != nil && fd.native != nil {
		l := &regexpLeaf[struct{}]{slow: fd.native}
		fd.native, fd.elemOp = r.watchLeaf(elemRegExpExec, l.match), elemRegExpExec
		r.regexpExecDead = &l.dead
		r.regexpExecFD = fd
	}
	if fd := r.objFn(r.regexpTestFn); fd != nil && fd.native != nil {
		l := &regexpLeaf[struct{}]{test: true, slow: fd.native}
		fd.native, fd.elemOp, fd.callOp = r.watchLeaf(elemRegExpTest, l.match), elemRegExpTest, callOpRegExpTest
	}
	replaceDeadOf[struct{}](r)
	objectLeaves[struct{}](r)
}

// regexpLeafChecks gives the leaves their checks.
func regexpLeafChecks[_ any]() {
	exec, test := &regexpLeaf[struct{}]{}, &regexpLeaf[struct{}]{test: true}
	leafChecks[elemRegExpExec], leafChecks[elemRegExpTest] = exec.check, test.check
	regexpNativeChecks[0], regexpNativeChecks[1] = exec.statefulCheck, test.statefulCheck
	traceRegexpExecLeafHook = traceRegexpExecLeaf[struct{}]
	sweepRegexpExecLeafHook = sweepRegexpExecLeaf[struct{}]
	hasOwnLeafCheck[struct{}]()
	isArrayLeafCheck[struct{}]()
	createLeafCheck[struct{}]()
}

// regexpNativeChecks are exec's and test's checks for native code's leaf's
// calls (jitLeafFormOf), which pass on a global or a sticky RegExp too:
// leafChecks' refuse them, as a pure body that gave up after one is
// evaluated again, its match made again from where the first left
// lastIndex, but native code makes a leaf's call once, made again with a
// frame only where it errs, before it has written anything.
var regexpNativeChecks [2]func(r *Runtime, this Value, args []Value) bool

// regexpLeaf is exec's leaf, or test's where test is set, and the
// built-in's own function, slow. Its methods are what would be closures: a
// generic function's closures are laid out ahead of every generic
// instantiation there was.
type regexpLeaf[_ any] struct {
	slow NativeFunc
	test bool
	// dead is the RegExp the call about to be made -- its next, and only
	// that one -- is of where nothing reads the call's result but, at
	// most, whether it is truthy (see regexpdead.go): exec's match
	// then makes what it does besides, the legacy statics and lastIndex,
	// and gives back dummy, an object, for the array it would have made.
	// match takes it as it begins, whatever it then does.
	dead  Object
	dummy Object
	// reuse is the call about to be made -- its next, and only that one --
	// where its array may be made again in the memory of its site's last
	// (see regexpreuse.go), and reuseTable the arrays to make again.
	// match takes it as it begins.
	reuse      execReuseCall
	reuseTable *execReuseTable
	// spent is the match a leaf's call last found past the step budget,
	// which the calls made again find without matching again: a pattern's
	// source and flags, its subject and where the match began -- the start,
	// for a pattern neither global nor sticky -- fix whether a match with no
	// check spends the budget. They are compared, not the RegExp and the
	// String: a pure body evaluated again, from its start, makes its
	// literal's RegExp and its subject's concatenation anew.
	spent struct {
		source string
		flags  regexp.Flags
		s      String
		start  int
	}
}

// spends reports whether re's match of s from start, with no check, is the
// one spent remembers.
func (l *regexpLeaf[_]) spends(r *Runtime, re *regexp.Regexp, s String, start int) bool {
	m := l.spent.s
	return m != 0 && start == l.spent.start && re.Flags() == l.spent.flags && re.Source() == l.spent.source &&
		(m == s || r.strASCII(m) == r.strASCII(s) && r.strEquals(m, s))
}

// spend remembers re's match of s from start as one past the step budget,
// found by a call without a frame, for the calls made again (spends).
func (l *regexpLeaf[_]) spend(re *regexp.Regexp, s String, start int) {
	l.spent.source, l.spent.flags, l.spent.s, l.spent.start = re.Source(), re.Flags(), s, start
}

// errRegExpLeafAgain is a leaf's call's error where its match failed: it
// made nothing -- no error, which making may run the script's code
// (Error.stackTraceLimit's getter) -- and is made again with a frame, as
// the interpreter and native code make a leaf's call whose function errs,
// which throws.
var errRegExpLeafAgain = errors.New("regexp: a leaf's match made again with a frame")

// leafAgain is a RegExp leaf's error where its call is to be made again
// with a frame (errRegExpLeafAgain) -- or, where the runtime is stopped,
// the stop itself: what the leaf made before it met the stop it leaves as
// the built-in's own loop leaves it, and the call made again with a frame
// stops at its first tick.
func (r *Runtime) leafAgain() error {
	if r.stopped != nil {
		return r.stopped
	}
	return errRegExpLeafAgain
}

// match is exec's or test's function (funcData.native): the built-in's
// own, slow, for anything but a string matched by a RegExp whose lastIndex
// is a number -- and, for test, whose exec is the built-in -- which it
// matches in one pass, as the built-in does: regexpMatch's steps, without
// what the built-in asks first of a value that may be anything -- its
// receiver's data, its argument's conversion, lastIndex's -- and without
// the calls between. lastIndex, a number, converts calling nothing, and
// matters only to a global or a sticky pattern (stateful). A match is
// asked the check regexpMatch would ask (a deadline's, an abort's) and its
// errors are regexpMatch's, the step budget's SyntaxError among them, and
// so is a write of lastIndex that cannot be: a leaf's call, its RegExp
// neither global nor sticky, writes none, and where its match fails errs
// with nothing made (errRegExpLeafAgain), its call made again with a frame
// (framed). The interpreter and native code's leaf routine call it, the
// leaf's check passed or not.
func (l *regexpLeaf[_]) match(r *Runtime, this Value, args []Value) (Value, error) {
	dead := l.dead
	l.dead = 0
	var reuse execReuseCall // gcroot: the call has them in registers
	if l.reuse.site != nil {
		reuse.set(l.reuse.site, l.reuse.recv, l.reuse.locals)
		l.reuse.set(nil, 0, nil)
	}
	return l.matchOf(r, this, args, dead, &reuse, false)
}

// matchOf is match's call, told of it by its caller rather than through
// the leaf: dead, the RegExp of a call whose result nothing reads, and
// reuse, of one whose array may be made again (see match). Where once is
// set, the call is made once and nothing has been asked of it: what
// statefulCheck would refuse, or anything the built-in's own function
// would match, errs with nothing made (errRegExpLeafAgain), to be made as
// any other call is.
func (l *regexpLeaf[_]) matchOf(r *Runtime, this Value, args []Value, dead Object, reuse *execReuseCall, once bool) (Value, error) {
	if once && r.stopped != nil {
		return Undefined, r.stopped
	}
	if len(args) == 0 || !args[0].IsString() || !this.IsObject() {
		if once {
			return Undefined, r.leafAgain()
		}
		return l.slow(r, this, args)
	}
	o := this.Object()
	oh := r.heap.ObjectHeader(heap.Ref(o))
	if oh.Kind != heap.Kind(ClassRegExp) || oh.Valn == 0 || !(*(*Value)(r.heap.Ptr(oh.Vals))).IsNumber() {
		if once {
			return Undefined, r.leafAgain()
		}
		return l.slow(r, this, args)
	}
	d := r.objRegExpData(o)
	if d == nil || l.test && !r.execIsBuiltin(this) {
		if once {
			return Undefined, r.leafAgain()
		}
		return l.slow(r, this, args)
	}
	if once {
		if initS := r.regexpInitShape; initS == nil || oh.Aux32 != initS.recordID {
			sh := r.shapeByID(oh.Aux32)
			if sh == nil || len(sh.keys) == 0 || sh.keys[0].key != atomLastIndex ||
				d.re.Flags()&(regexp.FlagGlobal|regexp.FlagSticky) != 0 && sh.keys[0].flags&propWritable == 0 {
				return Undefined, r.leafAgain()
			}
		}
	}
	re, s := d.re, args[0].String()
	if re.Flags()&(regexp.FlagGlobal|regexp.FlagSticky) != 0 {
		return l.stateful(r, o, d, s, dead == o, reuse)
	}
	var check func() error
	if (r.abort != nil || r.ctxDone != nil) && !re.NeverFails(r.strASCII(s)) {
		check = r.checkInterruptInside
	}
	if check == nil && l.spent.s != 0 && l.spends(r, re, s, 0) {
		// A leaf's call found it past the budget: made again with a frame,
		// it throws; made again without one -- a pure body that gave up
		// evaluated again, a leaf's call in it made anew, as often as pure
		// calls nest it -- it errs again, without matching again.
		if !l.framed(r) {
			return Undefined, r.leafAgain()
		}
		l.spent.source, l.spent.s = "", 0
		return l.failed(r, regexp.ErrComplexity)
	}
	var j subject
	j.enter(r, s)
	if j.ascii && regexp.MissesASCII[struct{}](re, j.bytes, 0) {
		r.LeaveNoGC()
		// A pattern anchored at the start whose first unit is not the
		// subject's: no match, which writes nothing.
		if l.test {
			return False, nil
		}
		return Null, nil
	}
	caps, err := j.match(re, r.legacyRegExp.spare(), 0, check)
	r.LeaveNoGC()
	if err != nil {
		if !l.framed(r) {
			if check == nil && err == regexp.ErrComplexity {
				l.spend(re, s, 0)
			}
			return Undefined, r.leafAgain()
		}
		return l.failed(r, err)
	}
	if caps == nil {
		if l.test {
			return False, nil
		}
		return Null, nil
	}
	r.takeLegacyMatch(d.legacy(), s, caps)
	if l.test {
		return True, nil
	}
	if dead == o {
		return Obj(l.dummyOf(r)), nil
	}
	if reuse.recv == o {
		return Obj(matchResultReused[struct{}](r, &l.reuseTable, reuse, re, caps, s)), nil
	}
	return Obj(matchResultOf[struct{}](r, re, caps, s)), nil
}

// dummyOf is what exec gives back for its result where nothing reads it
// (dead): an empty array, frozen, made at its first, the same each time.
func (l *regexpLeaf[_]) dummyOf(r *Runtime) Object {
	if l.dummy == 0 {
		l.dummy = r.freezeArray(r.newArrayFrom(nil))
	}
	return l.dummy
}

// stateful is match's of s by o, d's RegExp, global or sticky: from where
// lastIndex, a number, says, and written back, as regexpMatch's
// stateful branch matches. Where dead is set, nothing reads the result
// (see match).
func (l *regexpLeaf[_]) stateful(r *Runtime, o Object, d *regexpData, s String, dead bool, reuse *execReuseCall) (Value, error) {
	re := d.re
	start, err := 0, error(nil)
	if li := r.objValAt(o, 0); li.Number() >= 0 && li.Number() <= maxStringLength {
		start = int(li.Number()) // toLength's, of what a match left there
	} else {
		n, err := r.toLength(li)
		if err != nil {
			return Undefined, err
		}
		start = int(min(n, maxStringLength+1))
	}
	var j subject
	j.enter(r, s)
	var caps []int
	if start <= j.len() {
		if re.Flags()&(regexp.FlagUnicode|regexp.FlagUnicodeSets) != 0 && j.inPair(start) {
			start--
		}
		var check func() error
		if (r.abort != nil || r.ctxDone != nil) && !re.NeverFails(j.ascii) {
			check = r.checkInterruptInside
		}
		if check == nil && l.spent.s != 0 && l.spends(r, re, s, start) {
			r.LeaveNoGC()
			// As match's: a call without a frame found it past the budget.
			if !l.framed(r) {
				return Undefined, r.leafAgain()
			}
			l.spent.source, l.spent.s = "", 0
			return l.failed(r, regexp.ErrComplexity)
		}
		if caps, err = j.match(re, r.legacyRegExp.spare(), start, check); err != nil {
			r.LeaveNoGC()
			// A call without a frame -- native code's, whose check passes
			// on a global or a sticky RegExp (statefulCheck) -- has written
			// nothing yet, and errs with nothing made, as match's does.
			if !l.framed(r) {
				if check == nil && err == regexp.ErrComplexity {
					l.spend(re, s, start)
				}
				return Undefined, r.leafAgain()
			}
			return l.failed(r, err)
		}
	}
	r.LeaveNoGC()
	if caps == nil {
		if err := r.setLastIndex(o, Int(0)); err != nil {
			return Undefined, err
		}
		if l.test {
			return False, nil
		}
		return Null, nil
	}
	if err := r.setLastIndex(o, Int(caps[1])); err != nil {
		return Undefined, err
	}
	r.takeLegacyMatch(d.legacy(), s, caps)
	if l.test {
		return True, nil
	}
	if dead {
		return Obj(l.dummyOf(r)), nil
	}
	if reuse.recv == o {
		return Obj(matchResultReused[struct{}](r, &l.reuseTable, reuse, re, caps, s)), nil
	}
	return Obj(matchResultOf[struct{}](r, re, caps, s)), nil
}

// framed reports whether exec's or test's call has a frame of its own, the
// innermost: a leaf's call has none, and its innermost frame is its
// caller's.
func (l *regexpLeaf[_]) framed(r *Runtime) bool {
	f := r.topFrame()
	return f != nil && f.cl == nil && (f.callee == r.regexpExecFn || f.callee == r.regexpTestFn)
}

// failed is match's error where the matcher's match failed, as
// regexpMatch makes it: the step budget's SyntaxError, or the check's.
func (l *regexpLeaf[_]) failed(r *Runtime, err error) (Value, error) {
	if err == regexp.ErrComplexity {
		return Undefined, r.throwError(errSyntax, "%s", regexp.ErrComplexity.Error())
	}
	return Undefined, err
}

// check is the leaf's check (leafChecks). A global or a sticky pattern is
// refused first: every exec and test of them asks it, which a leaf's call
// never makes. A string's match by any other may fail -- spend the step
// budget, or meet the check's interrupt -- and then errs with nothing made
// (errRegExpLeafAgain), to be made again with a frame; a match of any other
// primitive is the built-in's (slow), which throws where it fails, and so
// is a leaf's only where it cannot (regexp's NeverFails).
func (l *regexpLeaf[_]) check(r *Runtime, this Value, args []Value) bool {
	if !this.IsObject() {
		return false
	}
	o := this.Object()
	d := r.objRegExpData(o)
	if d == nil {
		return false
	}
	re := d.re
	if re.Flags()&(regexp.FlagGlobal|regexp.FlagSticky) != 0 {
		return false
	}
	// The subject: a primitive's string, all ASCII but for a string's.
	ascii, str := true, false
	if len(args) > 0 {
		switch a := args[0]; {
		case a.IsString():
			ascii, str = r.strASCII(a.String()), true
		case a.IsNumber(), a.IsBool(), a.IsUndefined(), a.IsNull():
		default:
			return false
		}
	}
	// lastIndex, which ToLength converts, a number.
	oh := r.heap.ObjectHeader(heap.Ref(o))
	vn := oh.Valn
	if !str && !re.NeverFails(ascii) || vn == 0 {
		return false
	}
	if !(*(*Value)(r.heap.Ptr(oh.Vals))).IsNumber() {
		return false
	}
	if initS := r.regexpInitShape; initS != nil && oh.Aux32 == initS.recordID {
		if !l.test {
			return true
		}
		return r.pristine(r.proto.regexp) || r.propsIntact(r.proto.regexp, r.regexpExecProps)
	}
	sh := r.shapeByID(oh.Aux32)
	if sh == nil || len(sh.keys) == 0 || sh.keys[0].key != atomLastIndex {
		return false
	}
	// test's call of exec is the built-in's (execIsBuiltin).
	if !l.test {
		return true
	}
	return sh.proto == r.proto.regexp && vn == 1 &&
		(r.pristine(sh.proto) || r.propsIntact(sh.proto, r.regexpExecProps))
}

// statefulCheck is check where the call is made once (regexpNativeChecks):
// a global or a sticky RegExp passes too, given a string, matched from where
// lastIndex, a number, says -- which ToLength converts calling nothing --
// and lastIndex written back, which it must be writable for, as a frozen
// RegExp's is not: setLastIndex then cannot fail, and a match that fails
// errs with nothing written (stateful).
func (l *regexpLeaf[_]) statefulCheck(r *Runtime, this Value, args []Value) bool {
	if !this.IsObject() {
		return false
	}
	o := this.Object()
	d := r.objRegExpData(o)
	if d == nil || d.re.Flags()&(regexp.FlagGlobal|regexp.FlagSticky) == 0 {
		return l.check(r, this, args)
	}
	oh := r.heap.ObjectHeader(heap.Ref(o))
	vn := oh.Valn
	if len(args) == 0 || !args[0].IsString() || vn == 0 || !(*(*Value)(r.heap.Ptr(oh.Vals))).IsNumber() {
		return false
	}
	if initS := r.regexpInitShape; initS != nil && oh.Aux32 == initS.recordID {
		if !l.test {
			return true
		}
		return r.pristine(r.proto.regexp) || r.propsIntact(r.proto.regexp, r.regexpExecProps)
	}
	sh := r.shapeByID(oh.Aux32)
	if sh == nil || len(sh.keys) == 0 || sh.keys[0].key != atomLastIndex || sh.keys[0].flags&propWritable == 0 {
		return false
	}
	if !l.test {
		return true
	}
	return sh.proto == r.proto.regexp && vn == 1 &&
		(r.pristine(sh.proto) || r.propsIntact(sh.proto, r.regexpExecProps))
}

var (
	traceRegexpExecLeafHook func(deadPtr *Object, v *heap.Visitor)
	sweepRegexpExecLeafHook func(deadPtr *Object, isLive func(heap.Ref) bool)
)

// traceRegexpExecLeaf traces engine-heap references retained by a Realm's
// regexpLeaf[struct{}] from regexpleaf.go so regexpLeaf stays ordered after
// layoutPadMVT.
func traceRegexpExecLeaf[_ any](deadPtr *Object, v *heap.Visitor) {
	l := (*regexpLeaf[struct{}])(unsafe.Add(unsafe.Pointer(deadPtr), -int(unsafe.Offsetof(regexpLeaf[struct{}]{}.dead))))
	if l.dead != 0 {
		v.VisitRef(heap.Ref(l.dead))
	}
	if l.dummy != 0 {
		v.VisitRef(heap.Ref(l.dummy))
	}
	if l.reuse.recv != 0 {
		v.VisitRef(heap.Ref(l.reuse.recv))
	}
	if l.spent.s != 0 {
		v.VisitRef(heap.Ref(l.spent.s))
	}
	if l.reuseTable != nil && !v.IsMajor() {
		for i := range l.reuseTable.e {
			e := &l.reuseTable.e[i]
			if e.arr != 0 {
				v.VisitRef(heap.Ref(e.arr))
			}
			for _, s := range e.strs {
				if s != 0 {
					v.VisitRef(heap.Ref(s))
				}
			}
		}
	}
}

// sweepRegexpExecLeaf sweeps weak engine-heap references in a Realm's
// regexpLeaf[struct{}].
func sweepRegexpExecLeaf[_ any](deadPtr *Object, isLive func(heap.Ref) bool) {
	l := (*regexpLeaf[struct{}])(unsafe.Add(unsafe.Pointer(deadPtr), -int(unsafe.Offsetof(regexpLeaf[struct{}]{}.dead))))
	if l.spent.s != 0 && !isLive(heap.Ref(l.spent.s)) {
		l.spent.s = 0
	}
	if l.reuseTable != nil {
		for i := range l.reuseTable.e {
			e := &l.reuseTable.e[i]
			dead := e.arr != 0 && !isLive(heap.Ref(e.arr))
			if !dead {
				for _, s := range e.strs {
					if s != 0 && !isLive(heap.Ref(s)) {
						dead = true
						break
					}
				}
			}
			if dead {
				*e = execReuseEntry{}
			}
		}
	}
}
