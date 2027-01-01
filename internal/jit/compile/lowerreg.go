package compile

import (
	"fmt"
	"maps"
	"math/bits"
	"slices"
	"sync"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/crash"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// The lowering of register code (bytecode.RegCode) into the slot IR, the
// JIT's front end (internal/jit/README.md, "Register code and its
// lowering"). A register is a slot:
// the program's first Regs slots are the frame's registers, its states
// have no operands (every Depth 0), and most register instructions are one
// IR instruction with their operands named. A register instruction that
// does several things is several IR instructions of the same origin
// (ir.Program's Origin), which keep the atomicity rule: what may leave does
// so before anything of the instruction has committed, and what follows a
// commit is Generic. Past the registers are the captured bindings' slots
// (UpvalueBase) and the expansions' scratch slots, which no state holds.

// LowerReg lowers fn's register code rc for the new pipeline's entry. What
// it does not lower it refuses, with the reason by its kind.
func LowerReg(rc *bytecode.RegCode, fn *bytecode.Function) (*ir.Program, error) {
	return lowerRegRecovered(rc, fn, lowering{ssa: true})
}

// LowerRegCold is LowerReg with a scratch of its own (regScratch), made
// for it and let go of, not the one the process's lowerings keep
// (regScratchPool): what it allocates is the same at every call, whatever
// lowerings ran before it -- the pool keeps the scratch in a slot of the
// processor the lowering ran on, which one on another finds empty -- as
// the build's and the backend's are, each in a workspace of its own. A
// measure of a lowering's memory uses it (vm's TestJITCompileLinear).
func LowerRegCold(rc *bytecode.RegCode, fn *bytecode.Function) (*ir.Program, error) {
	return lowerRegRecovered(rc, fn, lowering{ssa: true, cold: true})
}

// LowerRegHot is LowerReg for a function its callers have shown to be hot.
func LowerRegHot(rc *bytecode.RegCode, fn *bytecode.Function) (*ir.Program, error) {
	return lowerRegRecovered(rc, fn, lowering{ssa: true, hot: true})
}

// LowerRegInline is LowerReg for a native callee or an inlined one.
func LowerRegInline(rc *bytecode.RegCode, fn *bytecode.Function) (*ir.Program, error) {
	return lowerRegRecovered(rc, fn, lowering{ssa: true, callee: true})
}

// LowerRegForwardWith is LowerRegInline, with hints, for a callee that
// hands its arguments on, f.apply(x, arguments) (apply_args), inlined
// where its caller knows what it forwards to: its apply_args is the
// inliner's to make the call of f
// with the call's own arguments (ssa.InlineSite's Forward), not one that
// reads them from the frame's context (ir.Program's Forwards).
func LowerRegForwardWith(rc *bytecode.RegCode, fn *bytecode.Function, h Hints) (*ir.Program, error) {
	if fn == nil || !forwardsNatively(fn) {
		return nil, refuse(-1, "not a forwarding function")
	}
	return lowerRegRecovered(rc, fn, lowering{ssa: true, callee: true, forward: true, hints: h})
}

// LowerRegWith is LowerReg with hints, whose PCs are register pcs: what
// the function's native code learned at its exits.
func LowerRegWith(rc *bytecode.RegCode, fn *bytecode.Function, h Hints) (*ir.Program, error) {
	return lowerRegRecovered(rc, fn, lowering{ssa: true, hints: h})
}

// LowerRegHotWith is LowerRegHot with hints, as LowerRegWith's.
func LowerRegHotWith(rc *bytecode.RegCode, fn *bytecode.Function, h Hints) (*ir.Program, error) {
	return lowerRegRecovered(rc, fn, lowering{ssa: true, hot: true, hints: h})
}

// LowerRegInlineWith is LowerRegInline with hints, as LowerRegWith's.
func LowerRegInlineWith(rc *bytecode.RegCode, fn *bytecode.Function, h Hints) (*ir.Program, error) {
	return lowerRegRecovered(rc, fn, lowering{ssa: true, callee: true, hints: h})
}

// regHinted reports whether the program's instruction of register pc rpc
// is one of pcs, a hint's register pcs (sorted ascending when len >= 32),
// adding to *steps the entries it looked at (ir.Program's HintSteps).
func regHinted(pcs []int32, rpc uint32, steps *int) bool {
	return len(pcs) != 0 && regHintedSlow(pcs, rpc, steps)
}

//go:noinline
func regHintedSlow(pcs []int32, rpc uint32, steps *int) bool {
	if len(pcs) < 32 {
		*steps += len(pcs)
		return slices.Contains(pcs, int32(rpc))
	}
	*steps += bits.Len(uint(len(pcs)))
	_, ok := slices.BinarySearch(pcs, int32(rpc))
	return ok
}

// regSoleOrigin reports whether p's instruction pc is the only one its
// register instruction was lowered to (ir.Program's Origin).
func regSoleOrigin(p *ir.Program, pc int) bool {
	o := p.Origin
	return (pc == 0 || o[pc-1] != o[pc]) && (pc+1 == len(o) || o[pc+1] != o[pc])
}

// regHints applies h, by register pc, to p: an addition that met a
// string Go's, and an element access that met what is no number read as it
// is (ir's Reference), before the reads each takes are decided
// (selectNumericProperties); then, after them, an element read that met
// strings read as it is too. It returns the program pcs of the
// element reads that read strings (Hints' StringReads), whose additions
// stringConcats has Go make. An addition the compiler marked an append to
// an upvalue (RAdd's RAddAppend) may grow the string the
// binding alone holds in place (Owned), as the interpreter's rsAdd does:
// unmarked, a closure's s += x had made a new string at each call.
func regHints(rc *bytecode.RegCode, p *ir.Program, h Hints, after bool) []int32 {
	var strs []int32
	steps := &p.HintSteps
	for pc := range p.Code {
		in := &p.Code[pc]
		if p.Maps[pc].Depth < 0 {
			continue
		}
		rpc := p.Origin[pc]
		switch {
		case !after && (in.Op == ir.Binary || in.Op == ir.StringAdd) && regHinted(h.WholeOps, rpc, steps) && regSoleOrigin(p, pc):
			// An operator that met an object (Hints' WholeOps): run whole,
			// a string's addition among them -- append's too.
			if host := regHostAt(rc, int(rpc)); host.Whole {
				if form, ok := regOperates(rc.Code[rpc]); ok && !rc.Typed {
					// An operator of two values, which it says and passes:
					// an append's, or a prepend's, the string its register
					// alone holds among them (Form).
					host.Operate, host.Operator, host.Form, host.Left, host.Right = true, ir.Add, form, in.Left, in.Right
					if in.Op == ir.Binary {
						host.Operator = in.Operator
					}
				}
				*in = host
			}
		case !after && (in.Op == ir.Unary || in.Op == ir.Update && !in.Postfix) && regHinted(h.WholeOps, rpc, steps) && regSoleOrigin(p, pc):
			// An operator of one operand that met an object, made as one of
			// two (ir.Form); x | 0 as itself.
			host := regHostAt(rc, int(rpc))
			if s := regOneForm(rc.Code[rpc]); !rc.Typed && host.Whole && (s != ir.FormNone || in.Operator == ir.Int32) {
				o, k := ir.BitOr, 0.0
				if s != ir.FormNone {
					o, k = s.Pair()
				}
				host.Operate, host.Operator, host.Form, host.Left, host.Right = true, o, s, in.Left, number(k)
				*in = host
			}
		case !after && in.Op == ir.Branch && regHinted(h.WholeOps, rpc, steps) &&
			(in.Operator == ir.Eq && !in.Strict && regLooseEq(rc.Code[rpc].Op()) && regSoleOrigin(p, pc) || regRelational(rc.Code[rpc].Op()) && regWholeBranch(p, pc)):
			// A loose equality that compared an object with a primitive, a
			// relational comparison that met an object: compared whole by
			// Go, which may run the object's conversion, the branch taken
			// on its answer.
			in.Whole = true
		case !after && in.Op == ir.Binary && in.Operator == ir.Add && regHinted(h.StringAdds, rpc, steps):
			w := rc.Code[rpc]
			*in = ir.Instruction{Op: ir.StringAdd, Left: in.Left, Right: in.Right, Dest: in.Dest, Generic: in.Generic,
				Owned: w.Op() == bytecode.RAdd && w.X()&bytecode.RAddAppend != 0}
		case !after && (in.Op == ir.ArrayRead || in.Op == ir.ArrayWrite) && regHinted(h.ElementReads, rpc, steps):
			// Read as it is, and the key of either.
			in.Reference = true
		case after && in.Op == ir.ArrayRead && regHinted(h.StringReads, rpc, steps):
			in.Reference = true
			strs = append(strs, int32(pc))
		}
	}
	return strs
}

// LowerRegKindsWith lowers fn's register code rc with hints h at once for
// an entry (LowerRegWith), a function shown to be hot (LowerRegHotWith)
// and a callee (LowerRegInlineWith), which differ only in what they
// refuse: the program those that take it share, the program each would
// have been lowered to alone, and each kind's refusal, its own lowering's.
func LowerRegKindsWith(rc *bytecode.RegCode, fn *bytecode.Function, h Hints) (p *ir.Program, entry, hot, callee error) {
	errs := []error{nil, nil, nil}
	p = lowerRegKindsRecovered(rc, fn, []lowering{{ssa: true, hints: h}, {ssa: true, hot: true, hints: h}, {ssa: true, callee: true, hints: h}}, errs)
	return p, errs[0], errs[1], errs[2]
}

// lowerRegRecovered turns a panic in the lowering into a refusal.
func lowerRegRecovered(rc *bytecode.RegCode, fn *bytecode.Function, m lowering) (*ir.Program, error) {
	errs := []error{nil}
	p := lowerRegKindsRecovered(rc, fn, []lowering{m}, errs)
	if errs[0] != nil {
		return nil, errs[0]
	}
	return p, nil
}

// lowerRegKindsRecovered is lowerRegLits of the kinds ms, a panic the
// refusal of each not refused before it.
func lowerRegKindsRecovered(rc *bytecode.RegCode, fn *bytecode.Function, ms []lowering, errs []error) (p *ir.Program) {
	defer func() {
		if v := recover(); v != nil {
			p = regRefused(errs, crash.Of(v))
		}
	}()
	return lowerRegLits(rc, regView(rc, fn), ms, nil, errs)
}

// regView is fn as rc's instructions see it: code compiled at the
// function's first call (bytecode.RegLater) keeps its names, constants
// and property sites -- the function's own and those it adds -- in rc
// (RegCode.Names), and leaves the Function's, shared by then, as they
// were. The view's VMCode is nil, which the lowering never reads: a
// callee a background compile inlines may be making its first run on the
// runtime's goroutine, which stores fn's (bytecode's CopyWithoutVMCode).
func regView(rc *bytecode.RegCode, fn *bytecode.Function) *bytecode.Function {
	if rc == nil || fn == nil || rc.Names == nil && rc.Constants == nil && rc.PropSites == 0 {
		return fn
	}
	view := fn.CopyWithoutVMCode()
	if rc.Names != nil {
		view.Names = rc.Names
	}
	if rc.Constants != nil {
		view.Constants = rc.Constants
	}
	if rc.PropSites != 0 {
		view.PropSites = rc.PropSites
	}
	return view
}

// regLowering is one register function's lowering in progress.
type regLowering struct {
	rc *bytecode.RegCode
	fn *bytecode.Function
	m  lowering
	pc int
	// code and origin are the program's instructions so far, and patch
	// marks those whose Target is a register pc, until it is an index.
	code   []ir.Instruction
	origin []uint32
	patch  []bool
	// scratch is the first scratch slot, used how many the current
	// register instruction has taken, most the most any has.
	scratch, used, most int
	// this is a derived constructor's this slot, past the captured
	// bindings, before the scratch slots, or -1 (ir.Program's This); joins
	// marks, in one, the register pcs more than one way reaches.
	this  int
	joins []bool
	// lits are the regexp_lit calls lowered as calls of their literal's
	// method (regexpLit), by register pc; litHosts those lowered as Go's whole,
	// their window's registers live past them.
	lits     []int
	litHosts map[int]bool
	// ins counts, by register pc, the jumps and handlers that reach it,
	// not the instruction before falling to it (regJumpIns).
	ins []int
	// lastBack is, by register pc, the last reachable instruction that
	// jumps back to it, -1 for none (lastBackOf).
	lastBack []int
	// typed says the code is typed code (LowerTyped), whose branches its
	// own successors name (typedSuccessors).
	typed bool
	// past is the register pc after the loads of the boolean boolBranch
	// lowered last: those before it are Nops.
	past int
	// hintSteps are the hints' entries the lowering looked at so far
	// (ir.Program's HintSteps).
	hintSteps int
}

// regScratch is what a lowering grows its program's instructions and analysis
// tables in (regLowering's code, origin, patch, reach, jump counts, starts,
// and liveRegs workspaces). Programs take independent copies of what they keep;
// none of these slices hold pointers. It is kept from one lowering for the
// next (regScratchPool), except under LowerRegCold.
type regScratch struct {
	_          [0]func()
	code       []ir.Instruction
	origin     []uint32
	patch      []bool
	reach      []bool
	queue      []int
	ins        []int
	lastBack   []int
	start      []int
	lb         ir.LiveBuilder
	ops        []ir.LiveOp
	opAt       []int32
	all        []bool
	falls      []bool
	far        []int32
	stepped    []int32
	unread     []ir.LiveOp
	starts     []bool
	blockStart []int32
	blockOf    []int32
	in         []ir.LiveSet
	predAt     []int32
	preds      []int32
	fill       []int32
	dirty      []bool
	roots      []ir.LiveSet
}

//go:noinline
func growBools(s *[]bool, n int) []bool {
	if cap(*s) < n {
		*s = make([]bool, n)
		return *s
	}
	b := (*s)[:n]
	clear(b)
	*s = b
	return b
}

//go:noinline
func growInts(s *[]int, n int, zero bool) []int {
	if cap(*s) < n {
		*s = make([]int, n)
		return *s
	}
	b := (*s)[:n]
	if zero {
		clear(b)
	}
	*s = b
	return b
}

//go:noinline
func growInt32s(s *[]int32, n int, zero bool) []int32 {
	if cap(*s) < n {
		*s = make([]int32, n)
		return *s
	}
	b := (*s)[:n]
	if zero {
		clear(b)
	}
	*s = b
	return b
}

//go:noinline
func growLiveSets(s *[]ir.LiveSet, n int, zero bool) []ir.LiveSet {
	if cap(*s) < n {
		*s = make([]ir.LiveSet, n)
		return *s
	}
	b := (*s)[:n]
	if zero {
		clear(b)
	}
	*s = b
	return b
}

// trim keeps code, origin and patch, emptied, in s for the next lowering,
// or lets all of s go where any of its tables grew past what most
// functions need, so that the pool keeps no huge function's tables.
//
//go:noinline
func (s *regScratch) trim(code []ir.Instruction, origin []uint32, patch []bool) {
	const maxCap = 65536
	if cap(code) > maxCap || cap(s.ops) > maxCap*2 || cap(s.far) > maxCap*2 || cap(s.preds) > maxCap*2 || s.lb.Bytes() > 512<<10 ||
		max(cap(s.reach), cap(s.queue), cap(s.ins), cap(s.start), cap(s.in), cap(s.roots), cap(s.opAt), cap(s.blockOf)) > maxCap*2 {
		*s = regScratch{}
		return
	}
	s.code, s.origin, s.patch = code[:0], origin[:0], patch[:0]
}

// regScratchPool holds the scratch no lowering has. Separate runtimes
// lower at once, each lowering with one of its own.
var regScratchPool = sync.Pool{New: func() any { return new(regScratch) }}

// emit appends in, of the current register instruction's origin; a
// Target it has is a register pc where jump is set.
func (l *regLowering) emit(in ir.Instruction, jump bool) {
	l.code = append(l.code, in)
	l.origin = append(l.origin, uint32(l.pc))
	l.patch = append(l.patch, jump)
}

// loopTest finds the test of the loop the jump at pc enters: register
// code's loops test at their end -- jmp to the test, the body, the test
// and its branch back to the body, which the interpreter runs one branch
// of each turn -- and the interpreter's back edge, where native code is
// entered by on-stack replacement, is that branch's, at the body's first
// instruction. As it is, that loop has two ways in, the test's from the
// jump and the body's from the entry, and no header that every turn
// passes but the body's, which the jump bypasses: the builder's loop of
// the body's header (ssa's back edges, by pc) reached back to the
// function's start, and the values the loop carries were phis of two
// blocks, the test's not a header's -- not unboxed past the loop, boxed at
// every turn for a use after it, and no loop pass saw them. So the test is
// also lowered in place of the jump (lowerLoopTest), its branch the other
// way, to the loop's end, as compilers rotate a loop: the body's first
// instruction is then the header of a loop with one way in, the entry's
// and the copy's.
//
// The test is what the jump reaches before the body: its instructions
// from t to the last that goes back to the body (lastBackOf), each going on
// only forward -- to the next, past it within the test or out of the
// loop, or to the body, as an || in the test does -- and ending in one of
// three ways into the body:
//
//   - a branch back to the body, b, made the other way in the copy, to
//     b+1, the loop's end (back is pc+1);
//   - a far branch, the body past its 16 bits of offset (regcomp's
//     gen.jump): b taken to a jmp of 32 bits to the body at b+2, past a
//     jmp to the loop's end at b+1 -- made the other way to b+1 too (back
//     is b+2);
//   - a jmp to the body, which the instruction before it, b, goes on to:
//     a loop with no test, for (;;), or a test that ends in a branch out
//     of the loop. The copy goes on into the body as b did (back is that
//     jmp, b+1; b is t-1 for a test of none).
//
// Left as they were, the last two had their bodies entered by the entry
// and their tests by the jump, neither block on every way into the other,
// and no loop pass saw the loop: the 16,000 string additions of a loop
// of 8,000 statements were made one by one, not by a builder. And a test
// with an || had been copied to its first branch to the body only, the
// copy going on into the test's rest, which the loop's turns run too.
//
// t is the test's first register pc, b its last, and back the
// instruction it jumps to the body by: a jump of the copy's to back goes
// to the body. invert says the copy's last branch is made the other way.
// Every instruction from t to b is reachable, in the jump's handler, and
// none suspends or is a step Go may take elsewhere (an iterator's).
func (l *regLowering) loopTest(pc int, reach []bool) (t, b, back int, invert, ok bool) {
	rc := l.rc
	w := rc.Code[pc]
	if w.Op() != bytecode.RJmp {
		return 0, 0, 0, false, false
	}
	t = regTarget(pc, int32(w.BC()))
	e := l.lastBack[pc+1]
	if t <= pc+1 || t >= len(rc.Code) || e < t {
		return 0, 0, 0, false, false
	}
	h := rc.HandlerAt(pc)
	var sbuf [4]int
	succ := l.successors(e, sbuf[:0])
	switch {
	case len(succ) == 2 && succ[0] == e+1 && succ[1] == pc+1:
		b, back, invert = e, pc+1, true
	case rc.Code[e].Op() != bytecode.RJmp:
		return 0, 0, 0, false, false
	case e-2 >= t && rc.Code[e-1].Op() == bytecode.RJmp && slices.Equal(l.successors(e-2, sbuf[:0]), []int{e - 1, e}):
		b, back, invert = e-2, e, true
	case e == t || slices.Contains(l.successors(e-1, sbuf[:0]), e):
		b, back = e-1, e
	default:
		return 0, 0, 0, false, false
	}
	if rc.HandlerAt(e) != h {
		return 0, 0, 0, false, false
	}
	for k := t; k <= b; k++ {
		x := rc.Code[k]
		if !reach[k] || rc.HandlerAt(k) != h || regGoBranches(x) {
			return 0, 0, 0, false, false
		}
		switch x.Op() {
		case bytecode.RIterNext, bytecode.RAwait, bytecode.RYield, bytecode.RYieldStar, bytecode.REndParams, bytecode.RGenEntry, bytecode.RIterResume:
			return 0, 0, 0, false, false
		}
		succ := l.successors(k, sbuf[:0])
		if len(succ) == 0 {
			return 0, 0, 0, false, false
		}
		for _, s := range succ {
			if s <= k && s != pc+1 {
				return 0, 0, 0, false, false
			}
		}
	}
	return t, b, back, invert, true
}

// successors is where the instruction at pc goes on to, as register
// code's or as typed code's (typedSuccessors).
func (l *regLowering) successors(pc int, buf []int) []int {
	if l.typed {
		return append(buf, typedSuccessors(l.rc, pc)...)
	}
	return regSuccessorsInto(l.rc, pc, l.rc.Code[pc], buf)
}

// lastBackOf is, by register pc, the last reachable instruction of l's
// code that jumps back to it -- to it or before itself -- -1 for none.
func (l *regLowering) lastBackOf(reach []bool, buf *[]int) []int {
	last := growInts(buf, len(l.rc.Code)+1, false)
	for i := range last {
		last[i] = -1
	}
	var sbuf [4]int
	for pc := range l.rc.Code {
		if !reach[pc] {
			continue
		}
		for _, t := range l.successors(pc, sbuf[:0]) {
			if t >= 0 && t <= pc {
				last[t] = pc
			}
		}
	}
	return last
}

// lowerLoopTest lowers the jump at pc into the loop whose test is t to b
// (loopTest) as a copy of the test: a Nop of the jump's, then the test's
// instructions, of their own origins, their jumps inside it to the copy's
// and their jumps to back to the body, and where invert says, its branch
// back to the body made the other way, to the loop's end, past b, so that
// it goes on into the body, which is next. Where the lowering of the
// test's last instruction does not end in that branch, or, not inverted,
// does not go on to the next, nothing is copied and it reports false.
func (l *regLowering) lowerLoopTest(pc, t, b, back int, invert bool, lower func(int) bool) bool {
	mark, lits := len(l.code), len(l.lits)
	l.emit(ir.Instruction{Op: ir.Nop}, false)
	at := make([]int, max(b-t+1, 0))
	undo := func() bool {
		l.pc, l.used = pc, 0
		l.code, l.origin, l.patch, l.lits = l.code[:mark], l.origin[:mark], l.patch[:mark], l.lits[:lits]
		return false
	}
	for k := t; k <= b; k++ {
		at[k-t] = len(l.code)
		l.pc, l.used = k, 0
		if !lower(k) {
			return undo()
		}
	}
	l.pc, l.used = pc, 0
	last := len(l.code) - 1
	if in := &l.code[last]; invert {
		if in.Op != ir.Branch || !l.patch[last] || in.Target != back || l.origin[last] != uint32(b) {
			return undo()
		}
		in.When, in.Target = !in.When, b+1
	} else if b >= t && (l.origin[last] != uint32(b) || in.Op == ir.Jump || in.Op == ir.Return) {
		return undo()
	}
	for i := mark; i < len(l.code); i++ {
		if !l.patch[i] {
			continue
		}
		switch x := l.code[i].Target; {
		case x > t && x <= b:
			l.code[i].Target, l.patch[i] = at[x-t], false
		case x == back:
			l.code[i].Target = pc + 1
		}
	}
	return true
}

// lowerOne lowers register code's instruction at pc (lower), for a
// copy of a loop's test.
func (l *regLowering) lowerOne(pc int) bool {
	l.lower(pc)
	return true
}

// regJumpIns counts, by register pc, the jumps of rc's reachable code
// and the handlers that go there.
func regJumpIns(rc *bytecode.RegCode, reach []bool, buf *[]int) []int {
	var ins []int
	if buf != nil {
		ins = growInts(buf, len(rc.Code)+1, true)
	} else {
		ins = make([]int, len(rc.Code)+1)
	}
	var sbuf [4]int
	for pc, w := range rc.Code {
		if !reach[pc] {
			continue
		}
		for _, t := range regSuccessorsInto(rc, pc, w, sbuf[:0]) {
			if t != pc+1 && t >= 0 && t < len(ins) {
				ins[t]++
			}
		}
	}
	for _, h := range rc.Handlers {
		if int(h.To) < len(ins) {
			ins[h.To]++
		}
	}
	return ins
}

// boolBranch lowers, at pc, the register code a comparison's boolean
// value compiles to -- a compare-and-branch to pc+3, load_false or
// load_true to a register, a jump to pc+4, the other boolean to the
// register at pc+3, which nothing else jumps into -- as the comparison
// it is: the comparison's Binary to the register, negated where the
// branch's way makes it so, and a jump past the loads, which are left
// unreached. Lowered as the branches, the boolean was a phi of two
// constants that a test of it, a callback's result's, branched on again;
// as the comparison, it is what a branch on it takes as its condition. An
// exit at the comparison
// runs the compare-and-branch again, which the interpreter goes on from
// to the loads. The loads and the jump are Nops (past), which native code
// falls through to pc+4, so that the comparison, the register's copies
// and what reads it are one block: an operator
// of the boolean takes its number natively (ir.Instruction's Bools,
// markBools), where a jump to pc+4 had begun a block there and the
// operator, not knowing it a boolean, deoptimized at it -- Emscripten's
// code ORs and ANDs comparisons, and Octane's zlib's largest function
// deoptimized at one after another, each compile of it a second's.
// Where the branch's lowering is not a Branch to pc+3 of an operator a
// Binary has, or is a loose equality Go compares whole, nothing is
// lowered and it reports false.
func (l *regLowering) boolBranch(pc int, reach []bool) bool {
	rc := l.rc
	if pc+4 >= len(rc.Code) {
		return false
	}
	w := rc.Code[pc]
	if regLooseEq(w.Op()) && regHinted(l.m.hints.WholeOps, uint32(pc), &l.hintSteps) {
		// A loose equality Go compares whole (Hints' WholeOps): the
		// branch it goes on from (regHints).
		return false
	}
	var sbuf [4]int
	succ := regSuccessorsInto(rc, pc, w, sbuf[:0])
	if len(succ) != 2 || succ[0] != pc+1 || succ[1] != pc+3 {
		return false
	}
	x, j, y := rc.Code[pc+1], rc.Code[pc+2], rc.Code[pc+3]
	loads := func(a, b bytecode.ROp) bool {
		return a == bytecode.RLoadTrue && b == bytecode.RLoadFalse || a == bytecode.RLoadFalse && b == bytecode.RLoadTrue
	}
	if !loads(x.Op(), y.Op()) || x.A() != y.A() || j.Op() != bytecode.RJmp || regTarget(pc+2, int32(j.BC())) != pc+4 {
		return false
	}
	for q := pc + 1; q <= pc+4; q++ {
		if !reach[q] {
			return false
		}
	}
	if l.ins[pc+1] != 0 || l.ins[pc+2] != 0 || l.ins[pc+3] != 1 {
		return false
	}
	mark, lits := len(l.code), len(l.lits)
	l.pc, l.used = pc, 0
	l.lower(pc)
	last := len(l.code) - 1
	in := l.code[last]
	switch {
	case last < mark || in.Op != ir.Branch || !l.patch[last] || in.Target != pc+3:
	case in.Operator == ir.Eq || in.Operator == ir.Lt || in.Operator == ir.Le || in.Operator == ir.Gt || in.Operator == ir.Ge:
		r := int(x.A())
		if in.When != (y.Op() == bytecode.RLoadTrue) {
			// Negated: the comparison to a scratch slot, which commits
			// nothing, and its negation to the register, the origin's one
			// write and its last -- the comparison written to the register
			// first, the Not, which may leave, came after a write the
			// interpreter would make again (the atomicity rule).
			t := l.temp()
			l.code[last] = ir.Instruction{Op: ir.Binary, Operator: in.Operator, Left: in.Left, Right: in.Right, Dest: t, Strict: in.Strict}
			l.patch[last] = false
			l.emit(ir.Instruction{Op: ir.Unary, Operator: ir.Not, Left: ir.Slot(t), Dest: r}, false)
		} else {
			l.code[last] = ir.Instruction{Op: ir.Binary, Operator: in.Operator, Left: in.Left, Right: in.Right, Dest: r, Strict: in.Strict}
			l.patch[last] = false
		}
		l.past = pc + 4
		return true
	}
	l.code, l.origin, l.patch, l.lits = l.code[:mark], l.origin[:mark], l.patch[:mark], l.lits[:lits]
	return false
}

// regexpLit lowers regexp_lit at pc, w, that calls -- /x/.exec(s) or
// /x/.test(s), RLitCall -- as a call of the literal's method: the
// literal's RegExp from its pool (ObjectLiteral), its method read
// (ReferenceRead), both in scratch slots, the argument copied past them,
// and the call of the method in that window (a Window Host), its value to
// R[B] -- nothing committed before the call, so that an exit anywhere runs
// the instruction whole again, as the interpreter makes it. The window's
// registers, R[A] and R[A+1], are not written: where they are live past
// the instruction (litHosts, lowerRegLits' check), or the method's name is
// not the function's, it reports false and the instruction is Go's whole.
func (l *regLowering) regexpLit(pc int, w bytecode.RInstr) bool {
	x := w.X()
	if l.litHosts[pc] {
		return false
	}
	name := "exec"
	if x&bytecode.RLitTest != 0 {
		name = "test"
	}
	key := slices.Index(l.fn.Names, name)
	if key < 0 {
		return false
	}
	a := w.A()
	if x&bytecode.RLitCall == 0 {
		// One that does not call: the literal and its method to the
		// window, R[A+1] and R[A], for the call_method_w after it --
		// the read first, which may run a getter, then only copies.
		method, lit := l.temp(), l.temp()
		l.emit(ir.Instruction{Op: ir.ObjectLiteral, Dest: lit}, false)
		l.emit(ir.Instruction{Op: ir.ReferenceRead, Left: ir.Slot(lit), Dest: method, Key: uint32(key)}, false)
		l.emit(ir.Instruction{Op: ir.Copy, Dest: int(a) + 1, Left: ir.Slot(lit)}, false)
		l.emit(ir.Instruction{Op: ir.Copy, Dest: int(a), Left: ir.Slot(method)}, false)
		return true
	}
	method, lit, arg := l.temp(), l.temp(), l.temp()
	l.emit(ir.Instruction{Op: ir.ObjectLiteral, Dest: lit}, false)
	l.emit(ir.Instruction{Op: ir.ReferenceRead, Left: ir.Slot(lit), Dest: method, Key: uint32(key)}, false)
	l.emit(ir.Instruction{Op: ir.Copy, Dest: arg, Left: reg(a + 2)}, false)
	l.emit(ir.Instruction{Op: ir.Host, Extra: 1, When: true, Window: true, Left: ir.Slot(method), Dest: int(w.B())}, false)
	l.lits = append(l.lits, pc)
	return true
}

// litArgCall lowers call_method_w w, which makes its first argument a
// RegExp literal (RMarkLitArg), R[A+2], that the register compiler left
// for the call to make, as regexpLit lowers regexp_lit's call: the
// literal's RegExp from its pool (ObjectLiteral), the window copied past it into scratch slots, the RegExp its first
// argument, and the call in that window (a Window Host), its value to
// R[B]: nothing committed before the call, so that an exit anywhere runs
// the instruction whole again, which makes the literal itself.
func (l *regLowering) litArgCall(w bytecode.RInstr) {
	a, n := int(w.A()), 2+int(w.X())
	win := make([]int, n)
	for i := range win {
		win[i] = l.temp()
	}
	l.emit(ir.Instruction{Op: ir.ObjectLiteral, Dest: win[2]}, false)
	for i, t := range win {
		if i != 2 {
			l.emit(ir.Instruction{Op: ir.Copy, Dest: t, Left: ir.Slot(a + i)}, false)
		}
	}
	l.emit(ir.Instruction{Op: ir.Host, Extra: int(w.X()), When: true, Window: true, Left: ir.Slot(win[0]), Dest: int(w.B())}, false)
}

// litsLive are the register pcs of l's regexpLit calls whose window's
// registers -- R[A] and R[A+1], but the one the value goes to -- are live
// past them in p, whose instructions of register pc q start at start[q].
func (l *regLowering) litsLive(p *ir.Program, start []int) []int {
	var live []int
	for _, pc := range l.lits {
		w := l.rc.Code[pc]
		a, b := int(w.A()), int(w.B())
		next := start[pc+1]
		if next >= len(p.Code) {
			continue
		}
		for _, r := range [2]int{a, a + 1} {
			if r != b && p.LiveAt(next, r) {
				live = append(live, pc)
				break
			}
		}
	}
	return live
}

// temp is a scratch slot of the current register instruction's.
func (l *regLowering) temp() int {
	s := l.scratch + l.used
	l.used++
	l.most = max(l.most, l.used)
	return s
}

// name is the index in fn.Names of the name operand n of the instruction
// at pc (bytecode.RNameFar).
func (l *regLowering) name(n uint16) uint32 {
	if n == bytecode.RNameFar && l.pc < len(l.rc.FarNames) {
		return l.rc.FarNames[l.pc]
	}
	return uint32(n)
}

// siteName is the name of property site c.
func (l *regLowering) siteName(c uint16) uint32 {
	if int(c) < len(l.rc.SiteName) {
		return l.rc.SiteName[c]
	}
	panic(fmt.Sprintf("property site %d past the code's names", c))
}

func reg(n uint16) ir.Operand { return ir.Slot(int(n)) }

func number(n float64) ir.Operand { return ir.Literal(ir.Float(n)) }

// regTarget is where a jump of the instruction at pc by off goes.
func regTarget(pc int, off int32) int { return pc + 1 + int(off) }

// regTypes are the types RJTypeof's X names, in the VM's typeofNames'
// order, as ir's TypeTest names them.
var regTypes = [8]uint32{ir.TypeUndefined, ir.TypeObject, ir.TypeBoolean, ir.TypeNumber, ir.TypeString, ir.TypeSymbol, ir.TypeBigInt, ir.TypeFunction}

// regBranch is a compare-and-branch's operator and the way it jumps.
func regBranch(op bytecode.ROp) (ir.Operator, bool, bool) {
	switch op {
	case bytecode.RJLt, bytecode.RJLtI, bytecode.RJLtU:
		return ir.Lt, true, true
	case bytecode.RJNLt, bytecode.RJNLtI, bytecode.RJNLtU:
		return ir.Lt, false, true
	case bytecode.RJLe, bytecode.RJLeI, bytecode.RJLeU:
		return ir.Le, true, true
	case bytecode.RJNLe, bytecode.RJNLeI, bytecode.RJNLeU:
		return ir.Le, false, true
	case bytecode.RJGt, bytecode.RJGtI:
		return ir.Gt, true, true
	case bytecode.RJNGt, bytecode.RJNGtI:
		return ir.Gt, false, true
	case bytecode.RJGe, bytecode.RJGeI:
		return ir.Ge, true, true
	case bytecode.RJNGe, bytecode.RJNGeI:
		return ir.Ge, false, true
	case bytecode.RJEq, bytecode.RJEqI, bytecode.RJSEq, bytecode.RJSEqI:
		return ir.Eq, true, true
	case bytecode.RJNe, bytecode.RJNeI, bytecode.RJSNe, bytecode.RJSNeI:
		return ir.Eq, false, true
	}
	return 0, false, false
}

// regLooseEq reports whether op is a loose equality's branch, == or !=, of
// two registers or of one and its immediate.
func regLooseEq(op bytecode.ROp) bool {
	switch op {
	case bytecode.RJEq, bytecode.RJNe, bytecode.RJEqI, bytecode.RJNeI:
		return true
	}
	return false
}

// regRelational reports whether op is a relational comparison's branch, <,
// <=, > or >= or their negations, of two registers, of one and its
// immediate, or of one and a captured binding.
func regRelational(op bytecode.ROp) bool {
	switch op {
	case bytecode.RJLt, bytecode.RJNLt, bytecode.RJLe, bytecode.RJNLe, bytecode.RJGt, bytecode.RJNGt, bytecode.RJGe, bytecode.RJNGe,
		bytecode.RJLtI, bytecode.RJNLtI, bytecode.RJLeI, bytecode.RJNLeI, bytecode.RJGtI, bytecode.RJNGtI, bytecode.RJGeI, bytecode.RJNGeI,
		bytecode.RJLtU, bytecode.RJNLtU, bytecode.RJLeU, bytecode.RJNLeU:
		return true
	}
	return false
}

// regWholeBranch reports whether the branch at pc of p may be compared
// whole: the only instruction of its origin, or one whose bound its origin
// reads from a cell before it (ir's WholeAlone, which asks it marked).
func regWholeBranch(p *ir.Program, pc int) bool {
	in := &p.Code[pc]
	was := in.Whole
	in.Whole = true
	ok := p.WholeAlone(pc)
	in.Whole = was
	return ok
}

// regGoBranches reports whether the instruction w is one Go runs that may
// go on past the instruction after it, a jump it skips (the register
// form's iter_resume, iter_unpack_delegate, iter_result and
// async_iter_close): native code has an entry there as at the jump.
func regGoBranches(w bytecode.RInstr) bool {
	switch w.Op() {
	case bytecode.RIterResume, bytecode.RIterUnpackDelegate, bytecode.RIterResult, bytecode.RAsyncIterClose:
		return true
	}
	return false
}

// regDefinition reports whether cold operation op makes a class's or an
// object literal's member, or a private one's, which a callee's code
// leaves to Go: of those,
// what reads only its operands and the frame, and the operations Go makes
// from native code (GoOperands), a callee keeps.
func regDefinition(op bytecode.ROp) bool {
	switch op {
	case bytecode.RDefineGetterIndex, bytecode.RDefineSetterIndex, bytecode.RClassGetterIndex,
		bytecode.RClassSetterIndex,
		bytecode.RAddPrivateMethod, bytecode.RAddPrivateGetter, bytecode.RAddPrivateSetter,
		bytecode.RDefinePrivateMethod, bytecode.RDefinePrivateGetter,
		bytecode.RDefinePrivateSetter:
		// A key in a register, a computed name's or a private name's: the
		// frame Go makes from native code does not show the registers.
		return true
	}
	return false
}

// regRefusal is the reason the instruction at pc is not lowered, or "".
func regRefusal(rc *bytecode.RegCode, fn *bytecode.Function, m lowering, pc int) string {
	w := rc.Code[pc]
	op := w.Op()
	switch op {
	case bytecode.RBin:
		raw := uint32(w.X())
		if _, ok := operator(raw); !ok && raw != uint32(bytecode.OpMod) && raw != uint32(bytecode.OpPow) {
			return "unsupported operator " + bytecode.Op(w.X()).String()
		}
	case bytecode.RUnary:
		switch bytecode.Op(w.X()) {
		case bytecode.OpNeg, bytecode.OpPos, bytecode.OpNot, bytecode.OpBitNot, bytecode.OpTypeOf, bytecode.OpToNumber, bytecode.OpToNumeric:
		default:
			return "unsupported operator " + bytecode.Op(w.X()).String()
		}
	case bytecode.RApplyArgs:
		if m.callee && !forwardsNatively(fn) {
			// A callee's apply_arguments hands on its arguments
			// natively or not at all.
			return "unsupported opcode apply_arguments"
		}
	case bytecode.RSwitch:
		for _, c := range rc.Switches[w.BC()] {
			if c.Kind == bytecode.SwitchStr && regStringConst(fn, c.Str) < 0 {
				return "switch case of no constant"
			}
		}
	case bytecode.RDirectEval:
		return "direct eval"
	case bytecode.RWithGet, bytecode.RWithGetThis, bytecode.RWithDelete, bytecode.RWithSet,
		bytecode.RWithResolve, bytecode.RWithRead, bytecode.RWithWrite, bytecode.RWithPush, bytecode.RWithPop,
		bytecode.RDebug:
		// with and debugger statements, which run in the interpreter.
		return "unsupported opcode " + op.String()
	case bytecode.RMovFar, bytecode.RMovToFar, bytecode.RFarInit:
		// Registers past 16 bits, past what native code's records name.
		return "slot budget"
	}
	if m.callee && regDefinition(op) {
		return "unsupported opcode " + op.String()
	}
	return ""
}

// regStringConst is the index of a string constant of fn's whose value is
// s, or -1.
func regStringConst(fn *bytecode.Function, s string) int {
	for i, c := range fn.Constants {
		if c.Kind == bytecode.ConstString && c.Str == s {
			return i
		}
	}
	return -1
}

// regRefused gives err to each of errs that has none yet, the kinds being
// lowered still, and returns no program.
func regRefused(errs []error, err error) *ir.Program {
	for i := range errs {
		if errs[i] == nil {
			errs[i] = err
		}
	}
	return nil
}

// regKindsLeft reports whether any of errs has none yet: a kind being
// lowered still.
func regKindsLeft(errs []error) bool {
	for _, err := range errs {
		if err == nil {
			return true
		}
	}
	return false
}

// regFunctionRefusal is the reason fn's register code rc is not lowered as
// m says whatever its instructions, or "".
func regFunctionRefusal(rc *bytecode.RegCode, fn *bytecode.Function, m lowering) string {
	switch {
	case fn == nil || rc == nil:
		return "nil function"
	case !rc.Wide:
		return "no register code"
	case (fn.TopLevel || fn.IsModule) && m.callee:
		return "top-level or module code"
	case (fn.Async || fn.Generator) && m.callee:
		return "async or generator function"
	case fn.Kind != bytecode.KindNormal && fn.Kind != bytecode.KindArrow && fn.Kind != bytecode.KindMethod && fn.Kind != bytecode.KindConstructor &&
		fn.Kind != bytecode.KindGetter && fn.Kind != bytecode.KindSetter && fn.Kind != bytecode.KindDerivedConstructor:
		return "special function kind"
	case fn.HasDirectEval || len(fn.EvalScopes) != 0:
		return "direct eval"
	case fn.NeedsScopes:
		// Its frame must have the scopes its function object keeps, which
		// neither a native call's nor one Go makes of its level has.
		return "with or eval scope"
	case (fn.UsesArguments || fn.MappedArguments) && !argumentsOwn(fn):
		return "arguments object"
	case len(rc.Code) == 0:
		return "no instructions"
	case rc.NumRegs < 2 || rc.NumRegs > maxSlots || len(fn.Upvalues) > maxSlots || rc.NumRegs+len(fn.Upvalues) > maxSlots || rc.Params < 0 || 2+rc.Params > rc.NumRegs:
		return "slot budget"
	}
	return ""
}

// lowerRegLits lowers fn's register code rc for each of the kinds ms at
// once, the regexp_lit calls at the register pcs in litHosts Go's whole
// (regexpLit). The kinds differ only in what they refuse (lowering's
// callee and hot; their cold, forward and hints are ms[0]'s): each refused
// has its refusal in errs, the one it would have had lowered alone, at the
// same check, and those that are not share the program it returns, the one
// each would have been lowered to alone. A kind with a refusal in errs
// already is not lowered.
func lowerRegLits(rc *bytecode.RegCode, fn *bytecode.Function, ms []lowering, litHosts map[int]bool, errs []error) *ir.Program {
	m := ms[0]
	for i, mk := range ms {
		if errs[i] != nil {
			continue
		}
		if why := regFunctionRefusal(rc, fn, mk); why != "" {
			errs[i] = refuse(-1, why)
			continue
		}
		for pc := range len(rc.Code) {
			if why := regRefusal(rc, fn, mk, pc); why != "" {
				errs[i] = refuse(pc, why)
				break
			}
		}
	}
	if !regKindsLeft(errs) {
		return nil
	}
	n := len(rc.Code)
	var ls *regScratch
	var l regLowering
	if !m.cold {
		ls = regScratchPool.Get().(*regScratch)
		defer func() {
			ls.trim(l.code, l.origin, l.patch)
			regScratchPool.Put(ls)
		}()
	} else {
		ls = new(regScratch)
	}
	reach, err := regReachableInto(rc, ls)
	if err != nil {
		return regRefused(errs, err)
	}
	l = regLowering{rc: rc, fn: fn, m: m, scratch: rc.NumRegs + len(fn.Upvalues), this: -1, litHosts: litHosts,
		ins: regJumpIns(rc, reach, &ls.ins), code: ls.code[:0], origin: ls.origin[:0], patch: ls.patch[:0]}
	l.lastBack = l.lastBackOf(reach, &ls.lastBack)
	derived := fn.Kind == bytecode.KindDerivedConstructor
	if derived {
		// A derived constructor's this binding, past the captured
		// bindings (ir.Program's This): the context's This, which its
		// super() binds.
		l.this, l.scratch = l.scratch, l.scratch+1
		l.joins = regJoins(rc, reach)
	}
	start := growInts(&ls.start, n+1, false)
	for pc := range n {
		start[pc] = len(l.code)
		l.pc, l.used = pc, 0
		if !reach[pc] || pc < l.past {
			l.emit(ir.Instruction{Op: ir.Nop}, false)
			continue
		}
		if t, b, back, invert, ok := l.loopTest(pc, reach); ok && l.lowerLoopTest(pc, t, b, back, invert, l.lowerOne) {
			continue
		}
		if l.boolBranch(pc, reach) {
			continue
		}
		l.lower(pc)
	}
	start[n] = len(l.code)
	if l.scratch+l.most > maxSlots {
		return regRefused(errs, refuse(-1, "slot budget"))
	}
	for i := range l.code {
		if l.patch[i] {
			t := l.code[i].Target
			if t < 0 || t >= n || !reach[t] {
				return regRefused(errs, refuse(int(l.origin[i]), "branch target out of bounds"))
			}
			l.code[i].Target = start[t]
		}
	}
	starts := make([]int32, n+1)
	for pc, i := range start {
		starts[pc] = int32(i)
	}
	p := &ir.Program{Code: slices.Clone(l.code), Origin: slices.Clone(l.origin), Starts: starts, Maps: make([]ir.StateMap, len(l.code)),
		Regs: rc.NumRegs, Locals: l.scratch + l.most, ParamBase: 2, Params: rc.Params,
		UpvalueBase: rc.NumRegs, Upvalues: len(fn.Upvalues),
		ArrowThis:        fn.Kind == bytecode.KindArrow && fn.UsesThis,
		ClassConstructor: fn.Kind == bytecode.KindConstructor,
		TailOwn:          tailOwn(fn),
		This:             derived, DerivedConstructor: derived,
	}
	for i := range p.Maps {
		p.Maps[i] = ir.StateMap{PC: l.origin[i]}
		if !reach[l.origin[i]] {
			p.Maps[i].Depth = -1
		}
	}
	p.Bytes = RegBytes(rc)
	p.Size = int(p.Bytes[len(p.Bytes)-1])
	p.HintSteps = l.hintSteps
	l.handlers(p, start, reach)
	for pc := range n {
		w := rc.Code[pc]
		var toBuf [2]int
		to := toBuf[:0]
		switch {
		case w.Op() == bytecode.RIterNext:
			// Go may take the loop's end: a step it runs whole jumps there
			// (the VM's jitRegWhole).
			to = append(to, regTarget(pc, w.SC()))
		case regGoBranches(w):
			to = append(to, pc+1, pc+2)
		case w.Op() == bytecode.RGenEntry && pc == 0:
			// A first run enters past it, which does nothing there (the
			// VM's regGenRun).
			to = append(to, pc+1)
		case w.Op() == bytecode.REndParams && (fn.Async || fn.Generator):
			// The first resumption enters past the parameters.
			to = append(to, pc+1)
		case w.Op() == bytecode.RAwait:
			// An await's resumption enters after it (the VM's regGenRun).
			to = append(to, pc+1)
		case w.Op() == bytecode.RYield && pc+1 < n && rc.Code[pc+1].Op() == bytecode.RJmp:
			// A yield's resumption by next enters past the jump after it,
			// as regGenResume goes on; its return's, at the return path
			// the jump goes past.
			to = append(to, regTarget(pc+1, int32(rc.Code[pc+1].BC())), pc+2)
		}
		for _, t := range to {
			if reach[pc] && t < n && reach[t] && !slices.Contains(p.Entries, start[t]) {
				p.Entries = append(p.Entries, start[t])
			}
		}
	}
	for i, mk := range ms {
		if errs[i] == nil && regHostOnly(p, rc, fn, mk) {
			errs[i] = refuse(-1, hostOnly)
		}
	}
	if !regKindsLeft(errs) {
		return nil
	}
	regHints(rc, p, m.hints, false)
	regCaptured(p, rc, fn)
	if fn.MappedArguments && fn.ParamCount > 0 && (fn.AssignsParams || paramCaptured(fn)) {
		p.ArgumentParams = min(fn.ParamCount, rc.Params)
	}
	selectNumericProperties(p, true, m.hints.BigInts)
	stringConcats(p, regHints(rc, p, m.hints, true))
	markBools(p)
	p.FrameArgs = frameArgs(fn)
	p.FrameCallee = fn.FrameCallee
	p.ReadsThis = fn.UsesThis || fn.HasDirectEval || fn.TopLevel
	p.NewTarget = fn.UsesNewTarget
	if forwardsNatively(fn) && !m.forward && slices.ContainsFunc(rc.Code, func(w bytecode.RInstr) bool { return w.Op() == bytecode.RApplyArgs }) {
		p.Forwards = true
	}
	p.ParamsHome = !fn.AssignsParams && !fn.MappedArguments && !fn.HasDirectEval && len(fn.EvalScopes) == 0 &&
		!fn.Generator && !fn.Async && !paramCaptured(fn)
	p.HomeParams = nil
	if m.hints.KeepParams && fn.AssignsParams {
		p.HomeParams = make([]bool, p.Params)
	}
	p.ShownParams = m.hints.KeepParams
	liveRegsWithScratch(p, rc, m.hints.KeepParams, ls)
	if LiveCheck != nil {
		LiveCheck(p, fn)
	}
	regStringParts(p)
	if live := l.litsLive(p, start); len(live) != 0 {
		// Their window's registers read past them, which the lowering
		// does not write: Go's whole.
		hosts := maps.Clone(litHosts)
		if hosts == nil {
			hosts = map[int]bool{}
		}
		for _, pc := range live {
			hosts[pc] = true
		}
		return lowerRegLits(rc, fn, ms, hosts, errs)
	}
	return p
}

// regStringParts makes each conversion of a part where it is -- to_string's
// or str_part's, a StringConcat of one part -- whose register is read by a
// concat of more parts and by nothing before it, a StringPart: the
// concat converts a primitive that
// calls nothing the same, so the part needs only checking to be one, not a
// call of Go of its own. Register code's concat reads its parts where they
// are, or copies of them in scratch slots (lowerRegLits' block): a copy of
// the part's register into the concat's run is the concat's read. Where
// anything else reads or writes the register first, a jump lands between
// them, the code goes elsewhere, or the register is live past the concat
// -- which would read it unconverted -- it stays as it is. An exit between
// them leaves the register the primitive it was, which the interpreter's
// concat converts the same. It runs on p's liveness (liveRegs).
func regStringParts(p *ir.Program) {
	joins := joined(p)
	for pc := range p.Code {
		in := p.Code[pc]
		if in.Op != ir.StringConcat || in.Extra != 1 || p.Maps[pc].Depth < 0 || in.Dest < 0 || in.Dest >= p.Regs {
			continue
		}
		d := in.Dest
		copies := []int{d}
		reads := func(c ir.Instruction) bool {
			return c.Op == ir.StringConcat && c.Extra > 1 && slices.ContainsFunc(copies, func(s int) bool { return c.Dest <= s && s < c.Dest+c.Extra })
		}
		for k := pc + 1; k < len(p.Code); k++ {
			c := p.Code[k]
			if joins[k] || p.Maps[k].Depth < 0 {
				break
			}
			if reads(c) {
				// Live past the concat's origin, whose instructions are
				// all as live as its first.
				next := k + 1
				for next < len(p.Code) && p.Origin[next] == p.Origin[k] {
					next++
				}
				// A concat whose result is the part's own register writes
				// it: what is live there after it is the result, not the
				// part (str_part r7; concat r7 = r7..r9; ret r7).
				if next < len(p.Code) && (c.Dest == d || !p.LiveAt(next, d)) {
					p.Code[pc] = ir.Instruction{Op: ir.StringPart, Left: ir.Slot(d), Dest: d}
				}
				break
			}
			if c.Op == ir.Copy && c.Left.Slot == d && c.Dest >= p.Regs {
				// Into the concat's run of scratch slots.
				copies = append(copies, c.Dest)
				continue
			}
			if c.Op == ir.Jump || c.Op == ir.Branch || c.Op == ir.Return || c.Op == ir.Rethrow || c.Op == ir.Host && !c.Whole && !c.Window ||
				c.Left.Slot == d || c.Right.Slot == d || c.Third.Slot == d || c.Dest == d || c.Extra == d && c.Op != ir.StringConcat && c.Op != ir.ArrayLiteral ||
				c.Op == ir.StringConcat && c.Dest <= d && d < c.Dest+c.Extra || c.Window && c.Left.Slot <= d && d < c.Left.Slot+2+c.Extra {
				break
			}
		}
	}
}

// regReachable is which register instructions the code's start reaches,
// by its jumps, its fall from one to the next and its handlers.
func regReachable(rc *bytecode.RegCode) ([]bool, error) {
	return regReachableInto(rc, nil)
}

func regReachableInto(rc *bytecode.RegCode, ls *regScratch) ([]bool, error) {
	n := len(rc.Code)
	var reach []bool
	var qbuf [32]int
	var queue []int
	if ls != nil {
		reach = growBools(&ls.reach, n)
		queue = ls.queue[:0]
	} else {
		reach = make([]bool, n)
		queue = qbuf[:0]
	}
	reach[0] = true
	queue = append(queue, 0)
	var sbuf [4]int
	for changed := true; changed; {
		changed = false
		for len(queue) > 0 {
			pc := queue[len(queue)-1]
			queue = queue[:len(queue)-1]
			w := rc.Code[pc]
			for _, t := range regSuccessorsInto(rc, pc, w, sbuf[:0]) {
				if t < 0 || t >= n {
					if ls != nil {
						ls.queue = queue[:0]
					}
					if t == n {
						return nil, refuse(pc, "fallthrough past function")
					}
					return nil, refuse(pc, "branch target out of bounds")
				}
				if !reach[t] {
					reach[t] = true
					queue = append(queue, t)
				}
			}
		}
		for _, h := range rc.Handlers {
			if reach[h.To] {
				continue
			}
			for j := 0; j+1 < len(h.Ranges); j += 2 {
				for pc := h.Ranges[j]; pc < h.Ranges[j+1] && int(pc) < n; pc++ {
					if reach[pc] {
						t := int(h.To)
						if t < 0 || t >= n {
							if ls != nil {
								ls.queue = queue[:0]
							}
							return nil, refuse(-1, "branch target out of bounds")
						}
						if !reach[t] {
							reach[t] = true
							queue = append(queue, t)
						}
						changed = true
						break
					}
				}
				if reach[h.To] {
					break
				}
			}
		}
	}
	if ls != nil {
		ls.queue = queue[:0]
	}
	return reach, nil
}

// RegSuccessors is where rc's code may go on from w, the instruction at
// pc: its jumps' targets and the next instruction it falls to.
func RegSuccessors(rc *bytecode.RegCode, pc int, w bytecode.RInstr) []int {
	return regSuccessors(rc, pc, w)
}

// regSuccessors is where the code may go on from w, the instruction at pc.
func regSuccessors(rc *bytecode.RegCode, pc int, w bytecode.RInstr) []int {
	return regSuccessorsInto(rc, pc, w, nil)
}

// regSuccessorsInto is regSuccessors appended to buf, which may be a
// caller's small array (buf[:0]) for a loop that reads each answer before
// it asks the next: the answer is buf's, overwritten by the next call
// given the same buf, and no caller keeps it past that.
func regSuccessorsInto(rc *bytecode.RegCode, pc int, w bytecode.RInstr, buf []int) []int {
	switch op := w.Op(); op {
	case bytecode.RJmp:
		return append(buf, regTarget(pc, int32(w.BC())))
	case bytecode.RRet, bytecode.RRetUndef, bytecode.RThrow:
		return buf
	case bytecode.RJmpF, bytecode.RJmpT:
		return append(buf, pc+1, regTarget(pc, int32(w.BC())))
	case bytecode.RSwitch, bytecode.RSwitchTypeof:
		buf = append(buf, pc+1)
		for _, c := range rc.Switches[w.BC()] {
			buf = append(buf, int(c.To))
		}
		return buf
	case bytecode.RJTypeof, bytecode.RJBool, bytecode.RJNull, bytecode.RJNotNull, bytecode.RIterNext:
		return append(buf, pc+1, regTarget(pc, w.SC()))
	default:
		if _, _, ok := regBranch(op); ok {
			return append(buf, pc+1, regTarget(pc, w.SC()))
		}
		if regGoBranches(w) {
			return append(buf, pc+1, pc+2)
		}
	}
	return append(buf, pc+1)
}

// regJoins marks the register pcs of rc a jump or a handler reaches: those
// the instruction before is not the only way to.
func regJoins(rc *bytecode.RegCode, reach []bool) []bool {
	joins := make([]bool, len(rc.Code)+1)
	var sbuf [4]int
	for pc, w := range rc.Code {
		if !reach[pc] {
			continue
		}
		for _, t := range regSuccessorsInto(rc, pc, w, sbuf[:0]) {
			if t != pc+1 && t >= 0 && t < len(joins) {
				joins[t] = true
			}
		}
	}
	for _, h := range rc.Handlers {
		if int(h.To) < len(joins) {
			joins[h.To] = true
		}
	}
	return joins
}

// undefinedAt reports whether register r certainly holds undefined at
// register pc, as the instructions straight before it, which nothing
// jumps between, leave it: load_undef's, or moved from one.
func (l *regLowering) undefinedAt(pc, r int) bool {
	for q := pc - 1; q >= 0 && !l.joins[q+1]; q-- {
		w := l.rc.Code[q]
		switch w.Op() {
		case bytecode.RLoadUndef:
			if int(w.A()) == r {
				return true
			}
			continue
		case bytecode.RMove:
			if int(w.A()) == r {
				r = int(w.B())
			}
			continue
		case bytecode.RNop:
			continue
		}
		return false
	}
	return false
}

// handlers gives p the code's handlers: rc's, innermost first, in the
// order ir's table has them, an outer one before those inside it; and
// each instruction's innermost.
func (l *regLowering) handlers(p *ir.Program, start []int, reach []bool) {
	rc := l.rc
	if len(rc.Handlers) == 0 {
		return
	}
	k := len(rc.Handlers)
	// rc's handler i is the table's k-1-i.
	covers := func(h *bytecode.RHandler, pc uint32) bool {
		for j := 0; j+1 < len(h.Ranges); j += 2 {
			if pc >= h.Ranges[j] && pc < h.Ranges[j+1] {
				return true
			}
		}
		return false
	}
	p.Handlers = make([]ir.Handler, k)
	for i := range rc.Handlers {
		h := &rc.Handlers[i]
		outer := int32(0)
		if len(h.Ranges) > 0 {
			// The innermost of those after it in rc's order -- outside it
			// -- that holds its first instruction.
			for j := i + 1; j < k; j++ {
				if covers(&rc.Handlers[j], h.Ranges[0]) {
					outer = int32(k - j)
					break
				}
			}
		}
		p.Handlers[k-1-i] = ir.Handler{PC: uint32(start[h.To]), Outer: outer, Reg: int32(h.Reg), Finally: !h.Catches}
	}
	p.HandlerAt = make([]int32, len(p.Code))
	for i := range p.Code {
		if h := rc.HandlerAt(int(l.origin[i])); h != nil {
			p.HandlerAt[i] = int32(k - handlerIndex(rc.Handlers, h))
		}
	}
	for _, h := range rc.Handlers {
		if reach[h.To] && !slices.Contains(p.Entries, start[h.To]) {
			// A throw Go catches goes on natively at its handler.
			p.Entries = append(p.Entries, start[h.To])
		}
	}
}

// handlerIndex is h's index in hs.
func handlerIndex(hs []bytecode.RHandler, h *bytecode.RHandler) int {
	for i := range hs {
		if &hs[i] == h {
			return i
		}
	}
	panic("handler not in the code's")
}

// tailOwn is ir.Program's TailOwn of fn's register code.
func tailOwn(fn *bytecode.Function) bool {
	return fn.Strict && (fn.Kind == bytecode.KindNormal || fn.Kind == bytecode.KindMethod || fn.Kind == bytecode.KindArrow ||
		fn.Kind == bytecode.KindGetter || fn.Kind == bytecode.KindSetter)
}

// frameArgs is ir.Program's FrameArgs of fn's register code.
func frameArgs(fn *bytecode.Function) bool {
	return fn.HasRest || fn.UsesArguments || fn.MappedArguments || fn.SuperForwards
}

// GivesFrame is ir.Program's GivesFrame of the program register code of fn
// is lowered to, for one who has no program of it: whether fn's own native
// code gives its frame to a callee at a call in tail position deep in the
// stack.
func GivesFrame(fn *bytecode.Function) bool { return tailOwn(fn) && !frameArgs(fn) }

// regCaptured marks the registers closures the code makes capture
// (Program's Captured), and of those the ones a closure assigns.
func regCaptured(p *ir.Program, rc *bytecode.RegCode, fn *bytecode.Function) {
	for pc, w := range rc.Code {
		if w.Op() != bytecode.RClosureW || p.Maps[p.At(uint32(pc))].Depth < 0 {
			continue
		}
		k := w.BC()
		if int(k) >= len(rc.Caps) || int(k) >= len(fn.Constants) || fn.Constants[k].Fn == nil {
			continue
		}
		ups := fn.Constants[k].Fn.Upvalues
		for i, r := range rc.Caps[k] {
			if i >= len(ups) || !ups[i].FromParent || int(r) >= p.Regs {
				continue
			}
			if p.Captured == nil {
				p.Captured = make([]bool, p.Regs)
			}
			p.Captured[r] = true
			if ups[i].Assigned {
				if p.Assigned == nil {
					p.Assigned = make([]bool, p.Regs)
				}
				p.Assigned[r] = true
			}
		}
	}
	// In cells of their own (ir.Program's Cells).
	p.Cells = p.Captured != nil
}

// regHostOnly reports whether the code does nothing native code saves time
// on: host operations without a loop or an element's work -- but for a callee, one shown to be hot that
// makes calls, and a generator a loop's step resumes. A method call whose
// cache has held a built-in the build makes a loop of (Hints' LoopCalls)
// is a loop.
func regHostOnly(p *ir.Program, rc *bytecode.RegCode, fn *bytecode.Function, m lowering) bool {
	host, loop, indexed, calls := false, false, false, false
	for i, in := range p.Code {
		if p.Maps[i].Depth < 0 {
			continue
		}
		switch in.Op {
		case ir.Nop, ir.Copy, ir.CopyPair, ir.StoreLoad, ir.Swap, ir.Unary, ir.Update, ir.Jump, ir.Branch, ir.Return,
			ir.ArrayRead, ir.ArrayWrite, ir.ArrayLength, ir.ArrayKey, ir.ArrayUpdate, ir.UpvalueRead, ir.UpvalueWrite,
			ir.Coercible, ir.StringMethod, ir.StringCode, ir.Rethrow, ir.ArgumentRead, ir.StringFreeze, ir.StringAdd, ir.NewTarget:
		case ir.Binary:
			host = host || in.Operator == ir.Mod || in.Operator == ir.Pow
		default:
			host = true
		}
		if (in.Op == ir.Jump || in.Op == ir.Branch) && in.Target <= i {
			loop = true
		}
	}
	steps := 0
	for pc, w := range rc.Code {
		switch w.Op() {
		case bytecode.RGetIndex, bytecode.RGetIndexI, bytecode.RSetIndex, bytecode.RSetIndexI, bytecode.RGetIndexPre, bytecode.RGetIndexPost,
			bytecode.RAddIndex, bytecode.RAddIndexK, bytecode.RAddIndexI:
			indexed = true
		case bytecode.RCallMW:
			calls = true
			if regHinted(m.hints.LoopCalls, uint32(pc), &steps) {
				loop = true
			}
		case bytecode.RCallW, bytecode.RNewW, bytecode.RApplyArgs, bytecode.RCallSpread:
			calls = true
		case bytecode.RCallWT, bytecode.RCallMWT:
			// A call in tail position may be the function's own, which
			// native code makes a jump to its start deep in the stack
			// (ssa.OpTailSelf): a loop.
			calls, loop = true, true
		case bytecode.RSuperCall, bytecode.RSuperForward:
			// A super(): a call all the same.
			calls = true
		}
	}
	return host && !loop && !indexed && !m.callee && !(m.hot && calls) && !GeneratorResumable(fn)
}

// lower appends the IR of the register instruction at pc.
func (l *regLowering) lower(pc int) {
	rc, fn := l.rc, l.fn
	w := rc.Code[pc]
	a, b, c := w.A(), w.B(), w.C()
	host := func() { l.emit(l.hostAt(pc), false) }
	copyTo := func(dest int, src ir.Operand) { l.emit(ir.Instruction{Op: ir.Copy, Dest: dest, Left: src}, false) }
	binary := func(op ir.Operator, left, right ir.Operand, strict bool) {
		l.emit(ir.Instruction{Op: ir.Binary, Operator: op, Left: left, Right: right, Dest: int(a), Strict: strict}, false)
	}
	branch := func(op ir.Operator, left, right ir.Operand, when, strict bool, target int) {
		l.emit(ir.Instruction{Op: ir.Branch, Operator: op, Left: left, Right: right, When: when, Strict: strict, Target: target}, true)
	}
	// block lowers an operation of the n registers from first, a literal's
	// elements or a concat's parts, to dest: in place where they start at
	// dest, else copied to scratch slots first, the result copied out.
	block := func(dest, first, n int, op ir.Instruction) {
		base := first
		if dest != first {
			base = l.scratch + l.used
			for range n {
				l.temp()
			}
			if n == 0 {
				base = l.temp()
			}
			for i := range n {
				copyTo(base+i, ir.Slot(first+i))
			}
		}
		op.Dest, op.Extra = base, n
		l.emit(op, false)
		if base != dest {
			copyTo(dest, ir.Slot(base))
		}
	}
	switch op := w.Op(); op {
	case bytecode.RNop:
		l.emit(ir.Instruction{Op: ir.Nop}, false)
	case bytecode.RMove:
		copyTo(int(a), reg(b))
	case bytecode.RLoadInt:
		copyTo(int(a), number(float64(int32(w.BC()))))
	case bytecode.RLoadConst:
		k := w.BC()
		switch fn.Constants[k].Kind {
		case bytecode.ConstNumber:
			copyTo(int(a), number(fn.Constants[k].Num))
		case bytecode.ConstString:
			// Read from a cell the VM keeps it in (ssa.ConstantFeedback).
			l.emit(ir.Instruction{Op: ir.StringConst, Dest: int(a), Key: k}, false)
		case bytecode.ConstBigInt:
			l.emit(ir.Instruction{Op: ir.BigIntConst, Dest: int(a), Key: k}, false)
		default:
			host()
		}
	case bytecode.RLoadUndef, bytecode.RLoadNull, bytecode.RLoadTrue, bytecode.RLoadFalse, bytecode.RLoadUninit:
		v := ir.Value{Kind: ir.Undefined}
		switch op {
		case bytecode.RLoadNull:
			v.Kind = ir.Null
		case bytecode.RLoadTrue:
			v = ir.Bool(true)
		case bytecode.RLoadFalse:
			v = ir.Bool(false)
		case bytecode.RLoadUninit:
			v.Kind = ir.Uninitialized
		}
		copyTo(int(a), ir.Literal(v))
	case bytecode.RLoadEmpty:
		// The empty string, a constant the VM keeps a cell of.
		l.emit(ir.Instruction{Op: ir.StringConst, Dest: int(a)}, false)
	case bytecode.RLoadThis:
		// The frame's this, which register code reads from register 1;
		// what this instruction reads is the frame's.
		host()
	case bytecode.RCheckRef:
		l.emit(ir.Instruction{Op: ir.Copy, Dest: int(a), Left: reg(a), Check: true, CheckSlot: int(a)}, false)
	case bytecode.RGetUpval:
		l.emit(ir.Instruction{Op: ir.UpvalueRead, Dest: int(a), Key: w.BC()}, false)
	case bytecode.RSetUpval:
		l.emit(ir.Instruction{Op: ir.UpvalueWrite, Left: reg(a), Key: w.BC()}, false)
	case bytecode.RGetGlobal, bytecode.RGetGlobalInstanceOf:
		// No operand: native code reads the binding where the global object,
		// or a script's lexical bindings, have it.
		l.emit(ir.Instruction{Op: ir.BindingRead, Left: ir.Literal(ir.Value{Kind: ir.Undefined}), Dest: int(a), Key: l.name(b)}, false)
	case bytecode.RSetGlobal:
		l.emit(ir.Instruction{Op: ir.BindingWrite, Left: reg(a), Key: l.name(b)}, false)
	case bytecode.RGetProp, bytecode.RGetPropNext:
		l.emit(ir.Instruction{Op: ir.PropertyRead, Left: reg(b), Dest: int(a), Key: l.siteName(c)}, false)
	case bytecode.RGetMethod:
		l.emit(ir.Instruction{Op: ir.ReferenceRead, Left: reg(b), Dest: int(a), Key: l.siteName(c)}, false)
	case bytecode.RGetMethodW:
		// The method, then the receiver beside it in the call's window: the
		// read first, which may run a getter -- after it only copies, which
		// do not leave. A receiver in register A is read before A is written.
		t := l.temp()
		l.emit(ir.Instruction{Op: ir.ReferenceRead, Left: reg(b), Dest: t, Key: l.siteName(c)}, false)
		if a+1 != b {
			copyTo(int(a)+1, reg(b))
		}
		copyTo(int(a), ir.Slot(t))
	case bytecode.RSetProp:
		l.emit(ir.Instruction{Op: ir.PropertyWrite, Left: reg(a), Right: reg(b), Key: l.siteName(c)}, false)
	case bytecode.RGetIndex:
		l.emit(ir.Instruction{Op: ir.ArrayRead, Left: reg(b), Right: reg(c), Dest: int(a)}, false)
	case bytecode.RGetIndexI:
		l.emit(ir.Instruction{Op: ir.ArrayRead, Left: reg(b), Right: number(float64(c)), Dest: int(a)}, false)
	case bytecode.RSetIndex:
		l.emit(ir.Instruction{Op: ir.ArrayWrite, Left: reg(a), Right: reg(b), Third: reg(c)}, false)
	case bytecode.RSetIndexI:
		l.emit(ir.Instruction{Op: ir.ArrayWrite, Left: reg(a), Right: number(float64(b)), Third: reg(c)}, false)
	case bytecode.RGetIndexPre, bytecode.RGetIndexPost:
		// x[++i], x[i++]: the step and the read into scratch slots, either
		// of which may leave, and then both written, as the interpreter
		// writes neither until both are known. The object is register B's
		// before the step.
		step, elem := l.temp(), l.temp()
		l.emit(ir.Instruction{Op: ir.Binary, Operator: ir.Add, Left: reg(c), Right: number(float64(int8(w.X()))), Dest: step}, false)
		key := reg(c)
		if op == bytecode.RGetIndexPre {
			key = ir.Slot(step)
		}
		l.emit(ir.Instruction{Op: ir.ArrayRead, Left: reg(b), Right: key, Dest: elem}, false)
		copyTo(int(c), ir.Slot(step))
		copyTo(int(a), ir.Slot(elem))
	case bytecode.RDefineField:
		if pc < len(l.rc.Aux) && l.rc.Aux[pc] != 0 {
			// A class's field, defined on this through a cache site.
			l.emit(ir.Instruction{Op: ir.PropertyWrite, Left: reg(a), Right: reg(b), Key: l.name(c), Define: true}, false)
			break
		}
		l.emit(ir.Instruction{Op: ir.FieldDefine, Left: reg(a), Right: reg(b), Key: l.name(c)}, false)
	case bytecode.RDefinePrivate:
		// A private field, added to this under the key in register C.
		l.emit(ir.Instruction{Op: ir.PropertyWrite, Left: reg(a), Right: reg(b), Third: reg(c), Private: true, Define: true}, false)
	case bytecode.RNewObject:
		l.emit(ir.Instruction{Op: ir.ObjectLiteral, Dest: int(a)}, false)
	case bytecode.RNewArray:
		if !regArrayFits(int(c)) {
			host()
			break
		}
		block(int(a), int(b), int(c), ir.Instruction{Op: ir.ArrayLiteral})
	case bytecode.RNewArrayE:
		l.emit(ir.Instruction{Op: ir.ArrayLiteral, Dest: int(a)}, false)
	case bytecode.RIterNext:
		l.emit(ir.Instruction{Op: ir.IterStep, Left: reg(b), Dest: int(a), Target: regTarget(pc, w.SC())}, true)
	case bytecode.RAdd:
		binary(ir.Add, reg(b), reg(c), false)
	case bytecode.RSub:
		binary(ir.Sub, reg(b), reg(c), false)
	case bytecode.RMul:
		binary(ir.Mul, reg(b), reg(c), false)
	case bytecode.RBin:
		raw := uint32(w.X())
		switch raw {
		case uint32(bytecode.OpMod):
			binary(ir.Mod, reg(b), reg(c), false)
		case uint32(bytecode.OpPow):
			binary(ir.Pow, reg(b), reg(c), false)
		default:
			o, _ := operator(raw)
			binary(o, reg(b), reg(c), strictOp(raw))
		}
	case bytecode.RBitAnd, bytecode.RBitOr, bytecode.RBitXor, bytecode.RShl, bytecode.RShr, bytecode.RUShr:
		binary(ir.BitAnd+ir.Operator(op-bytecode.RBitAnd), reg(b), reg(c), false)
	case bytecode.RAndI, bytecode.ROrI, bytecode.RXorI, bytecode.RShlI, bytecode.RShrI, bytecode.RUShrI:
		if op == bytecode.ROrI && w.SC() == 0 {
			// x | 0.
			l.emit(ir.Instruction{Op: ir.Unary, Operator: ir.Int32, Left: reg(b), Dest: int(a)}, false)
			break
		}
		binary(ir.BitAnd+ir.Operator(op-bytecode.RAndI), reg(b), number(float64(w.SC())), false)
	case bytecode.RAddI:
		binary(ir.Add, reg(b), number(float64(w.SC())), false)
	case bytecode.RSubI:
		binary(ir.Sub, reg(b), number(float64(w.SC())), false)
	case bytecode.RMulI:
		binary(ir.Mul, reg(b), number(float64(w.SC())), false)
	case bytecode.RInc, bytecode.RDec:
		o := ir.Add
		if op == bytecode.RDec {
			o = ir.Sub
		}
		l.emit(ir.Instruction{Op: ir.Update, Operator: o, Left: reg(b), Dest: int(a), Extra: -1}, false)
	case bytecode.RPostInc, bytecode.RPostDec:
		// R[A] = R[B], then R[B] = R[A] + 1: the old value at A, the new
		// at B, which wins where they are one register.
		o := ir.Add
		if op == bytecode.RPostDec {
			o = ir.Sub
		}
		extra := int(a)
		if a == b {
			extra = -1
		}
		if l.metObject(pc) {
			// An object's old value its routine's, a number, then the step.
			form := ir.FormPostInc
			if op == bytecode.RPostDec {
				form = ir.FormPostDec
			}
			old := l.temp()
			l.operate(ir.Mul, form, reg(b), number(1), old)
			l.emit(ir.Instruction{Op: ir.Update, Operator: o, Left: ir.Slot(old), Dest: int(b), Extra: extra, Postfix: true, Generic: true}, false)
			break
		}
		l.emit(ir.Instruction{Op: ir.Update, Operator: o, Left: reg(b), Dest: int(b), Extra: extra, Postfix: true}, false)
	case bytecode.RUnary:
		var o ir.Operator
		switch bytecode.Op(w.X()) {
		case bytecode.OpNeg:
			o = ir.Neg
		case bytecode.OpNot:
			o = ir.Not
		case bytecode.OpBitNot:
			o = ir.BitNot
		case bytecode.OpTypeOf:
			host()
			return
		default:
			o = ir.Pos
		}
		l.emit(ir.Instruction{Op: ir.Unary, Operator: o, Left: reg(b), Dest: int(a)}, false)
	case bytecode.RTypeof:
		// Go's, from native code where the VM says so (ir's Window).
		l.emit(ir.Instruction{Op: ir.Host, Window: true, Left: reg(b), Dest: int(a)}, false)
	case bytecode.RJmp:
		l.emit(ir.Instruction{Op: ir.Jump, Target: regTarget(pc, int32(w.BC()))}, true)
	case bytecode.RJmpF, bytecode.RJmpT:
		branch(ir.Truth, reg(a), ir.Operand{}, op == bytecode.RJmpT, false, regTarget(pc, int32(w.BC())))
	case bytecode.RJBool:
		branch(ir.Eq, reg(a), ir.Literal(ir.Bool(w.X()&1 != 0)), w.X()&bytecode.RCmpTrue != 0, true, regTarget(pc, w.SC()))
	case bytecode.RJNull, bytecode.RJNotNull:
		// == null, document.all's stand-in included, which ?? does not
		// take for null (ir's Nullish): the loose equality.
		branch(ir.Eq, reg(a), ir.Literal(ir.Value{Kind: ir.Null}), op == bytecode.RJNull, w.X()&bytecode.RNullStrict != 0, regTarget(pc, w.SC()))
	case bytecode.RJLt, bytecode.RJNLt, bytecode.RJLe, bytecode.RJNLe, bytecode.RJGt, bytecode.RJNGt, bytecode.RJGe, bytecode.RJNGe,
		bytecode.RJEq, bytecode.RJNe, bytecode.RJSEq, bytecode.RJSNe:
		o, when, _ := regBranch(op)
		branch(o, reg(a), reg(b), when, op == bytecode.RJSEq || op == bytecode.RJSNe, regTarget(pc, w.SC()))
	case bytecode.RJLtI, bytecode.RJNLtI, bytecode.RJLeI, bytecode.RJNLeI, bytecode.RJGtI, bytecode.RJNGtI, bytecode.RJGeI, bytecode.RJNGeI,
		bytecode.RJEqI, bytecode.RJNeI, bytecode.RJSEqI, bytecode.RJSNeI:
		o, when, _ := regBranch(op)
		branch(o, reg(a), number(float64(w.SB())), when, op == bytecode.RJSEqI || op == bytecode.RJSNeI, regTarget(pc, w.SC()))
	case bytecode.RJLtU, bytecode.RJNLtU, bytecode.RJLeU, bytecode.RJNLeU:
		// The bound read from its cell into a scratch slot, which commits
		// nothing, then the compare.
		t := l.temp()
		l.emit(ir.Instruction{Op: ir.UpvalueRead, Dest: t, Key: uint32(b)}, false)
		o, when, _ := regBranch(op)
		branch(o, reg(a), ir.Slot(t), when, false, regTarget(pc, w.SC()))
	case bytecode.RJTypeof:
		t := l.temp()
		l.emit(ir.Instruction{Op: ir.TypeTest, Left: reg(a), Dest: t, Key: regTypes[w.X()&^bytecode.RCmpTrue&7], When: true}, false)
		branch(ir.Truth, ir.Slot(t), ir.Operand{}, w.X()&bytecode.RCmpTrue != 0, false, regTarget(pc, w.SC()))
	case bytecode.RSwitch:
		// The cases' strict equalities in order, a branch to each body;
		// the next instruction where none holds. Nothing commits.
		for _, sc := range rc.Switches[w.BC()] {
			var v ir.Operand
			switch sc.Kind {
			case bytecode.SwitchNum:
				v = number(sc.Num)
			case bytecode.SwitchTrue:
				v = ir.Literal(ir.Bool(true))
			case bytecode.SwitchFalse:
				v = ir.Literal(ir.Bool(false))
			case bytecode.SwitchNull:
				v = ir.Literal(ir.Value{Kind: ir.Null})
			case bytecode.SwitchStr:
				t := l.temp()
				l.emit(ir.Instruction{Op: ir.StringConst, Dest: t, Key: uint32(regStringConst(fn, sc.Str))}, false)
				v = ir.Slot(t)
			default:
				panic(fmt.Sprintf("switch case of kind %d", sc.Kind))
			}
			branch(ir.Eq, reg(a), v, true, true, int(sc.To))
		}
	case bytecode.RSwitchTypeof:
		t := l.temp()
		for _, sc := range rc.Switches[w.BC()] {
			kind, ok := typeNames[sc.Str]
			if sc.Kind != bytecode.SwitchStr || !ok {
				kind = ir.TypeNone
			}
			l.emit(ir.Instruction{Op: ir.TypeTest, Left: reg(a), Dest: t, Key: uint32(kind), When: true}, false)
			branch(ir.Truth, ir.Slot(t), ir.Operand{}, true, false, int(sc.To))
		}
	case bytecode.RRet:
		l.emit(ir.Instruction{Op: ir.Return, Left: reg(a)}, false)
	case bytecode.RRetUndef:
		l.emit(ir.Instruction{Op: ir.Return, Left: ir.Literal(ir.Value{Kind: ir.Undefined})}, false)
	case bytecode.RCallW, bytecode.RCallMW, bytecode.RNewW:
		// A call, made natively where the VM knows its callee (the VM's
		// feedback, by the call's register pc), by Go otherwise.
		// Not marked Tail: a call in tail position is RCallWT's or
		// RCallMWT's (below).
		if op == bytecode.RCallMW && w.X() >= 1 && pc < len(rc.Marks) && rc.Marks[pc]&bytecode.RMarkLitArg != 0 {
			l.litArgCall(w)
			break
		}
		l.emit(ir.Instruction{Op: ir.Host, Extra: int(w.X()), When: op == bytecode.RCallMW, Window: true, Left: reg(a), Dest: int(b)}, false)
	case bytecode.RClosureW:
		l.emit(ir.Instruction{Op: ir.Closure, Dest: int(a), Key: w.BC()}, false)
	case bytecode.RThrow:
		// A throw a catch clause of the function catches, the innermost
		// handler: its register given the value, and a jump there.
		if h := rc.HandlerAt(pc); h != nil && h.Catches {
			copyTo(int(h.Reg), reg(a))
			l.emit(ir.Instruction{Op: ir.Jump, Target: int(h.To)}, true)
			break
		}
		host()
	case bytecode.RInstanceOf, bytecode.RInstanceOfNext:
		// Go's, from native code where the VM says so (ir's Window).
		l.emit(ir.Instruction{Op: ir.Host, Window: true, Left: reg(b), Right: reg(c), Dest: int(a), Extra: 1}, false)
	case bytecode.RIn:
		// key in obj: Go's, called from native code where that runs nothing.
		l.emit(ir.Instruction{Op: ir.HasProperty, Left: reg(b), Right: reg(c), Dest: int(a)}, false)
	case bytecode.RPrivateIn:
		// #x in obj: natively for the shapes its site met, and otherwise by
		// a call of Go.
		l.emit(ir.Instruction{Op: ir.HasProperty, Left: reg(c), Right: reg(b), Dest: int(a), Private: true}, false)
	case bytecode.RDelete:
		l.emit(ir.Instruction{Op: ir.DeleteProperty, Left: reg(b), Right: reg(c), Dest: int(a), Strict: fn.Strict || w.X()&bytecode.RMarkStrict != 0}, false)
	case bytecode.RArguments:
		// Go's, from the frame's arguments (ir's Frame).
		l.emit(ir.Instruction{Op: ir.Host, Frame: true, Dest: int(a)}, false)
	case bytecode.RLit:
		if !l.regexpLit(pc, w) {
			host()
		}
	case bytecode.RNewArrayK:
		// An array of constants, its arrays sharing them (the VM's shared
		// literals): natively from its site's pool, its arrays whole as Go
		// makes them (ssa's LiteralSite's Shared), or, where the site has
		// given sharing up, its elements written from the constants loaded
		// to scratch slots.
		if !l.constArray(int(a), rc.Literals[rc.Aux[pc]]) {
			host()
		}
	case bytecode.RApplyArgs:
		// f.apply(x, arguments): R[B] f, R[B+1] apply, R[B+2] x, a call of
		// f with the frame's arguments where apply is the realm's, natively
		// or by Go (ssa.CallSite's Forward); anything else the
		// interpreter's, as where the arguments' object, R[C], was made.
		l.emit(ir.Instruction{Op: ir.Host, Extra: 2, Window: true, Left: reg(b), Third: reg(c), Dest: int(a)}, false)
	case bytecode.RAddProp, bytecode.RAddPropI:
		// o.k += v: the read, which may run a getter, so that the addition
		// and the store after it are Generic.
		var v ir.Operand
		if op == bytecode.RAddProp {
			v = reg(b)
		} else {
			v = number(float64(w.SB()))
		}
		key := l.siteName(c)
		old, sum := l.temp(), l.temp()
		l.emit(ir.Instruction{Op: ir.PropertyRead, Left: reg(a), Dest: old, Key: key}, false)
		l.addOrStep(w, old, v, sum, true)
		l.emit(ir.Instruction{Op: ir.PropertyWrite, Left: reg(a), Right: ir.Slot(sum), Key: key, Generic: true}, false)
	case bytecode.RAddIndex, bytecode.RAddIndexK, bytecode.RAddIndexI:
		// a[k] += v: the element's read and the addition into scratch
		// slots, which commit nothing, then the store.
		key, v := reg(b), reg(c)
		switch op {
		case bytecode.RAddIndexK:
			key, v = number(float64(c)), reg(b)
		case bytecode.RAddIndexI:
			v = number(float64(w.SC()))
		}
		old, sum := l.temp(), l.temp()
		l.emit(ir.Instruction{Op: ir.ArrayRead, Left: reg(a), Right: key, Dest: old}, false)
		l.addOrStep(w, old, v, sum, false)
		l.emit(ir.Instruction{Op: ir.ArrayWrite, Left: reg(a), Right: key, Third: ir.Slot(sum)}, false)
	case bytecode.RGetLength:
		l.emit(ir.Instruction{Op: ir.ArrayLength, Left: reg(b), Dest: int(a)}, false)
	case bytecode.RArgsLen:
		l.emit(ir.Instruction{Op: ir.ArgumentRead, When: true, Left: number(0), Third: reg(b), Dest: int(a)}, false)
	case bytecode.RArgsIndex:
		l.emit(ir.Instruction{Op: ir.ArgumentRead, Left: reg(c), Third: reg(b), Dest: int(a)}, false)
	case bytecode.RConcat:
		block(int(a), int(b), int(c), ir.Instruction{Op: ir.StringConcat})
	case bytecode.RStrPart:
		// The part converted where it is, a concat of one.
		l.emit(ir.Instruction{Op: ir.StringConcat, Dest: int(a), Extra: 1}, false)
	case bytecode.RKeyOfBase:
		l.emit(ir.Instruction{Op: ir.ArrayKey, Left: reg(b), Right: reg(c), Dest: int(a)}, false)
	case bytecode.RNewObjectLit:
		// The object, its fields defined in order, then given to register
		// A: the definitions, on an object nothing else sees yet, commit
		// nothing (ir.Program's CommitsAt), the copy last.
		keys := rc.ObjKeys[rc.Aux[pc]]
		t := l.temp()
		l.emit(ir.Instruction{Op: ir.ObjectLiteral, Dest: t}, false)
		for i, k := range keys {
			l.emit(ir.Instruction{Op: ir.FieldDefine, Left: ir.Slot(t), Right: ir.Slot(int(b) + i), Key: k}, false)
		}
		copyTo(int(a), ir.Slot(t))
	case bytecode.RAppend:
		// A local's append: a string's from the start.
		in := ir.Instruction{Op: ir.StringAdd, Left: reg(a), Right: reg(b), Dest: int(a), Owned: true}
		if w.X() == bytecode.RAppendPrefix {
			in.Left, in.Right, in.Prefix = reg(b), reg(a), true
		}
		l.emit(in, false)
	case bytecode.RStrFreeze:
		l.emit(ir.Instruction{Op: ir.StringFreeze, Left: reg(a)}, false)
	case bytecode.RCharCodeAt:
		// The method's permission, then the code unit: neither commits,
		// and anything else leaves for the interpreter's read and call.
		t := l.temp()
		l.emit(ir.Instruction{Op: ir.StringMethod, Left: reg(b), Dest: t}, false)
		l.emit(ir.Instruction{Op: ir.StringCode, Left: ir.Slot(t), Right: reg(b), Third: ir.Slot(int(w.X())), Dest: int(a)}, false)
	case bytecode.RYield:
		// Go's: the interpreter suspends the frame (the VM's regWhole runs
		// no yield), and its resumption enters the code past it. A
		// synchronous generator's, in code a loop's step or a call of
		// next resumed natively, suspends it natively (ir.Instruction's
		// Suspend), its value R[B].
		l.emit(ir.Instruction{Op: ir.Host, Suspend: fn.Generator && !fn.Async, Left: reg(b)}, false)
	case bytecode.RAwait:
		// Go's where the frame suspends, its resumption entering the code
		// past it. An async function's, which the interpreter goes on past
		// in place where its await's job resumed the frame, no job waits
		// and the value is settled (the VM's regSuspend), native code goes
		// on past in place the same way (ir.Instruction's Await): an async
		// generator's never does.
		l.emit(ir.Instruction{Op: ir.Host, Await: fn.Async && !fn.Generator, Left: reg(b), Dest: int(a)}, false)
	case bytecode.RCallWT, bytecode.RCallMWT:
		// A call in tail position: made as the ordinary call while the
		// stack is shallow, natively or by Go, as the interpreter's
		// rhCallWT makes it, native code going on after it (ir's Tail);
		// deeper, where the frame is given to the callee, the interpreter's
		// (regWhole runs none), so that native code keeps no frame a tail
		// call would have given up, and the frame ends after it.
		l.emit(ir.Instruction{Op: ir.Host, Extra: int(w.X()), When: op == bytecode.RCallMWT, Window: true, Tail: true, Left: reg(a), Dest: int(b)}, false)
	case bytecode.RGetPrivate:
		// A private member's read, R[A] = R[B].#R[C]: a property read of
		// the key the register holds (ir.Instruction's Private), for the
		// shapes its site met; Go's,
		// native code going on after it, wherever the key or the shape is
		// another (the VM's privateProperty).
		l.emit(ir.Instruction{Op: ir.PropertyRead, Left: reg(b), Dest: int(a), Key: l.name(uint16(l.rc.Aux[pc])), Third: reg(w.C()), Private: true}, false)
	case bytecode.RSetPrivate:
		// R[A].#R[C] = R[B], a writable field's write, as the read.
		l.emit(ir.Instruction{Op: ir.PropertyWrite, Left: reg(a), Right: reg(b), Key: l.name(uint16(l.rc.Aux[pc])), Third: reg(w.C()), Private: true}, false)
	case bytecode.RStepJLt, bytecode.RStepJLe, bytecode.RStepJLtI, bytecode.RStepJGtI, bytecode.RStepJGeI, bytecode.RStepJLeU:
		// A step and its partner: lowered as the step alone, which falls
		// to the partner at pc+1, lowered as the compare it is, so that
		// the IR is the code's before the two were fused -- inc's or
		// dec's update, add_imm's or sub_imm's binary, by X.
		if !bytecode.StepPaired(rc.Code, pc) {
			panic(fmt.Sprintf("jit: %v at %d without its partner", op, pc))
		}
		switch k := bytecode.StepK(w.X()); {
		case w.X()&bytecode.RStepAdd == 0:
			o := ir.Add
			if k < 0 {
				o = ir.Sub
			}
			l.emit(ir.Instruction{Op: ir.Update, Operator: o, Left: reg(a), Dest: int(a), Extra: -1}, false)
		case k > 0:
			binary(ir.Add, reg(a), number(float64(k)), false)
		default:
			binary(ir.Sub, reg(a), number(float64(-k)), false)
		}
	case bytecode.RAddI32, bytecode.RSubI32, bytecode.RAddII32:
		// (x op y) | 0: the operator into a scratch slot and the ToInt32
		// of the | 0, whose position's pc past the code Aux[pc] is, from it -- the
		// IR of the add, sub, add_imm or sub_imm and the or_imm 0 the
		// instruction stands for, the sum in a scratch slot rather than a
		// register. The operator commits nothing, as arithmetic is built
		// (ssa's commitsBuilt), so the ToInt32 may leave as the or_imm's
		// does, the instruction run again from its start.
		if pc >= len(rc.Aux) || int64(rc.Aux[pc]) < int64(len(rc.Code)) {
			panic(fmt.Sprintf("jit: %v at %d without its | 0's position", op, pc))
		}
		o, right := ir.Add, reg(c)
		switch {
		case op == bytecode.RSubI32:
			o = ir.Sub
		case op == bytecode.RAddII32 && w.X() == bytecode.RAddII32Sub:
			// x - K, SC -K: sub_imm's.
			o, right = ir.Sub, number(float64(-w.SC()))
		case op == bytecode.RAddII32:
			right = number(float64(w.SC()))
		}
		if l.metObject(pc) {
			l.operate(o, ir.FormInt32, reg(b), right, int(a))
			break
		}
		sum := l.temp()
		l.emit(ir.Instruction{Op: ir.Binary, Operator: o, Left: reg(b), Right: right, Dest: sum}, false)
		l.emit(ir.Instruction{Op: ir.Unary, Operator: ir.Int32, Left: ir.Slot(sum), Dest: int(a)}, false)
	default:
		if !op.Cold() {
			panic(fmt.Sprintf("jit: no register lowering for %v", op))
		}
		l.lowerCold(pc, w)
	}
}

// RegArrayLiteral reports whether the lowering makes the array literal of
// the register instruction at register pc rpc of rc, fn's register code --
// new_array's, new_array_k's -- natively, an ir.ArrayLiteral, as far as the
// instruction says: one of no more elements than an ArrayLiteral takes,
// new_array_k's of constants that are numbers, strings or BigInts. The
// lowering decides so by it; any other is Go's.
func RegArrayLiteral(rc *bytecode.RegCode, fn *bytecode.Function, rpc int) bool {
	if rc == nil || rpc < 0 || rpc >= len(rc.Code) {
		return false
	}
	w := rc.Code[rpc]
	switch w.Op() {
	case bytecode.RNewArray:
		return regArrayFits(int(w.C()))
	case bytecode.RNewArrayK:
		if rpc >= len(rc.Aux) || int(rc.Aux[rpc]) >= len(rc.Literals) {
			return false
		}
		return regConstArrayFits(regView(rc, fn).Constants, rc.Literals[rc.Aux[rpc]])
	}
	return false
}

// regArrayFits reports whether an array literal of n elements is an
// ir.ArrayLiteral's.
func regArrayFits(n int) bool { return n <= ir.MaxArrayLiteral }

// regConstArrayFits reports whether new_array_k's literal of the
// constants lit, of consts, is an ir.ArrayLiteral's: no longer than one
// takes, each constant a number, a string or a BigInt.
func regConstArrayFits(consts []bytecode.Constant, lit []bytecode.LitElem) bool {
	if !regArrayFits(len(lit)) {
		return false
	}
	for _, x := range lit {
		if x.Kind != bytecode.LitConst {
			continue
		}
		if int(x.K) >= len(consts) {
			return false
		}
		switch consts[x.K].Kind {
		case bytecode.ConstNumber, bytecode.ConstString, bytecode.ConstBigInt:
		default:
			return false
		}
	}
	return true
}

// constArray lowers new_array_k's literal of the constants lit to dest:
// each loaded to a scratch slot, the literal made over them (ArrayLiteral),
// its result copied out. It reports false, lowering nothing, for a literal
// longer than an ArrayLiteral takes or of a constant other than a number,
// a string or a BigInt.
func (l *regLowering) constArray(dest int, lit []bytecode.LitElem) bool {
	consts := l.fn.Constants
	if !regConstArrayFits(consts, lit) {
		return false
	}
	base := l.scratch + l.used
	for range lit {
		l.temp()
	}
	if len(lit) == 0 {
		base = l.temp()
	}
	for i, x := range lit {
		v := ir.Value{Kind: ir.Undefined}
		switch x.Kind {
		case bytecode.LitConst:
			switch c := consts[x.K]; c.Kind {
			case bytecode.ConstNumber:
				l.emit(ir.Instruction{Op: ir.Copy, Dest: base + i, Left: number(c.Num)}, false)
			case bytecode.ConstString:
				l.emit(ir.Instruction{Op: ir.StringConst, Dest: base + i, Key: x.K}, false)
			case bytecode.ConstBigInt:
				l.emit(ir.Instruction{Op: ir.BigIntConst, Dest: base + i, Key: x.K}, false)
			}
			continue
		case bytecode.LitTrue:
			v = ir.Bool(true)
		case bytecode.LitFalse:
			v = ir.Bool(false)
		case bytecode.LitNull:
			v.Kind = ir.Null
		}
		l.emit(ir.Instruction{Op: ir.Copy, Dest: base + i, Left: ir.Literal(v)}, false)
	}
	l.emit(ir.Instruction{Op: ir.ArrayLiteral, Dest: base, Extra: len(lit)}, false)
	l.emit(ir.Instruction{Op: ir.Copy, Dest: dest, Left: ir.Slot(base)}, false)
	return true
}

// lowerCold appends the IR of operation w at pc, one of no hot loop: a few
// natively, and Go's the rest.
func (l *regLowering) lowerCold(pc int, w bytecode.RInstr) {
	a, b := w.A(), w.B()
	switch sub := w.Op(); sub {
	case bytecode.RNewRegExp:
		// From a pool the VM fills with its pattern's, as an object
		// literal's.
		l.emit(ir.Instruction{Op: ir.ObjectLiteral, Dest: int(a)}, false)
	case bytecode.RTemplateObject:
		l.emit(ir.Instruction{Op: ir.TemplateObject, Dest: int(a), Key: w.BC()}, false)
	case bytecode.RIterClose:
		if w.X() == bytecode.RIterCloseForIn {
			// A for-in's cursor, which closing marks done for the next
			// loop to take, and nothing else: native code marks it so
			// (ssa.OpForInDone). Left as it was, no loop native code
			// left early gave its cursor back, and each made a new one.
			l.emit(ir.Instruction{Op: ir.IterClose, Left: reg(b), When: true}, false)
			break
		}
		l.emit(ir.Instruction{Op: ir.IterClose, Left: reg(b)}, false)
	case bytecode.RGetGlobalOpt:
		l.emit(ir.Instruction{Op: ir.BindingRead, Left: ir.Literal(ir.Value{Kind: ir.Undefined}), Dest: int(a), Key: l.name(b)}, false)
	case bytecode.RIterStep, bytecode.RIterRest:
		l.emit(ir.Instruction{Op: ir.IterStep, Left: reg(b), Dest: int(a), When: true, Rest: sub == bytecode.RIterRest}, false)
	case bytecode.RCheckCoercible:
		l.emit(ir.Instruction{Op: ir.Coercible, Left: reg(a)}, false)
	case bytecode.RToString:
		l.emit(ir.Instruction{Op: ir.StringConcat, Dest: int(a), Extra: 1}, false)
	case bytecode.RCheckGlobalRef:
		l.emit(ir.Instruction{Op: ir.BindingCheck, Dest: int(a), Key: l.name(b)}, false)
	case bytecode.RAssertResolved:
		// R[A], check_global_ref's answer, checked natively (ir.Resolved):
		// Go throws the ReferenceError from an exit where it is false. R[A]
		// keeps it.
		l.emit(ir.Instruction{Op: ir.Resolved, Left: reg(a), Right: reg(a), Dest: int(a), Key: l.name(b)}, false)
	case bytecode.RGetUpvalCheck:
		l.emit(ir.Instruction{Op: ir.UpvalueRead, Dest: int(a), Key: w.BC(), Check: true}, false)
	case bytecode.RSetUpvalCheck:
		if k := w.BC(); int(k) < len(l.fn.Upvalues) && l.fn.Upvalues[k].Mutable {
			l.emit(ir.Instruction{Op: ir.UpvalueWrite, Left: reg(a), Key: k, Check: true}, false)
			break
		}
		// A constant's assignment, which throws.
		l.emit(ir.Instruction{Op: ir.Host}, false)
	case bytecode.RSuperCall:
		if l.this < 0 {
			l.emit(l.hostAt(pc), false)
			break
		}
		// A derived constructor's super(...) of the B arguments in the
		// registers from C: a call of the parent with the instance as its
		// receiver, natively or by Go (ssa.CallSite's Super), as the stack
		// form's super_call -- the this slot, then the arguments, from the
		// window's first register, Left; the this it binds R[A]'s, and
		// register 1's and the this slot's from here.
		l.emit(ir.Instruction{Op: ir.Host, Window: true, Extra: int(b), Left: reg(w.C()), Dest: int(a)}, false)
	case bytecode.RThis, bytecode.RCheckThis:
		this := l.this
		if this < 0 && l.fn.Kind == bytecode.KindArrow {
			// An arrow of a derived constructor's, which shares its this
			// binding or captured its value: its register 1, the value
			// bound, wherever its code runs -- Go enters it only once the
			// binding it shares is bound, writing the value there
			// (jitRegThisBound), and a native call only so, giving it the
			// value (mir's arrowBound) -- and a bound binding changes no
			// more. Checked all the same, as V8's code checks the hole of
			// the this its context holds.
			this = 1
		}
		if this < 0 {
			l.emit(l.hostAt(pc), false)
			break
		}
		// A derived constructor's this binding, the this slot, or an
		// arrow's register 1: checked bound, Go's where not, which throws
		// (ssa's this check).
		dest := int(a)
		if sub == bytecode.RCheckThis {
			dest = l.temp()
		}
		l.emit(ir.Instruction{Op: ir.Copy, Dest: dest, Left: ir.Slot(this), Check: true, CheckSlot: this}, false)
	case bytecode.RDerivedRet:
		if l.this < 0 || !l.undefinedAt(pc, int(a)) {
			// Anything but undefined returned -- an object, or what the
			// construction throws for -- is Go's.
			l.emit(l.hostAt(pc), false)
			break
		}
		// undefined returned: the this binding, checked bound -- Go's
		// where not, which throws.
		l.emit(ir.Instruction{Op: ir.Copy, Dest: int(a), Left: ir.Slot(l.this), Check: true, CheckSlot: l.this}, false)
	case bytecode.RNewTarget:
		if l.fn.Generator || l.fn.Async {
			// A generator's, undefined, and an async function's, which its
			// frame has at each resumption: Go's, from the frame.
			l.emit(ir.Instruction{Op: ir.Host, Frame: true, Dest: int(a)}, false)
			break
		}
		l.emit(ir.Instruction{Op: ir.NewTarget, Dest: int(a)}, false)
	case bytecode.RRestParam:
		// Go's, from the frame (ir's Frame).
		l.emit(ir.Instruction{Op: ir.Host, Frame: true, Dest: int(a)}, false)
	case bytecode.RCloseRegs:
		// A scope's end, closing what closures captured of the B
		// registers from A: natively, or by a call of Go on the frame
		// (ssa.GoClose).
		l.emit(ir.Instruction{Op: ir.CloseUpvalues, Key: uint32(a), Extra: int(b)}, false)
	case bytecode.RWrap:
		// x op y, the second argument of the asUintN or asIntN call right
		// after it: the operator alone, the call made after it as any
		// call, which native code makes of BigInts held in their values
		// (ssa/bigint.go) -- the interpreter's wrap's way when the callee
		// is another, never passing the call over, so that native code
		// goes on after it.
		o, ok := regWrapOperator(l.rc, pc)
		if !ok {
			l.emit(l.hostAt(pc), false)
			break
		}
		l.emit(ir.Instruction{Op: ir.Binary, Operator: o, Left: reg(b), Right: reg(w.C()), Dest: int(a)}, false)
	default:
		l.emit(l.hostAt(pc), false)
	}
}

// regWrapOperator is the operator of rc's wrap at pc (its Aux's
// operation's), or false for one it does not know.
func regWrapOperator(rc *bytecode.RegCode, pc int) (ir.Operator, bool) {
	if pc >= len(rc.Aux) {
		return 0, false
	}
	switch op := bytecode.ROp(rc.Aux[pc] & 127); op {
	case bytecode.RAdd:
		return ir.Add, true
	case bytecode.RSub:
		return ir.Sub, true
	case bytecode.RMul:
		return ir.Mul, true
	case bytecode.RBitAnd, bytecode.RBitOr, bytecode.RBitXor, bytecode.RShl, bytecode.RShr:
		return ir.BitAnd + ir.Operator(op-bytecode.RBitAnd), true
	}
	return 0, false
}

// hostAt is the Host of the register instruction at pc, which Go runs
// whole: called from native code where Go may run it on the frame and the
// registers it reads and writes are known (RegAccess) -- up to four read,
// one written -- the code going on after it (ir.Instruction's Whole); left
// to an exit otherwise. A return, a suspension, a call in tail position
// and a throw, which end the frame's flow or are the interpreter's alone,
// leave.
func (l *regLowering) hostAt(pc int) ir.Instruction { return regHostAt(l.rc, pc) }

// regHostAt is hostAt of rc's instruction pc.
func regHostAt(rc *bytecode.RegCode, pc int) ir.Instruction {
	switch rc.Code[pc].Op() {
	case bytecode.RRet, bytecode.RRetUndef, bytecode.RYield, bytecode.RCallWT, bytecode.RCallMWT, bytecode.RAwait,
		bytecode.RYieldStar, bytecode.REndParams, bytecode.RGenEntry, bytecode.RIterResume, bytecode.RThrow,
		bytecode.RCheckThis, bytecode.RDeleteSuper, bytecode.RSuperCall, bytecode.RSuperForward, bytecode.RSuperSpread, bytecode.RDerivedRet:
		// Or reads the frame's this binding, which no operand names.
		return ir.Instruction{Op: ir.Host}
	}
	var rbuf [8]int
	var wbuf [4]int
	reads, writes, all := regAccessInto(rc, pc, rbuf[:0], wbuf[:0])
	if all || len(reads) > 4 || len(writes) > 1 {
		return ir.Instruction{Op: ir.Host}
	}
	in := ir.Instruction{Op: ir.Host, Whole: true, Extra: len(reads), Dest: -1}
	for i, r := range reads {
		switch i {
		case 0:
			in.Left = ir.Slot(r)
		case 1:
			in.Right = ir.Slot(r)
		case 2:
			in.Third = ir.Slot(r)
		case 3:
			in.Fourth = int32(r)
		}
	}
	if len(writes) == 1 {
		in.Dest = writes[0]
	}
	return in
}

// addOrStep emits the operator of w, o.k += v or o[k] += v, into the scratch
// slot sum: the addition of v to old, the slot the read before it gave, or,
// where w is ++ or --, a step (bytecode's UpdateStep), which converts a
// string to a number where + would join it to one.
func (l *regLowering) addOrStep(w bytecode.RInstr, old int, v ir.Operand, sum int, generic bool) {
	switch bytecode.UpdateStep(w) {
	case 1:
		l.emit(ir.Instruction{Op: ir.Update, Operator: ir.Add, Left: ir.Slot(old), Dest: sum, Extra: -1, Generic: generic}, false)
	case -1:
		l.emit(ir.Instruction{Op: ir.Update, Operator: ir.Sub, Left: ir.Slot(old), Dest: sum, Extra: -1, Generic: generic}, false)
	default:
		l.emit(ir.Instruction{Op: ir.Binary, Operator: ir.Add, Left: ir.Slot(old), Right: v, Dest: sum, Generic: generic}, false)
	}
}

// regOperates reports whether w is an arithmetic, bitwise or shift operator
// of two operands and one result, nothing else of the instruction read or
// written (ir.Instruction's Operate). An addition that appends to an
// upvalue's string in place (RAddAppend) is not one.
func regOperates(w bytecode.RInstr) (ir.Form, bool) {
	switch w.Op() {
	case bytecode.RAdd:
		if w.X()&bytecode.RAddAppend != 0 {
			return ir.FormAppend, true
		}
		return ir.FormNone, true
	case bytecode.RAppend:
		if w.X() == bytecode.RAppendPrefix {
			return ir.FormPrepend, true
		}
		return ir.FormAppend, true
	case bytecode.RSub, bytecode.RMul,
		bytecode.RBitAnd, bytecode.RBitOr, bytecode.RBitXor, bytecode.RShl, bytecode.RShr, bytecode.RUShr,
		bytecode.RAddI, bytecode.RSubI, bytecode.RMulI,
		bytecode.RAndI, bytecode.ROrI, bytecode.RXorI, bytecode.RShlI, bytecode.RShrI, bytecode.RUShrI:
		return ir.FormNone, true
	case bytecode.RBin:
		op := bytecode.Op(w.X())
		return ir.FormNone, op == bytecode.OpDiv || op == bytecode.OpMod || op == bytecode.OpPow
	}
	return ir.FormNone, false
}

// operate emits the operator o, of form, of register instruction pc on
// left and right for its routine to make (ir.Instruction's Operate), its
// answer to dest.
func (l *regLowering) operate(o ir.Operator, form ir.Form, left, right ir.Operand, dest int) {
	n := 1
	if right.Slot >= 0 {
		n = 2
	}
	l.emit(ir.Instruction{Op: ir.Host, Whole: true, Extra: n, Operate: true, Operator: o, Form: form, Left: left, Right: right, Dest: dest}, false)
}

// metObject reports whether the operator at register pc met an object
// (Hints' WholeOps), in code native code makes operators for.
func (l *regLowering) metObject(pc int) bool {
	return !l.rc.Typed && regHinted(l.m.hints.WholeOps, uint32(pc), &l.hintSteps)
}

// regOneForm is the operator of one operand w is that converts it to a
// number (ir.Form), if it is one.
func regOneForm(w bytecode.RInstr) ir.Form {
	switch w.Op() {
	case bytecode.RInc:
		return ir.FormInc
	case bytecode.RDec:
		return ir.FormDec
	case bytecode.RUnary:
		switch bytecode.Op(w.X()) {
		case bytecode.OpNeg:
			return ir.FormNeg
		case bytecode.OpPos:
			return ir.FormPos
		case bytecode.OpBitNot:
			return ir.FormNot
		case bytecode.OpToNumeric:
			return ir.FormNumeric
		}
	}
	return ir.FormNone
}

// LiveCheck, which the VM's tests set, is told of each program lowered from
// fn's register code once its liveness is made.
var LiveCheck func(p *ir.Program, fn *bytecode.Function)

// liveRegs fills p's Live (ir.Program's): for each instruction, the
// registers the code from there may read before it writes them, a backward
// dataflow over the program, each Host's registers by its register
// instruction (RegAccess). A throw goes to the handler in force, whatever
// the instruction writes; a register a closure captures is live
// throughout, which the closure may read at any call. keepParams does
// the same for parameters observable through legacy Function.arguments.
//
// The dataflow runs over the program's blocks, each block's set at its
// start found again from its successors' until none changes, and then each
// instruction's from its block's end: the sets are ir.Liveness's, each the
// one after it with what the instruction writes taken out and what it
// reads put in, which shares the rest. A dense row of every register at
// every instruction had made the liveness of n registers and m
// instructions n·m bits, and each pass over it as long, whatever the
// instructions changed.
func liveRegs(p *ir.Program, rc *bytecode.RegCode, keepParams bool) {
	liveRegsWithScratch(p, rc, keepParams, nil)
}

func liveRegsWithScratch(p *ir.Program, rc *bytecode.RegCode, keepParams bool, ls *regScratch) {
	if ls == nil {
		ls = new(regScratch)
	}
	n, m := p.Regs, len(p.Code)
	lb := &ls.lb
	lb.Reset(n)
	captured := func(r int) bool { return r >= 0 && r < len(p.Captured) && p.Captured[r] }
	keptParam := func(r int) bool { return keepParams && r >= p.ParamBase && r < p.ParamBase+p.Params }
	ops := ls.ops[:0]
	for r := range min(n, len(p.Captured)) {
		if p.Captured[r] {
			ops = append(ops, ir.LiveOp{Slot: int32(r)})
		}
	}
	if keepParams {
		for r := p.ParamBase; r < min(n, p.ParamBase+p.Params); r++ {
			if !captured(r) {
				ops = append(ops, ir.LiveOp{Slot: int32(r)})
			}
		}
	}
	always := lb.Apply(lb.Empty(), ops)
	reach := func(i int) bool { return i >= 0 && i < m && p.Maps[i].Depth >= 0 }

	// Each reachable instruction's changes, in order: the registers it
	// writes taken out -- but a captured one, which is live throughout --
	// then those it reads put in; or all of them, where it may read any.
	opAt := growInt32s(&ls.opAt, m+1, false)
	all := growBools(&ls.all, m)
	ops = ops[:0]
	kill := func(r int) {
		if k := r - p.ParamBase; k >= 0 && k < len(p.HomeParams) {
			p.HomeParams[k] = true
		}
		if r >= 0 && r < n && !captured(r) && !keptParam(r) {
			ops = append(ops, ir.LiveOp{Slot: int32(r), Clear: true})
		}
	}
	gen := func(r int) {
		if r >= 0 && r < n {
			ops = append(ops, ir.LiveOp{Slot: int32(r)})
		}
	}
	// The parameters a mapped arguments object aliases where the code, or
	// a closure, assigns them (ArgumentParams), live at each read of the
	// arguments: Go's read of
	// arguments[k] is given them, and the object the interpreter makes at
	// an exit -- for a key past the arguments -- reads their registers.
	aliased := func(op bytecode.ROp) {
		switch op {
		case bytecode.RArgsIndex, bytecode.RArgsLen, bytecode.RArguments, bytecode.RApplyArgs:
			for k := range p.ArgumentParams {
				gen(p.ParamBase + k)
			}
		}
	}
	// The instructions' successors but the next one -- a jump's, and the
	// handler in force -- and whether each goes on to the next.
	falls := growBools(&ls.falls, m)
	far := growInt32s(&ls.far, 2*m, false)
	// stepped is the register a loop's step writes where it goes on, the
	// next instruction, by the step's index; -1 elsewhere.
	stepped := growInt32s(&ls.stepped, m, false)
	var accReadsBuf [8]int
	var accWritesBuf [4]int
	for i := range m {
		opAt[i] = int32(len(ops))
		far[2*i], far[2*i+1] = -1, -1
		stepped[i] = -1
		if !reach(i) {
			continue
		}
		ins := &p.Code[i]
		switch ins.Op {
		case ir.Jump:
			far[2*i] = int32(ins.Target)
		case ir.Return:
		case ir.Branch, ir.IterStep:
			falls[i] = true
			if ins.Op == ir.Branch || !ins.When {
				far[2*i] = int32(ins.Target)
			}
		default:
			falls[i] = true
			if ins.Op == ir.Host {
				if w := rc.Code[p.Origin[i]]; regGoBranches(w) {
					far[2*i] = int32(p.At(p.Origin[i] + 2))
				}
			}
		}
		if p.HandlerAt != nil && p.HandlerAt[i] != 0 {
			far[2*i+1] = int32(p.Handlers[p.HandlerAt[i]-1].PC)
		}
		if ins.Op == ir.Host {
			reads, writes, a := regAccessInto(rc, int(p.Origin[i]), accReadsBuf[:0], accWritesBuf[:0])
			for _, r := range writes {
				kill(r)
			}
			if w := rc.Code[p.Origin[i]]; w.Op() == bytecode.RCallW || w.Op() == bytecode.RCallWT || w.Op() == bytecode.RNewW {
				// The receiver the plain call or the construction writes
				// (RegAccess).
				kill(int(w.A()) + 1)
			}
			all[i] = a
			for _, r := range reads {
				gen(r)
			}
			aliased(rc.Code[p.Origin[i]].Op())
		} else {
			a, b := ins.Writes()
			if ins.Op == ir.IterStep && !ins.When {
				// A loop's step writes its value only where it goes on:
				// at the loop's end the register is what it was. Its
				// register is taken out of what the next instruction's
				// set has alone (transfer): a register no code past the loop reads is not live at the
				// step, nor kept alive across it for a state there.
				if k := a - p.ParamBase; k >= 0 && k < len(p.HomeParams) {
					p.HomeParams[k] = true
				}
				if a >= 0 && a < n && !captured(a) {
					stepped[i] = int32(a)
				}
				a = -1
			}
			kill(a)
			kill(b)
			var rbuf [8]int
			for _, r := range irReadsInto(ins, rbuf[:0]) {
				gen(r)
			}
			if ins.Op == ir.ArgumentRead {
				aliased(rc.Code[p.Origin[i]].Op())
			}
			if ins.Op == ir.Update {
				switch w := rc.Code[p.Origin[i]]; w.Op() {
				case bytecode.RAddIndexK:
					// The step of o[1]++ is its operation's own (addOrStep),
					// and in a register too, which Go's reads at an exit.
					gen(int(w.B()))
				case bytecode.RInc, bytecode.RDec:
					// The handlers of native code, and the baseline tier's
					// code, step the register that they write, which holds
					// what the one read was converted from. Left out of an
					// exit's state it held whatever a call before had left
					// there, a number, and r = o.k++ stored that and 1.
					gen(int(w.A()))
				}
			}
			if ins.Check {
				if w := rc.Code[p.Origin[i]]; w.Op() == bytecode.RDerivedRet {
					// derived_ret's copy of the this binding, its operand
					// known undefined (the lowering's undefinedAt), leaves where
					// the slot is unbound for Go to run the instruction,
					// which reads the operand: live there, its undefined in
					// the exit's state. Dead to the copy, the exit had left
					// the window's stale value, which Go's derived_ret
					// returned -- a derived constructor whose this an
					// arrow's super() bound, which native code's this slot
					// does not see.
					gen(int(w.A()))
				}
			}
		}
	}
	opAt[m] = int32(len(ops))
	ls.ops = ops
	ls.unread = ls.unread[:0]
	for r, read := range [2]bool{p.FrameCallee, p.ReadsThis} {
		if !read && r < n && !captured(r) {
			ls.unread = append(ls.unread, ir.LiveOp{Slot: int32(r), Clear: true})
		}
	}

	// The blocks: an instruction that any but the one before goes to starts
	// one, and one that goes anywhere but to the next ends its own, so that
	// within a block each instruction goes on to the next, but for the
	// handler in force.
	starts := growBools(&ls.starts, m+1)
	starts[0], starts[m] = true, true
	for i := range m {
		if j := far[2*i]; j >= 0 && int(j) < m {
			starts[j] = true
		}
		if j := far[2*i+1]; j >= 0 && int(j) < m {
			starts[j] = true
		}
		if !falls[i] || far[2*i] >= 0 {
			starts[i+1] = true
		}
	}
	blockStart := ls.blockStart[:0]
	blockOf := growInt32s(&ls.blockOf, m, false)
	for i := range m {
		if starts[i] {
			blockStart = append(blockStart, int32(i))
		}
		blockOf[i] = int32(len(blockStart) - 1)
	}
	nb := len(blockStart)
	blockStart = append(blockStart, int32(m))
	ls.blockStart = blockStart
	// Each block's set at its start, from, at a reachable start, every
	// register a closure captures, which the solution has there.
	in := growLiveSets(&ls.in, nb, true)
	for k := range nb {
		if reach(int(blockStart[k])) {
			in[k] = always
		}
	}
	// The blocks whose sets read a block's: those that go to it, and
	// those with an instruction it is the handler of.
	predAt := growInt32s(&ls.predAt, nb+1, true)
	addLivePredEdges(ls, nb, m, nil)
	for k := range nb {
		predAt[k+1] += predAt[k]
	}
	preds := growInt32s(&ls.preds, int(predAt[nb]), false)
	fill := growInt32s(&ls.fill, nb, false)
	copy(fill, predAt[:nb])
	addLivePredEdges(ls, nb, m, fill)
	dirty := growBools(&ls.dirty, nb)
	for k := range dirty {
		dirty[k] = true
	}
	for changed := true; changed; {
		changed = false
		for k := nb - 1; k >= 0; k-- {
			if !dirty[k] {
				continue
			}
			dirty[k] = false
			if s := liveTransfer(ls, p, always, m, k, nil); !lb.Equal(s, in[k]) {
				in[k] = s
				changed = true
				for _, q := range preds[predAt[k]:predAt[k+1]] {
					dirty[q] = true
				}
			}
		}
	}
	roots := growLiveSets(&ls.roots, m, false)
	for k := range nb {
		liveTransfer(ls, p, always, m, k, roots)
	}
	// An exit anywhere in a register instruction's lowering runs it again
	// from its start (ir.Program's Origin): what is live at each of its
	// instructions is what is live at its first, which the interpreter
	// reads -- new_array's elements, copied to scratch slots, are read
	// there, not where the literal is made.
	for i := 1; i < m; i++ {
		if p.Origin[i] == p.Origin[i-1] {
			roots[i] = roots[i-1]
		}
	}
	p.Live = lb.Finish(roots)
}

//go:noinline
func addLivePredEdges(ls *regScratch, nb, m int, fill []int32) {
	blockStart, blockOf, falls, far, predAt, preds := ls.blockStart, ls.blockOf, ls.falls, ls.far, ls.predAt, ls.preds
	add := func(from int, to int32) {
		if fill == nil {
			predAt[to+1]++
		} else {
			preds[fill[to]] = int32(from)
			fill[to]++
		}
	}
	for k := range nb {
		last := int(blockStart[k+1]) - 1
		if falls[last] && last+1 < m {
			add(k, blockOf[last+1])
		}
		if j := far[2*last]; j >= 0 && int(j) < m {
			add(k, blockOf[j])
		}
		for i := blockStart[k]; i < blockStart[k+1]; i++ {
			if j := far[2*i+1]; j >= 0 && int(j) < m {
				add(k, blockOf[j])
			}
		}
	}
}

//go:noinline
func liveTransfer(ls *regScratch, p *ir.Program, always ir.LiveSet, m, k int, roots []ir.LiveSet) ir.LiveSet {
	lb := &ls.lb
	blockStart, blockOf, in, falls, far, stepped, all, ops, opAt := ls.blockStart, ls.blockOf, ls.in, ls.falls, ls.far, ls.stepped, ls.all, ls.ops, ls.opAt
	reach := func(i int) bool { return i >= 0 && i < m && p.Maps[i].Depth >= 0 }
	at := func(j int32) ir.LiveSet {
		if !reach(int(j)) {
			return lb.Empty()
		}
		return in[blockOf[j]]
	}
	s, e := int(blockStart[k]), int(blockStart[k+1])
	cur := lb.Empty()
	lb.Edit()
	for i := e - 1; i >= s; i-- {
		if roots != nil && i < e-1 && p.Origin[i] != p.Origin[i+1] {
			lb.Edit()
		}
		if !reach(i) {
			cur = lb.Empty()
			if roots != nil {
				roots[i] = cur
			}
			continue
		}
		switch {
		case i == e-1:
			cur = always
			if falls[i] {
				next := at(int32(i + 1))
				if r := stepped[i]; r >= 0 && lb.Has(next, int(r)) {
					var one [1]ir.LiveOp
					one[0] = ir.LiveOp{Slot: r, Clear: true}
					next = lb.Apply(next, one[:])
				}
				cur = lb.Union(next, cur)
			}
			cur = lb.Union(cur, at(far[2*i]))
		case !reach(i + 1):
			// What a reachable instruction's set has, after one that
			// is not.
			cur = always
		}
		if all[i] {
			// Every register, but the function's and its this where the
			// code reads neither: a native call leaves those of its
			// callee's window as the stack had them (ssa.CallSite's
			// ReadsFunction). One read after it is live all the same.
			next := cur
			cur = lb.Full()
			for k, u := range ls.unread {
				if !lb.Has(next, int(u.Slot)) {
					cur = lb.Apply(cur, ls.unread[k:k+1])
				}
			}
		} else {
			cur = lb.Apply(cur, ops[opAt[i]:opAt[i+1]])
		}
		if j := far[2*i+1]; j >= 0 {
			// The handler in force: what it reads, but for the register
			// it is given what was thrown in, which a throw writes on its
			// way there (the VM's regCatch). Counted live, a catch's
			// binding was live wherever its try is, the try's loop's
			// header among them, which merged it there for the states
			// alone and boxed it at every turn.
			h := at(j)
			if r := int(p.Handlers[p.HandlerAt[i]-1].Reg); lb.Has(h, r) && !lb.Has(always, r) {
				var one [1]ir.LiveOp
				one[0] = ir.LiveOp{Slot: int32(r), Clear: true}
				h = lb.Apply(h, one[:])
			}
			cur = lb.Union(cur, h)
		}
		if roots != nil {
			roots[i] = cur
		}
	}
	return cur
}

// irReads is the slots in reads.
func irReads(in *ir.Instruction) []int {
	return irReadsInto(in, nil)
}

// irReadsInto is irReads appended to out, which may be a caller's small
// array (out[:0]), read before the next call given it and kept by no
// caller past that.
func irReadsInto(in *ir.Instruction, out []int) []int {
	if in.ChecksSlot() {
		out = append(out, in.CheckSlot)
	}
	switch in.Op {
	case ir.Copy, ir.Unary, ir.Update, ir.ArrayLength, ir.Return, ir.Rethrow, ir.IterStep, ir.IterClose, ir.Coercible,
		ir.StringFreeze, ir.StringMethod, ir.TypeTest, ir.BindingWrite, ir.StringPart, ir.UpvalueWrite,
		ir.PropertyRead, ir.ReferenceRead, ir.BindingRead:
		if in.Left.Slot >= 0 {
			out = append(out, in.Left.Slot)
		}
	case ir.CopyPair, ir.StoreLoad, ir.Binary, ir.Raw, ir.StringAdd, ir.ArrayRead, ir.ArrayKey, ir.ArrayUpdate, ir.Resolved,
		ir.HasProperty, ir.DeleteProperty, ir.FieldDefine, ir.PropertyWrite:
		if in.Left.Slot >= 0 {
			out = append(out, in.Left.Slot)
		}
		if in.Right.Slot >= 0 {
			out = append(out, in.Right.Slot)
		}
	case ir.Swap:
		out = append(out, in.Dest, in.Extra)
	case ir.ArrayWrite, ir.StringCode:
		if in.Left.Slot >= 0 {
			out = append(out, in.Left.Slot)
		}
		if in.Right.Slot >= 0 {
			out = append(out, in.Right.Slot)
		}
		if in.Third.Slot >= 0 {
			out = append(out, in.Third.Slot)
		}
	case ir.ArgumentRead:
		if in.Left.Slot >= 0 {
			out = append(out, in.Left.Slot)
		}
		if in.Third.Slot >= 0 {
			out = append(out, in.Third.Slot)
		}
	case ir.Branch:
		if in.Left.Slot >= 0 {
			out = append(out, in.Left.Slot)
		}
		if in.Operator != ir.Truth && in.Operator != ir.Nullish && in.Right.Slot >= 0 {
			out = append(out, in.Right.Slot)
		}
	case ir.ArrayLiteral, ir.StringConcat:
		for k := range in.Extra {
			out = append(out, in.Dest+k)
		}
	}
	if (in.Private && in.Op != ir.HasProperty || in.Op == ir.Raw && in.Raw == ir.RawStore) && in.Third.Slot >= 0 {
		out = append(out, in.Third.Slot)
	}
	return out
}

//go:noinline
func appendSpan(dst []int, from, n int) []int {
	for i := range n {
		dst = append(dst, from+i)
	}
	return dst
}

// RegAccess is the registers the register instruction at pc, which Go
// runs (a Host), reads and writes, in the order a whole Host's operands
// name them (ir.Instruction's Whole); all where it may read any.
func RegAccess(rc *bytecode.RegCode, pc int) (reads, writes []int, all bool) {
	return regAccessInto(rc, pc, nil, nil)
}

//go:noinline
func regAccessInto(rc *bytecode.RegCode, pc int, reads, writes []int) (r, w []int, all bool) {
	w0 := rc.Code[pc]
	a, b, c := int(w0.A()), int(w0.B()), int(w0.C())
	r0, r1, r2, r3 := -1, -1, -1, -1
	wr := -1
	switch w0.Op() {
	case bytecode.RCallW, bytecode.RCallWT, bytecode.RNewW:
		// A plain call's or construction's receiver register, R[A+1], the call
		// writes (regCallThis, regConstruct) -- and reads nowhere: a read had
		// kept the register live from the function's start, carried round its
		// loops (liveRegs, which kills it).
		reads = appendSpan(append(reads, a), a+2, int(w0.X()))
		wr = b
	case bytecode.RCallMW, bytecode.RCallMWT:
		reads = appendSpan(reads, a, 2+int(w0.X()))
		wr = b
	case bytecode.RNewArray:
		reads = appendSpan(reads, b, c)
		wr = a
	case bytecode.RObjectRest:
		reads = appendSpan(append(reads, b), c, int(rc.Aux[pc]))
		wr = a
	case bytecode.RCallSpread:
		reads = appendSpan(reads, a, 3)
		wr = b
	case bytecode.RSuperCall:
		// Register 1 too, in a derived constructor, which it is not
		// counted as writing: what is live there stays so.
		reads = appendSpan(reads, c, b)
		wr = a
	case bytecode.RApplyArgs:
		reads = appendSpan(reads, b, 3)
		r0, wr = c, a
	case bytecode.RLit:
		if w0.X()&bytecode.RLitCall != 0 {
			r0 = a + 2
			writes = append(writes, a, a+1, b)
		} else {
			writes = append(writes, a, a+1)
		}
	case bytecode.RGetPrivate, bytecode.RInstanceOf, bytecode.RInstanceOfNext, bytecode.RPrivateIn,
		bytecode.RAdd, bytecode.RSub, bytecode.RMul, bytecode.RBin, bytecode.RAddI32, bytecode.RSubI32,
		bytecode.RBitAnd, bytecode.RBitOr, bytecode.RBitXor, bytecode.RShl, bytecode.RShr, bytecode.RUShr:
		r0, r1, wr = b, c, a
	case bytecode.RPostInc, bytecode.RPostDec:
		writes = append(writes, a)
		r0, wr = b, b
	case bytecode.RSetPrivate, bytecode.RDefineIndex, bytecode.RDefineGetterIndex, bytecode.RDefineSetterIndex,
		bytecode.RClassGetterIndex, bytecode.RClassSetterIndex, bytecode.RClassIndex,
		bytecode.RAddPrivateMethod, bytecode.RAddPrivateGetter, bytecode.RAddPrivateSetter,
		bytecode.RDefinePrivate, bytecode.RDefinePrivateMethod, bytecode.RDefinePrivateGetter, bytecode.RDefinePrivateSetter:
		r0, r1, r2 = a, b, c
	case bytecode.RSuperGet, bytecode.RSuperBase:
		// super's base is its home object's prototype, its receiver this,
		// register 1 -- where a derived constructor's binding is not, the
		// frame's.
		r0, wr = 1, a
	case bytecode.RSuperSet:
		r0, r1 = a, 1
	case bytecode.RSuperGetIndex:
		r0, r1, r2, wr = b, c, 1, a
	case bytecode.RSuperSetIndex:
		// super[R[B]] = R[C] on the base R[A], this the receiver.
		r0, r1, r2 = a, b, c
		if w0.X()&bytecode.RSetOwnBase == 0 {
			r3 = 1
		}
	case bytecode.RDerivedRet, bytecode.RToPropertyKey:
		r0, wr = a, a
	case bytecode.RAppend:
		// R[A] += R[B].
		r0, r1, wr = a, b, a
	case bytecode.RAddI, bytecode.RSubI, bytecode.RMulI,
		bytecode.RAndI, bytecode.ROrI, bytecode.RXorI, bytecode.RShlI, bytecode.RShrI, bytecode.RUShrI,
		bytecode.RInc, bytecode.RDec, bytecode.RAddII32, bytecode.RTypeof, bytecode.RUnary, bytecode.RYield, bytecode.RForOfStart, bytecode.RForInStart, bytecode.RIterRest:
		r0, wr = b, a
	case bytecode.RThrow, bytecode.RJBool, bytecode.RSetUpvalCheck:
		r0 = a
	case bytecode.RArguments, bytecode.RNewArrayK, bytecode.RLoadThis, bytecode.RLoadConst,
		bytecode.RRestParam, bytecode.RNewTarget, bytecode.RTemplateObject, bytecode.RThis, bytecode.RNewDispose,
		bytecode.RPrivateName, bytecode.RNewPrivateMethods, bytecode.RDeleteVar, bytecode.RImportMeta:
		wr = a
	case bytecode.RCopyDataProps, bytecode.RSetProtoOf, bytecode.RArrayPush, bytecode.RArraySpread, bytecode.RNewClass,
		bytecode.RSetHomeObject, bytecode.RDefineMethod, bytecode.RInstallPrivateMethods,
		// An accessor's half, a literal's or a class's, and a function
		// named after its key, made by Go on their operands (jitRegFrameless),
		// not a host exit.
		bytecode.RDefineGetter, bytecode.RDefineSetter,
		bytecode.RClassGetter, bytecode.RClassSetter, bytecode.RSetFuncName,
		bytecode.RAddDisposable:
		r0, r1 = a, b
	case bytecode.RIterCloseThrow:
		r0 = b
	case bytecode.RAssignConst, bytecode.RThrowRef, bytecode.RCheckThis, bytecode.RDeleteSuper, bytecode.RCloseRegs:
		// close_regs reads and writes no register's value: what it
		// changes is what the closures' cells hold.
	case bytecode.RDispose:
		if c == 1 {
			r0, r1 = a, b
		} else {
			r0 = a
		}
	default:
		return reads, writes, true
	}
	if r0 >= 0 {
		reads = append(reads, r0)
		if r1 >= 0 {
			reads = append(reads, r1)
			if r2 >= 0 {
				reads = append(reads, r2)
				if r3 >= 0 {
					reads = append(reads, r3)
				}
			}
		}
	}
	if wr >= 0 {
		writes = append(writes, wr)
	}
	return reads, writes, false
}
