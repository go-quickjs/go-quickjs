//go:build quickjs_jit && !android && !ios && (((linux || windows) && amd64) || ((darwin || linux) && arm64))

package jit

import (
	"encoding/binary"
	"fmt"
	"runtime"
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// The backend for this target is compiled in.
const supported = true

// SSACode owns a function the new pipeline compiled (internal/jit/mir) and
// its executable memory. It belongs to one runtime.
type SSACode struct {
	code  []byte
	arena *Arena
	// entries is each slot IR PC's code offset, or -1: a slice, since every
	// exit to Go looks one up.
	entries []int32
	// callEntry, resume and genEntry are the offsets of the code's call
	// entry, resume routine and generator entry, or -1 (mir's Code); lazy
	// its lazy exit's (LazyExit).
	callEntry, resume, genEntry, tailEntry, lazy int32
	// noElements is mir's Code's NoElements (NoElements), in the room the
	// offsets leave before the next word.
	noElements bool
	// exits are the descriptions the code's exits name by address, calls
	// those its native calls do (abi.Context's CallState).
	exits   []*abi.ExitDescriptor
	calls   []*abi.CallState
	goCalls []*abi.GoCallState
	// homes are the homes its entries read, by PC (mir's Code.EntryHomes),
	// which Run and CopyHomes fill; valueSize and numOffset are its
	// encoding's, for them.
	homes                []abi.EntryHome
	valueSize, numOffset int32
	// footprint is what the code holds (Footprint), which never changes
	// while it is open.
	footprint int
	// cleanup releases the executable memory once the code is unreachable,
	// for a host that abandons it (releaseAbandoned); Close stops it.
	cleanup runtime.Cleanup
	// cells are mir's Code's Cells (Cells): past the fields above, which
	// it moved none of.
	cells []uintptr
	// bindings is mir's Code's Bindings.
	bindings []unsafe.Pointer
	// inside is mir's Code's Inside, and insideCases its InsideCases.
	inside      []uintptr
	insideCases [2]int32
	// broken is mir's Code's Broken.
	broken *[2]uint32
	// frame is mir's Code's Frame: the frame's layout, its header words'
	// slots among it (Frame).
	frame *abi.ExitFrame
	// conts are the offsets of its native calls' continuations and lazy
	// prefixes, ascending, each with its call's index in calls: made at
	// the first CallAt.
	conts []codeCont
}

// codeCont is a native call's continuation or lazy prefix (abi.CallState's
// Cont, Lazy), at offset off, of the code's call i.
type codeCont struct{ off, i uint32 }

// placedCode is an SSACode's executable memory and its arena: what its
// cleanup releases, which refers to nothing of the code's.
type placedCode struct {
	arena *Arena
	code  codePlace
}

// releaseAbandoned releases the executable memory of code nothing reaches
// any more, an SSACode's or a RawCode's whose runtime was collected
// without Close. A cleanup, not a finalizer: an SSACode reaches what it
// holds -- its function and closure, its targets, through them its
// runtime and the cache that holds the code -- and a finalizer's object
// in such a cycle is never collected, nor anything the cycle holds, so
// that every runtime that compiled code and was dropped without
// ReleaseClosed stayed in memory with its stack and its heap for the life
// of the process.
func releaseAbandoned(p placedCode) { _ = p.arena.releaseAt(p.code) }

// NewSSACode publishes compiled code in a, a runtime's arena (nil gives it
// one of its own): written, then sealed executable.
func NewSSACode(a *Arena, c *mir.Code) (*SSACode, error) {
	if a == nil {
		a = NewArena()
	}
	placed, err := a.place(c.Bytes)
	if err == nil {
		err = a.synchronize(placed.at, placed.code)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return newSSACode(a, placed.run(), c), nil
}

// NewSSACodeApart publishes compiled code in a as NewSSACode does, but apart
// from the code placed before it (PlaceRawApart), so that the arena's other
// code may run on other threads meanwhile: a compile in the background is
// placed so by its worker, while the runtime's goroutine runs on.
func NewSSACodeApart(a *Arena, c *mir.Code) (*SSACode, error) {
	placed, err := a.placeApart([][]byte{c.Bytes})
	if err == nil {
		err = a.synchronize(placed.at, placed.code...)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	codes := placed.run()
	code := codes[0]
	codes[0] = nil
	return newSSACode(a, code, c), nil
}

// newSSACode is the SSACode of c, placed in a as code.
func newSSACode(a *Arena, code []byte, c *mir.Code) *SSACode {
	n := 0
	for pc := range c.Entries {
		n = max(n, pc+1)
	}
	entries := make([]int32, n)
	for i := range entries {
		entries[i] = -1
	}
	for pc, off := range c.Entries {
		entries[pc] = int32(off)
	}
	s := &SSACode{code: code, arena: a, entries: entries, callEntry: int32(c.CallEntry), resume: int32(c.Resume), lazy: int32(c.Lazy), noElements: c.NoElements, cells: c.Cells, bindings: slices.Clone(c.Bindings), broken: c.Broken, inside: c.Inside, insideCases: c.InsideCases, genEntry: int32(c.GenEntry), tailEntry: int32(c.TailEntry), exits: c.Exits,
		calls: c.Calls, goCalls: c.GoCalls, homes: c.EntryHomes, frame: c.Frame}
	if len(c.EntryHomes) != 0 {
		enc := c.Encoding()
		s.valueSize, s.numOffset = enc.ValueSize, enc.NumOffset
	}
	s.footprint = footprint(len(code), cap(entries), c)
	s.cleanup = runtime.AddCleanup(s, releaseAbandoned, placedCode{a, codeAt(code)})
	if CodePlaced != nil {
		CodePlaced(s, c)
	}
	return s
}

// CodePlaced, where a test sets it, is given each code as it is placed, and
// what it was placed from, which says where in its bytes its constants and
// its data are (mir.Code's Text and Data). Codes are placed in several
// goroutines at once, which all call it.
var CodePlaced func(s *SSACode, c *mir.Code)

// Text is the code where it runs, its constants past its instructions
// (mir.Code's Text): for a profiler of native code, which maps an address
// to an offset in it. It must not be written.
func (s *SSACode) Text() []byte { return s.code }

// GoCallStates is the descriptions of the code's calls of Go
// (abi.Context's GoState), which the code holds: what the contexts let go of
// as it is closed (the VM's jitForgetCalls), and what the VM's leaf keeps its
// account of a call in (abi.GoCallState's BigScore), which a test reads.
func (s *SSACode) GoCallStates() []*abi.GoCallState { return s.goCalls }

// CallStates is the descriptions of the code's native calls, in the order
// of the indexes their markers hold (abi.CallMarker), for the contexts to let
// go of as it is closed (the VM's jitForgetCalls), and for tests.
func (s *SSACode) CallStates() []*abi.CallState { return s.calls }

// Exits are the descriptions of the code's exits.
func (s *SSACode) Exits() []*abi.ExitDescriptor { return s.exits }

// HasEntry reports whether the code can be entered at a slot IR PC.
func (s *SSACode) HasEntry(pc int) bool {
	return pc >= 0 && pc < len(s.entries) && s.entries[pc] >= 0
}

// EntryAddress is the address of the code's entry at a slot IR PC, which a
// caller's native code jumps to (mir's native calls), or 0 for none.
func (s *SSACode) EntryAddress(pc int) uintptr {
	if s == nil || len(s.code) == 0 || !s.HasEntry(pc) {
		return 0
	}
	return uintptr(unsafe.Pointer(&s.code[s.entries[pc]]))
}

// CallEntry is the address of the code's call entry, where its native
// callers jump (abi.Context's ReturnTo), or 0 for none.
func (s *SSACode) CallEntry() uintptr {
	if s == nil || len(s.code) == 0 || s.callEntry < 0 {
		return 0
	}
	return uintptr(unsafe.Pointer(&s.code[s.callEntry]))
}

// GenEntry is the address of the code's generator entry, where a loop's
// step that resumes a generator of the function natively jumps (mir's
// Code.GenEntry), or 0 for none.
func (s *SSACode) GenEntry() uintptr {
	if s == nil || len(s.code) == 0 || s.genEntry < 0 {
		return 0
	}
	return uintptr(unsafe.Pointer(&s.code[s.genEntry]))
}

// TailEntry is the address of the code's entry for another function's
// call in tail position (mir's Code.TailEntry), or 0 for none.
func (s *SSACode) TailEntry() uintptr {
	if s == nil || len(s.code) == 0 || s.tailEntry < 0 {
		return 0
	}
	return uintptr(unsafe.Pointer(&s.code[s.tailEntry]))
}

// Run enters at a slot IR PC with ctx, which must hold the frame's addresses
// and the back-edge counter; it returns when native code exits, with the
// exit record in ctx -- or, for an exit that left its frame to Go
// (abi.ExitTable), in the context that left, the caller's to apply
// (ApplyExit): ctx, or a native callee's, which only the caller knows.
func (s *SSACode) Run(pc int, ctx *abi.Context) error {
	if s == nil || len(s.code) == 0 {
		return ErrClosed
	}
	if !s.HasEntry(pc) {
		return fmt.Errorf("jit: no entry at pc %d", pc)
	}
	s.CopyHomes(pc, ctx)
	enterSSA(&s.code[s.entries[pc]], ctx)
	runtime.KeepAlive(s)
	runtime.KeepAlive(ctx)
	return nil
}

// CopyHomes copies, for an entry at slot IR PC pc into ctx's frame, which
// has every register in its window, each register the entry reads from its
// home (mir's layRegHomes) there, a plain copy of its word.
// Run makes it; a caller that jumps to the entry's address (EntryAddress)
// makes it first. A frame a native call entered with its parameters alone
// has no window to copy from, and is never entered there by Go: it goes
// on where it left, its homes as it left them.
func (s *SSACode) CopyHomes(pc int, ctx *abi.Context) {
	if len(s.homes) == 0 {
		return
	}
	k, _ := slices.BinarySearchFunc(s.homes, int32(pc), func(h abi.EntryHome, pc int32) int { return int(h.PC - pc) })
	for ; k < len(s.homes) && s.homes[k].PC == int32(pc); k++ {
		h := s.homes[k]
		from := unsafe.Add(ctx.Locals, int(h.Reg*s.valueSize))
		to := unsafe.Add(ctx.Stack, int(h.Home*s.valueSize))
		*(*uint64)(unsafe.Add(to, int(s.numOffset))) = *(*uint64)(unsafe.Add(from, int(s.numOffset)))
	}
}

// Resume goes on in s's code at addr, where a native call returns to after
// its callee (abi.Context.ReturnTo), with ctx, the callee's context, which
// holds the call's result (RetValue) and where its frame began (Base): a
// caller's code goes on after a callee Go finished. Its resume routine
// (mir's Code.Resume) takes the result from ctx as a native callee's return
// leaves it, and goes on at addr, which it finds in ctx's ReturnTo. It
// returns as Run does.
func (s *SSACode) Resume(addr uintptr, ctx *abi.Context) error {
	if s == nil || len(s.code) == 0 {
		return ErrClosed
	}
	base := uintptr(unsafe.Pointer(&s.code[0]))
	if addr < base || addr >= base+uintptr(len(s.code)) || s.resume < 0 {
		return fmt.Errorf("jit: %#x is not in the code", addr)
	}
	ctx.ReturnTo = addr
	enterSSA(&s.code[s.resume], ctx)
	runtime.KeepAlive(s)
	runtime.KeepAlive(ctx)
	return nil
}

// ResumeAddress is where a caller that jumps to the code itself, ctx in
// the context register, goes on in it as Resume would: ctx's ReturnTo set
// to addr, the address of the code's resume routine -- or 0, nothing set,
// where addr is not in the code or the code has no such routine.
func (s *SSACode) ResumeAddress(addr uintptr, ctx *abi.Context) uintptr {
	if s == nil || len(s.code) == 0 || s.resume < 0 {
		return 0
	}
	if base := uintptr(unsafe.Pointer(&s.code[0])); addr < base || addr >= base+uintptr(len(s.code)) {
		return 0
	}
	ctx.ReturnTo = addr
	return uintptr(unsafe.Pointer(&s.code[s.resume]))
}

// GoOn goes on in s's code where a call of Go of its level, whose context
// is ctx, goes on (abi.Context's GoResume: the routine that reads the
// level's registers again and goes on at GoSite) once Go has made the call
// as callGo's would: its result in the call's keep cell, ctx's GoStatus
// and GoSite as goCall leaves them. It returns as Run does.
func (s *SSACode) GoOn(ctx *abi.Context) error {
	if s == nil || len(s.code) == 0 {
		return ErrClosed
	}
	base, addr := uintptr(unsafe.Pointer(&s.code[0])), ctx.GoResume
	if addr < base || addr >= base+uintptr(len(s.code)) {
		return fmt.Errorf("jit: %#x is not in the code", addr)
	}
	enterSSA(&s.code[addr-base], ctx)
	runtime.KeepAlive(s)
	runtime.KeepAlive(ctx)
	return nil
}

// RebaseExitLocals has an exit of s's that left its frame to Go
// (abi.ExitTable), whose code's frame was at from, write it at to instead:
// the locals' register it saved, if it is from, made to. Go moves a frame
// so where native code ran on memory of the VM's own (a register
// generator's values) and Go reads the frame where it reads any frame's.
// Any other exit it leaves alone.
//
// The level ctx is of may have left for a call of Go rather than by an
// exit: ctx's exit is then an earlier one's, of code since released, whose
// description is gone. So the register is asked of s, whose exits all have
// the locals in one, never of ctx's description; what an earlier exit saved
// nothing reads.
func (s *SSACode) RebaseExitLocals(ctx *abi.Context, from, to unsafe.Pointer) {
	if ctx.ExitKind != abi.ExitTable || len(s.exits) == 0 {
		return
	}
	if at := &ctx.Regs[s.exits[0].LocalsReg]; asPointer(at) == from {
		*at = uint64(uintptr(to))
	}
}

// NoElements reports whether s's code depends on its realm's no-elements
// protector (mir's Code.NoElements): the install lists it on it.
func (s *SSACode) NoElements() bool { return s != nil && s.noElements }

// Cells are the validity cells of the prototype chains s's code takes as
// compiled (mir's Code.Cells): the install lists it on each.
func (s *SSACode) Cells() []uintptr {
	if s == nil {
		return nil
	}
	return s.cells
}

// Bindings are the VM's cells of the constant global bindings s's code took
// the values of (mir's Code.Bindings): the install lists it on each.
func (s *SSACode) Bindings() []unsafe.Pointer {
	if s == nil {
		return nil
	}
	return s.bindings
}

// Inside are the shapes s's code takes every object of to have its values
// in its own allocation (mir's Code.Inside): the install lists it on each.
// InsideCases counts its cases that do, and those that load where the
// values are.
func (s *SSACode) Inside() []uintptr {
	if s == nil {
		return nil
	}
	return s.inside
}

// InsideCases is Inside's count.
func (s *SSACode) InsideCases() (direct, loaded int) {
	if s == nil {
		return 0, 0
	}
	return int(s.insideCases[0]), int(s.insideCases[1])
}

// Broken is what s's code asks after its calls, of a compile that has it ask
// (mir's Code.Broken), or nil.
func (s *SSACode) Broken() *[2]uint32 {
	if s == nil {
		return nil
	}
	return s.broken
}

// LazyExit is the address of the routine a native call of s's code returns
// to once the code is invalid (mir's Code.Lazy, abi.ExitLazy): what a
// broken dependency sets the call's callee's ReturnTo to, as V8 sets a
// marked activation's return pc to its lazy deoptimization exit. It is 0
// for code that makes no native call, which no callee returns into.
func (s *SSACode) LazyExit() uintptr {
	if s == nil || len(s.code) == 0 || s.lazy < 0 {
		return 0
	}
	return uintptr(unsafe.Pointer(&s.code[s.lazy]))
}

// Len is the bytes of s's code, 0 for none.
func (s *SSACode) Len() int {
	if s == nil {
		return 0
	}
	return len(s.code)
}

// Contains reports whether addr is in s's code, which is open: where a
// native call in it returns to (abi.Context.ReturnTo) is, and in no other
// code, though the function was compiled again since.
func (s *SSACode) Contains(addr uintptr) bool {
	if s == nil || len(s.code) == 0 {
		return false
	}
	base := uintptr(unsafe.Pointer(&s.code[0]))
	return addr >= base && addr < base+uintptr(len(s.code))
}

// Frame is the frame's layout of s's levels (abi.ExitFrame), where Go
// finds a level's header words (abi.Context's HeaderAt).
func (s *SSACode) Frame() *abi.ExitFrame {
	if s == nil {
		return nil
	}
	return s.frame
}

// Start is the address of s's first instruction, 0 for no code.
func (s *SSACode) Start() uintptr {
	if s == nil || len(s.code) == 0 {
		return 0
	}
	return uintptr(unsafe.Pointer(&s.code[0]))
}

// CallAt is the state of s's native call whose continuation or lazy
// prefix (abi.CallState's Cont, Lazy) is at addr, the word a frame record
// of its callee's level holds where the call returns to, or nil where addr
// is neither.
func (s *SSACode) CallAt(addr uintptr) *abi.CallState {
	start := s.Start()
	if start == 0 || addr <= start || addr >= start+uintptr(len(s.code)) {
		return nil
	}
	if s.conts == nil && len(s.calls) != 0 {
		conts := make([]codeCont, 0, 2*len(s.calls))
		for i, st := range s.calls {
			conts = append(conts, codeCont{st.Cont, uint32(i)}, codeCont{st.Lazy, uint32(i)})
		}
		slices.SortFunc(conts, func(a, b codeCont) int { return int(a.off) - int(b.off) })
		s.conts = conts
	}
	off := uint32(addr - start)
	k, ok := slices.BinarySearchFunc(s.conts, off, func(c codeCont, off uint32) int { return int(c.off) - int(off) })
	if !ok {
		return nil
	}
	return s.calls[s.conts[k].i]
}

// CallOf is the state of s's index'th call (abi.CallMarker's index),
// where addr is that call's continuation or lazy prefix (abi.CallState's
// Cont, Lazy), or nil: CallAt by the call marker before addr, which the
// VM reads where the code lies (Arena's CodeWord).
func (s *SSACode) CallOf(addr uintptr, index uint32) *abi.CallState {
	if s == nil || uint64(index) >= uint64(len(s.calls)) {
		return nil
	}
	off := addr - s.Start()
	if off >= uintptr(len(s.code)) {
		return nil
	}
	if st := s.calls[index]; uint32(off) == st.Cont || uint32(off) == st.Lazy {
		return st
	}
	return nil
}

// CallMarkedAt is CallOf using the call marker before addr inside s's own
// code, returning the call's state and its code id, or nil where addr is
// outside s or does not follow a valid marker for a call of s.
func (s *SSACode) CallMarkedAt(addr uintptr) (*abi.CallState, uint32) {
	if s == nil || len(s.code) < abi.CallMarkerSize {
		return nil, 0
	}
	base := uintptr(unsafe.Pointer(&s.code[0]))
	if addr < base+abi.CallMarkerSize || addr >= base+uintptr(len(s.code)) {
		return nil, 0
	}
	off := addr - base
	id, index := abi.CallMarkerOf(binary.LittleEndian.Uint64(s.code[off-abi.CallMarkerSize:]))
	if uint64(index) >= uint64(len(s.calls)) {
		return nil, 0
	}
	if st := s.calls[index]; uint32(off) == st.Cont || uint32(off) == st.Lazy {
		return st, id
	}
	return nil, 0
}

// Footprint is the memory s holds, which its owner counts against its
// budget: the executable memory it owns, as placed (CodeFootprint), and
// what describes it -- its entries and its exits' descriptions.
func (s *SSACode) Footprint() int {
	if s == nil || len(s.code) == 0 {
		return 0
	}
	return s.footprint
}

// CodeFootprint is what c's code will hold once placed (SSACode's
// Footprint): what a runtime asks before it places the code, to make room
// for it or refuse it.
func CodeFootprint(c *mir.Code) int {
	n := 0
	for pc := range c.Entries {
		n = max(n, pc+1)
	}
	return footprint(alignUp(len(c.Bytes), codeAlign), n, c)
}

func footprint(code, entries int, c *mir.Code) int {
	exits, calls := c.Exits, c.Calls
	n := code + int(unsafe.Sizeof(SSACode{})) + entries*4 + cap(exits)*8 + cap(calls)*8 + cap(c.GoCalls)*8 + cap(c.EntryHomes)*int(unsafe.Sizeof(abi.EntryHome{}))
	var frame *abi.ExitFrame
	frameOf := func(f *abi.ExitFrame) {
		if f != frame {
			// One for the code's descriptions (mir's exitDescriptor).
			frame = f
			n += int(unsafe.Sizeof(*f)) + cap(f.Slots)*int(unsafe.Sizeof(abi.ExitSlot{})) + cap(f.Tree)*4 + cap(f.Words)*8 +
				cap(f.Inlines)*int(unsafe.Sizeof(abi.ExitInline{}))
		}
	}
	for _, x := range exits {
		n += int(unsafe.Sizeof(*x))
		frameOf(x.Frame)
	}
	for _, st := range calls {
		n += int(unsafe.Sizeof(*st)) + cap(st.Records)*int(unsafe.Sizeof(abi.CallRecord{}))
		frameOf(st.Frame)
	}
	for _, st := range c.GoCalls {
		n += int(unsafe.Sizeof(*st)) + cap(st.Args)*int(unsafe.Sizeof(abi.GoCallArg{}))
	}
	return n
}

// Size is the executable memory s owns.
func (s *SSACode) Size() int {
	if s == nil {
		return 0
	}
	return len(s.code)
}

// Close releases the executable memory; it is idempotent.
func (s *SSACode) Close() error {
	if s == nil || len(s.code) == 0 {
		return nil
	}
	if err := s.arena.release(s.code); err != nil {
		return err
	}
	s.code, s.arena = nil, nil
	s.cleanup.Stop()
	return nil
}

//go:noescape
func enterSSA(code *byte, ctx *abi.Context)

// callGo is where native code calls Go (entry_*.s), and callGoAddr its
// address.
func callGo()
func callGoAddr() uintptr

// framePointer is its caller's frame pointer (entry_*.s), which a test
// checks native code's calls of Go leave as they found it.
func framePointer() uintptr

// CallGo is where native code jumps to call Go (abi.Encoding's CallGo).
func CallGo() uint64 { return uint64(callGoAddr()) }

// callGoClobber is callGo, every register native code may keep given junk
// first, and callGoClobberAddr its address.
func callGoClobber()
func callGoClobberAddr() uintptr

// CallGoClobber is CallGo for tests: what native code jumps to there fills
// every register it may keep with junk before Go is called, so that code
// that did not save one it reads after the call goes wrong.
func CallGoClobber() uint64 { return uint64(callGoClobberAddr()) }

// storeRef is where native code stores a pointer of Go's while Go's collector
// marks (entry_*.s), and storeRefAddr its address: V8's code's call of its
// write barrier, a routine that saves nothing native code keeps, calling
// storeRefGo.
func storeRef()
func storeRefAddr() uintptr

// StoreRef is where native code jumps to store a pointer of Go's with Go's
// write barrier (abi.Encoding's StoreRef).
func StoreRef() uint64 { return uint64(storeRefAddr()) }

// storeRefClobber is storeRef, every register native code may keep given
// junk first, and storeRefClobberAddr its address.
func storeRefClobber()
func storeRefClobberAddr() uintptr

// StoreRefClobber is StoreRef for tests: what native code jumps to there
// fills every register it may keep with junk before it stores, so that code
// that did not save one it keeps across the store goes wrong.
func StoreRefClobber() uint64 { return uint64(storeRefClobberAddr()) }

// storeRefCounting is storeRef, counted in storeRefCalls first, and
// storeRefCountingAddr its address.
func storeRefCounting()
func storeRefCountingAddr() uintptr

// storeRefCalls is how many stores storeRefCounting has passed on to
// storeRef: native code's, on the goroutine that runs it.
var storeRefCalls uint64

// StoreRefCounting is StoreRef for tests: what native code jumps to there
// is counted (StoreRefCalls) before it stores, so that a test sees which
// of the code's stores reach Go's write barrier.
func StoreRefCounting() uint64 { return uint64(storeRefCountingAddr()) }

// StoreRefCalls is how many stores have gone through StoreRefCounting in
// the process so far; read on the goroutine that ran the code.
func StoreRefCalls() uint64 { return storeRefCalls }

// storeRefGo is what storeRef calls: the store, which compiled Go makes
// with its write barrier while the collector marks -- the old pointer and
// the new shaded, as the hybrid barrier does. It never grows the stack,
// which storeRef's caller, native code, did not check, nor preempts: what
// it does is the barrier's, which compiled Go makes in any function.
// Neither the race detector nor checkptr is told of the store: slot is
// any word of Go's memory native code writes a pointer of Go's to.
//
//go:nosplit
//go:norace
//go:nocheckptr
func storeRefGo(slot *unsafe.Pointer, p unsafe.Pointer) { *slot = p }

// HostCall is Go's side of a call from native code (abi.Context's GoOp):
// it does what ctx.GoOp says with ctx.GoArgs, its result to
// ctx.KeepAt(ctx.GoKeep), and reports whether it did. It is set once, by the
// VM, before any code runs.
var HostCall func(ctx *abi.Context) bool

// goCall is what callGo calls: HostCall, whose answer it puts in
// ctx.GoStatus; it returns where the code goes on.
func goCall(ctx *abi.Context) uintptr {
	ctx.C2Take()
	fail := ExpandGoCall(ctx)
	ctx.GoStatus = 1
	if HostCall != nil && HostCall(ctx) {
		ctx.GoStatus, ctx.GoLast = 0, 0
	} else if ctx.GoStatus == abi.GoCaught && ctx.GoLast != 0 {
		// What it threw is the frame's handler's: on at the call's
		// continuation there, asked only of a call Go did not make.
		st := (*abi.GoCallState)(asPointer((*uint64)(unsafe.Pointer(&ctx.GoLast))))
		ctx.GoSite += uintptr(int64(st.Catch))
		ctx.GoStatus, ctx.GoLast = 0, 0
	} else if fail != 0 {
		// Where the call goes if Go did nothing, its code testing nothing.
		ctx.GoSite += uintptr(int64(fail))
	}
	ctx.C2Give()
	return ctx.GoResume
}

// stackRoom is where native code asks for more of the VM's stack (entry_*.s),
// and stackRoomAddr its address.
func stackRoom()
func stackRoomAddr() uintptr

// StackRoom is where native code jumps to ask for more of the VM's stack
// (abi.Encoding's StackRoom).
func StackRoom() uint64 { return uint64(stackRoomAddr()) }

// HostRoom has the VM's stack hold slots up to end for native code's calls, the
// VM's as HostCall is, and reports whether it does. It runs nothing and reads
// nothing of what the code has in registers, a loop's count among it.
var HostRoom func(ctx *abi.Context, end uint64) bool

// stackRoomGo is what stackRoom calls: it returns where the code goes on.
func stackRoomGo(ctx *abi.Context, end uint64, again uintptr) uintptr {
	if HostRoom != nil && HostRoom(ctx, end) {
		return again
	}
	return ctx.ExitBack
}

// WeakPool is a weak pointer to p, which a list of pools keeps (the VM's
// arrayRooms) without keeping the pools or their code. It is made here,
// past the layout lock's anchor ExpandGoCall, so that its instantiation
// is laid out with this package's code: in the VM's it moved the generic
// functions after it, which the lock does not hold, and in package abi,
// linked before this one, the anchor.
func WeakPool(p *abi.ObjectPool) weak.Pointer[abi.ObjectPool] { return weak.Make(p) }
