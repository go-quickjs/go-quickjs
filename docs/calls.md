# Calls

How a JavaScript call runs in native code, between the register
interpreter's native handlers, the baseline tier's code and the
optimizing tier's: the frame record every call writes in the value
stack, the handlers that make calls, how Go makes the frames it needs
from the records, the calls baseline code makes, the entry word, a
throw's way to its caller, the bridge by which the interpreter
enters optimized code, the handlers' calls optimized code makes, and the
native Call by which a builtin of optimized code's calls script. docs/register-interpreter.md describes the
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
- [Optimized code's calls by the handlers](#optimized-codes-calls-by-the-handlers)
- [The native Call](#the-native-call)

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

A callee whose calls go to the optimizing tier the owned handlers enter
by the bridge (below) for every kind of call they make of it: a call, a
method's, a call through Function.prototype.call -- the callee one
register on, its this the call's first operand, coerced as the site's
cache says (`through`) -- and a construction of a base constructor with
no fields to initialize, its object made first as the interpreter's
construction makes it (`nativeNew`), the frame a construction's, whose
result the bridge's return makes: what is not an object returned gives
the object (`bridgeAdapter`), as V8's `JSConstructStubGeneric` enters
whatever code a constructor has. A derived class's constructor, or one
that reads `new.target`, is Go's, as before: the bridge's link is given
to neither (`jitBridgeLink`), nor to a callee that keeps its arguments.
The plain handlers, which the interpreter's calls are made by, are as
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
entered as Go drives one it entered itself. The native loop drives a
level the bridge entered one stretch to each of its turns (below), the
stretch split into its beginning (`jitRegStretchBegin`,
`jitDriveStepBegin`), the code's entry, and its end (`jitRegStretchEnd`,
`jitDriveRest`). A run Go enters itself -- a call of Go's, a built-in's
callback, a call the bridge does not take -- is driven the same way
where the handlers run natively with the feedback dispatcher
(`jitRegRunLoop`): the frame is the base frame of a run of the
handlers' own, its stretches entered by the loop and its exits the
loop's, and where its code leaves it for good the handlers go on with it
in place, in the same run. A run Go enters is driven so only where its
code makes a call a native loop serves: a native call, whose callees'
calls of Go may be the handlers', a call of a function or a method
`jitIn` may make, or a comparison the native routine may make
(`jitRegEntry`'s `loopCalls`, `jitNeedsLoop`, from the code's calls).
Code that makes none Go enters with no native loop (`jitRegRunGo`),
whose setup -- the handlers' state, a native context, the loop's entry
and exit of the level -- it would pay for nothing: a map's callback,
each call a run in a loop of its own, had run 16% slower. The Go table
and typed code keep a loop of Go's (`jitRegGoOnAt`).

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
that lets the level go and pops the record as `ret` does.

A call the check refuses runs in place where Go would not enter the
code either (`inPlaceCheck`): the frame made as for any call, and its
first instruction dispatched by the caller's table, where the check's
answer (the context's `inPlace`) has `bridgeIn` dispatch it rather than
enter the code. So run are

- a leaf whose code the cache holds and has not parked, which Go answers
  without the code (`rhCallW`), its code Go's or its native callers'
  alone (`jitRegEntry.callee`);
- code judged slow at its entries (`entrySlow`), not due to be compiled
  again, whose retry is not due: the call counted toward the retry as
  Go counts the calls it declines (`jitRegRetrySlow`'s `slowCalls`),
  once its frame is made, so that a call the frame's making leaves to Go
  is counted once, by Go; the retry's call is Go's. Code for native
  callers alone, which Go declines uncounted, runs uncounted.

The native Call (below) takes the same answer of code judged slow. Any other call the check
refuses is Go's (`nativeJITCall`), which applies every policy. In
Typescript's first run the handlers' calls of Go of a callee went from
248,246 to 10,727: 147,814 calls of leaves and 81,706 of code judged slow
run in place.

Where the code leaves for Go -- an exit, which returns to the native
loop with `retDone` 3, or a call of Go (`jitHostCall`, `jitGoDirect`,
the stubs) -- Go first takes the level over as a run of its own
(`jitBridgeTake`: the callee's frame made from its record, the level's
run and stretch, a call of Go its native callees made still pending).
The native loop then drives the level as a frame of its own, a stretch
at each of its turns: where the code leaves, the loop ends its stretch
and handles how it left (`nativeJITExit`), begins the next and enters it
as it enters the handlers' code, through
`nativeEnter` and the context's `enterAt`, which `jitLevelEnter` jumps
from to the code -- its entry, its resume routine where a native callee
Go finished returns -- with the level's context, so that its next exit
comes back to the loop as the level's (`retDone` 3, the stretch in
`regBridge`, carrying the run's state, its drive, which is the level's:
the exit's own where the level ends at its first exit). Where the
code leaves the frame for good, the handlers go on with it in place,
from the register pc it left at; where it ends, it ends as the
handlers' frames end in Go, a throw meeting the caller's second address.
No loop of Go's runs the level to its end. Finished background compiles
are installed at the budget's checks, not at calls.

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

## Optimized code's calls by the handlers

The bridge's other way: optimized code's call of a function that has no
optimized code -- one the interpreter's handlers run, or its baseline
code -- is made by the handlers with no call of Go, as V8's optimized
code calls a function's interpreted or baseline code through the Call
builtin. Such a call is a call of Go in the code: a site the feedback
gave no optimized callee (`ssa.GoCall`, through `GoFast`), or a native
call whose link has no entry (its call of Go, through the routine that
saves every register). mir sends either, while the level's context
names a native context (`abi.Context`'s `Region`), to the feedback
block's `jitIn` (`abi.Encoding`'s `JITIn` and `JITInFast`), one compare
of the context's word at each; with no region it goes to Go as before.

`jitIn` takes the call where a call handler would make it the same way:

- a call of a function, plain or a method's, of the level's own code
  (not one it inlined), whose operands the context holds;
- a closure's function, not bound and with nothing of what only some
  functions have, of this realm, which the JIT does not take
  (`jitEnters`), with no typed code;
- register code a call handler enters as it is (`regCode`'s `jitIn`):
  no class constructor, no arguments kept, no `new.target`, no
  suspension, no direct eval, not a leaf (a body a call may answer
  without a frame, whose runs count nothing toward its compile: a native
  caller's call of Go compiles it at once, and calls it natively from
  then on). A plain call of a function that coerces
  its `this` gives it the global object, and a method's call of one
  must have an object receiver, as the call handlers' caches give them
  (`regCallThis`, `regCallObjThis`);
- no frame of the handlers' above the level's, room for the callee's
  registers, a Go frame within the limit and its block, no interrupt
  due.

It then makes the level's frame the native context's top frame again
from its base state, writes the callee's window past the stack's top
from the call's operands (each pointer word through the barrier while
the collector marks), makes the callee's frame as a call handler's
`enter` makes it -- its record's continuation `jitBack` -- marks the
level (`abi.ExitNative`) and runs the callee in its tier: its baseline
code, entered at its entry word (`closureCode`'s `jitBLEntry`) with the
baseline table the context's, as the owned variant's calls enter it, or
the feedback dispatcher's handlers where its template has none
(nativegen's `jitEnter`). The table is set at each call: left as a
return's dispatch made it (`blCaller`), it had been the calling level's
template's tier, whatever the callee's. Baseline code's returns are the
feedback dispatcher's handlers, and count the callee's runs toward its
compile alike (`TestBaselineReturnsCountRuns`). Anything
it refuses goes to Go as the call of Go it was, with nothing written
that Go reads. `jitBack`, where the callee's return comes, gives the
level its stack top and the runtime its budget back, writes the
result to the call's keep cell, clears the mark and goes on where the
call of Go goes on (`GoResume`, which `jitInFast` sets for a `GoFast`
call): the code after the call cannot tell the handlers' return from
Go's.

**The native context.** A level gets one at its first call of Go of a
function `jitIn` could make (`jitInAttach`, in `jitRegGoCallMade`): a
state of its frame, as `nativeRun` makes one, its base frame the level's.
That call is Go's; the next go by `jitIn`. A level that never calls such a
function gets none. The level may be a run's Go entered, or a native
callee's level of one: a call of Go from a native callee's code makes the
level's frame for the call at its depth past the run's frame, the depths
of the levels between kept for their frames (`jitRegGoCallNested`,
`jitLazyLevels`), and the native context's base frame is that frame.
The native context records what the level had then -- its context's
`Code` and `Locals`, the runtime's frame depth native code runs it at and
the run calls of Go are of (`jitState`'s `regRunAt`) -- which `jitIn`
checks the calling level still has: a context names its native context
past the level's end, for whatever level a later call runs in it, and a
level that has another goes back to Go, which gives it its own.

A context keeps its native context for the next level in it, of any
code. As a stretch ends, Go marks the native contexts of its levels
stale (`jitInStaleFrom`: no run's, what they held of the levels done let
go of). One already stale, bound to no level since an earlier stretch's
end, is passed over: it holds nothing to let go of, and only Go's attach
or the native rebind makes it any run's again. Reset at every stretch's
end with the rest, the kept contexts of earlier, deeper runs cost
Typescript 8% of its time. Go takes a native context back only where its
context goes (the contexts
shrunk), where a level it may not rebind runs in it, or where a call in
tail position gives the run's frame to another function's code
(`jitInDetach`). Where `jitIn` finds a level of other code than its
native context was given for, or of that code at another window, frame
depth or run, it rebinds the native context natively (`jitRebind`, laid
at the feedback block's end), as Go's `jitInAttach` would have, and makes
the call: so a level's first call in each run is no call of Go, whatever
level ran in the context before it. The level's frame is at the
runtime's frame depth past one for each level from the run's root
context on, and past one more for a level a built-in's loop calls -- a
forEach's callback, below which Go puts the built-in's frame
(`jitInLoopBelow`: the context below it its caller's and in such a loop,
its `Loop`) -- (`jitInLevelDepth`, the one statement of it, which Go's
attach and the frames Go makes for the level are checked against; native
code computes it from the runtime's frame depth, the context's `Level`,
`regRunAt` and the context below's `Live` and `Loop`), and the
base state's window, frame slot, closure and register code are written
anew, each pointer through the barrier, and the context's Code: the
handlers' state for the callee is made from them at each call
(`jitSetUp`). It rebinds only where the run's frame is the
runtime's top frame -- native code runs the run and its native callees'
levels, no frame of the handlers' past them -- and refuses, the call then
Go's, where Go's attach would refuse or check what it cannot: a level
below the run's root; the run's own level where it is a native callee's,
its frame given away by a call in tail position, or the run not its own;
a native callee's level where a generator's resumption may be among the
levels below it, or whose context names no closure; a level of typed
code, or of a function with calls in tail position, as Go's attach
refuses them; a slot past the frames' block at hand. Go attached each
level of other code before: in Typescript's run, 39,161 calls of Go of
62,523 attaches and misses (`TestJITInRebindsOtherCode` holds the
native context to what Go's attach writes, at every call of Go from a
level whose context is current). Levels the bridge entered from the handlers'
frames, and their native callees, are given native contexts by Go, which
takes the bridge's level over first (`jitBridgeTake`): the one-loop
driver (docs/jit-design.md, stage 6's "One loop") removes that.

`jitIn` makes the callee's frame past the level's: it raises the
runtime's frame depth to the level's frame's (`nativeCtx`'s `jitDepth`),
the next free context to the one past the level's, which a bridge in the
callee's frames takes, and records the level as the one in a region
(`jitState`'s `jitInL`, an integer word, the context's address), each as it
found it kept in the native context, which `jitBack`, a refusal and Go's
end of the region put back.

A level is refused, its call Go's, counted by why (`JITInRefusals`,
`-jitreport`), where it is:

- `nested`: a call of Go that is no native callee's level nor a run's --
  none the suites make;
- `generators`: a native callee's level among whose levels below it is a
  generator's resumption, whose frames a call of Go makes at once
  (`jitRegGoCallLevels`);
- `bridged`: a level the bridge entered that runs natively, which Go has
  not taken over (`jitBridgeTake`), whose exits the handlers' loop takes;
- `given`: a frame given to another function's code by a call in tail
  position, whose base state is the code given away from's;
- `typed`: typed code's level, whose calls the typed table makes;
- `tail`: a function with calls in tail position, which may give its
  frame to another function's code natively, under the base state;
- `not top`: a frame that is not the runtime's top frame: a script's or a
  module's body, past whose frame Go's own frames lie.

**Tier-up.** A callee's runs count toward its compile wherever they
are called from: its returns count them down (the feedback dispatcher's
`ret`) and, once they are spent, mark the function (`jitEnters`), whose
next call -- `jitIn` makes none of a marked callee -- is Go's, which
compiles it or arms the count again (`jitRegCallTier`), as for an
interpreted caller's call. Go learns at that call what it learns of a
call native code makes of a function with no code, as at every such
call before `jitIn`: the site's callee for the caller's next compile, and
whether to compile the callee for its native callers now
(`jitRegNativeCallee`). Those compile a callee once it has warmed up, or
at once where the caller's site calls it often (`jitRegCalledOften`): how
often the site calls for each of the caller's runs (`jitCallFrequency`,
the inliner's frequency too), from the calls at the site and the runs the
feedback dispatcher counts while the caller runs without native code
(`jitRegCounts`), against `jitInliningFrequency`. That is V8's call
frequency (`FeedbackNexus::ComputeCallFrequency`, the site's call count
over its function's invocations); where ours differs: the runs are
counted at returns, not entries, the counts begin at the first call's
caches, not with a feedback vector, and the frequency is known only once
`jitCountsEnough` runs are counted, a minimum V8 has none of (it answers
0 for no invocations). Being per run, once known it is decided for good.
Until it is known -- fewer of the caller's runs counted, none counted (the
Go table's runs, native code's, a site that is no call of a function), or
the callee's budget not begun -- the answer is the ratio of all the
callee's runs to all the caller's, the inliner's fallback order without
counts too, and the callee's calls stay Go's and ask again, up to
`jitCountsEnough` times (`jitEntry`'s `oftenAsks`; `-jitreport`'s "asked
again: caller's frequency not known yet"). A callee whose code the cache
let go of is learned anew by its native callers (`jitRegLetGoOf` clears
`jitInKnown`). Before a
function warms up its count ends at each run, so that its calls are Go's
until then whoever makes them.

`jitIn` takes a callee only once Go has learned it as its native callers'
callee (`closureCode`'s `jitInKnown`): a site learns its callees from the
calls of Go it makes of them -- settling together the functions it meets
in its first calls, then each as a known callee (`jitRegCallSeen`,
`jitRegKnownCallee`), as an interpreter's call feedback does before V8
optimizes -- and `jitRegNativeCalleeN` marks the callee once it has decided
what it compiles it on: its budget, a fresh
budget after an invalidation, or nothing, for a function the JIT refuses.
Taken by `jitIn` from its first call, a callee's sites never settled and
it was never known: Octane's Game Boy's dispatcher of its CB-prefixed
opcodes was compiled on its own budget at 399 runs rather than for its
native caller at 137, and the opcodes' functions, leaves compiled at a
native caller's first call of Go, never.

**Where the callee's frames leave native code.** An exit in them
returns, as every exit does, to the Go loop that entered native code: a
stretch's (`jitRegStretch`), which finds the level in a region
(`jitInL`), one of its own or past it, marked, and runs the frames by the
native loop (`jitInRegion`, `nativeDrive`) until the frame `jitIn` made
ends. The level is of the run it was given its native context in, not
necessarily the stretch's: a level the bridge entered from frames the
handlers run for a level of the stretch, which Go took over, runs on in
the stretch's native code, and its native callees with it. For a native
callee's level Go makes first what its call of Go made of the levels
below it -- their depths, the level's frame (`jitRegNestedBegin`, which
`jitRegGoCallNested` shares) -- and ends them after (`jitRegNestedEnd`). Go gives that frame's record `jitOut` for a
continuation first, so that its native return comes back to Go
(`retDone` 4), and a frame Go ends at it stops there
(`nativeJITInEnd`), its value or its throw the call's. The level then
goes on as after Go's call of the callee (jit's `goCall`): its result
in the call's keep cell, a throw its frame's handler's where the code
catches it at the call (`jitRegCaught`) or the call's to finish at the
exit its refusal goes to (`regPending`), and the level's code entered
again where the call of Go goes on (`SSACode.GoOn`). A throw never
enters the level at its record's second address: Go meets every throw
of the frame `jitIn` made.

**The frames below the callee's, where Go reads them.** Not every entry
of Go from the callee's frames is an exit: the handlers call Go of their
own -- a slow path's, a getter's, a host function's -- which runs with
no region, and a stack trace, `Function.caller` or the memory meter read
the frames below the callee's there. A run's own level has its frame,
Go's; a native callee's level has none, nor have the levels between it
and its run's, whose room holds what earlier frames left. So `jitIn`, for
a native callee's level, raises the depth below which Go makes frames
when it reads one (the Runtime's `jitLazyTop`, `frameAt`, as a call of Go
from a native callee puts its levels' frames off) past the level's
frame, keeping what it found, which `jitBack`, a refusal and the region's
end put back. A read below it makes them (`jitInMakeFrames`): for each
level in a region, from `jitInL` through each native context's
`jitPrevL`, that is a native callee's, what a call of Go from it makes
(`jitRegNestedBegin`), at the depths `jitIn` made the callee's frame
past, left made. Every reader of a frame below the top goes through
`frameAt`; the code that indexes the frames itself pushes the top frame
or reads the top frame or the one past it, which is never among them.
The levels' code stays open meanwhile: their contexts name it, which
keeps the cache from dropping it (`regInUse`), and no code is closed
while a level is in a region (`closeSSA`, `jitCloseRetired`).

**What a call of Go did besides the call.** Go's call of a function from
a level (`jitRegGoCallMade`, `jitRegGoCallNested`, `jitRegGoCallInlined`)
did bookkeeping beside it, which a call `jitIn` makes does not:

- Learning the site's target (`jitRegCallSeen`, the site's "made" mark,
  a generic site's link): kept by leaving to Go the first call of each
  function at each place the code makes the call (`abi.GoCallState`'s
  `JITInSeen`, `jitInLearn`; "left: learning"), as many as a site learns
  targets, then any. A call of Go of a function whose code native callers
  no longer call, or of one with no code yet, still learns at each call,
  since a site of a script function never settles; a target it has
  learned is answered without the site's cache or the callable checks
  (`jitRegCallKnownTarget`): only its known callee's answer and its link.
- Deciding whether to compile the callee for its native callers
  (`jitRegNativeCalleeN`): asked again while the caller's frequency is not
  known (above).
- Compiling the level's code again when due (`jitRegCompileDueNow`): its
  exits check it as before; a reopt for an inlined callee that leaves at
  every call is due at once (`jitRegInlineDue`), not after the learned
  budget, which only settles new feedback.

What stays with calls of Go, deliberately: the judgments of what calls of
Go cost (`ssaStats`' calls of Go as stretches, `jitRegCalleeProfitOf`,
`jitRegRunGoProfit`, `regGoMark`'s callee work), which a call by the
handlers, no call of Go, does not cost; and reporting (`noteRegGoCall`).
What `jitIn` does itself: an interrupt due leaves the call to Go, the
back-edge budget goes with the call (`nativeCtx`'s `budget`), the stack's
room and the frame limit are checked at the raised depth, and the cache's
aging counts native callers' calls through links (`regUses`); it takes no
context, so the contexts' growth at a call of Go has nothing to grow for.

`JITInCounts` counts the calls `jitIn` made, those a level with a
native context left to Go, the native contexts given and the times Go
ran the callees' frames; `-jitreport` prints them, and the calls left to
Go by why (`jitInWhyLeft`: the native context busy with another call's
frames, too many operands, a primitive receiver of a function that
coerces its this, the frame limit, an interrupt due, the frames' block,
the stack's room).

## The native Call

A builtin that optimized code runs -- a routine of the feedback block's,
entered from a level of the optimizing tier's code, as V8's builtins are
entered from its optimized code -- calls a function of the script's the
way V8's builtins call through the `Call` builtin: on the same stack, into
whatever code the function has (`jitCall`, nativegen's
`amd64_jitcall.go` and `arm64_jitcall.go`). It is the first part of the
one loop (docs/jit-design.md, stage 6's "One loop"): a call of script
from native code made a frame push on the native frame stack, not Go's
entry of a function.

- **The frame.** As jitIn makes a call's: in the level's native context
  (the `Region` jitIn uses, given the level by Go, rebound natively to a
  later run of its code), the level the top frame again from its base
  state, the callee's window at the stack's top past its record, its this
  the builtin's operand, each pointer word through the barrier while the
  collector marks, and its frame made by a copy of the call handlers'
  `enter`, its record returning to `jitBack`. `jitBack` writes the answer
  to the builtin's call's keep cell and goes on where the builtin said
  (the context's `GoResume`): past its call, in the builtin.
- **The callee, whatever its code.** Its register code, run by the
  handlers. Where its calls go to the JIT (`jitEnters`): its optimized
  code, entered by the bridge from the frame the Call made where the
  bridge may (`bridgeCheck`, with its sample of one call in 129 left to
  Go); else, where Go would decline the code to the interpreter -- judged
  slow, not due to be compiled again, its retry not due -- its register
  code run by the handlers in place, the call counted toward the retry as
  Go counts the calls it declines (`jitRegRetrySlow`'s `slowCalls`), code
  for native callers alone uncounted (the bridge's `inPlaceCheck`); else
  the builtin leaves the call to Go. A leaf whose answer the handlers read
  from its code, a constant, is answered by the builtin with no frame.
  A callee may be a leaf (`regCode`'s `callIn`, jitIn's `jitIn` without
  its refusal of leaves): what jitIn refuses for a call site's sake -- a
  leaf, a callee the JIT takes, one Go has not learned as the site's --
  it refuses so that the site's code is compiled again for its callee,
  and a builtin has no site to compile again.
- **Where its frames leave for Go.** Go runs them by `nativeDrive`
  (`jitInRegion`), and, the callee done, goes on with the builtin's work
  from where it stood, which the builtin says in a word of the native
  context (`jitCallSpec`'s stage): a comparison's, its operand whose
  `valueOf` was called (`jitInCompared`). A throw from the callee's frames
  always ends in Go there, as jitIn's do.

**The comparison's builtin.** A branch's comparison that may run script
(`abi.GoCallCompare`; internal/jit/README.md, "Calls of Go") is
made by the feedback block's `jitCompare` where the level has a native
context, as V8's optimized code calls its `LessThan` or `Equal` builtin,
whose `ToPrimitive` calls `valueOf` through `Call`: an object operand's
`valueOf` found by the comparison's caches (`jitCmpCache`, kept in its
description's `LeafForm`: for each operand's position, where an object of
a shape finds `Symbol.toPrimitive` -- nowhere, a chain's cell -- and where
it finds `valueOf`, as a site's cache answers a read), called by the
native Call; a number its answer, the operand's; two numbers compared,
the boolean to the call's keep cell. What it does not make it leaves to
Go (`jitCompareRestGo`) with what it did: the operands it made numbers,
and, past a `valueOf` that answered anything else, that answer, which Go
goes on from in place of that operand's conversion (`jitCmpApply`) --
`valueOf` is never called twice. Go fills the caches and gives the level
its native context at the comparisons it makes (`jitCmpLearn`).
`JITCompareCounts` counts the comparisons the builtin made and its calls.
