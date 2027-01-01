//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// Every test of the package runs with the bridge stack checked
// (jitBridgeStackCheck) where Go takes a level the bridge entered and as
// the runtime's turn ends: the stack holds an entry for each context a
// level the bridge entered runs in (its Native), in the contexts' order,
// each naming the level's window (its Base); the window's frame record is
// the handlers', not an optimized caller's (jitRegWalk finds none); the
// level's depth word, where its context holds the level's own words, has
// its low bit clear, as its code reads a native caller's; and the stack is
// empty as the turn ends, every level that ended -- returned, taken,
// thrown through, left by an interrupt -- having popped its entry. Each
// context's In words are its own and held (jitInsOwn), and each level
// whose callee jitIn runs keeps its words in them as its context holds
// them (abi.InWords' InLevel). Each entry's window holds the
// function its level runs, and its code (jitBridgeEntry's e) is the
// cache's or, let go of while the level runs it, the retired list's, or
// none where the level gave its frame to another function's code and the
// first's was closed. It runs where Go makes the frames below those
// callees (jitInMakeFrames) too. And where code is closed that an entry
// names, the level is asked for the code it runs, by its context and the
// frame records (jitBridgeOwn), which must be other code
// (jitBridgeForgetCheck). And a level whose frame is the handlers' runs the
// function its frame's state is of, unless its context says that the frame
// was given to another (jitGivenUnmarked).
func init() {
	jitBridgeForgetCheck = func(s *jitState, b *jitBridgeEntry) {
		r := s.rt
		e := (*jitRegEntry)(nativePtr(&b.e))
		if b.kept != 0 || b.ctor != 0 {
			panic("vm: the code of a bridged level that cannot give its frame up closed")
		}
		n := s.takesOwnByRecords
		own, ok := r.jitBridgeOwn(s.ssaCtxs[b.slot])
		s.takesOwnByRecords = n
		if !ok {
			panic("vm: the code a bridge stack entry names closed, its level not found by the records")
		}
		if own.e == nil || own.e == e {
			panic("vm: the code a bridged level runs closed")
		}
	}
	jitBridgeStackCheck = func(r *Runtime, returned bool) {
		s := r.jit
		if s == nil {
			return
		}
		if !returned && r.jitTest.gcAtTake {
			runtime.GC()
		}
		var bases []int
		for _, c := range s.ssaCtxs {
			if c.Native != 0 {
				bases = append(bases, int(jitLevelOf(c).Base()))
			}
		}
		fail := func(why string) {
			got := make([]uint64, len(s.bridges))
			for i, b := range s.bridges {
				got[i] = b.base
			}
			panic(fmt.Sprintf("vm: the bridge stack %v, the bridged contexts' windows %v (returned %v): %s", got, bases, returned, why))
		}
		if len(bases) != len(s.bridges) {
			fail("not one entry for each level the bridge entered")
		}
		for i, b := range s.bridges {
			if int(b.base) != bases[i] {
				fail("an entry names another window")
			}
			// Its slot the context it was entered in, whose Native is its
			// native context (what native code and Go now ask the entry).
			if b.slot >= uint64(len(s.ssaCtxs)) || s.ssaCtxs[b.slot].Native != b.nc || jitLevelOf(s.ssaCtxs[b.slot]).Base() != b.base {
				fail("an entry's slot or native context not its context's")
			}
			if _, ok := r.jitRegWalk(int(b.base)); ok {
				fail("an entry's window has an optimized caller's record")
			}
			// The window's register 0 the function whose code the level
			// runs, which the frame holds; the entry's code the cache's
			// (jitBridgeEntry's e), code of the window's function where the
			// level is a construction's or keeps its arguments, which
			// never give the frame up.
			if int(b.base) >= len(r.stack) {
				fail("an entry's window past the stack")
			}
			o := r.stack[b.base].Object()
			if o == 0 || r.objFn(o) == nil || r.objFn(o).closure == nil {
				fail("an entry's window holds no function")
			}
			// Its code the JIT's: the cache's, or, let go of while the
			// level runs it, the retired list's (regClose), its code open;
			// or none, closed once the level had given its frame to
			// another function's code (jitBridgeForget), which one that
			// never gives it up keeps.
			e := (*jitRegEntry)(nativePtr(&b.e))
			if e == nil {
				if b.kept != 0 || b.ctor != 0 {
					fail("the code of a level that cannot give its frame up let go of")
				}
				continue
			}
			if e.code == nil || (!e.cached || s.regCache[e.key] != e) && !slices.Contains(s.regRetired, e) {
				fail("an entry's code neither the cache's nor kept while it runs")
			}
			// The code of the window's function and its realm, not always
			// the function's newest: a level goes on in the code it was
			// entered in while other code of the function is installed.
			if (b.kept != 0 || b.ctor != 0) && e.key != r.jitRegKeyOf(r.objFn(o).closure) {
				fail("a level that cannot give its frame up runs another function's code than its entry's")
			}
		}
		for _, c := range s.ssaCtxs {
			if c.Native == 0 || c.CodeID() == 0 || jitLevelOf(c).Code()&abi.CodeKept != 0 {
				continue
			}
			if wb := int(jitLevelOf(c).Base()); wb >= 0 && wb < len(r.stack) && jitLevelOf(c).Locals() == unsafe.Pointer(&r.stack[wb]) {
				if r.jitHeaderWord(c, abi.LevelDepth)&1 != 0 {
					fail("a bridged level's depth word says Go entered it")
				}
			}
		}
		if returned && len(s.bridges) != 0 {
			fail("entries left as the turn ends")
		}
		if why := jitInsOwn(s); why != "" {
			fail(why)
		}
		if why := jitGivenUnmarked(r); why != "" {
			fail(why)
		}
		// Each level whose callee jitIn runs: its In words hold its words
		// as its context does (InLevel), which the call's end writes back.
		for at := s.jitInL; at != 0; {
			c := s.jitInCtx(at)
			if c.In != at {
				fail(fmt.Sprintf("jitIn's chain names In words %#x of a context whose In is %#x", at, c.In))
			}
			in := c.Ins()
			// A level sent to its call's refusal, a dependency of its code
			// broken since (jitInLeave): where the call goes on is changed
			// in the In words alone, to the refusal its description names
			// past where the call went on before, which the context holds
			// still.
			var left *jitInLeft
			for i := range s.inLeft {
				if s.inLeft[i].in == in {
					left = &s.inLeft[i]
				}
			}
			if left != nil && (left.compare || left.operate) && in.InLevel[slices.Index(abi.InLevelWords[:], int32(unsafe.Offsetof(c.GoResume)))] != left.resume {
				// A comparison's or an operator's, whose first operand's
				// conversion was under way as the level was sent, and has
				// returned since: the second's is, called at another place
				// of the routine's than the one the sending found. jitBack
				// wrote the refusal into the context as the first returned,
				// and the second's call its In words from the context: the
				// two agree, at the refusal.
				if refusal := left.site + uintptr(int64((*abi.GoCallState)(nativePtr(&in.InCmpSt)).Fail)); c.GoSite != refusal {
					fail(fmt.Sprintf("level %d, back from the conversion that sent it to its call's refusal, goes on at %#x in its context, not at the refusal %#x", jitLevelOf(c).Index(), c.GoSite, refusal))
				}
				left = nil
			}
			for i, off := range abi.InLevelWords {
				got, want := in.InLevel[i], *(*uintptr)(unsafe.Add(unsafe.Pointer(c), off))
				if left != nil && (off == int32(unsafe.Offsetof(c.GoResume)) || off == int32(unsafe.Offsetof(c.GoSite))) {
					was := left.site
					if off == int32(unsafe.Offsetof(c.GoResume)) {
						was = left.resume
					}
					if want != was {
						fail(fmt.Sprintf("level %d, sent to its call's refusal, has word %d %#x in its context, not the call's %#x", jitLevelOf(c).Index(), i, want, was))
					}
					if was == left.site {
						st := in.InLevel[0]
						if left.compare {
							st = in.InCmpSt
						}
						want += uintptr(int64((*abi.GoCallState)(nativePtr(&st)).Fail))
					}
				}
				if got != want {
					fail(fmt.Sprintf("level %d's In words hold word %d (offset %d) %#x, its context %#x", jitLevelOf(c).Index(), i, off, got, want))
				}
			}
			at = in.InPrevL
		}
	}
}

// jitGivenUnmarked says which level the bridge entered runs another
// function than the one its frame's state is of, or nothing: each level
// whose frame a call by the handlers made theirs (the entry's framed). The
// frame its native context's top, the state's closure and code are its
// window's function's, or the context's Given is set, for the next of
// levelFrame and jitBridgeFrame to make the state again. A call of its made
// by the handlers under way, levelFrame has made it so already: the closure
// the callee's frame record holds for its caller is the window's
// function's. So a give nobody marks is found at the next call by the
// handlers under which Go makes the frames, and at the next take.
func jitGivenUnmarked(r *Runtime) string {
	s := r.jit
	for i := range s.bridges {
		b := &s.bridges[i]
		if b.framed == 0 {
			continue
		}
		own := r.objFn(r.stack[b.base].Object()).closure
		n := (*nativeCtx)(nativePtr(&b.nc))
		wb := int((n.regs - uintptr(unsafe.Pointer(&r.stack[0]))) / unsafe.Sizeof(Value(0)))
		if wb == int(b.base) {
			if s.ssaCtxs[b.slot].Given != 0 && b.kept == 0 && b.ctor == 0 {
				continue
			}
			if cl, c := (*closure)(nativePtr(&n.cl)), (*regCode)(nativePtr(&n.rc)); cl != own || c.fn != own.fn {
				return fmt.Sprintf("the level at window %d runs %q, its frame's state of %q with the code of %q, its context not marked", wb, own.fn.Name, cl.fn.Name, c.fn.Name)
			}
			continue
		}
		if n.nf == 0 {
			// The loop names no frame while Go runs one it gave up
			// (jitGoesOn).
			continue
		}
		for d := n.depth; d > 0; {
			if jitRecordIn(r, wb) {
				// The window of a level an optimized call entered, which the
				// frame above it is of: one Go finishes alone
				// (jitUnwindTopBegin), whose record names its caller, a
				// level still native. No frame of the loop's: not counted,
				// and its record holds its caller's window, no closure.
				if wb = jitRecordCaller(r, wb); wb == int(b.base) {
					break
				}
				continue
			}
			_, cwb := r.nativeRecord(wb)
			if cl := (*closure)(nativePtr((*uintptr)(unsafe.Pointer(&r.stack[wb-bytecode.RFrameRecRegs+1])))); cwb == int(b.base) {
				if cl != own {
					return fmt.Sprintf("the level at window %d runs %q, its call by the handlers made as %q's", cwb, own.fn.Name, cl.fn.Name)
				}
				break
			}
			wb = cwb
			d--
		}
	}
	return ""
}

// jitInsOwn says what is wrong with s's contexts' In words, or nothing:
// each context's are those of its slot in inBlocks, which holds them for
// the collector, a chunk for each chunk of ssaCtxs, as jitInCtx finds a
// context by them. Two contexts so share none. One pass, a comparison a
// context: it runs at every take, and a deep recursion has thousands.
func jitInsOwn(s *jitState) string {
	at := 0
	for _, b := range s.inBlocks {
		if at+len(b) > len(s.ssaCtxs) {
			return fmt.Sprintf("In words of %d contexts or more, and %d contexts", at+len(b), len(s.ssaCtxs))
		}
		for i := range b {
			if in := s.ssaCtxs[at+i].In; in != uintptr(unsafe.Pointer(&b[i])) {
				return fmt.Sprintf("context %d's In words %#x not its slot's, %p", at+i, in, &b[i])
			}
		}
		at += len(b)
	}
	if at != len(s.ssaCtxs) {
		return fmt.Sprintf("In words held of %d contexts of %d", at, len(s.ssaCtxs))
	}
	return ""
}

// Every test of the package runs with the state a native loop keeps of a
// frame of its own checked (nativeStateCheck) where Go takes a level the
// bridge entered, where a stretch of a level the loop runs ends, where Go
// gives such a frame to another function's code, and as Go makes the
// frames calls of Go put off for a read of the stack (stackWalkCheck) and
// runs a frame given to another function (givenRunCheck): the state's closure
// is the frame's, its code the frame's function's, and the window's
// register 0, where it holds a function, that closure, but at a give,
// whose callee native code writes there after it. A frame given to
// another function's code in place whose state stays the code's it was
// given from's (nativeGiven) fails it.
func init() {
	nativeStateCheck = checkNativeState
	walk := func(r *Runtime, where string) {
		s := r.jit
		if s == nil {
			return
		}
		for i := range s.regBridge {
			if b := &s.regBridge[i]; b.f != nil && b.nc != nil {
				checkNativeState(r, b.nc, nil, where)
			}
		}
	}
	stackWalkCheck = func(r *Runtime) { walk(r, "stack walk") }
	givenRunCheck = func(r *Runtime) { walk(r, "a given frame's run") }
}

// checkNativeState is nativeStateCheck: of state s, or else native
// context n's top frame's, where Go has made that frame.
func checkNativeState(r *Runtime, n *nativeCtx, s *regState, where string) {
	var f *frame
	var c *regCode
	var cl *closure
	wb := -1
	if s == nil && n.nf == 0 {
		// It names no frame: Go or another loop runs the one it had.
		return
	}
	switch {
	case s != nil:
		f, c, cl, wb = s.f, s.c, s.cl, s.wb
	case n.depth == 0:
		f, c, cl, wb = n.st.f, n.st.c, n.st.cl, n.st.wb
	case n.framed >= n.depth:
		f, c, cl = (*frame)(nativePtr(&n.nf)), (*regCode)(nativePtr(&n.rc)), (*closure)(nativePtr(&n.cl))
		if f != nil && c != nil {
			wb = f.base - int(c.locals)
		}
	default:
		// A frame Go has not made (nativeMake): its window, which the
		// context's regs name, holds the function, whose closure the
		// state's and whose code its code must be.
		c, cl = (*regCode)(nativePtr(&n.rc)), (*closure)(nativePtr(&n.cl))
		if c == nil || cl == nil || n.regs == 0 {
			return
		}
		if where != "give" {
			if v := *(*Value)(nativePtr(&n.regs)); v.IsObject() {
				if fd := r.objFn(v.object()); fd != nil && fd.closure != nil && fd.closure != cl {
					panic(fmt.Sprintf("vm: a native loop's state of an unmade frame at %s: its closure %q is not the window's %q", where, cl.fn.Name, fd.closure.fn.Name))
				}
			}
		}
		if c.fn != cl.fn {
			panic(fmt.Sprintf("vm: a native loop's state of an unmade frame at %s: its code, of %q, is not its closure's", where, c.fn.Name))
		}
		return
	}
	if f == nil || c == nil || cl == nil || f.cl == nil {
		return
	}
	name := func(cl *closure) string {
		if cl == nil || cl.fn == nil {
			return "?"
		}
		return fmt.Sprintf("%q", cl.fn.Name)
	}
	why := ""
	switch {
	case cl != f.cl:
		why = "its closure " + name(cl) + " is not the frame's"
	case c.fn != f.cl.fn:
		why = fmt.Sprintf("its code, of %q, is not the frame's function's", c.fn.Name)
	case where != "give" && wb >= 0 && wb < len(r.stack) && r.stack[wb].IsObject():
		// Not at a give, whose window native code writes once Go has
		// given the frame (jitRegTailTo).
		if fd := r.objFn(r.stack[wb].object()); fd != nil && fd.closure != nil && fd.closure != f.cl {
			why = "the window's register 0 holds " + name(fd.closure)
		}
	}
	if why != "" {
		panic(fmt.Sprintf("vm: a native loop's state of a frame of %s (window %d) at %s: %s", name(f.cl), wb, where, why))
	}
}
