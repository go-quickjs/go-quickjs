//go:build quickjs_jit && !android && !ios && ((amd64 && (linux || windows)) || (arm64 && (darwin || linux)))

package engine

// How code is placed and dropped while other threads run native code.
//
// Placing code makes pages of the Code's arena writable, which no thread may
// be running then, and dropping it gives its bytes back, which no thread may
// be running or return into (jit_mem.go). So a thread says which Code's
// native code it is in, and who places or drops code of a Code -- its writer
// -- stops the threads from entering it and waits for those in it. (Code
// placed apart from the running code, placeReady, does without.)
//
// Each exec has a word (execRun.in): the id of the Code it is in, or 0. An
// exec is in one Code at a time: native code enters no other Code's, and
// every exit leaves the Code before Go does the exit's work. Each Code has a
// flag, stop, and a lock, gate, which its writer holds from before it sets
// the flag until it has cleared it. A Code has one writer at a time, which
// holds its compile lock.
//
//   - To enter, an exec stores the Code's id in its word, then loads the
//     flag (execRun.enter). Where it is clear the exec is in. Where it is
//     set, the exec leaves again, as below, and takes the gate, stores the id
//     and releases the gate: no flag is set while it holds the gate, and the
//     next writer finds the word.
//   - To leave, it stores 0, then loads the flag, and where it is set leaves
//     a token for the writer (left) if there is none (execRun.leave).
//   - The writer sets the flag, then reads every exec's word, and waits for
//     each that names its Code to change (stopRuns).
//
// The atomics are sequentially consistent, so of a word's store and the
// flag's load after it, and the flag's store and the word's load after it,
// one load at least sees the other's store: an exec that found the flag
// clear is waited for, and one the writer did not find turns back. An exec
// made meanwhile is in the list the writer walks (jitExecs) before its word
// is first stored: added before the walk, it is as any other; added after
// it, its word's store and the load after come after the flag was set.
//
// What the writer waits for is the word, not a number of tokens: it takes a
// token only to sleep between two readings of the word. An exec whose word
// the writer read as the Code's stores 0 later, so it loads the flag later
// still, finds it set, and leaves a token, or finds one there that the
// writer has not taken: the writer reads the word again after either. A
// token left late, for a writer that is done, has a later one read a word
// once more.
//
// The writer waits for the gate as any does, and past it for code that runs
// to its next exit; an exec that waits enters as soon as it has the gate,
// however many writers wait. sync.Mutex keeps either from being passed over
// for ever.
//
// What an exec changes while in a Code -- the chain of the Code's levels, a
// level's exit address and its return stack entries -- the writer reads as
// it was when the exec last left it: the word it read was stored after.
//
// Every way out of native code leaves the Code. A trap is an exit, since
// compiled code checks what could fault and never faults, and so is a call of
// a host function: a panic or runtime.Goexit in one begins outside the
// Code. Each level that one ends is ended in its Code, and that left
// (endLevels), at the latest as the call that began on the exec ends
// (invoke): so one that begins inside a Code, in Go's work for the
// allocation stub (jitAllocStub), leaves it too.

// jitLineBytes is the most bytes a CPU's cache line has, or two lines that
// it fetches together.
const jitLineBytes = 128

// enter has the exec enter cj's native code, or change what a writer of
// cj's reads: it waits for a writer under way.
func (r *execRun) enter(cj *codeJIT) {
	r.in.Store(cj.id)
	if cj.stop.Load() {
		r.enterStopped(cj)
	}
}

// enterStopped is enter's where the flag was set.
func (r *execRun) enterStopped(cj *codeJIT) {
	r.leave(cj)
	cj.gate.Lock()
	r.in.Store(cj.id)
	cj.gate.Unlock()
}

// leave has the exec leave cj's native code.
func (r *execRun) leave(cj *codeJIT) {
	r.in.Store(0)
	if cj.stop.Load() {
		cj.sayLeft()
	}
}

// sayLeft leaves the writer a token, if there is none. It is out of line so
// that leave is small.
//
//go:noinline
func (cj *codeJIT) sayLeft() {
	select {
	case cj.left <- struct{}{}:
	default:
	}
}

// stopRuns stops the execs from entering cj's native code and waits for
// those in it, until startRuns. cj.mu is held, by a goroutine whose execs
// are in no Code.
func (cj *codeJIT) stopRuns() {
	cj.gate.Lock()
	cj.stop.Store(true)
	if t := cj.test; t != nil && t.jit.stopped != nil {
		t.jit.stopped()
	}
	// The list's lock is held for the walk alone, not for the wait: a call
	// that makes an exec takes it.
	waits := cj.waits
	jitExecs.mu.Lock()
	for _, e := range jitExecs.list {
		if e.run.in.Load() == cj.id {
			waits = append(waits, e.run)
		}
	}
	jitExecs.mu.Unlock()
	if t := cj.test; t != nil && t.jit.walked != nil {
		t.jit.walked()
	}
	for _, r := range waits {
		for r.in.Load() == cj.id {
			if c := runChecks; c != nil {
				c.await(cj, r)
				continue
			}
			<-cj.left
		}
	}
	// Kept for the next, holding no exec's record.
	clear(waits)
	cj.waits = waits[:0]
}

// startRuns lets the execs enter cj's native code again.
func (cj *codeJIT) startRuns() {
	cj.stop.Store(false)
	cj.gate.Unlock()
}
