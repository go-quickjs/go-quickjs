//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import ()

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
// calling level's is): while any call has put frames off, no code is
// closed (closeSSA, jitCloseRetired), so that what the levels return to
// stays. The call's end pins it (jitRegLazyDone).
type jitLazyLevels struct {
	root, idx, depth int
	made             bool
	// realm is the realm the call was made in, which the levels are made
	// in (jitRegMakeLazy), from from on in regLazyLevels.
	realm *Realm
	from  int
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

// frameAt is the frame at a depth, counting from the bottom, made first
// if it is one of the native levels whose frames a call of Go put off
// (jitLazyLevels). It is a build without the JIT's (jit_disabled.go) and
// that test, which reads the Runtime's jitLazyTop, not the JIT state's, so
// that it stays small enough to inline (TestIntendedInlining): it was a
// call in every caller in a build with the JIT, where a build without has
// it inline, the code of those callers that much shorter than there.
func (r *Runtime) frameAt(i int) *frame {
	if i < r.jitLazyTop {
		r.jitMakeLazyFrames()
	}
	return &r.frames[uint(i)/frameBlockSize][uint(i)%frameBlockSize]
}

// jitMakeLazyFrames makes the frames every call of Go under way put off,
// as jitRegGoCallNested would have made them, where it left room for them
// (jitRegMakeLazy).
func (r *Runtime) jitMakeLazyFrames() {
	s := r.jit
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
	// And those below the callees jitIn runs for native callees' levels,
	// which no call of Go put off: the handlers' calls of Go, a host's
	// function among them, read them as any call does.
	r.jitInMakeFrames()
}

// jitLazyDone ends the innermost call of Go's put-off frames, as the call
// returns, keeping nothing of it: the frame and the realm it held, past
// the list's end, had kept a realm a host dropped alive -- a deep
// recursion's, whose calls of Go put their levels off.
func (r *Runtime) jitLazyDone() {
	s := r.jit
	s.lazy[len(s.lazy)-1] = jitLazyLevels{}
	s.lazy = s.lazy[:len(s.lazy)-1]
	r.jitLazyTop = 0
	if n := len(s.lazy); n != 0 && !s.lazy[n-1].made {
		r.jitLazyTop = s.lazy[n-1].end
	}
	// Past the frames of the native callees' levels jitIn calls callees of
	// (jitInLazyTop), which the call's end leaves as they were.
	r.jitLazyTop = max(r.jitLazyTop, r.jitInLazyTop())
}

// jitFrameBlocks has the blocks of frames up to the one depth is in, as
// pushes up to it would have made them: a call of Go leaves room for the
// frames it puts off, past which its calling level's frame is pushed.
func (r *Runtime) jitFrameBlocks(depth int) {
	for uint(depth)/frameBlockSize >= uint(len(r.frames)) {
		r.frames = append(r.frames, make([]frame, frameBlockSize))
	}
}
