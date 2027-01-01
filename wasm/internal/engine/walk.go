package engine

import (
	"fmt"
	"sync"
	"unsafe"
)

// A host whose own collector frees the values wasm holds -- JavaScript's,
// which reach wasm as externrefs, as the functions it imports -- walks wasm's
// objects as part of its collection: from the objects of its own that stand
// for them and from the calls that run, to the host's values they hold.
// Were each of those values a root of the host's instead, a cycle through
// both sides -- an import's closure that has the instance -- would never go.

// Walker walks wasm's objects, each once in a collection, and gives the
// host the values of its own it comes to.
type Walker struct {
	// Host is given each value of the host's: what HostRef was given, a
	// host function's Held, an exception's Host.
	Host func(v any)
	// Gen numbers the collection. An object walked is marked with it, so
	// that one the walk comes to again is left; it is not 0, and one
	// host's walks take each number once. The objects of two hosts are
	// not shared, but for what holds no reference: a memory, a module's
	// code.
	Gen uint32

	work []Ref
}

// Ref walks what r refers to, and all it reaches.
func (w *Walker) Ref(r Ref) {
	w.ref(r)
	w.drain()
}

// Function walks f: its instance, or, a host function, what it holds.
func (w *Walker) Function(f *Function) {
	if f != nil {
		w.Ref(FuncRef(f))
	}
}

// Instance walks inst: its functions, tables, globals and segments.
func (w *Walker) Instance(inst *Instance) {
	w.instance(inst)
	w.drain()
}

// Table walks t's elements.
func (w *Walker) Table(t *Table) {
	w.table(t)
	w.drain()
}

// Global walks g's reference.
func (w *Walker) Global(g *Global) {
	w.global(g)
	w.drain()
}

// Calls walks the calls that run or wait and the instances being made.
func (w *Walker) Calls(c *Calls) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, x := range c.active {
		x.visitFrames(w.ref)
		for _, s := range x.calls {
			if s.fn != nil {
				w.ref(FuncRef(s.fn))
			}
		}
	}
	for _, inst := range c.making {
		w.instance(inst)
	}
	w.drain()
}

// ref marks what r refers to and puts it with the work, or gives it to the
// host.
func (w *Walker) ref(r Ref) {
	if r.p == nil || r.IsI31() {
		return
	}
	h := objHeader(r.p)
	if h.walked == w.Gen {
		return
	}
	h.walked = w.Gen
	if h.kind == ObjHost {
		w.Host((*Host)(r.p).V)
		return
	}
	w.work = append(w.work, r)
}

func (w *Walker) drain() {
	for len(w.work) > 0 {
		r := w.work[len(w.work)-1]
		w.work = w.work[:len(w.work)-1]
		switch r.Kind() {
		case ObjStruct:
			for _, c := range structCells(r.p)[1:] {
				w.ref(c)
			}
		case ObjArray:
			if a := asArray(r); a.hdr.rtt.refElems {
				for _, e := range a.refs() {
					w.ref(e)
				}
			}
		case ObjExn:
			e := (*Exception)(r.p)
			for _, v := range e.Vals {
				w.ref(v.R)
			}
			if e.Host != nil {
				w.Host(e.Host)
			}
		case ObjFunc:
			f := (*Function)(r.p)
			if f.Held != nil {
				w.Host(f.Held)
			}
			w.instance(f.Inst)
		}
	}
	w.work = w.work[:0]
}

func (w *Walker) instance(inst *Instance) {
	if inst == nil || inst.walked == w.Gen {
		return
	}
	inst.walked = w.Gen
	for _, f := range inst.Funcs {
		// Its own come back to it alone.
		if f != nil && f.Inst != inst {
			w.ref(FuncRef(f))
		}
	}
	for _, t := range inst.Tables {
		w.table(t)
	}
	for _, g := range inst.Globals {
		w.global(g)
	}
	for _, seg := range inst.elems {
		for _, r := range seg {
			w.ref(r)
		}
	}
}

func (w *Walker) table(t *Table) {
	if t == nil || t.walked == w.Gen {
		return
	}
	t.walked = w.Gen
	for _, r := range t.Elems {
		w.ref(r)
	}
}

func (w *Walker) global(g *Global) {
	if g != nil {
		w.ref(g.Ref)
	}
}

// Calls are the calls of a host's instances that run, a call that waits on
// a suspended stack among them, and the instances being made: what of
// wasm's no object of the host's need stand for.
type Calls struct {
	mu     sync.Mutex
	active []*exec
	making []*Instance
}

func (c *Calls) enter(x *exec) {
	c.mu.Lock()
	c.active = append(c.active, x)
	c.mu.Unlock()
}

func (c *Calls) leave(x *exec) {
	c.mu.Lock()
	c.active = removeLast(c.active, x)
	c.mu.Unlock()
}

func (c *Calls) begin(inst *Instance) {
	if c != nil {
		c.mu.Lock()
		c.making = append(c.making, inst)
		c.mu.Unlock()
	}
}

func (c *Calls) end(inst *Instance) {
	if c != nil {
		c.mu.Lock()
		c.making = removeLast(c.making, inst)
		c.mu.Unlock()
	}
}

// Leave takes the call t traces from the calls before it ends: a call that
// waited and will not go on ends on a goroutine of its own, its frames given
// back while the host's collection may walk the others.
func (c *Calls) Leave(t *Trace) {
	c.mu.Lock()
	if t.x != nil {
		c.active = removeLast(c.active, t.x)
	}
	c.mu.Unlock()
}

// removeLast takes the last x from s, if it is there.
func removeLast[T comparable](s []T, x T) []T {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == x {
			copy(s[i:], s[i+1:])
			var zero T
			s[len(s)-1] = zero
			return s[:len(s)-1]
		}
	}
	return s
}

// Past is what CheckWalked leaves in the reference slots the walk takes as
// no frame's: where one was.
type Past struct {
	Func        *Function
	Chunk, Slot int
}

func (p *Past) String() string {
	return fmt.Sprintf("reference slot %d of chunk %d, past the frames of a call in function %d", p.Slot, p.Chunk, p.Func.Index)
}

// CheckWalked looks, for the host's tests, at the calls just walked for what
// the walk missed. It gives gone each value of the host's in a word of the
// frames -- their slots as each frame has them, not as the exec counts them --
// with where it is. And it puts a value that says where it was (Past) in
// each reference slot past the frames that holds one: no code reads such a
// slot before it writes it, so that the value is met where the walk stopped
// short of a frame's end.
func (c *Calls) CheckWalked(gone func(v any, where string)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, x := range c.active {
		look := func(r Ref, d int, what string, i int) {
			if v, ok := r.Host(); ok {
				if _, past := v.(*Past); !past {
					gone(v, fmt.Sprintf("%s %d of call %d of %d, function %d", what, i, d, len(x.calls), x.funcAt(d)))
				}
			}
		}
		for d := 1; d <= x.depth && d < len(x.frames); d++ {
			// The frame object of a depth native code runs is of an earlier
			// call, its slots perhaps past the frames.
			f := x.frames[d]
			for i := range f.r {
				if x.inFrames(&f.r[i]) {
					look(f.r[i], d, "reference slot", i)
				}
			}
		}
		for i, v := range x.vals {
			look(v.R, len(x.calls), "argument", i)
		}
		if len(x.calls) == 0 {
			continue
		}
		last := x.calls[len(x.calls)-1].fn
		for k := x.rc; k < len(x.rchunks); k++ {
			from := 0
			if k == x.rc {
				from = x.rsp
			}
			for i := from; i < len(x.rchunks[k]); i++ {
				p := &x.rchunks[k][i]
				if p.p != nil && !p.IsI31() {
					*p = HostRef(&Past{Func: last, Chunk: k, Slot: i})
				}
			}
		}
	}
}

// funcAt is the index of the function of call d, counted from 1.
func (x *exec) funcAt(d int) int {
	if d < 1 || d > len(x.calls) || x.calls[d-1].fn == nil {
		return -1
	}
	return int(x.calls[d-1].fn.Index)
}

// inFrames reports whether p is a reference slot of the frames in use.
func (x *exec) inFrames(p *Ref) bool {
	for k := 0; k <= x.rc && k < len(x.rchunks); k++ {
		c := x.rchunks[k]
		n := len(c)
		if k == x.rc {
			n = x.rsp
		}
		if n > 0 {
			at := uintptr(unsafe.Pointer(p)) - uintptr(unsafe.Pointer(&c[0]))
			if at < uintptr(n)*unsafe.Sizeof(Ref{}) {
				return true
			}
		}
	}
	return false
}
