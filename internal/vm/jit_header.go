//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// A level's header words -- its closure, its captured bindings' cells,
// what closures captured of it, its cells, its loop of a built-in's call,
// its calls' checks' finds, an async function's resumed job -- are its
// frame's, laid by its code past the keep cells (mir's layHeader), the
// closure and the loop in its core, the slot below its frame record (abi's
// LevelWord). Go reads and writes them through the code's frame layout
// (abi.ExitFrame's Header), which the context names while contexts last:
// its Code, or its run's entry.

// jitFrameOf is the frame layout of the code whose level runs in context
// c, nil where none does: an inlined callee's frame's description, a
// context no level runs in, one that names no code of its (a breach,
// jitRegCodeNamed).
func (r *Runtime) jitFrameOf(c *abi.Context) *abi.ExitFrame {
	if e := r.jitCodeOf(c); e != nil {
		return e.code.Frame()
	}
	return nil
}

// jitCodeOf is the entry whose code the level in context c runs: the code
// its entry named (abi.Context's Code) -- Go's entry of a run's own level
// names it too (jitRegContextFor), and a call in tail position names the
// code it gives the frame to -- or, where none is named, the run's; nil
// where none runs.
func (r *Runtime) jitCodeOf(c *abi.Context) *jitRegEntry {
	s := r.jit
	switch jitLevelOf(c).Live() {
	case abi.LiveCall:
		return r.jitRegCodeNamed(c)
	case 0:
		if id := c.CodeID(); id != 0 && id < uint64(len(s.regSelves)) {
			if e := s.regSelves[id]; e != nil && e.code != nil {
				return e
			}
		}
		if i := int(jitLevelOf(c).Index()); i < len(s.regRuns) {
			if e := s.regRuns[i].e; e != nil && e.code != nil {
				return e
			}
		}
	}
	return nil
}

// jitHeader is the address of the header word w of the level in context
// c, nil where its code keeps none or no code runs there (jitFrameOf).
func (r *Runtime) jitHeader(c *abi.Context, w abi.LevelWord) *uint64 {
	if f := r.jitFrameOf(c); f != nil {
		return jitHeaderIn(c, f, w)
	}
	return nil
}

// jitLevelHeader is the address of the header word w of level l, found by
// the level itself -- its code's frame layout (l.e) and its operands'
// first (l.stack), as its callee's frame record names them -- not by a
// context: nil where its code keeps no such word, or the level is an
// inlined callee's. Where an exit expanded the level's frame, the copy
// it kept (jitHeaderIn).
func (r *Runtime) jitLevelHeader(l *jitRegLevel, w abi.LevelWord) *uint64 {
	return r.jitLevelHeaders(l).at(r, w)
}

// jitLevelHeaders is where level l's header words are, found once for the
// several the making of its frame reads (jitRegPushLevel): its code's frame
// layout, nil where it has none, and the VM stack's slot its operands' first
// is, or, kept, the context whose copy has them.
func (r *Runtime) jitLevelHeaders(l *jitRegLevel) (h jitHeaders) {
	if l == nil || l.inline || l.e == nil || l.e.code == nil {
		return h
	}
	f := l.e.code.Frame()
	if f == nil {
		return h
	}
	if l.ctx < len(r.jit.ssaCtxs) {
		if c := r.jit.ssaCtxs[l.ctx]; jitLevelOf(c).Code()&abi.CodeKept != 0 && jitExpanded(c, f) {
			return jitHeaders{f: f, kept: c}
		}
	}
	if si, ok := r.jitStackIndex(l.stack); ok {
		h.f, h.at0 = f, si
	}
	return h
}

// jitHeaders is a level's header, as jitLevelHeaders found it.
type jitHeaders struct {
	f    *abi.ExitFrame
	kept *abi.Context
	at0  int
}

// at is the address of h's word w, nil where the level's code keeps none.
func (h jitHeaders) at(r *Runtime, w abi.LevelWord) *uint64 {
	switch {
	case h.f == nil:
		return nil
	case h.kept != nil:
		return jitHeaderIn(h.kept, h.f, w)
	}
	return jitStackHeaderAt(r, h.at0, h.f, w)
}

// jitLevelArgs is the arguments level l's native call gave it, in its
// frame's argument area past its window's registers (mir's argsEntry), by
// its header's count (abi.LevelArgc), as jitArgArea finds them by its
// context: false where its code keeps none there.
func (r *Runtime) jitLevelArgs(l *jitRegLevel) ([]Value, bool) {
	argc, mark := r.jitLevelHeader(l, abi.LevelArgc), r.jitLevelHeader(l, abi.LevelArgcRef)
	if argc == nil || mark == nil || *(*unsafe.Pointer)(unsafe.Pointer(mark)) == unsafe.Pointer(&jitNoArgArea) {
		return nil, false
	}
	if c := r.jit.ssaCtxs[l.ctx]; jitExpanded(c, l.e.code.Frame()) {
		return nil, false
	}
	n := min(int(*argc), abi.MaxGoArgs)
	i, ok := r.jitStackIndex(l.window)
	at := i + int(l.e.code.Frame().CallRegs)
	if !ok || at+n > len(r.stack) {
		return nil, false
	}
	return r.stack[at : at+n : at+n], true
}

// jitHeaderIn is the address of the header word w of the level in context
// c, whose code's frame layout is f: in its frame, or, where its frame was
// expanded -- a frame a native call entered with its parameters alone,
// made a frame with every register (jitRegExpanded) -- the copy whatever
// expanded it kept before laying the interpreter's frame over the header
// (abi.HeaderKept: an exit of the code, jit.ApplyExit, jit.ExpandCall).
func jitHeaderIn(c *abi.Context, f *abi.ExitFrame, w abi.LevelWord) *uint64 {
	slot := f.Header[w]
	if slot < 0 {
		return nil
	}
	if jitLevelOf(c).Code()&abi.CodeKept != 0 && jitExpanded(c, f) {
		k := &c.Ins().Kept
		if jitHeaderReadHook != nil {
			jitHeaderReadHook(c, f, w, true)
		}
		if w.GoRef() {
			return (*uint64)(unsafe.Pointer(&k.Refs[w]))
		}
		return &k.Nums[w]
	}
	if jitHeaderReadHook != nil {
		jitHeaderReadHook(c, f, w, false)
	}
	r := (*Runtime)(c.Host)
	if r == nil {
		return nil
	}
	si, ok := r.jitStackIndex(uintptr(jitLevelOf(c).Stack()))
	if !ok {
		return nil
	}
	return r.jitStackWord(si+int(slot), uintptr(f.Enc.NumOffset))
}

// jitStackAt is jitStackIndex of p, -1 where p is none of the VM stack's
// slots (nil, a generator's own values) or r is nil.
func (r *Runtime) jitStackAt(p unsafe.Pointer) int {
	if r == nil {
		return -1
	}
	if i, ok := r.jitStackIndex(uintptr(p)); ok {
		return i
	}
	return -1
}

// jitStackWord is the word off bytes into slot i of r's VM stack, nil
// where i is none of its slots: the only way Go makes a pointer into a
// frame of native code, so that none points past the stack's end, and
// nothing past it is read or written. TestNoFramePointerUnbounded holds
// every such address to it.
func (r *Runtime) jitStackWord(i int, off uintptr) *uint64 {
	if r == nil || i < 0 || i >= len(r.stack) {
		return nil
	}
	return (*uint64)(unsafe.Add(unsafe.Pointer(&r.stack[i]), off))
}

// jitStackHeader is the address of the header word w, in a frame of the
// code whose layout is f, whose operands' first is stack (abi.HeaderWord's
// place): nil where the code keeps no such word or it lies outside r's VM
// stack (jitStackWord).
func jitStackHeader(r *Runtime, stack unsafe.Pointer, f *abi.ExitFrame, w abi.LevelWord) *uint64 {
	return jitStackHeaderAt(r, r.jitStackAt(stack), f, w)
}

// jitStackHeaderAt is jitStackHeader of the frame whose operands' first is
// slot i of r's VM stack, nil for i < 0.
func jitStackHeaderAt(r *Runtime, i int, f *abi.ExitFrame, w abi.LevelWord) *uint64 {
	slot := f.Header[w]
	if slot < 0 || i < 0 {
		return nil
	}
	return r.jitStackWord(i+int(slot), uintptr(f.Enc.NumOffset))
}

// jitExpanded reports whether the level in context c reads its header
// from the copy its expansion kept (abi.HeaderKept): the level whose window
// and code the copy names, from the expansion -- an exit of its code,
// jit.ApplyExit, jit.ExpandCall, each before it lays the interpreter's
// frame, and each marking the context's Code (abi.CodeKept) -- until Go
// has its code go on (jitHeaderBack) or finishes it (jitRegFinishLevel).
// A native call that runs in the context next has stored its code's id
// unmarked, whatever its window and code: a level Go finished or unwound
// otherwise leaves no copy that answers for it.
func jitExpanded(c *abi.Context, f *abi.ExitFrame) bool {
	if c.In == 0 {
		return false
	}
	k := &c.Ins().Kept
	return k.Valid != 0 && k.Code&abi.CodeKept != 0 && k.Code == jitLevelOf(c).Code() && k.Locals == uintptr(jitLevelOf(c).Locals())
}

// jitHeaderBack puts the header of the level in context c, whose code's
// frame layout is f, back in its frame as Go has the code go on in it --
// an entry (jitRegContextFor), where a native call returns to after Go
// finished its callee, where a call of Go goes on: from the copy its
// expansion kept, if it was expanded (jitExpanded) and the copy is of
// the code c names, which goes, and the mark with it (abi.CodeKept). From
// then on the frame holds the level's header: native code reads and
// writes it there, and a copy kept on would answer for the frame's.
func jitHeaderBack(c *abi.Context, f *abi.ExitFrame) {
	marked := jitLevelOf(c).Code()&abi.CodeKept != 0
	jitLevelOf(c).SetCode(jitLevelOf(c).Code() &^ abi.CodeKept)
	if c.In == 0 || c.Ins().Kept.Valid == 0 {
		// None kept, which a call of Go, its way back to native code
		// among these, mostly finds: no copy to clear, its pointers with
		// the barrier.
		return
	}
	if k := &c.Ins().Kept; marked && k.Code == jitLevelOf(c).Code()|abi.CodeKept && k.Locals == uintptr(jitLevelOf(c).Locals()) {
		for w := abi.LevelWord(0); w < abi.NumLevelWords; w++ {
			switch p := jitStackHeader((*Runtime)(c.Host), jitLevelOf(c).Stack(), f, w); {
			case p == nil:
			case w.GoRef():
				*(*unsafe.Pointer)(unsafe.Pointer(p)) = k.Refs[w]
			default:
				*p = k.Nums[w]
			}
		}
	}
	c.Ins().Kept = abi.HeaderKept{}
}

// jitHeaderGone drops the copy of the header of the level that ran in
// context c (abi.HeaderKept), which Go has ended -- finished, or unwound
// and run to its end -- and the mark of it in c's Code (abi.CodeKept): no
// copy outlives its level to answer for the context until native code
// enters it again.
func jitHeaderGone(c *abi.Context) {
	jitLevelOf(c).SetCode(jitLevelOf(c).Code() &^ abi.CodeKept)
	c.LevelCellsKeep = nil
	if c.In != 0 && c.Ins().Kept.Valid != 0 {
		c.Ins().Kept = abi.HeaderKept{}
	}
}

// jitLevelTop is where the VM's stack's top is while the level in context
// c, which runs e's code, runs on top: its frame's end, past its operands'
// first (the context's Stack) by what its code lays there (jitRegEntry's
// frameEnd) -- where a native call's entry leaves it, its next native
// callee's window starts, and the handlers find its core below it
// (abi.CoreAt), its caller's below its window. Go puts it there wherever
// it has the code go on.
func (r *Runtime) jitLevelTop(c *abi.Context, e *jitRegEntry) int {
	at := (uintptr(jitLevelOf(c).Stack()) - uintptr(unsafe.Pointer(unsafe.SliceData(r.stack)))) / unsafe.Sizeof(Value(0))
	return int(at) + e.frameEnd()
}

// jitHeaderReadHook, which the package's tests set, is told of each read of
// a level's header word through jitHeaderIn, its code's frame layout f,
// and whether it read the kept copy.
var jitHeaderReadHook func(c *abi.Context, f *abi.ExitFrame, w abi.LevelWord, kept bool)

// jitHeaderWord is the header word w of the level in context c, 0 where
// there is none (jitHeader).
func (r *Runtime) jitHeaderWord(c *abi.Context, w abi.LevelWord) uint64 {
	if p := r.jitHeader(c, w); p != nil {
		return *p
	}
	return 0
}

// jitSetHeader writes the word w of the level in context c's header, where
// its code keeps one.
func (r *Runtime) jitSetHeader(c *abi.Context, w abi.LevelWord, v uint64) {
	if p := r.jitHeader(c, w); p != nil {
		*p = v
	}
}

// jitSetHeaderRef writes v, a pointer of Go's, as the word w of the level
// in context c's header, where its code keeps one. The frame is no memory
// Go's collector scans: the cells' block, which nothing else may hold, is
// held by the context (LevelCellsKeep).
func (r *Runtime) jitSetHeaderRef(c *abi.Context, w abi.LevelWord, v unsafe.Pointer) {
	if w == abi.LevelCells {
		c.LevelCellsKeep = v
	}
	if p := r.jitHeader(c, w); p != nil {
		*(*unsafe.Pointer)(unsafe.Pointer(p)) = v
	}
}

// jitHeaderRef is the word w of the level in context c's header, a pointer
// of Go's, nil where there is none.
func (r *Runtime) jitHeaderRef(c *abi.Context, w abi.LevelWord) unsafe.Pointer {
	if p := r.jitHeader(c, w); p != nil {
		return *(*unsafe.Pointer)(unsafe.Pointer(p))
	}
	return nil
}

// jitHeaderValue is the VM value the header word num of the level in
// context c holds (a derived constructor's this binding:
// abi.LevelThisNum), and whether its code keeps it.
func (r *Runtime) jitHeaderValue(c *abi.Context, num abi.LevelWord) (Value, bool) {
	n := r.jitHeader(c, num)
	if n == nil {
		return 0, false
	}
	return Value(*n), true
}

// jitSetHeaderValue writes v as the header word num of the level in
// context c, where its code keeps it.
func (r *Runtime) jitSetHeaderValue(c *abi.Context, num abi.LevelWord, v Value) {
	if n := r.jitHeader(c, num); n != nil {
		*n = uint64(v)
	}
}

// jitCtxClosure is the closure of the level in context c, its header's;
// nil where none.
func (r *Runtime) jitCtxClosure(c *abi.Context) *closure {
	if p := r.jitHeaderRef(c, abi.LevelClosure); p != nil {
		return (*closure)(p)
	}
	return nil
}
