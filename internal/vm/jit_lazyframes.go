//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "fmt"

// jitLazyLevels is a call of Go from a native callee whose levels below
// the calling one have no frames yet (jitRegGoCallNested): those of contexts
// root+1 to idx-1, at depth on, the calling level's frame past them -- or,
// for a built-in's call (top), of contexts root+1 to idx, the calling
// level's among them. They
// are made when a frame among them is read -- frameAt, which a stack trace,
// a function's caller, a generator's search for its own run read through
// -- from the contexts, which hold where each level is while the call
// runs: what it runs natively runs in contexts past idx. made says they
// have been.
//
// While the call runs, the levels' code is pinned by none of it (the
// calling level's is): it stays because the records say what each level
// runs, where its callee returns to (regLevelsOf), so that the cache lets
// what the levels return to go but does not close it. The call's end pins it (jitRegLazyDone).
//
// It holds no pointer: the levels are made in their run's realm
// (jitLazyRealm), not one the record keeps, so that a call writes it in
// place (jitPushLazy) -- no zeroing, no typed copy, no write barrier --
// and its end only shortens the list, the words left past it keeping
// nothing alive.
type jitLazyLevels struct {
	root, idx, depth int
	made             bool
	// from is where the levels made of it begin in regLazyLevels.
	from int
	// end is the depth past the frames put off, where frames that are
	// none of them begin (the Runtime's jitLazyTop while the call is the
	// innermost).
	end int
	// top says the calling level's frame is put off too
	// (jitRegBuiltinPutOff): made with the others, the level read again
	// from the run's context, which holds its words while the call runs
	// (jitRegRunTopAt), at its call's register pc pc, its frame record's
	// caller found then (jitRegNestedCaller), from the run's own window
	// rootWin. The level itself kept here had made the record a dozen
	// words longer, its write a tenth of such a call.
	top     bool
	pc      int
	rootWin uintptr
	// Nothing compares them: comparable, with padding holes, the type had
	// a compiler-made equality function among the package's code.
	_ [0]func()
}

// jitLazyNative is a built-in's frame a call of Go from native code put off
// (jitRegNativeMade): the depth it is at, and its callee's window in the
// VM's stack -- the function at top, its this past it, its argc arguments
// past that -- which holds them while the built-in runs. It is made, as
// nativeFrame makes it, when a frame at or below it is read (frameAt): a
// stack trace, a function's caller, the debugger's walk -- not the
// built-in's question of its own new.target, which the record answers
// (jitTopPutOff). V8-like: V8's code calls a builtin past
// an exit frame of the return address and frame pointer alone, which a
// stack walk finds; ours writes nothing of the built-in's frame until it
// is read. Made at every call, the frame had been 96 instructions of a
// call of Array.prototype.copyWithin from native code's 1,419. It holds no
// pointer: written in place, its end only shortens the list.
type jitLazyNative struct {
	depth, top, argc int
	// lazyTop is the depth below which Go made frames as the call began,
	// which its end puts back where nothing was made.
	lazyTop int
	made    bool
	_       [0]func()
}

// jitMakeNativeFrame makes the built-in's frame ln put off, as nativeFrame
// makes it, of its callee's window.
func (r *Runtime) jitMakeNativeFrame(ln *jitLazyNative) {
	u := uint(ln.depth)
	f := &r.frames[u/frameBlockSize][u%frameBlockSize]
	o := r.stack[ln.top].Object()
	f.cl = nil
	f.native = r.objFn(o).name.text()
	f.this = r.stack[ln.top+1]
	f.newTarget = Undefined
	f.callee = o
	f.args = r.stack[ln.top+2 : ln.top+2+ln.argc]
	if len(f.handlers) != 0 {
		f.handlers = f.handlers[:0]
	}
	if len(f.openUpvalues) != 0 {
		f.openUpvalues = f.openUpvalues[:0]
	}
}

// jitLazyTopNow is the depth below which Go makes frames, of the records
// under way: the innermost call's put-off levels' end, the innermost
// built-in's frame put off, and the levels jitIn runs callees of -- each
// list's innermost record unmade if any is, a make making them all.
func (r *Runtime) jitLazyTopNow() int {
	s := r.jit
	top := r.jitLevelsLazyTop()
	if n := len(s.lazyNative); n != 0 && !s.lazyNative[n-1].made {
		top = max(top, s.lazyNative[n-1].depth+1)
	}
	return top
}

// jitLevelsLazyTop is jitLazyTopNow of the native levels' frames alone:
// the innermost call's put-off levels' end and the levels jitIn runs
// callees of, not the built-ins' frames put off.
func (r *Runtime) jitLevelsLazyTop() int {
	s := r.jit
	top := 0
	if n := len(s.lazy); n != 0 && !s.lazy[n-1].made {
		top = s.lazy[n-1].end
	}
	return max(top, r.jitInLazyTop())
}

// jitTopPutOff is the built-in whose frame, the innermost, a call of Go
// from native code put off and nothing has made (jitLazyNative), or nil:
// what a built-in asks of its own frame -- whether it was called with
// new, which such a call never is, or which built-in it is -- answered
// without making it, as the call had made none.
func (r *Runtime) jitTopPutOff() Object {
	d := r.frameDepth - 1
	if d < 0 || d >= r.jitLazyTop {
		return 0
	}
	s := r.jit
	if n := len(s.lazyNative); n != 0 {
		if ln := &s.lazyNative[n-1]; !ln.made && ln.depth == d {
			return r.stack[ln.top].Object()
		}
	}
	return 0
}

// frameAt is the frame at a depth, counting from the bottom, made first
// if it is one of the native levels whose frames a call of Go put off
// (jitLazyLevels). It is a build without the JIT's (jit_disabled.go) and
// that test, which reads the Runtime's jitLazyTop, not the JIT state's, so
// that it stays small enough to inline (TestIntendedInlining): it was a
// call in every caller in a build with the JIT, where a build without has
// it inline, the code of those callers that much shorter than there.
func (r *Runtime) frameAt(i int) *frame {
	if i < r.jitLazyTop {
		r.jitMakeLazyFrames(i)
	}
	return &r.frames[uint(i)/frameBlockSize][uint(i)%frameBlockSize]
}

// jitMakeLazyFrames makes the frames every call of Go under way put off,
// as jitRegGoCallNested would have made them, where it left room for them
// (jitRegMakeLazy), for a read of the frame at depth i. A read at or
// above every native level's frame put off, with no native callee's
// levels jitIn runs under way -- a callback's caller, the built-in's own
// frame -- makes the built-ins' frames alone
// (jitLazyNative), as their calls had made them before they were put
// off: the levels below, whose making is many times a built-in frame's,
// stay put off until a frame of theirs is read. Making them all there,
// a call of Object from native code, which asks its frame whether it was
// called with new, had made its callers' levels at every call: Web
// Tooling's lebab ran 9 to 17% more instructions so.
func (r *Runtime) jitMakeLazyFrames(i int) {
	s := r.jit
	if stackWalkCheck != nil {
		stackWalkCheck(r)
	}
	if n := len(s.lazy); s.jitInL == 0 && (n == 0 || s.lazy[n-1].made || i >= s.lazy[n-1].end) {
		for j := range s.lazyNative {
			if ln := &s.lazyNative[j]; !ln.made {
				ln.made = true
				s.lazyNativeMade++
				r.jitMakeNativeFrame(ln)
			}
		}
		r.jitLazyTop = r.jitLevelsLazyTop()
		return
	}
	// Cleared, and each set marked made, before any frame is filled: a
	// frame read while they are being filled would be handed back unfilled.
	// None is: the filling pushes frames, which reads none, and reads the
	// contexts, the stack and an accessor's property, none of which reads a
	// frame or meters memory. A change that has it read one -- a stack
	// trace, the memory meter's walk -- must fill them first.
	r.jitLazyTop = 0
	s.lazyMade++
	saved := r.frameDepth
	for j := range s.lazy {
		lz := &s.lazy[j]
		if lz.made {
			continue
		}
		lz.made = true
		r.frameDepth = lz.depth
		r.jitRegMakeLazy(lz)
	}
	r.frameDepth = saved
	// And the built-ins' frames calls of Go put off (jitLazyNative).
	for j := range s.lazyNative {
		if ln := &s.lazyNative[j]; !ln.made {
			ln.made = true
			s.lazyNativeMade++
			r.jitMakeNativeFrame(ln)
		}
	}
	// And those below the callees jitIn runs for native callees' levels,
	// which no call of Go put off: the handlers' calls of Go, a host's
	// function among them, read them as any call does.
	r.jitInMakeFrames()
}

// jitLazyDone ends the innermost call of Go's put-off frames, as the call
// returns. The record holds no pointer, so the list is only shortened.
func (r *Runtime) jitLazyDone() {
	s := r.jit
	depth := s.lazy[len(s.lazy)-1].depth
	s.lazy = s.lazy[:len(s.lazy)-1]
	// Past the frames of the native callees' levels jitIn calls callees of
	// (jitInLazyTop), which the call's end leaves as they were, and of the
	// built-ins' frames put off below.
	r.jitLazyTop = r.jitLazyTopNow()
	if jitCheckLazyTop {
		r.jitCheckMade(depth)
	}
}

// jitCheckLazyTop has jitRegBuiltinPutOff check, at the end of a call
// whose levels no frame was made of, that what made the depth below which
// Go makes frames as the call began is as it was, and jitLazyDone that no
// frame past the depth it finds is one nothing made (jitCheckMade): set by
// internal/vm's tests.
var jitCheckLazyTop bool

// jitCheckMade panics where a frame below depth that Go reads as made,
// past jitLazyTop, is one nothing made: a stack trace and the collector
// read what the calls before left there. The package's tests give a frame
// past the runtime's depth a base no maker writes (checkFrameKind).
func (r *Runtime) jitCheckMade(depth int) {
	for i := r.jitLazyTop; i < depth; i++ {
		f := &r.frames[uint(i)/frameBlockSize][uint(i)%frameBlockSize]
		if f.cl != nil && f.base < 0 || f.cl == nil && f.native == "" && f.callee == 0 {
			panic(fmt.Sprintf("vm: the frame at depth %d of %d, past the %d Go makes when it reads one, was never made", i, depth, r.jitLazyTop))
		}
	}
}

// jitLazyAt is what the depth below which Go makes frames (jitLazyTop)
// follows from as a call of Go's levels are put off (jitPushLazy): the
// calls' records and their makes (jitMakeLazyFrames), and the calls jitIn
// has under way, the innermost's context.
type jitLazyAt struct {
	records int
	makes   uint64
	jitInL  uintptr
}

// jitLazyNow is the jitLazyAt of now.
func (s *jitState) jitLazyNow() jitLazyAt {
	return jitLazyAt{records: len(s.lazy), makes: s.lazyMade, jitInL: s.jitInL}
}

// jitCheckLazyDone panics where, at the end of the innermost call of Go
// whose levels were put off, no frame of them made, what the depth below
// which Go makes frames followed from as it began, at, is not as it was
// with the call's record gone: the depth the call found then, which its
// end puts back, is then the depth to put back, frames read meanwhile or
// not. It had been compared with what jitLazyDone finds -- the ends of the
// records below and the depths of jitIn's calls under way, those whose
// frames a make had made among them -- which is no depth Go reads frames
// by: a call put off after a callee jitIn ran read a stack found 0, and
// jitLazyDone the jitIn call's depth.
func (r *Runtime) jitCheckLazyDone(at jitLazyAt) {
	s := r.jit
	now := s.jitLazyNow()
	now.records--
	if now != at {
		panic(fmt.Sprintf("vm: put-off levels' end finds %+v, %+v as they were put off", now, at))
	}
}

// jitPushLazy puts off the frames of a call of Go from a native callee's
// level, as lz says, the record written in place past the list's end, with
// nothing of it read before (jitLazyLevels): its made and from cleared.
func (s *jitState) jitPushLazy(lz jitLazyLevels) {
	if n := len(s.lazy); n < cap(s.lazy) {
		s.lazy = s.lazy[:n+1]
		s.lazy[n] = lz
		return
	}
	s.lazy = append(s.lazy, lz)
}

// jitLazyRealm is the realm lz's levels are made in: their run's, the
// realm of the function the run's frame runs. A native run's levels are of
// one realm -- native callers call no function of another (jitRegTarget)
// -- and the realm the runtime is in while native code runs is the running
// function's, which a call of Go from it was made in.
func (r *Runtime) jitLazyRealm(lz *jitLazyLevels) *Realm {
	if f := r.jit.regRuns[lz.root].f; f != nil && f.cl != nil && f.cl.realm != nil {
		return f.cl.realm
	}
	return r.Realm
}

// jitFrameBlocks has the blocks of frames up to the one depth is in, as
// pushes up to it would have made them: a call of Go leaves room for the
// frames it puts off, past which its calling level's frame is pushed.
func (r *Runtime) jitFrameBlocks(depth int) {
	for uint(depth)/frameBlockSize >= uint(len(r.frames)) {
		r.frames = append(r.frames, make([]frame, frameBlockSize))
	}
}
