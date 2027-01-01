//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// Typed code in a runtime with the JIT (internal/jit/README.md, "Typed
// code"): a validated asm.js module's functions compiled natively from
// their typed code at its link, as V8 compiled validated asm.js at its
// instantiation, rather than through warm-up and feedback.
//
// The JIT compiles a closure's register code, keyed by its function; a
// function of a module has two codes, its ordinary code and its typed
// code. So a linked closure has a twin (asmTwin): a closure of the same
// upvalues, realm and call caches, whose function is a copy of the
// closure's whose register code is the typed code, and whose template is
// its own -- its native code, its counts, its key in the JIT's cache.
// Typed call sites enter the twin (regCallKind), the typed interpreter
// runs its frames where it has no native code, and the JIT compiles it as
// it compiles any register code, its lowering typed code's
// (compile.LowerTyped). A frame of the twin is the function's to anything
// that reads it -- its function's name, script, positions, which its own
// register code, the typed code, gives.

// The VM's heap of typed code begins with an abi.HeapCell, which native
// code reads (ssa.HeapFeedback).
var _ [unsafe.Offsetof(asmHeap{}.base) - uintptr(abi.OffHeapBase)]struct{}
var _ [unsafe.Offsetof(asmHeap{}.len) - uintptr(abi.OffHeapLen)]struct{}
var _ [uintptr(abi.OffHeapBase) - unsafe.Offsetof(asmHeap{}.base)]struct{}
var _ [uintptr(abi.OffHeapLen) - unsafe.Offsetof(asmHeap{}.len)]struct{}

// asmTwin is the twin of linked closure cl, whose typed code is t.
func asmTwin(cl *closure, t *regCode) *closure {
	fn := cl.fn.CopyWithoutVMCode() // cl.fn is shared, and another runtime may be at its code's word
	fn.Reg = bytecode.RegReady(t.rc)
	fn.VMCode = unsafe.Pointer(t)
	cc := &closureCode{env: cl.env, names: cl.names, consts: cl.consts, ic: cl.ic, reg: t, regCalls: cl.regCalls, regEpochs: cl.regEpochs}
	return &closure{fn: fn, upvalues: cl.upvalues, closureCode: cc, realm: cl.realm}
}

// jitTypedLinked gives cl, just linked with its typed code t, its twin,
// keeps its heap current (asmHeapKeep), links the module's other
// functions cl calls, and compiles the twin's code natively: at the
// link, before it runs, in the background where the runtime compiles
// there, the typed interpreter running it until its code installs. A
// compile that the JIT refuses or has no room for leaves the function to
// the typed interpreter.
func (r *Runtime) jitTypedLinked(cl *closure, t *regCode) {
	x := t.typedExt()
	if x.twin != nil {
		return
	}
	tw := asmTwin(cl, t)
	x.twin = tw
	if h := x.heap; h != nil {
		r.asmHeapKeep(h)
	}
	link := func(v Value) {
		if !v.IsObject() {
			return
		}
		fd := r.objFn(v.Object())
		if fd == nil || fd.closure == nil || fd.bound {
			return
		}
		if sc := fd.closure; !sc.asmTried {
			if sc.reg == nil {
				r.regOf(sc)
			}
			if sc.reg != nil {
				r.regTypedOf(v.Object(), sc)
			}
		}
	}
	for k, up := range t.rc.Asm {
		if k >= len(cl.upvalues) {
			continue
		}
		switch up.Kind {
		case bytecode.AsmUpFunc:
			link(r.getUpval(cl.upvalues[k]))
		case bytecode.AsmUpTable:
			// A function table's functions, each called through it
			// natively from the first compile (jitTypedTableTargets).
			if v := r.getUpval(cl.upvalues[k]); v.IsObject() {
				for _, e := range r.objElems(v.object()) {
					if !isHole(e) {
						link(e)
					}
				}
			}
		}
	}
	s := r.jitState()
	if s.blTier {
		// Baseline code of its own, the typed interpreter's no more.
		r.jitBLTypedCompile(cl, tw, t)
	}
	if !s.unavailable {
		s.regLearnedOf(r.jitRegKeyOf(tw)).typed = true
	}
	e := r.jitRegFor(tw, t)
	if e == nil && !s.unavailable && s.jobsFull() && s.regPendingJobs[r.jitRegKeyOf(tw)] == nil {
		// The background has no room for it (jitJobsMax), and nothing
		// asks a typed function to be compiled again: compiled on the
		// spot. A module's functions, linked at once, had filled it at
		// its fifth, and the rest ran in the typed interpreter for good --
		// zlib 2.6 times as long in the background as on the spot.
		s.onSpot = true
		e = r.jitRegFor(tw, t)
		s.onSpot = false
	}
	if e != nil && e.code != nil && !e.invalid {
		// Its calls enter it from now on, as tier-up's (setJITReg); one
		// compiled in the background installs itself so.
		tw.closureCode.setJITReg(e)
	}
}

// asmHeapKeep keeps h current as its buffer's bytes move or go
// (bufferChanged): native code reads its cell with no check of the epoch.
// The runtime holds h weakly: what native code reads h for is its typed
// code's, which holds it (typedExt's heap), as the code compiled from it
// holds the twin. Held strongly, every module a runtime had linked kept
// its heap for the runtime's life -- Octane's zlib its 128 MB buffer,
// long after the program had let it go and its code had been flushed.
func (r *Runtime) asmHeapKeep(h *asmHeap) {
	h.at(r)
	if len(r.asmHeaps) == cap(r.asmHeaps) {
		// The heaps collected let go of before the list grows.
		r.asmHeapsAt()
	}
	r.asmHeaps = append(r.asmHeaps, weak.Make(h))
}

// Heap is typed code's heap (ssa.HeapFeedback): its abi.HeapCell's
// address, or 0 for none.
func (f *jitRegFeedback) Heap() uintptr {
	if f.rc == nil || !f.rc.Typed {
		return 0
	}
	c := f.fb.cl.reg
	if c == nil || !c.typed || c.typedExt().heap == nil {
		return 0
	}
	return uintptr(unsafe.Pointer(c.typedExt().heap))
}

// RawMath is the computation of typed code's Math function at program pc
// (ssa.RawMathFeedback): the intrinsic of a call of that function of the
// realm's Math.
func (f *jitRegFeedback) RawMath(pc int) (ssa.Intrinsic, bool) {
	return jitRawMathOf(f.rc, f.p, pc)
}

// jitRawMathOf is RawMath's answer at pc of p, rc's program: of the code
// alone, which a snapshot's worker derives as the feedback does.
func jitRawMathOf(rc *bytecode.RegCode, p *ir.Program, pc int) (ssa.Intrinsic, bool) {
	if rc == nil || !rc.Typed || pc < 0 || pc >= len(p.Code) {
		return ssa.Intrinsic{}, false
	}
	in := &p.Code[pc]
	if in.Op != ir.Raw || in.Raw != ir.RawFMath || int(in.Key) >= len(bytecode.TMathNames) {
		return ssa.Intrinsic{}, false
	}
	switch name := bytecode.TMathNames[in.Key]; name {
	case "pow":
		return ssa.Intrinsic{Op: ssa.OpPowF64}, true
	case "atan2":
		return ssa.Intrinsic{Op: ssa.OpMathCall, Go: ssa.GoAtan2}, true
	default:
		op := asmMathOps[name]
		if op == 0 || int(op) >= len(unaryMath) {
			return ssa.Intrinsic{}, false
		}
		return ssa.Intrinsic{Op: ssa.OpMathCall, Go: ssa.GoMath, Fn: int(op)}, true
	}
}

// regWholeTyped is regWhole of typed code c's instruction w at rpc, by
// the typed table.
func (r *Runtime) regWholeTyped(f *frame, c *regCode, wb, rpc int, w bytecode.RInstr) (next int, ok bool, err error) {
	switch w.Op() {
	case bytecode.RRet, bytecode.RRetUndef:
		return 0, false, nil
	}
	st := r.regEnterTyped(f, c)
	if st.wb != wb {
		panic("vm: register frame's window moved")
	}
	next = regTypedTable[w.Op()](st.regs, w, rpc, st)
	if next < 0 && next != regDone {
		next = regTypedSlowTable[w.Op()](st.regs, w, ^next, st)
	}
	err = st.err
	r.regLeaveTyped(st)
	if next < 0 {
		if err == nil {
			panic("vm: typed instruction ended its frame without an error")
		}
		return 0, true, err
	}
	return next, true, nil
}

// jitTypedLower is typed code rc's lowering, of whatever kind is asked:
// its native callers' and Go's entries are one code.
func jitTypedLower(rc *bytecode.RegCode, fn *bytecode.Function) (*ir.Program, error) {
	p, err := jitcompile.LowerTyped(rc, fn)
	if err == nil {
		p.Checked = true
	}
	return p, err
}

// regTableTargets gives the call w at pc, of typed code, whose function is
// a function table's element (ttab_get, the instruction that last wrote
// the call's function register before it), the table's functions as its
// targets: called natively from the first compile, each checked by its
// object, as targets a call learned are. The table's functions are fixed
// by validation and linked with the function (jitTypedLinked). Learned a
// call of Go at a time, each a compile again, the calls through a table
// of four made by the micro-benchmarks' asm_table were Go's for most of a
// run: 45 ns a call, against 9 of the ordinary code's native calls.
func (f *jitRegFeedback) regTableTargets(t *jitRegTargets, pc int, w bytecode.RInstr, rpc int32, argc int, method bool) {
	rc, l := f.rc, f.fb.e
	if rc == nil || !rc.Typed || method || l == nil {
		return
	}
	fa := w.A()
	for q := int(rpc) - 1; q >= 0; q-- {
		x := rc.Code[q]
		if x.A() != fa {
			continue
		}
		c := int(x.C())
		if x.Op() != bytecode.TTabGet || c >= len(rc.Asm) || c >= len(f.fb.cl.upvalues) {
			return
		}
		r := f.fb.r
		tab := r.getUpval(f.fb.cl.upvalues[c])
		if !tab.IsObject() {
			return
		}
		for _, e := range r.objElems(tab.object()) {
			if isHole(e) || !e.IsObject() {
				continue
			}
			o := e.Object()
			fd := r.objFn(o)
			if fd == nil || fd.closure == nil || fd.bound {
				continue
			}
			cl, crc := jitTypedCallee(fd.closure)
			if crc == nil {
				continue
			}
			n := t.n
			f.regAddTarget(t, pc, argc, method, o, cl, crc, nil, 0, false, false)
			if t.n > n && !jitRegCallKnown(l, rpc, o) {
				l.took()
				l.nativeCalls = append(l.nativeCalls, jitLearn(rpc, cl, o))
			}
		}
		return
	}
}

// regTableEntries is, for the call w at pc of typed code whose function is
// a function table's element (ttab_get) of more functions than a call
// checks one by one (jitCallTargets), the table's functions as native
// code calls them by the call's index (ssa.CallSite's Table): the address
// of an abi.TableEntry for each, kept by the compile, and the table's
// length; 0 for any other call. An entry of a function native callers do
// not call -- an import's, one of no typed code -- has no link, and Go
// makes the call. Checked one by one, a table's first four functions
// were native calls and the rest Go's.
func (f *jitRegFeedback) regTableEntries(pc int, w bytecode.RInstr, argc int) (uintptr, int) {
	rc := f.rc
	if rc == nil || !rc.Typed || w.Op() != bytecode.RCallW {
		return 0, 0
	}
	rpc := int(f.p.Origin[pc])
	fa := w.A()
	for q := rpc - 1; q >= 0; q-- {
		x := rc.Code[q]
		if x.A() != fa {
			continue
		}
		c := int(x.C())
		if x.Op() != bytecode.TTabGet || c >= len(rc.Asm) || c >= len(f.fb.cl.upvalues) {
			return 0, 0
		}
		r := f.fb.r
		tab := r.getUpval(f.fb.cl.upvalues[c])
		if !tab.IsObject() {
			return 0, 0
		}
		elems := r.objElems(tab.object())
		if len(elems) <= jitCallTargets || len(elems) != rc.Asm[c].Len {
			return 0, 0
		}
		k := f.fb.keep()
		entries := make([]abi.TableEntry, len(elems))
		for i, e := range elems {
			if isHole(e) || !e.IsObject() {
				continue
			}
			o := e.Object()
			entries[i].Callee = uintptr(o)
			k.holders = append(k.holders, o)
			fd := r.objFn(o)
			if fd == nil || fd.closure == nil || fd.bound {
				continue
			}
			cl, crc := jitTypedCallee(fd.closure)
			if crc == nil || !r.jitRegCallable(o, cl, crc, argc) {
				continue
			}
			l := r.jitState().regLinkOf(cl, crc)
			k.links = append(k.links, l)
			k.inlined = append(k.inlined, cl)
			entries[i].Closure = uintptr(unsafe.Pointer(cl))
			entries[i].Link = uintptr(unsafe.Pointer(l))
		}
		k.tables = append(k.tables, entries)
		return uintptr(unsafe.Pointer(&entries[0])), len(entries)
	}
	return 0, 0
}

// jitTypedCallee is the closure and code a native call of typed code
// enters for cl, a function the call's binding holds: its twin and typed
// code where it is linked to them, else nil -- what is no function of the
// module, an import, Go calls.
func jitTypedCallee(cl *closure) (*closure, *regCode) {
	t := cl.regTyped
	if t == nil || t.typedExt().asmCl != nil && t.typedExt().asmCl != cl || t.typedExt().twin == nil {
		return nil, nil
	}
	return t.typedExt().twin, t
}

// jitTypedCross reports whether e, a call site's cache marked
// regCallCross, holds a twin and its typed code (asmTwin), which native
// code calls natively whatever its caller's kind: the interpreter enters
// it in a code entry of its own, since its context holds one table, but
// native code reads no table and its heap from the callee's own cell
// (ssa.HeapFeedback), and an exit of the callee's goes on in the typed
// interpreter from the frame Go makes of its level (runRegFor). Left to
// Go, each call of a module's function from ordinary native code had
// been a call of Go and a code entry: asm_fib's fib(10), 177 calls, paid
// 185 ns for it.
func jitTypedCross(e *regCallCache, c *regCode) bool {
	if e.rc == nil || !e.rc.typed || e.cl == nil || c != e.rc || e.callee == 0 {
		return false
	}
	return e.rc.typedExt().twin == e.cl
}

// jitTypedTwinOf reports whether tw is the twin of cl (asmTwin), whose
// function object is cl's: a native call of typed code checks cl's object
// and enters tw's code.
func jitTypedTwinOf(cl, tw *closure) bool {
	t := cl.regTyped
	return t != nil && t.typedExt().twin == tw
}

// blTypedDueMap is the typed pc map's word (closureCode's jitBLTypedMap)
// of a template whose typed code's baseline code was let go of while its
// module lives: no map, and the typed baseline table's resume stub, which
// reads it at the template's next dispatch through that table, notes the
// template as due (Runtime's blDue), clears the word and goes on in the
// typed table; Go's next stop makes the code again (blTypedDueOf).
const blTypedDueMap uintptr = 1

// blUsed reports whether u's typed baseline code was used since the last
// look, and clears the word that says so (tw.closureCode.jitBLUsed).
func (u *blTypedUse) blUsed() bool {
	if cc := u.users[0].Value(); cc != nil && cc.jitBLUsed != 0 {
		cc.jitBLUsed = 0
		return true
	}
	return false
}

// blTypedDead reports whether u's typed register code, or both its
// templates, or a closure it was made for, have been collected: its module
// dropped, whose code is given back and not made again.
func (u *blTypedUse) blTypedDead() bool {
	return u.rc.Value() == nil || u.users[0].Value() == nil && u.users[1].Value() == nil ||
		u.cls[0].Value() == nil || u.cls[1].Value() == nil
}

// blDropTyped lets go of u's typed baseline code: the templates given it
// go on in the typed table from their frames' next dispatch through the
// typed baseline table (its resume stub's), its bytes and pages given
// back. No frame is in the code meanwhile (blOnStack), which holds no
// native pc across an exit or a call of Go that runs script. Where due,
// the module lives and the templates are marked so (blTypedDueMap), to be
// given the code again at their next call; otherwise u goes from
// blTypedCodes.
func (s *jitState) blDropTyped(u *blTypedUse, due bool) {
	b := u.b
	if b == nil {
		return
	}
	m := uintptr(0)
	if due {
		m = blTypedDueMap
	}
	for _, w := range u.users {
		if cc := w.Value(); cc != nil && cc.jitBLTyped == b {
			cc.jitBLTyped, cc.jitBLTypedMap = nil, m
			blTypedOffSet(cc)
		}
	}
	s.blBytes -= b.bytes + 4*len(b.pcmap)
	u.b = nil
	b.code.Close()
	if due {
		u.dropped = true
		s.blTypedDropped++
	} else {
		s.blForgetTyped(u)
	}
	s.blTypedRequeue()
}

// blForgetTyped removes u, which holds no code, from blTypedCodes, and
// clears the mark of its templates still marked due.
func (s *jitState) blForgetTyped(u *blTypedUse) {
	for _, w := range u.users {
		if cc := w.Value(); cc != nil && cc.jitBLTyped == nil && cc.jitBLTypedMap == blTypedDueMap {
			cc.jitBLTypedMap = 0
			blTypedOffSet(cc)
		}
	}
	if u.waiting {
		u.waiting = false
		s.blTypedWaiting--
	}
	if i := u.idx; i >= 0 && i < len(s.blTypedCodes) && s.blTypedCodes[i] == u {
		if u.dropped {
			u.dropped = false
			s.blTypedDropped--
		}
		last := len(s.blTypedCodes) - 1
		if i != last {
			moved := s.blTypedCodes[last]
			s.blTypedCodes[i] = moved
			moved.idx = i
		}
		s.blTypedCodes[last] = nil
		s.blTypedCodes = s.blTypedCodes[:last]
	}
	u.idx = -1
	u.rc = weak.Pointer[regCode]{}
	u.users = [2]weak.Pointer[closureCode]{}
	u.cls = [2]weak.Pointer[closure]{}
}

// blTypedRequeue hands the templates whose code waits for room
// (blTypedUse's waiting) back to the due ring, now that code was let go
// of: their compile is asked again at Go's next stop. Where the ring is
// full, a template is marked due again (blTypedDueMap), and its next call
// notes it.
func (s *jitState) blTypedRequeue() {
	r := s.rt
	if s.blTypedWaiting == 0 || r == nil {
		return
	}
	for _, u := range s.blTypedCodes {
		if !u.waiting {
			continue
		}
		u.waiting = false
		s.blTypedWaiting--
		if cc := u.users[0].Value(); cc != nil && r.blDueN < len(r.blDue) {
			r.blDue[r.blDueN] = cc
			r.blDueN++
			if r.blDuePoll == 1 {
				r.setBackEdges(1)
				r.callsWithin(1)
			}
		} else {
			for _, w := range u.users {
				if cc := w.Value(); cc != nil && cc.jitBLTyped == nil {
					cc.jitBLTypedMap = blTypedDueMap
					blTypedOffSet(cc)
				}
			}
		}
		if s.blTypedWaiting == 0 {
			return
		}
	}
}

// blTypedDueOf makes again, at Go's stop that drains the due ring
// (blDueOf), the typed baseline code of cc's typed code, let go of while
// its module lives and asked for by its next call (blTypedDueMap): as
// its first compile made it, within the tier's bound. It reports whether
// cc is such a template. A compile that finds no room waits for room let
// go of (blTypedRequeue), its templates on the typed table meanwhile.
func (r *Runtime) blTypedDueOf(cc *closureCode) bool {
	s := r.jit
	if s == nil || s.blTypedDropped == 0 || cc.jitBLTyped != nil {
		return false
	}
	var u *blTypedUse
	for _, x := range s.blTypedCodes {
		if x.dropped && (x.users[0].Value() == cc || x.users[1].Value() == cc) {
			u = x
			break
		}
	}
	if u == nil {
		return false
	}
	if u.waiting {
		return true
	}
	t, tw, cl := u.rc.Value(), u.cls[0].Value(), u.cls[1].Value()
	if t == nil || tw == nil || cl == nil || u.blTypedDead() || !r.jitEnabled || !r.runNative {
		return true
	}
	if !r.blTypedCompile(cl, tw, t, u) {
		for _, w := range u.users {
			if c := w.Value(); c != nil && c.jitBLTyped == nil {
				c.jitBLTypedMap = 0
				blTypedOffSet(c)
			}
		}
		if u.idx >= 0 && !u.waiting {
			u.waiting = true
			s.blTypedWaiting++
		}
	}
	return true
}

// blReleaseTyped gives back, as the state is released (releaseJIT), the
// typed codes' baseline code no active frame is running or returns into:
// the templates given it run their typed code on the typed table again.
func (s *jitState) blReleaseTyped() {
	for i := len(s.blTypedCodes) - 1; i >= 0; i-- {
		u := s.blTypedCodes[i]
		if u.b == nil {
			s.blForgetTyped(u)
			continue
		}
		if !s.blOnStack(u.b) {
			s.blDropTyped(u, false)
		}
	}
}

// blDropTypedDead lets go of u, whose module or templates were collected,
// and its typed baseline code, if it still has it and no frame returns into
// it (blDropDead's rule).
func (s *jitState) blDropTypedDead(u *blTypedUse) {
	switch {
	case u.b == nil:
		s.blForgetTyped(u)
	case !s.blOnStack(u.b):
		s.blDropTyped(u, false)
	}
}

// blFlushTyped drops, at the flush's look (blFlush), typed baseline code
// whose module was collected, and lets go of typed baseline code that
// went unused for flushAge ticks and that no frame returns into, its
// templates given it again at their next call.
func (s *jitState) blFlushTyped(tick uint64) {
	for i := len(s.blTypedCodes) - 1; i >= 0; i-- {
		u := s.blTypedCodes[i]
		if u.blTypedDead() {
			s.blDropTypedDead(u)
			continue
		}
		if u.b == nil {
			continue
		}
		if u.blUsed() {
			u.tick, u.epoch = tick, s.epoch()
			continue
		}
		if tick >= u.tick+s.flushAge() && !s.blOnStack(u.b) {
			s.blDropTyped(u, true)
		}
	}
}

// blTypedVictims drops the typed baseline code of collected modules and
// adds aged typed baseline code to v for blMakeRoom's reclaiming, the
// least recently used first (reclaim, blReclaimTyped).
func (s *jitState) blTypedVictims(v []jitVictim, last, now uint64) []jitVictim {
	for i := len(s.blTypedCodes) - 1; i >= 0; i-- {
		u := s.blTypedCodes[i]
		if u.blTypedDead() {
			s.blDropTypedDead(u)
			continue
		}
		if u.b == nil {
			continue
		}
		if u.blUsed() {
			u.epoch = max(u.epoch, last)
		}
		if u.epoch+jitCodeAge > now && !s.settling {
			continue
		}
		b := u.b
		v = append(v, jitVictim{tu: u, class: jitVictimBaseline, used: u.epoch, serial: u.serial, bytes: b.bytes + 4*len(b.pcmap)})
	}
	return v
}

// blReclaimTyped lets go of u's typed baseline code, a victim
// blTypedVictims listed, if it still has it and no frame returns into it
// (reclaim): its templates are given it again at their next call.
func (s *jitState) blReclaimTyped(u *blTypedUse) {
	if u.b != nil && u.idx >= 0 && !s.blOnStack(u.b) {
		s.blDropTyped(u, true)
	}
}
