package vm

import (
	"errors"
	"fmt"
	"runtime/debug"
	"strconv"

	"github.com/go-quickjs/go-quickjs/internal/jsnum"
)

// Unwound is the first panic that unwound frames of a runtime's: its
// value, and the stack it was raised on. The runtime restores nothing a
// panic unwinds -- its frame depth, its stack's top, the frames put off,
// the levels of native code and their contexts -- so it runs no more
// script once one has (ErrUnwound), whoever recovers the panic.
//
// The runtime records the panic (its host is told, by OnUnwound) as it
// leaves the call into the runtime that it unwinds, which each exported
// function that may run script guards (hostLeave), or a host's callback
// (hostCall), or a WebAssembly import's call of script (HostUnwound), and
// the panic goes on with its own value: a host that recovers it gets what
// was panicked. A goroutine's exit under such a call (runtime.Goexit, as
// testing's FailNow does), which no recover sees, is recorded there too:
// the call ends with its frames left and no panic.
//
// What calls Go code from below script asks, as that code returns,
// whether the runtime was unwound meanwhile or its frames are deeper than
// they were (HostUnwoundCheck): a call into the runtime under it ended
// abnormally, its panic recovered by the code, and the script would go on
// in the frames the call left. It panics in the script's place with the
// recorded value, or, where nothing was recorded, an error naming the
// frames left.
//
// An Unwound is itself panicked only across the WebAssembly engine's
// frames, whose calls make an error of a panic with one: an import's call
// of script panics with an Unwound, which is no error and which they let
// through, and the call of wasm the script made panics with its Value
// again.
type Unwound struct {
	Value any
	Stack []byte
}

// String is the panic's value as text.
func (u *Unwound) String() string { return fmt.Sprint(u.Value) }

// ErrUnwound is what a call into a runtime returns once a panic has
// unwound its frames.
var ErrUnwound = errors.New("vm: a panic unwound the runtime's frames; it runs no more script")

// unwoundBy records p, a panic leaving frames of r's, as the panic that
// unwound r, unless one is recorded already, and returns the record: p
// itself where it is an Unwound, else p with its stack -- a deferred
// function's, which the frames the panic is unwinding are still on.
func (r *Runtime) unwoundBy(p any) *Unwound {
	if u := r.unwound; u != nil {
		return u
	}
	u, ok := p.(*Unwound)
	if !ok {
		u = &Unwound{Value: p, Stack: debug.Stack()}
	}
	r.unwound = u
	if r.heap != nil {
		// The frames left name native levels that are gone.
		r.heap.EndCollections()
	}
	if h := r.OnUnwound; h != nil {
		h()
	}
	return u
}

// hostEnter begins a call of the host's that may run script, and gives what
// hostLeave, deferred with it, is to end it with: the frame depth. Whoever
// calls says nothing of what it holds (Runtime.below), and what runs under
// the call is told so: it is the engine's code first, which may hold a
// reference, and not the host's.
func (r *Runtime) hostEnter() int {
	if r.below == belowCode {
		r.below = belowHolds
		return r.frameDepth | fromCode
	}
	return r.frameDepth
}

// fromCode, with a call's frame depth, says that belowCode is to be put back.
const fromCode = 1 << 30

// hostLeave, deferred by each of the package's exported functions that may
// run script, ends the call of the host's it guards, which began at frame
// depth depth (hostEnter). A call that ends as it should leaves the depth as it was.
// One that a panic or its goroutine's exit unwinds left frames, which
// nothing takes down: it is recorded (Unwound), and a panic goes on with
// its own value. A function that can answer without running script does so
// before it defers this (TestEntriesGuardTheirFrames).
func (r *Runtime) hostLeave(depth int) {
	if depth&fromCode != 0 {
		depth, r.below = depth&^fromCode, belowCode
	}
	if r.frameDepth == depth {
		return
	}
	p := recover()
	if p == nil {
		r.unwoundBy("the goroutine exited under a call into the runtime")
	} else {
		r.unwoundBy(p)
	}
	if depth == 0 && r.hostCalls == 0 {
		r.left = true
		if r.atEnd&dueRelease != 0 {
			r.ReleaseClosed()
		}
	}
	if p != nil {
		panic(p)
	}
}

// releaseLeft puts r, closed, whose outermost call ended abnormally
// (left), in the state a runtime is in that nothing runs in, for
// ReleaseClosed to let go of what it holds as of any other's: its frames,
// its stack, the contexts and the code its native code was in. Nothing of
// them runs again: each function whose frame lay in them has been
// unwound, its deferred functions run, native code keeps no address on the
// goroutine's stack, and the runtime runs no more script. The stack is the
// engine heap's, which is closed next.
func (r *Runtime) releaseLeft() {
	r.left = false
	for _, block := range r.frames {
		clear(block)
	}
	r.frameDepth, r.frameHigh = 0, 0
	r.regExtras, r.argStack = nil, nil
	r.forgetStates()
	r.regFree, r.regFreeTyped, r.cbFree, r.nativeCtxs = nil, nil, nil, nil
	r.leaveJIT()
}

// leaveFailed tells a test's runtime of p, a panic of leaveJIT's, on whose
// stack it is called.
func (r *Runtime) leaveFailed(p any) {
	if t := r.test; t != nil && t.leaveFailed != nil {
		t.leaveFailed(p, debug.Stack())
	}
}

// FailLeft has r panic, with the panic and its stack, where the release of
// its JIT panics once a panic has unwound it, in place of passing over it
// (leaveJIT): for the tests of the module's other packages (hostaccess's
// JITCrashesFail).
func (r *Runtime) FailLeft() {
	if r.test == nil {
		r.test = new(testConfig)
	}
	r.test.leaveFailed = func(p any, stack []byte) {
		panic(fmt.Sprintf("vm: the release of an unwound runtime's JIT panicked: %v\n%s", p, stack))
	}
}

// FrameDepth is r's frame depth, for LeftSince.
func (r *Runtime) FrameDepth() int { return r.frameDepth }

// LeftSince reports, as Go code that script called returns to it, whether
// HostUnwoundCheck has a panic to raise: r was unwound meanwhile, or its
// frames are not at depth, as they were when the code was called.
func (r *Runtime) LeftSince(depth int) bool { return r.unwound != nil || r.frameDepth != depth }

// hostBigInt is toBigIntOperandVal for a host, an object's conversion guarded.
func (r *Runtime) hostBigInt(v Value) (Value, error) {
	if !v.IsObject() {
		return r.toBigIntOperandVal(v)
	}
	defer r.hostLeave(r.hostEnter())
	return r.toBigIntOperandVal(v)
}

// StoppedErrorText is errorText of an error object v for a runtime that was
// stopped or unwound, which runs no function of a script's or of its own to
// make a text. It reports false for any other value, and in a runtime that
// runs, whose script may say what the text is.
func (r *Runtime) StoppedErrorText(v Value) (string, bool) {
	if r.stopped == nil && r.unwound == nil || !v.IsObject() || r.objClass(v.Object()) != ClassError {
		return "", false
	}
	return r.errorText(v.Object())
}

// errorText is the text of an error object o, as Error.prototype.toString
// has it, of its name and message where they are data properties, o's or its
// chain's. It reports false where they are not. It runs none of a script's
// code and allocates nothing in the engine's heap.
func (r *Runtime) errorText(o Object) (string, bool) {
	text := func(key Atom, missing string) (string, bool) {
		p, how := r.plainProp(o, key)
		if how != propPlain {
			return "", false
		}
		switch p.Kind() {
		case KindString:
			return r.strCopyGo(p.String()), true
		case KindUndefined:
			return missing, true
		case KindNumber:
			return jsnum.FormatFloat(p.Number()), true
		case KindBigInt:
			return r.ValueBigIntText(p), true
		case KindBool:
			return strconv.FormatBool(p.BoolValue()), true
		case KindNull:
			return "null", true
		}
		// An object, which a script may convert, or a symbol, which has no
		// text: ToString throws an error of the heap's, which may be closing.
		return "", false
	}
	name, ok := text(atomName, "Error")
	if !ok {
		return "", false
	}
	message, ok := text(atomMessage, "")
	switch {
	case !ok:
		return "", false
	case name == "":
		return message, true
	case message == "":
		return name, true
	}
	return name + ": " + message, true
}

// closedStack gives the stack of an error object o, whose text is header,
// for the time after the runtime: its property where it is a string, and
// else its trace, written where it is asked for. It is nil where o has none.
// A closed runtime calls no Error.prepareStackTrace.
func (r *Runtime) closedStack(o Object, header string) func() string {
	var stack Value
	if p := r.objGetOwn(o, atomStack); p.ok() && !p.isAccessor() {
		stack = p.value()
	} else if st := r.traceOf(o); st == nil {
		return nil
	} else if !st.done {
		return r.closedTraceText(header, st.frames)
	} else {
		stack = st.value
	}
	if !stack.IsString() {
		return nil
	}
	text := r.strCopyGo(stack.String())
	return func() string { return text }
}

// unwoundCheck panics, as Go code that script called returns, where r was
// unwound meanwhile or its frames are not as they were when it was called
// (depth): a call into r under the code ended abnormally, and the script
// would go on in its frames. It panics with the recorded value, else with
// an error naming the frames left, which it records.
func (r *Runtime) unwoundCheck(depth int) {
	if r.unwound == nil && r.frameDepth == depth {
		return
	}
	if r.unwound == nil {
		r.unwoundBy(fmt.Errorf("vm: a call into the runtime under a Go function ended abnormally, %d frames left (a panic the function recovered, its goroutine's exit, or a call that another goroutine made and that is under way still)", r.frameDepth-depth))
	}
	panic(r.unwound.Value)
}
