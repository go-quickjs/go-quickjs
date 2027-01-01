//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

// Where Go's entries of optimized code come from (jitState's goEntries),
// which JITGoEntries counts by name: each is a crossing of Go's between
// native frames, which the call path's work makes a frame push of.
const (
	// jitFromCall: the handlers' call of a callee whose calls go to the
	// JIT, which the bridge did not enter (nativeJITCall).
	jitFromCall = iota
	// jitFromNew: a construction.
	jitFromNew
	// jitFromThrough: a call through the realm's Function.prototype.call
	// (regCallThrough).
	jitFromThrough
	// jitFromCallW: a call Go's call handler makes (rhCallW), which the
	// native handlers leave to it: a leaf's, a callee's that keeps its
	// arguments (regCallOut), a crossing to typed code.
	jitFromCallW
	// jitFromNative: a native caller's call of Go (jitRegGoCall).
	jitFromNative
	// jitFromCallback: a built-in's callback (regCallback).
	jitFromCallback
	// jitFromLoop: a frame the interpreter runs, at a loop's header
	// (jitRegLoop).
	jitFromLoop
	// jitFromResume: a generator's or an async function's resumption.
	jitFromResume
	// jitFromEnter: Go's call path (regEnterW) from a Go handler -- a call
	// the native handlers leave to it (regCallSlow) -- or from Go, a host's
	// call.
	jitFromEnter
	// jitFromOther: anything else -- a frame given to a callee by a call in
	// tail position, a frame Go made again.
	jitFromOther
	jitFromKinds
)

// jitFromNames are JITGoEntries' names of jitFrom's kinds.
var jitFromNames = [jitFromKinds]string{"a handlers' call", "a construction", "a call through call", "Go's call handler",
	"a native caller's call of Go", "a built-in's callback", "a loop's header", "a resumption", "Go's call path", "other"}

// jitNoteEntry names, for the census of Go's entries (JITGoEntries), where
// the call of cl that Go's call path makes next comes from: read and
// cleared at the path's jitRegEnter, which counts it only for cl.
func (r *Runtime) jitNoteEntry(from uint8, cl *closure) {
	if s := r.jit; s != nil {
		s.entryFrom, s.entryFromCl = from, cl
	}
}

// jitNoteCall, jitNoteThrough and jitNoteCallback name the handlers' call
// Go makes (nativeJITCall), a call through call (regCallThrough) and a
// built-in's callback (regCallback) for the census (jitNoteEntry).
func (r *Runtime) jitNoteCall(cl *closure) { r.jitNoteEntry(jitFromCall, cl) }

func (r *Runtime) jitNoteThrough(cl *closure) { r.jitNoteEntry(jitFromThrough, cl) }

func (r *Runtime) jitNoteCallback(cl *closure) { r.jitNoteEntry(jitFromCallback, cl) }

// jitNoteDone clears the name a caller gave its call (jitNoteEntry) as
// the call returns, entered or declined: none outlives its call.
func (r *Runtime) jitNoteDone() {
	if s := r.jit; s != nil {
		s.entryFrom, s.entryFromCl = 0, nil
	}
}

// jitEntryFrom is where the call of cl whose code jitRegEnter enters, of
// frame f from register pc start, comes from: native where a native
// caller's call of Go made it, else as the caller named it
// (jitNoteEntry) or as the frame and the code say; what the caller named
// is cleared. Asked only as Go enters the code, so that a call Go
// declines costs nothing of the census; a name a declined call left is
// taken by the function's next entry, which its callers name again first.
func (s *jitState) jitEntryFrom(f *frame, cl *closure, c *regCode, start int, native bool) uint8 {
	from, named := s.entryFrom, s.entryFromCl == cl
	s.entryFrom, s.entryFromCl = 0, nil
	switch {
	case start != 0 || c.suspends:
		return jitFromResume
	case native:
		return jitFromNative
	case named:
		return from
	case f.regKind == regFrameConstruct || f.regKind == regFrameEnter && f.newTarget.IsObject():
		return jitFromNew
	case f.regKind == regFrameCall:
		return jitFromCallW
	case f.regKind == regFrameEnter || f.regKind == regFrameThrough:
		return jitFromEnter
	}
	return jitFromOther
}

// jitNoteSlow counts the code of life judged slow, by its stretches (by 0) or
// by its native callers' calls of Go (by 1), where it was not already.
func (s *jitState) jitNoteSlow(life *jitEntry, by int) {
	if !life.entrySlow {
		s.slowJudged[by]++
		life.slowJudged++
	}
}

// JITGoEntries is how many times Go entered optimized code -- a call's
// entry, or a frame's at a loop's header -- by where the call came from.
func (r *Runtime) JITGoEntries() map[string]uint64 {
	m := map[string]uint64{}
	if s := r.jit; s != nil {
		for i, n := range s.goEntries {
			if n != 0 {
				m[jitFromNames[i]] = n
			}
		}
	}
	return m
}

// JITBridgeTakes is how many levels the handlers' bridge entered Go took
// over as runs of its own (jitBridgeTake): at a call of Go the level made,
// and at an exit.
func (r *Runtime) JITBridgeTakes() (atCall, atExit uint64) {
	if s := r.jit; s != nil {
		return s.bridgeTakes[0], s.bridgeTakes[1]
	}
	return 0, 0
}

// JITTopDeopts is how many times code was deoptimized at a site already
// built at the top of its ladder (jitSiteDeopts): none, but for a guard the
// site's code has whatever it learned, which fails at each run.
func (r *Runtime) JITTopDeopts() uint64 {
	if r.jit == nil {
		return 0
	}
	return r.jit.topDeopts
}

// JITUnnamedLevels is how many times Go read a native call's context that
// named no code of its, or a level's marked no native call's: a breach of
// the rule that every one is marked and names its code, which
// the package's tests panic at and every run's report shows; 0 in every
// run, a context standing so for good having held all code for good.
func (r *Runtime) JITUnnamedLevels() uint64 {
	if s := r.jit; s != nil {
		return s.regUnnamed
	}
	return 0
}

// JITNoEntryRefusals is how many compiles were refused for a native call
// whose callee may have no call entry at a call that may not call Go
// (mir.ErrNoCallEntry): none in every run, no register code making such
// a call.
func (r *Runtime) JITNoEntryRefusals() uint64 {
	if s := r.jit; s != nil {
		return s.noEntryRefusals
	}
	return 0
}

// JITSlowJudged is how many times code was judged slow, Go entering it no
// more until it is retried: by its stretches' work against their crossings
// (byStretches), and by its native callers' calls of Go of it (byCallers).
func (r *Runtime) JITSlowJudged() (byStretches, byCallers uint64) {
	if s := r.jit; s != nil {
		return s.slowJudged[0], s.slowJudged[1]
	}
	return 0, 0
}
