# Calls

How a JavaScript call runs in native code, between the register
interpreter's native handlers, the baseline tier's code and the
optimizing tier's: the frame record every call writes in the value
stack, the handlers that make calls, how Go makes the frames it needs
from the records, the calls baseline code makes, the entry word, a
throw's way to its caller, and the bridge by which the interpreter
enters optimized code. docs/register-interpreter.md describes the
interpreter's call path in Go and the native handlers in general,
internal/jit/README.md the baseline and optimizing tiers' code; this
document is the design of the calls they share.

## Contents

- [The frame record](#the-frame-record)
- [The plain call handlers](#the-plain-call-handlers)
- [Go's frames from the records](#gos-frames-from-the-records)
- [Exits during calls](#exits-during-calls)
- [Calls baseline code makes](#calls-baseline-code-makes)
- [The entry word](#the-entry-word)
- [Code a record returns into](#code-a-record-returns-into)
- [The optimizing tier's driver](#the-optimizing-tiers-driver)
- [Throws](#throws)
- [The bridge](#the-bridge)
- [Judging code the bridge enters](#judging-code-the-bridge-enters)

## The frame record

Every call a native handler, the Go table or Go itself makes writes a
frame record in the value stack, in the two registers register code
reserves below every call window (`bytecode.RFrameRecRegs`, regcomp's
`gen.window`): four words. The first register's number word is the
continuation the return goes to, a code address, and its pointer word
the caller's closure; the second's are the address of the caller's call
instruction and the caller's window. As V8's frames hold the return
address and the caller's frame pointer in the machine stack, the record
is part of the stack the frames are in, not a structure of the
interpreter's:

- **One chain.** A frame's record lies at its window less 32 bytes, so
  the records are one chain through the value stack down to the base
  frame, whose state its `regState` holds. Nothing pins a record pointer
  and no second stack is checked: the record has no capacity of its
  own, a call limited by the runtime's frame count and the stack's room.
- **One record for every tier.** The continuation says where the return
  goes: the interpreter's continuation (`contB`, `contA`, `contSuper`)
  for an interpreted caller, the code past the call site for a baseline
  caller. A return pops the record -- the caller's window and call --
  and jumps to the continuation, which makes the caller's state again
  from the closure the record holds (its code by the context's `rcOff`,
  a typed entry's typed code), stores the value in the call's register
  and goes on. There is no check of the caller's tier at the return.
- **The stack top given back** is the caller's window past its
  registers, which is at least every live register of a frame below:
  register code takes a call's window above every register live across
  the call, and nothing between the window's set-up and the call writes
  the record's two registers.
- **Addresses in number words.** The continuation and the call's address
  are in number words, which the collector does not read as pointers;
  the closure and the window are pointer words, stored as any Value is.

A window Go makes at the stack's top -- `apply`'s, `super()`'s,
`Reflect.construct`'s, a generator's step -- leaves the record's two
registers below it too, and the Go table's `rhCallW` writes the same
record, with no continuation.

## The plain call handlers

`call_w` and `call_method_w` natively are one handler each in every
variant, entered by the site cache's kind (`regCallCache`): a callee the
cache holds, entered as it is or with the cache's this and of no mark,
is one test of the kind and a jump to the call's fast entry, which knows
the frame keeps no arguments; a leaf -- a body answered from the window
or the closure with no frame -- is tried first. The fast entry checks
the stack's room and the depth, makes the callee's bindings past its
arguments undefined, writes the record and the context's state of the
callee (its closure, code, caches), and dispatches the callee's first
instruction. The rarer entries -- a frame that keeps its arguments, a
construction, `apply`'s target -- are the same handler's, out of line.
A tail call that gives its frame away writes no record: the callee's
frame is the caller's, its record the caller's.

## Go's frames from the records

A call's Go frame (`frame`, kind `regFrameCall`, keeping no arguments)
is not written by a native call. Go makes it from the record when it
needs it (`nativeMake`): at an exit, and in the Go functions the
handlers call with no exit that read the frame (`nativeMakeTop`); those
that read only its closure -- a construction's object, a literal -- read
the context's. A construction's, `super()`'s, a frame that keeps its
arguments and a generator's step are made by the call, above frames Go
may not have made, which it makes past them. Each frame's position is
its record's call. So a native call writes four words and the
interpreter's state of the callee, and a stack trace, `f.caller`, the
debugger and an exit see the frames they would in Go.

## Exits during calls

An exit -- an operation no handler finishes, a miss its Go handler
takes -- leaves the records as they are: the exit stub makes the top
frame's Go state where it is not made (`nativeTop`), Go makes the frames
below it from their records as it needs them, and the code goes on at
the pc the Go handler gives. Where a frame ends in Go -- its return, or
a throw -- Go pops its record and goes on at its continuation as a
native return does, so the continuation does not know whether Go or
native code returned to it. Native code calls native code without
recursing on the Go stack: the native loop (`nativeDrive`) enters the
code once and again after each exit Go finishes, however deep the
records are.

## Calls baseline code makes

`call_w`, `call_method_w`, their tail calls and `new_w` in baseline
code are made by the owned handlers (`native_owned_<arch>.s`, built with
the JIT alone): the interpreter's call handlers but for three things.
The record's continuation is the caller's baseline code past the call,
which the code puts in the context (`nativeCtx.blRet`); the callee is
entered at its entry word (below); and a call answered with no frame --
a leaf, a built-in -- goes on at the code past the call (`blNext`). The
return, `ret`'s handler as every return, jumps to the continuation,
which makes the caller's state the top frame's again, stores the value
and takes the baseline table back. A call between two functions with
baseline code so meets no dispatch table and no pc map either way, as a
call between two of V8's Sparkplug frames meets no interpreter. Where
the code records feedback it counts the call at its site itself, at an
address fixed at the compile; the plain handlers are byte for byte what
they were.

## The entry word

A template's entry word (`closureCode.jitBLEntry`) is the address its
calls enter: its baseline code's start where it has some, 0 where not,
and then the call goes through the dispatch table as an interpreted
call does. The owned handlers jump to it; Go enters a frame it starts at
its first instruction -- a callback a built-in calls, a frame Go makes
-- at the entry word too (`nativeEntryOf`, the context's `enterAt`),
the pinned registers loaded as the handlers' entry loads them. The
events that change a function's code change the word: the baseline
compile's install sets it, the flush and a template's code let go of
clear it. Nothing is asked at the call, as V8's Call builtin jumps to
the code its function's entry names.

## Code a record returns into

A record's continuation may be an address in a template's baseline code
while a callee runs. The JIT's flush, the cache's victims when it makes
room and the memory limit's settle keep code a live record returns into
(`blOnStack`): Go scans the value stack's number words up to its high
water for addresses in the code's range, and keeps what one falls in.

## The optimizing tier's driver

Go drives a frame in optimized code a stretch at a time: one stretch of
native code and how it left (`jitDriveStep`, over the run's state in a
`jitDrive`: the frame, its code, its window, where it goes on, how its
stretches are judged, the code held), then the next, until the frame
ends. A run's state lives in that value, not in a loop's Go locals, so
that the native loop can drive a level the interpreter's handlers
entered as Go drives one it entered itself.

## Throws

Every continuation a record names has a second address 16 bytes before
it (`throwPrefix`: the interpreter's `contB`, `contA` and `contSuper`,
and each owned call's continuation in baseline code): a jump to the
continuation's handler search, through the exit stub. A callee that ends
with a throw ends in Go (`nativeEnd`), which pops its frame as for a
return and makes the caller the top frame. Where the caller's handler
table -- its register code's, the same in every tier -- has a handler at
the call (`regCatches`), Go leaves the error pending on the caller's
state at the call (`regState.pend`), sets the context's miss and enters
the code at the record's continuation less 16 (`nativeThrow`); the exit
stub there runs the call's miss function (`nativeCallMiss`), which
throws what is pending, and the code goes on at the handler, in the
caller's tier. Where it has none, Go ends the caller with the throw
itself and goes on to its record in turn, as V8's unwinder drops a frame
whose handler table has no entry for its pc: a throw caught n frames up
enters the code once. The normal return tests no flag: an exceptional
completion is the other return address. A continuation of another tier
has its own search at its second address, which Go reaches the same
way, not knowing the caller's tier.

## The bridge

A call the interpreter's handlers make of a function whose calls go to
the optimizing tier (`jitEnters`) enters its optimized code with no call
of Go where nothing of Go's per-call policy applies, as V8's
interpreter's Call builtin jumps to a function's optimized code. The
handler asks the feedback dispatcher's check (`bridgeCheck`, through
the context's word `bridge`; a context made with the JIT off has
`bridgeNo` there, an answer of no):

- the code's link for the bridge set (`jitRegEntry.in`, given by
  `jitBridgeLink` at a call Go makes, for a function whose code has a
  call entry and needs nothing of Go at its entry: no call in tail
  position that gives its frame away, no suspension, no derived
  constructor's this, no arguments handed on or kept, no captured
  registers, not typed code);
- the code valid, cached, not parked, not a loop's alone, not judged
  slow, not due to be compiled again, not Go's alone; the JIT on;
- a context free for the level and its inlined frames, within the VM's
  frame limit (counted when not, `JITBridgeCounts`, the call then Go's);
- the contexts' shared stack and scope the callee's.

Each of those is a flag or a word the event that changes it sets -- an
install, an invalidation, a flush, a park, a slow judgment and its
retry -- not a question Go answers at the call. Then the handler makes
the callee's frame as for any call, its record returning to the
caller's continuation, and `bridgeIn` enters the code's call entry
(`jitRegEntry.inEntry`) in the next context (`ssaCtxs[ctxTop]`), as a
native caller of the optimizing tier enters it, its return an adapter
that lets the level go and pops the record as `ret` does. A call the
check refuses is Go's (`nativeJITCall`), which applies every policy.

Where the code leaves for Go -- an exit, which returns to the native
loop with `retDone` 3, or a call of Go (`jitHostCall`, `jitGoDirect`,
the stubs) -- Go first takes the level over as a run of its own
(`jitBridgeTake`: the callee's frame made from its record, the level's
run and stretch, a call of Go its native callees made still pending)
and drives it with the optimizing tier's driver to its end; the frame
then ends as the handlers' frames end in Go, a throw meeting the
caller's second address. Finished background compiles are installed at
the budget's checks, not at calls.

## Judging code the bridge enters

Go judges whether a function's native code pays at its entries: each
stretch -- an entry, a call of Go -- costs about what a round trip
through Go does, and code whose work does not make up for it is not
entered again until it is retried (`jitRegStretchWork`, `entrySlow`).
The bridge's entries cost no round trip, and are judged by a sample:

- a window of judgment begun afresh -- the function's first, a
  compile's, a retry's -- is Go's, so that its judgment is what it was
  without the bridge (`jitEntry.bridgeAt`: the bridge is given only once
  Go has judged the window);
- after it, the check counts the code's `bridgeLeft` down and leaves one
  call past each `jitBridgeSample` (128) to Go, whose entry Go judges as
  any of its own; a sample costs a 129th of a round trip a call;
- the work a bridged level did -- its back edges, at its code's loops'
  mean length -- counts toward its function's next compile
  (`jitEntry.bridgeWork`, in `jitRegSpent`), as a stretch's work does,
  so that the code is compiled again when it would have been.
