package bytecode

import (
	"math"
	"sync/atomic"
	"unsafe"
)

// What a function takes of Go's heap, for a runtime that has a memory limit and
// runs code compiled for it alone (Script.Own).

// Kept is about how many bytes f takes: its description, its tables and its
// register code, where it is compiled. The functions in it, its text
// (Script.Kept), its syntax tree (RegLater.EvalAST) and what a runtime makes to
// run it are not among them. It is reckoned once for a function that is
// compiled, and changes nothing of it: one that is frozen stays so.
func (f *Function) Kept() uint64 {
	k := keeping{text: f.Script}
	n := uint64(unsafe.Sizeof(*f))
	l := f.Reg
	if l == nil {
		return n + k.tables(f, f.Locals, f.Constants)
	}
	n += uint64(unsafe.Sizeof(*l))
	if !l.done.Load() {
		b := l.body.Load()
		switch {
		case b == nil: // frozen, or compiled just now: its block has the rest
			return n + k.tables(f, nil, nil)
		case b.Apart:
			return n + uint64(unsafe.Sizeof(*b)) + k.tables(f, b.Locals, b.Constants)
		}
		return n + uint64(unsafe.Sizeof(*b)) + k.tables(f, f.Locals, f.Constants)
	}
	rc := l.rc
	if rc == nil {
		return n + k.tables(f, f.Locals, f.Constants)
	}
	if n := atomic.LoadUint32(&rc.kept); n != 0 {
		return uint64(n)
	}
	n += k.tables(f, f.Locals, f.Constants) + k.code(rc)
	if len(rc.Names) != len(f.Names) {
		// A copy, which begins as the function's do.
		n += room(rc.Names) + k.texts(rc.Names[min(len(f.Names), len(rc.Names)):])
	}
	if f.Constants == nil {
		n += k.constants(rc.Constants)
	} else if len(rc.Constants) != len(f.Constants) {
		n += room(rc.Constants) + k.constantTexts(rc.Constants[min(len(f.Constants), len(rc.Constants)):])
	}
	if t := l.typed; t != nil {
		n += uint64(unsafe.Sizeof(*t))
		if !t.done.Load() {
			return n
		}
		if t.rc != nil {
			n += k.code(t.rc)
		}
	}
	atomic.StoreUint32(&rc.kept, uint32(min(n, math.MaxUint32)))
	return n
}

// keeping adds up what functions keep. What is a slice of their script's text is
// that text's.
type keeping struct{ text *Script }

// room is what a slice's array takes.
func room[T any](s []T) uint64 {
	var t T
	return uint64(cap(s)) * uint64(unsafe.Sizeof(t))
}

// rooms is what a slice of slices takes with theirs.
func rooms[T any](s [][]T) uint64 {
	n := room(s)
	for _, t := range s {
		n += room(t)
	}
	return n
}

// string is what s's text takes.
func (k keeping) string(s string) uint64 {
	if t := k.text; t != nil && len(t.text) != 0 &&
		uintptr(unsafe.Pointer(unsafe.StringData(s)))-uintptr(unsafe.Pointer(unsafe.StringData(t.text))) < uintptr(len(t.text)) {
		return 0
	}
	return uint64(len(s))
}

func (k keeping) texts(s []string) (n uint64) {
	for _, t := range s {
		n += k.string(t)
	}
	return n
}

func (k keeping) constantTexts(s []Constant) (n uint64) {
	for i := range s {
		n += k.string(s[i].Str) + k.string(s[i].Flags)
	}
	return n
}

func (k keeping) constants(s []Constant) uint64 { return room(s) + k.constantTexts(s) }

func (k keeping) tables(f *Function, locals []LocalDesc, consts []Constant) uint64 {
	n := k.string(f.Name) + k.string(f.TraceName) + room(f.Names) + k.texts(f.Names) + k.constants(consts) +
		room(locals) + room(f.Upvalues) + room(f.EvalScopes) + room(f.Templates)
	for i := range f.EvalScopes {
		e := &f.EvalScopes[i]
		n += room(e.Bindings) + room(e.PrivateNames) + room(e.ArgumentNames)
	}
	for i := range f.Templates {
		t := &f.Templates[i]
		n += room(t.Cooked) + k.texts(t.Cooked) + room(t.CookedValid) + room(t.Raw) + k.texts(t.Raw)
	}
	if d := f.Debug; d != nil {
		n += uint64(unsafe.Sizeof(*d)) + room(d.Statements)
	}
	return n
}

// code is what rc takes without its names and constants.
func (k keeping) code(rc *RegCode) uint64 {
	n := uint64(unsafe.Sizeof(*rc)) + room(rc.Code) + room(rc.Lines) + room(rc.SiteName) + rooms(rc.Caps) + room(rc.Aux) +
		room(rc.Marks) + rooms(rc.Switches) + rooms(rc.Literals) + rooms(rc.ObjKeys) + room(rc.ObjKeysHash) + room(rc.FarNames) +
		room(rc.LocalReg) + room(rc.Handlers) + room(rc.BackLive) + room(rc.Stores) + room(rc.Kinds) + room(rc.Floats) + room(rc.Asm)
	for i := range rc.Handlers {
		n += room(rc.Handlers[i].Ranges)
	}
	if p := rc.Forward; p != nil {
		n += uint64(unsafe.Sizeof(*p)) + room(p.Args)
	}
	return n
}

// consts is f's constants as they are, of a body that is frozen none.
func (f *Function) consts() []Constant {
	l := f.Reg
	if l == nil {
		return f.Constants
	}
	if !l.done.Load() {
		b := l.body.Load()
		switch {
		case b == nil:
			return nil
		case b.Apart:
			return b.Constants
		}
		return f.Constants
	}
	if rc := l.rc; rc != nil && rc.Constants != nil {
		return rc.Constants
	}
	return f.Constants
}

// EachKept calls do with each function that f's constants hold, thawing none.
func (f *Function) EachKept(do func(*Function)) {
	for _, c := range f.consts() {
		if c.Fn != nil {
			do(c.Fn)
		}
	}
}

// Kept is about how many bytes s takes, its text with it.
func (s *Script) Kept() uint64 {
	n := uint64(unsafe.Sizeof(*s)) + uint64(len(s.Name)+len(s.EvalOrigin)) + 4*uint64(s.lineCount.Load())
	if !s.HostText {
		n += uint64(len(s.text))
	}
	return n
}

// Block is the block f's body lies in, nil where it is not frozen or something
// holds its lock.
func (f *Function) Block() *Block {
	l := f.Reg
	if l == nil || l.done.Load() || l.body.Load() != nil || !l.mu.TryLock() {
		return nil
	}
	defer l.mu.Unlock()
	return l.block
}
