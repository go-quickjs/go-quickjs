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
- [What a returned call leaves](#what-a-returned-call-leaves)
- [The stack's room](#the-stacks-room)
- [The plain call handlers](#the-plain-call-handlers)
- [Go's frames from the records](#gos-frames-from-the-records)
- [What `f.arguments` reads](#what-farguments-reads)
- [Exits during calls](#exits-during-calls)
- [Calls baseline code makes](#calls-baseline-code-makes)
- [The entry word](#the-entry-word)
- [Code a record returns into](#code-a-record-returns-into)
- [The optimizing tier's driver](#the-optimizing-tiers-driver)
- [The lazy exit](#the-lazy-exit)
- [Throws](#throws)
- [The bridge](#the-bridge)
- [Judging code the bridge enters](#judging-code-the-bridge-enters)
- [Optimized code's calls by the handlers](#optimized-codes-calls-by-the-handlers)
- [The native Call](#the-native-call)

## The frame record

Every call a native handler, the Go table or Go itself makes writes a
frame record in the value stack, in the four registers register code
reserves below every call window (`bytecode.RFrameRecRegs`, regcomp's
`gen.window`), a word each: the continuation the return goes to, a code
address; the caller's closure; the address of the caller's call
instruction; and the caller's window. As V8's frames hold the return
address and the caller's frame pointer in the machine stack, the record
is part of the stack the frames are in, not a structure of the
interpreter's. An optimized level's record is written by the level's own
call entry, below its window, as V8's prologue writes its frame's
linkage, in the handlers' shape: the continuation (window - 32), the
call (window - 16), for an optimized caller its operands' first, its
call being the state its continuation names, and the caller's window
(window - 8). The caller's closure (window - 24) it leaves as it was.
The value stack lies outside Go's heap and is a root of the engine's, so
a record is written with plain stores, with no barrier. It lies in its
caller's frame's last four slots, past every value of it
(internal/jit/README.md, "The frame record"); a call whose callee Go runs
writes it in the routine that makes the callee's frame.
The record of a callee the handlers run for a level of optimized code
(nativegen's `jitIn`, `jitCall`, `linkIn`) has for its call the start of
the code of the frame it names, not the call's place: the call may be a
native callee's level's, in another function's code. Its pc is the call's
description's, which goes into the frame
(`TestNativeEntriesReadTheirCode`).
An optimized frame a native call entered has its window's parameters
alone, its operands, its registers' homes and its record past them
(internal/jit/README.md, "A frame a native call enters"), its native
callee's window past the record: the stack's top while it runs is that
frame's end, where a window Go makes for a call from it starts, the
callee's record in the frame's last four slots, which are its record's
and hold nothing live of its own. The callee's entry raises the stack's
high water past the frame it makes; a call that gives more arguments
than its callee has parameters, whose window may reach past that frame,
raises it past the window itself (mir's `windowHighWater`), as does a
call of Go whose operands the code writes to its callee's window rather
than to the context (`abi.GoOpWindow`) -- one of more operands than the
context holds, or a built-in's its site learned, which Go calls on the
window in place, its stack's top past the window while the built-in
runs (`jitRegBuiltinMade`; internal/jit/README.md, "Calls of Go") -- so
that the turn's end clears what the window held
(`TestJITCallWindowRaisesHighWater`, `TestJITBuiltinCallWindow`). So does
a call that finds, its window written, that its callee has no call entry
(mir's `windowLeft`), and a handler that goes back to optimized code
without the frame it wrote the arguments of (nativegen's `windowLeft`):
who writes past the stack's top and leaves without the callee's entry
raises the high water first (`TestJITWindowLeftIsCleared`). A closed
runtime's stack goes to the next one clear whole, what lies past the high
water looked at too (`ReleaseClosed`,
`TestClosedRuntimeLeavesNothing`). One whose script a panic or a
goroutine's exit unwound keeps its frames and its depth as they were left
until it is closed and the outermost call has ended, and its stack goes to
no other (`releaseLeft`, `TestUnwoundRuntimeGivesItsMemoryBack`).
A sweep of the stale slots while frames run -- at an interpreted back
edge's check or a native poll -- leaves the high water where it is: a
caller's registers past its callee's frame are written again once the
callee returns (`TestSweepLeavesTheHighWater`). A collection of the
engine's heap, which clears the stack past its top, lowers the high water
to the end of the furthest window a running frame has. Where a
recursion is bound by the stack's slots rather than the frame count, its
depth is what each tier's
frames' sizes give, an optimized frame's its own
(`TestJITSlotBoundRecursionDepth`).
Go finds an optimized caller's level from its callee's record: the
call marker the code lays just before the continuation (8 bytes of data
after the call's own jump: the code's id and the call's index; a call
that goes to `linkIn` where its callee has no code has the marker
linked, its description's address in the 8 bytes before it, which a call
in tail position of its callee reads -- `linkTail`, below), read
where the runtime's code range -- the address space its arena reserves
for its JIT budget, committed a chunk at a time -- says the address lies
in a chunk that holds code; the code by the marker's id, the call's
state by its index; and the caller's window and operands from the
record's words (internal/jit/README.md, "The frame record" and
"Allocation").
An optimized level's frame, from its window:

```
registers | scratch | operands ... | homes | spill slots | keep cells | calls' records | header | core [Depth|Closure] | record (4) | callee's window
```

The core, the two slots below the record's four, is where the handlers read
a level's closure without its code (internal/jit/README.md, "The
level's header and the frame's layout"), and its depth word
(`abi.LevelDepth`):

```
frame depth (bits 18-) | index of the level in its run (bits 2-17) | a generator among the levels (bit 1) | entered by Go or the bridge (bit 0)
```

A native call's callee's word is its caller's, the low bit clear, plus one
level and the frames the call makes -- its callee's, those of the frames
the call is made from inlined, a built-in loop's (`abi.CallDepthAdd`) -- or
the two of a generator's resumption, `next`'s and the generator's own
(`abi.GenFrames`), as the interpreter counts them: on
amd64 the AND and the one ADD they were, on arm64 an AND and two ADDs of
an immediate each, where the low bit had taken two shifts. Go's entry
writes the run's depth, level 0, the low bit set (`abi.DepthWord`); the
bridge's entry the frame past the runtime's, level 0. A call in tail
position keeps the frame's word. The native call that resumes a generator
-- a loop's step, a call of `next` -- sets bit 1 in the word it gives the
generator's level (`abi.DepthGens`: both low bits by an OR in the AND's
place, the low one cleared by the ADD, `abi.GenDepthAdd`), and every
callee's word has its caller's: so a level's own word says whether a
generator's resumption is among the levels of its run up to it, whose
frames are two and whose record lies elsewhere (`jitScanRecordAt`), and
what must ask -- Go at a call or an exit (vm's `jitRegGensIn`), the
handlers at a call of theirs (`jitLevel`) -- reads one word and walks no
level. A generator Go or the handlers resumed is its run's own level, not
among them. The bounds a call checks the depth
against are depths of words of no level (`abi.Bounds`' `DepthLimit`,
`DepthTail`), the bits below them never reaching the next frame:
a run's levels are fewer than the frames the VM allows (its
`maxGoRecursion`, 50,000, under 65,536). A call checks none where its
code's start has checked it already: the start checks the contexts its
inlined frames and every native call made in a loop take (`ssa`'s
`roomAtStart`, `ssa.Func`'s `FrameLevels`, `OpFrameRoom`), against the
same limit, and the level's word does not change while its code runs,
so a call whose depth past it is within them makes no check of its own
-- a loop's calls had each made one at every turn. Code that suspends,
whose resumptions enter it past its start, checks at each call. A call
whose start finds the levels past the VM's runs in the interpreter with
its whole function, where before only the call had been Go's. Go finds the level that left
native code among its run's by its index: its view, and its caller's
from its frame record, in the contexts past the run's that its index
says (`jitTopViews`), whatever the depth; the views of the levels below,
from the caller's record down, only where Go reads them -- an unwinding,
a stack trace's frames, a count of a code's levels
(`jitLevelViewsWhole`). While views stand, the run's context holds the run's
own level's window and operands' first again, and the place its call of Go
under way answers at, which counts from the operands' first (`GoKeep`), is
moved with them, there and back (`jitOperandsTo`): it is the calling level's
cell throughout. What makes a view for a call of Go ends it before the call
does (`jitViewBack`); one what the call ran left ends as the call returns,
the call's status and answers the run's context's (`jitViewBackRun`;
`TestJITAnswerUnderAView`). Go names a run's context by its slot wherever it
keeps it across a run past it (a view's `ViewOf` is its run's index plus
one), never by a pointer it reads there, so that one context may hold every
run's words, an outer run's in Go's copy while another runs. The package's
tests hold the rule: at each run Go begins past others, the contexts of
those under way are moved aside, each slot given a copy and
the context poisoned, and checked unwritten as the run ends
(`jitMoveRuns`). The chain of the levels whose callees `jitIn` runs,
which names them by their contexts, is not moved. The frame's end is the stack's
top while the level runs on top -- its entries put it there, and Go puts
it back there wherever it has the code go on, a call of Go's return
among them (`jitLevelTop`) -- and its native callee's window while one
runs.
An optimized level's closure is its frame's header's; Go reads a record's
closure and call words only where the handlers wrote it. Every return
is one return, the handlers' and optimized code's alike: the record
popped -- the continuation and the caller's window read from it, the
window into optimized code's window register (RSI on amd64, X1 on
arm64), the window that ended in R8 (X4) -- and the value in one
register (RAX on amd64, X15 on arm64), on at the
continuation, whichever tier's it is. A continuation that needs the
record's call reads it itself, below the window that ended: an optimized
one needs none of it. A generator's level a step resumed, whose
registers are the generator's own values, has its record below the room
past the step's frame (mir's genFrame), where its return reads it, the
room's start in R8 (X4). No optimized record is yet in the chain the
handlers walk (their depth counts none of them) until the
handlers enter optimized code by an entry of its own; a level's depth
comes with that entry:

- **One chain.** A frame's record lies at its window less 32 bytes, so
  the records are one chain through the value stack down to the base
  frame, whose state its `regState` holds. Nothing pins a record pointer
  and no second stack is checked: the record has no capacity of its
  own, a call limited by the runtime's frame count and the stack's room.
- **One record for every tier.** The continuation says where the return
  goes: the interpreter's continuation (`contB`, `contA`, `contSuper`)
  for an interpreted caller, the code past the call site for a baseline
  caller, the code past the call for an optimized caller. A return pops
  the record -- the caller's window and call -- and jumps to the
  continuation with the value in its register; the handlers'
  continuations keep it in the scratch, take the caller's window and read
  the call (`contIn`), make the caller's state again from the closure the record holds (its code by the
  context's `rcOff`, a typed entry's typed code), store the value in the
  call's register and go on; optimized code's takes it from the
  register. There is no check of the caller's tier at the return.
- **The stack top given back** is the caller's window past its
  registers, which is at least every live register of a frame below:
  register code takes a call's window above every register live across
  the call, and nothing between the window's set-up and the call writes
  the record's four registers.
- **No reference in a record.** Its four words are addresses of code, of
  Go's memory and of the stack itself, none a reference into the engine's
  heap: a collection, which reads the value stack's words, takes them for
  the numbers their bits are. Nor does Go's collector read them: the
  closure a record names is the one the functions of its template share,
  kept by the template, which the caller's function, register 0 of its
  window, keeps in turn. So the closure says whose code the caller runs,
  and register 0 which function it is, with what it captured.

A window Go makes at the stack's top -- `apply`'s, `super()`'s,
`Reflect.construct`'s, a generator's step -- leaves the record's four
registers below it too, and the Go table's `rhCallW` writes the same
record, with no continuation.

For `Reflect.construct(F, args, newTarget)`, `nativeReflect` reads
`newTarget.prototype` before making the object. When the two functions
differ, the object starts at the constructor root the prototype's own
layout keeps, if it keeps one of this tree, and F keeps its own cached
root (`targetRoot`), so that new.targets by turns make no layout. The
object's room is what F's objects came to need, learned on F's own root
whatever the new.target, or what the prototype's root learned, if more
(`targetRoom`). While F's own root is still learning, a base
constructor's call is left to Go, which notes what the object came to
have. The built-in's Go path (`constructWithTarget`) makes the object the
same way.

A derived class's construction makes its object early too, before its
`super()`, but only where new.target is a class (`fixedPrototype`), `new D`'s
among them: its prototype property is neither writable nor configurable, so
that this cannot be told from making the object when `super()` reaches the
base or built-in constructor. For any other new.target -- a plain
function, a proxy, an accessor -- the constructor runs with no object: the
frame's this, and its binding's value, are Undefined until `super()`, whose
parent's construction reads the prototype, once, and makes the object. The
handlers do so where the prototype is a data property and the parent register
code: `nativeReflect` enters the constructor, and `nativeSuper` makes the
object (`targetThis`) before it enters a base parent, or enters a derived one
with none. Go does it for the rest (`constructUnmade`, `superConstruct`).

So it is where the class's parents end in a built-in (`extendsNative`),
`new D` for D a class that extends Map or Error among them: the built-in
makes an object of its own, and one made early would be let go of. The
`new` site's entry says so (`regCallCache`'s `unmade`), as the parents were when
it was written: whether the object is made early or not is the same to a
script, so an entry a changed parent has made stale is as right.

The object made early is the first `super()`'s. Any other makes one of its
own, by the parent's whole construction with new.target: a second one after
one that threw, or one an arrow calls while the parent runs. So
`superConstruct` takes the object out of the frame's binding, leaving
Undefined there, before the parent runs. A `super()` the handlers or compiled
code make leaves it there, to be taken where its throw is caught
(`regCatch`) -- but the handlers' in a constructor that makes closures, one
of which may call `super()` meanwhile: `nativeSuper` takes it. For a frame
whose binding has no object, `nativeSuper` makes one, as above. Compiled
code's `super()` hands its parent the frame's instance, so such a frame is
not entered or gone on with in compiled code before `super()` has bound its
this (`jitRegThisBound`).


## What a returned call leaves

A call that returns clears nothing: each slot would cost a store.
What it left stays until something is written over it, a sweep
comes, or the turn ends and clears it all (`endTurn`). A collection of the
engine's heap reads the value stack up to its top and the frames that run,
and clears the stack past it, so that no window of a returned call keeps an
object from it. A sweep runs once each time a collector has run, the
engine's or Go's, where an interpreted back edge's budget is
spent (`sweepStaleSlots`) or native code polls (`jitPollSweep`). So a
program that loops keeps what a returned call left for one collection more.
A turn that comes to neither, a recursion that never loops, keeps it to
the turn's end; nothing of it outlives the turn.

| What is left | How much | A sweep |
|---|---|---|
| The windows past the running frame's, their arguments, locals and temporaries | up to the deepest the turn has reached | clears them |
| The records of the frames that returned: closure, receiver, arguments, the captures they had open | one a depth reached | clears them, and what a running frame's record holds past its own open captures |
| The arguments kept apart (`argStack`) | up to the most kept at once | clears them |
| The states a native loop made for frames that left an instruction to Go (`nativeCtx`'s `states`): the frame's closure, with all it captured | one a depth and native loop | clears those past the loop's depth (`endedStatesLetGo`) |
| The contexts of native levels that ended: closure, receiver, result, records | one a depth of native calls | clears them at a native poll only |
| The call caches' last callees and the constructors `instanceof` remembers | one a site; a small table | clears them |

Two things a sweep leaves. A slot within a running frame that the frame's
code has not written, or has done with, stays until the frame ends or writes
it: the interpreter's sweep clears the running frame's own past what the
instruction has live, a native poll's nothing below the stack's top, and
neither the callers'. And each native context keeps its last callee's cache
entry (`jitE`) until its next call or the turn's end (`jitEntriesClean`).
`TestSweepLetsEndedStatesGo` and `TestJITPollSweepLetsGo` hold the rest.

## The stack's room

The value stack is reserved at its largest size and committed in pieces
(docs/engine-heap-design.md, "The value stack"): `Runtime.stack` is the
part committed, `stackMax` its limit. A call checks its window's end once,
against `Runtime.stackEnd`, whoever makes it: Go's entries, the native
handlers, and optimized code by its copy in the context (`StackEnd`).
`stackEnd` is the length of `Runtime.stack` less the most any optimized
code compiled takes past its window (`jitState.regRoom`), so a window that
fits leaves the callee's optimized code room as well.

A handler leaves a call whose window does not fit to Go, as it leaves one at
the frame limit. Go's check fails there too and asks for more
(`growStack`): at least twice the slots, so that a stack comes to
its limit in a few steps, each once. The stack's base stays where it is, so
no address into it changes, and `setStack` writes the new end into the
runtime and every context (`jitStackRoom`). Where the stack is at its limit
the call is made while its window fits in `Runtime.stack`, and past that
throws the RangeError; so it does where the system refuses the memory, and
a later call asks again. Code that has counted what it takes past its
window asks `stackRoom` instead. A list of arguments is measured against
`stackMax`, not what is committed. A runtime at rest goes back to its first
slots (`giveStack`).

Optimized code that finds no room for a call it makes natively, or for the
window of a built-in's it has Go make, has Go ask for more and makes the call
again from its start, without leaving (mir's `noRoom`; package jit's assembly
routine `stackRoom`, which keeps the code's registers in a frame of Go's own
stack, and `HostRoom`, the VM's `jitHostRoom`). The call has written nothing by
then and its operands were evaluated before it. It leaves only where there is no
more to be had. Left there, Go would go on at the level, in the context of the
level's own index, and make a context of 20 KB for each level below it
(`TestJITStackGrowsInPlace`). A call in tail position, which takes no more stack
than its frame has but for a larger window, still leaves.

An optimized frame can end far past the window Go asks room for, by up to
`regRoom` slots. Where it ends within `stackSlack` slots of `StackEnd`, a
call of Go finds no room for its own window past it, while Go finds enough:
so where native code leaves with such a frame all the same, Go asks for more
of the stack (`jitStackNear`), and the next call has it.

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

A return takes a plain call's frame first, the other kinds out of line, and
counts one frame down. The continuation (`callerState`) then has the caller's
closure and window from the record, and as the caller's Go frame the one
before the callee's, which the context still names. That holds because every
entry takes the runtime's next slot for its frame and counts it, whether Go
makes the frame then, later in that slot (`nativeMake`), or never. Two cases
look the frame up by the depth instead: the callee's frame was the first of
its block, and a generator's step, which ends with two frames. In the
package's tests every handler Go runs checks it (`checkTopFrame`).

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

A frame's kind (`regKind`) is a closure's frame's: what makes one writes it.
A built-in's frame, which has no closure, has none: the field, as its base
and pc, is then what the frame before it at its depth left, and a reader
asks for the closure first (`checkFrameKind` holds the package's tests to
it).

A frame keeps the first `with` object it is inside in the frame itself
(`frame.scope`), its scope chain a slice over it, so that a frame's
first `with` makes no slice; `with_push`, which alone sets a frame's
scopes, runs only in frames Go has made. A closure or a direct eval that
captures the chain moves the object to a slice of its own first
(`captureScopes`); a frame that suspends -- a generator's, an async
function's -- keeps a slice of its own from the first push, which the
suspension saves. A function object keeps the chain it was made in, and Go
gives it to each frame it makes for a call of it (`regRunFD`,
`regEnterScoped`), whose code the native handlers leave to Go for that. A
native frame has none: a function that looks a name up in the chain, has a
direct eval, or makes a function that does either, itself or through those
it makes (`bytecode.Function`'s `NeedsScopes`, which the compiler counts),
is never native code's -- not compiled, neither for its calls nor for a
loop or a resumption entered in the middle, and no call's target
(`internal/jit/README.md`, "Refusals"). In the verifier's build each
function object made is checked to have scopes exactly where its code says
it needs them (`checkScopes`).

## What `f.arguments` reads

Under `WithNodeQuirks` a sloppy function's `f.arguments` is its innermost
call's arguments, as many as the call passed (`legacyArguments`). A frame
keeps no list of them unless its code needs one (`regCode`'s `args`), and no
call pays for the count, so both are found when they are asked for.

- **How many** the caller's instruction says, the one before the caller's
  `pc` (`regLegacyCount`): a call's or a construction's own count; for a
  derived class's constructor that passes its arguments on, theirs; for a
  setter native code calls, one; for a getter, and for an operand's `valueOf`
  or `toString` an operator or a comparison converts by (`regConverts`),
  none. `Symbol.toPrimitive` is given a hint no instruction says, so under
  `WithNodeQuirks` native code leaves an operator that converts by it to Go
  (`jitCmpFindWay`). A call at any other instruction has its arguments
  kept: the verifier's build panics where one has not. A call Go makes for a
  built-in, or through `call`, `apply` or a bound function, has no such
  instruction and keeps every argument at its depth while it runs
  (`regDirectLegacy`, `regScopedLegacy`); the call handlers leave a sloppy
  function called so to Go (`legacyKept`).
  Native code calls it itself, and through `call` the instruction counts the
  receiver too: the call's state says so (`abi.CallState`'s `Through`), and the
  frame Go makes of the level is marked with it, by its kind
  (`regFrameThrough`), when it is made. For an apply that hands the caller's
  arguments on (`apply_args`) they are the caller's, which its frame has as
  they were passed (`regLegacyApplied`): native code makes such a call only
  where no assignment to a parameter would show in them. A built-in's callback
  with nothing kept is one of a loop native code makes, and has as many as the
  built-in passes (`jitLoopPasses`). Nothing is kept for any of these, and the
  call pays nothing.
- **Each value**: a parameter only the function's frame keeps is read from the
  window, as it is now. One a closure captures, and every one of a function
  whose parameter list is not simple or that has `arguments` or a direct
  eval, is as the call passed it (`legacyReadsNow`). So is an argument past
  the parameters. From the first captured parameter on (`regCode`'s `keep`)
  the window may be written before anything asks, so a call with more
  arguments than `keep` is Go's, which keeps the rest (`regKeepWindow`).
  A function no `f.arguments` reads so -- a strict one, an arrow, a method
  (`legacyCode`), or one whose frame has its arguments -- has the greatest
  `keep`, 65,535: only a call with more arguments than that is Go's for
  their count.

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
which makes the caller's state the top frame's again (the owned
variant's `blCont`, which keeps the value from its registers first),
stores the value and takes the baseline table back. A call between two functions with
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
construction makes it (`nativeNew`), the level a construction, whose
result the level's end makes: what is not an object returned gives the
object (`levelEnd`), as V8's `JSConstructStubGeneric` makes its result
after whatever code a constructor has returns. A derived class's constructor, a
callee that reads `new.target` and one that hands its arguments on
(`f.apply(x, arguments)`) are Go's: the bridge's link is given to none of
them (`jitBridgeLink`). One that keeps its arguments only to read them the
bridge enters, as it does any other.
The plain handlers' `new_w` enters such a constructor by the bridge too:
where the callee's calls go to the JIT (`closureCode.jitEnters`), a check
out of line asks the bridge (`bridgeCheck`) before the object is made, so
that a construction it refuses leaves for Go with nothing made, and the
call's `enter` hands one it takes to the bridge (`bridgeCallAs`), out of
line too; what the plain handlers run otherwise is as it was.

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

A frame Go starts or goes on with -- a callback's, a generator's or an
async function's resumption, a frame below one that ended in Go --
dispatches through its template's tier's table. The template keeps that
too, as how far the table lies past the one its kind of code starts from
(`jitBLOff`, 0 without baseline code; `jitBLTypedOff` for typed code, the
context's `tierAt` saying which of the two its frames read), so that
`nativeSetTop`, which every such entry passes, adds a word and asks
nothing. A frame gone on with past its first instruction enters baseline
code where the template's pc map says that instruction's code is
(`nativeEntryOf`), not by a dispatch that ends in the resume stub, which
reads the same map. V8-like: its `ResumeGeneratorTrampoline` jumps to the
code its function's entry names, which finds the place to go on at from
the generator's state. The words are written where the map is; the vm
tests check them against it before every Go handler they run
(`tierWordsHeld`), the ones native code calls without leaving included,
since a word left at 0 changes no answer and only keeps a template from
its baseline code.

A callback a built-in keeps across calls (`regCallback`) uses the same
return handlers as an ordinary call. Where the callback keeps its
arguments, each call copies them to the argument stack as `regEnterW`
does and gives them back after closing the frame's upvalues, even on a
throw. A mapped arguments object still aliases that call's parameters.
The feedback dispatcher counts the
run toward the optimizing tier and its work toward the baseline tier,
including when baseline code returns through those handlers. Resuming
the built-in in Go spends neither budget again. At an interrupt poll
the callback resolves its dispatch table anew on the next native entry,
so code installed during the poll can run in the same callback window.

## Code a record returns into

A record's continuation may be an address in a template's baseline code
while a callee runs. The JIT's flush, the cache's victims when it makes
room and the memory limit's settle keep code a live record returns into
(`blOnStack`): Go scans the value stack's words up to its high
water for addresses in the code's range, and keeps what one falls in. A
look at all the code reads the stack twice at most, whatever code there
is (`blLookBegin`).
Baseline code that waits for a call of Go it makes with no exit -- a
megamorphic read or write, a comparison, a BigInt operator -- is gone on
with at an address no record holds: its native context's `after`, which
the code clears as it goes on, and which `blOnStack` looks at in every
context. The first two may run script (a getter, a proxy's trap, a
valueOf), under which the flush and the room are made.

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
code makes a call a native loop serves:
a native call, whose callees' calls of Go may be the handlers', a call
of a function or a method `jitIn` may make, or a comparison the native
routine may make (`jitRegEntry`'s `loopCalls`, `jitNeedsLoop`, from the
code's calls). Code that makes none Go enters with no native loop
(`jitRegRunGo`), whose setup -- the handlers' state, a native context,
the loop's entry and exit of the level -- it would pay for nothing: a
map's callback, each call a run in a loop of its own, had run 16%
slower. The Go table and typed code keep a loop of Go's
(`jitRegGoOnAt`).

A native callee's level that leaves native code deoptimizes its own
frame, and its caller goes on natively (`jitRegTopExit`, in a stretch a
native loop runs `jitUnwindTopBegin` and `jitUnwindTopEnd`): Go makes the
level's frame alone -- a frame of the loop, its record the loop's over
its own, where a native loop runs the stretch -- the levels below it put
off as for a call of Go from it, and finishes it; then its caller's code
goes on where the call returns to, in the run's context, from what the
level's frame record names -- the caller's window, its operands' first,
the continuation -- the answer in the context's `RetValue` (`jitResumeIn`,
mir's `resumeCall`), the loop entering it where one runs the stretch.
The levels below the caller never leave native code. Where the level may
not be finished alone, or its caller may not go on natively after it --
it threw, an interrupt stops the run -- Go finishes every level below it
as follows.

Where a native callee's level leaves native code in a stretch a native
loop runs, the native calls between the run's level and it -- each a
level of a callee's code in a context of its own -- become frames of
that loop (`jitUnwindBegin`), as V8's deoptimizer rewrites an optimized
frame's inlined and called frames into frames of the same stack: each
level is given its VM frame, as `jitRegUnwind` gives it one, and a frame
record past the one below it, whose continuation is the feedback
block's `levelBack` routine, the record's caller the level below; the
loop's top frame is the innermost, which goes on from where it left
(`jitUnwindFinish`): in its code, a stretch the loop enters, or in
place, the handlers', or ended. A level's end -- its code's return or
throw through the loop's exit, or its frame's native return, which
`retPop` sends to `levelBack` and `levelBack` to Go as a level's exit
(the jitState's `levelRet`) -- pops its frame (`jitLevelEnd`, from
`nativeEndFrame`, which knows the frame by its record's continuation,
and runs what a call in tail position gave it first), and its caller
goes on (`jitLevelEnded`): the level below, in its code where its call
returns to where that code is still valid (a stretch the loop enters,
`jitUnwindCaller`), else from its call by Go, the call's state written
to its window (`jit.ExpandCall`, `regPending`); the last, the run's own
stretch, which the loop enters again where the call returns to
(`jitUnwindRoot`). No level has a loop of its own, and no Go recursion
runs them, where `jitRegUnwind` ran each in a native loop of its own
(`jitRegRunLoopAt`), nested in Go's call; a stretch Go's own loop runs
still unwinds so. `JITUnwoundLevels` counts the levels, `-jitreport`
prints them.

Go writes a level's frame from a call's state (`jit.ExpandCall`) or an
exit's (`jit.ApplyExit`) over the slots the native code used. Where the
frame was entered with its parameters alone (`jitLevelCompact`), its
code kept operands, spills, keep cells, its header and its records past
them, over slots that are registers and operands in Go's frame: both
clear those slots first -- from past the parameters, or past the stack
where a frame of arguments lies there, up to the expanded frame's
operands or the snapshot, whichever is further (`clearCompact`) --
after reading every value and before writing any, so that no stale word
is read as a register.

An optimized callee returning a monomorphic own property reads the value
from the property's slot into the return register, or, on a return to Go,
writes it to `Ret`.

## The lazy exit

Optimized code that makes a native call ends in a routine, the lazy
exit (`mir`'s `lazyExit`), that a callee's return may go to instead of
the code past the call: the answer in the return register, the
context the callee returned to the level's own, a call made from inlined
frames' too -- it stores the answer in the callee's context, and the
address the return went to in `ExitSite`, and leaves with
`abi.ExitLazy`. Go finds the call's state by that address, the call's
lazy prefix or continuation (`SSACode.CallAt`, the VM's `jitTopCall`),
writes the level's frame from it (`jit.ExpandCall`) and finishes the
call's instruction with the answer in the interpreter (`jitLazyLeft`):
nothing of the code past the call runs. A construction whose constructor
returned no object answers the object it made, which lies in the window
that ended: Go reads it before it writes the level's frame, whose
registers may lie over that window. Not by the context's
`CallState`: every level of a run runs in the run's context, and the
callee's own native calls wrote it over; read so, at the run's own
level, Go wrote the frame from the callee's call's state and went on in
the function at the callee's pc. Three ways come there:

- Code invalidated while a call into it is under way (a dependency
  broke): Go rewrites the call's continuation to the routine
  (`jitLazyFrames`), as V8 deoptimizes an activation lazily at its
  call's return.
- A deep call in tail position whose path the code does not go on past
  (`InlineCache`'s `LazyReturn`), its continuation the routine from the
  start (`mir`'s `tailReturn`).
- A deep call's path that joins the code where the stack is shallow
  checks, past the call, the values it copied before it -- those read
  from cells live across the call, which the call may write, which the
  code would otherwise keep on every path (`ssa`'s `OpJoinCheck`). One
  whose cell the callee wrote leaves: the check puts the answer in the
  return register, walks the context forward to the one the
  callee returned to, and jumps into the routine, which leaves with
  `abi.ExitJoinLeft`, Go going on as at `ExitLazy`, the code still
  valid. The check gives the routine the call's continuation as the
  return's address, by which Go finds the call's state as above.

Both kinds name the call the level left at only until Go has taken the
exit. The run's levels below it then run on in the same context, and
their calls of Go write no kind: `jitLazyLeft`, which every such exit
passes, clears the run's, so that `jitTopCall` finds a later call of Go
from inlined frames by the state that call wrote.

They compose: a checked call under way in code that is invalidated
meanwhile has its continuation rewritten like any other and returns to
the routine directly, the check skipped -- past the call nothing of the
invalid code runs, and Go needs no cell the check would read; a call
that returns to its path is checked, and leaves, if it does, by the
routine with the register and the context a rewritten return would
have given it. Where the level was unwound meanwhile (above), its caller
goes on at the call's continuation in its code as before, the check
included, and Go takes either exit kind from the unwound level as from
one it entered.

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

A throw a handler is certain to take before it reaches Go takes no
stack snapshot: only an exception that reaches Go, or a debugger, reads
its frames. Where the value thrown is no Error, no debugger is attached,
and the throwing frame has a handler at the instruction, `rhThrow`
writes the value straight to its register and goes on at the handler.
Where the caller has one at the call -- which `directCatch` reads from
the frame's record: the caller's closure, the call and the caller's
window, against the frame below and its handler table; the record of a
callee the handlers run for a level of optimized code (its continuation
`jitBack` or `linkBack`) names the run's frame at no call, so that it is
the caller's only where the level is the run's own --
the frame ends without its own table asked again, and the throw borrows
the runtime's empty `Thrown` (`Runtime.caught`, `Thrown.local`), which the
handler gives back once its value is in the handler's register: the
interpreter's `regCatch`, or native code's `jitRegCaught` once the
call's keep cell has it; a throw while it is lent makes its own.
Anything else captures the frames, so an exception that reaches Go has
its stack.

## The bridge

A call the interpreter's handlers make of a function whose calls go to
the optimizing tier (`jitEnters`) enters its optimized code with no call
of Go where nothing of Go's per-call policy applies, as V8's
interpreter's Call builtin jumps to a function's optimized code. The
handler asks the feedback dispatcher's check (`bridgeCheck`, through
the context's word `bridge`; a context made with the JIT off has
`nativeBridgeNo` there, an answer of no):

- the code's entry word (`jitRegEntry.bridgeWord`): its call entry
  where its state lets the bridge enter it, 0 where not. The state is
  the code's link for the bridge (`jitRegEntry.in`, given by
  `jitBridgeLink` as the code is installed for the template, or at a call
  Go makes, for a function whose code has a call entry and needs nothing
  of Go at its entry: no suspension, no derived constructor's this, no arguments handed on,
  no captured registers, not typed code), and the code valid, cached,
  not parked, not a loop's alone, not judged slow, not due to be compiled
  again, not left to Go as a native callee (`jitBridgeEnters`). A
  function with calls in tail position is entered too: the bridge's
  entry sets the context's `TailFrame` as a native caller does (a call's
  frame that keeps no arguments, not a construction's), so that such a
  call deep in the stack gives the level's frame to the callee's code
  natively, as a native callee's -- to code of any kind a native caller
  may call, that the bridge's link refuses included. The level's entry on
  the bridge stack stays the entered function's (its kept arguments, none,
  and no construction), and names its code (`jitBridgeEntry.e`, which the JIT's cache holds, or,
  let go of while the level runs it, its retired list; the word is
  cleared as the code closes, once the level has given its frame up,
  `jitBridgeForget`), not
  its closure, which a frame given up no longer holds; what needs the
  level's closure reads its window's register 0. Go takes a bridged level
  over before it gives up any frame (every call of Go and every exit
  takes the bridged levels first). Where a frame of the native loop's is
  given to another function's code -- natively before Go's take-over,
  which finds it so (`jitBridgeFrame`), or by Go after it
  (`jitRegTailTo`) -- the loop's state of the frame becomes that code's
  (`regGive`, `nativeGiven`), at the level's window: the frame's end
  closes the captures by it, and a stack trace and an exit read it. The package's
  tests check that state at every take, stretch end and give, and as Go
  makes the frames put off for a read of the stack (`nativeStateCheck`);
- the JIT on;
- a context free for the level and its inlined frames, within the VM's
  frame limit (counted when not, `JITBridgeCounts`, the call then Go's);
- the contexts' shared stack the VM's, and their shared scope the
  callee's: asked by the callee's realm where it has no environment of
  its own (a script's function; `jitShared`'s realm, which a host's
  Contextify of the realm lets go of), by its environment otherwise.

The word is set by each event that changes the code's state, never
asked at a call (`setBridgeWord`; for an event of the function's state,
the word of the code the cache holds for it, `jitBridgeWordOf`): an
install, the link given, an invalidation, a park and an unpark, a flush
or a code let go of, a slow judgment and its retry, a compile due again
and the compile, a callee left to Go and called natively again. V8-like:
V8's install, deoptimization and flush set the code a function's calls
jump to; ours is the code's word the template names, and the check
keeps the runtime's state -- the JIT on, a context, the stack and scope
-- which no event of one code's owns. The package's tests check every
code's word against its state at each turn's end, install and look of
the cache (`jitBridgeWordsCheck`).

Then the handler writes the callee's frame record, as for any call, and
makes no frame of its own: V8-like, as V8's `Call` builtin jumps to a
function's optimized code with the frame's linkage alone. Its copy of
the call's entry (`enterLevel`) makes the window -- the this, the
arguments it keeps on the argument stack, the bindings past them
undefined, the checks of the stack's room and the frame limit -- but no
Go frame, raises neither depth, and `bridgeIn` enters the code's call
entry (`jitRegEntry.inEntry`) in the next context (`ssaCtxs[ctxTop]`),
as a native caller of the optimizing tier enters it. What the level is
goes on the bridge stack (`jitState.bridges`, an entry for each level
the bridge entered that Go has not taken, `jitBridgeEntry`), not in a
word of its context: the arguments it keeps and whether it is a
construction, as the copy said, its closure, the budget it began with,
its window's index, which names it, the native context whose loop
entered it, and the context slot it took, its identity -- V8-like, as V8's construct and
adaptor frames keep a call's own words while the callee runs. The check
leaves the call to Go where the stack is full, and Go grows it there.
`levelEnd` pops the entry; Go's take pops the entries of the levels it
takes, which are always the top ones, since only bridged levels push and
Go's nesting is LIFO. Native code tells a level the bridge entered from
any other by the stack (the top entry's slot at or past the innermost
run of Go's, `bridgedTop`), and Go by it too (`jitBridgedAt`): neither
asks the context's `Native`, which only the return's `contIn` reads, for
the native context to go on in. The package's tests check the stack against the
bridged levels at each take and as each turn ends, when it must be empty
(`jitBridgeStackCheck`), and end levels in every way one ends
(`TestBridgeStackBalanced`, `TestBridgeStackInterrupted`). The level's
return is every return: to the record's
continuation, where `contIn` finds a level ended by R9 (X5), its
context, which mir's return leaves there and the handlers' `retPop`
leaves 0 -- one test a return, the native context then the level's
`Native` -- and goes to `levelEnd`, which lets the level go: the
contexts' top, the bridged count, the arguments kept given back, a
construction's result made, the stack's top the caller's, and the
registers the handlers keep that the code does not (the table, the tag
base with the flag of Go's marking in its low bit, the budget), as V8's
interpreter reloads its
registers after a call. The caller's state is the top frame's still, so
the continuation goes on past its `callerState`. The level counts as one
frame in its bounds -- how many levels its inlined frames and calls in
tail position may take, from the level and the VM's frame depth with the
level's own frame in it -- which `bridgeIn` makes only where the level
or that depth differs from the last entry's (`jitState`'s `boundsKey`,
which each of Go's writes of the bounds resets).

Where the level needs a frame of the handlers', it gets one then. A
call it makes by the handlers (`jitIn` or `jitCompare`) makes its frame
first, on top of the caller's, as the call handler makes one
(`levelFrame`, its entry's `framed`), which its end pops, back at
the continuation's `callerState` (`levelEnd`, which gives back the
arguments a level kept and makes a construction's result first, framed
or not). A call's level marks its frame a call's, which Go makes whole
from the record where it reads it (`regFrameCall`). A construction's
(its entry's `ctor`) and one that keeps its arguments (`kept`) have more
than a record holds -- the construction's new.target, the kept arguments
on the argument stack and the parameters' window -- so `levelFrame`
writes the frame whole (`regFrameConstruct`, `regFrameEnter`), each
pointer of Go's through Go's write barrier while its collector marks, a
Go frame being Go's memory,
where every frame below it is made already (the native context's
`framed` at its depth), and counts it made; where one is not, the call
is Go's. Go's take-over of the level -- at a call of Go, an exit, a
throw -- makes the frame where no call made it (`jitBridgeFrame`): the Go
frame at the depth, a call's, a construction's or an entered one's with
the arguments the argument stack keeps, the depths one more, the native
context's top frame the level's, which then ends as the handlers' frames
end.

The frame is made for the function the level runs, which the entry does
not name once a call in tail position gave the level's frame away
natively. Where that function's code keeps its arguments, the call wrote
them in the level's argument area, as a native call does: the take copies
them from there to the argument stack's top and the frame's `args`
(`jitBridgeGivenArgs`), before an exit lays the interpreter's registers
over the area, and, where the code hands them on, to the context, where
code Go entered reads them (`jitForwardEntry`). `new.target` in it is
undefined. `levelFrame` makes no frame for such a function (`pastRecord`):
the call it is asked at is Go's, whose take makes it. The package's tests
and the `quickjs_verify` build hold each frame made of a bridged level to
the level's area (`jitVerifyFrameArgs`); `TestBridgeTailKeptArguments`
calls pairs of sites and callees at depths on both sides of
`tailCallDepth`, in every tier.

A level's frame that a call made the handlers' already may be given to
another function's code after it, and the state the native context keeps
of its top frame (its closure, caches and register code) is then to be
made that function's. Who gives a frame says so:

- Native code gives one by a call in tail position past `tailCallDepth`:
  to a callee the site learned, called itself or by
  `Function.prototype.call` (mir's `windowTailJump`), or to any register
  function through its link (`genericWindowTailJump`). Both go on at the
  callee's tail entry (`tailEntry`, `Code.TailEntry`), which sets the
  context's `Given`. A call of the level's own function goes on at the
  code's start (`tailSelf`), the state's function the same: its own by
  register 0, for a sibling of its template has the same closure and
  captures of its own, and is entered as any other function.
- Go gives one by `regGive` (`regTailTo`, `jitRegTailTo`), which makes
  the state itself (`nativeGiven`); the levels the bridge entered it has
  taken over before. `TestFrameGivesGoThroughRegGive` holds that there is
  no other.
- `linkTail` ends a native callee's level, whose frame is no frame of the
  handlers', and calls for its caller, whose own frame stays.

`levelFrame`, at the level's next call by the handlers, and
`jitBridgeFrame`, at a take, make the state again of the window's
function where `Given` is set, and clear it; the state's closure is not
compared with the window's, whose address may be the same for another
function. `levelFrame` clears it too as it makes a level's frame, so a
mark a level left that returned, or a native callee's of the level, which
sets the same context's, costs one making of the state as it is. A
construction's level and one that keeps its arguments give no frame up:
theirs is not made again whatever `Given` says. The package's tests check
at each take, and where Go makes the frames below a call by the handlers,
that a level whose context has no mark runs its state's function
(`jitGivenUnmarked`); `TestBridgeGivenFrame` gives frames in each of
these ways.

A call the check refuses runs in place where Go would not enter the
code either (`inPlaceCheck`): a copy of the call's entry of its own
makes the frame as for any call and dispatches its first instruction by
the caller's table (`inPlaceIn`), the call counted as the check's answer
(the context's `inPlace`) says. So run are

- a leaf whose code the cache holds and has not parked, which Go answers
  without the code (`rhCallW`), its code Go's or its native callers'
  alone (`jitRegEntry.callee`);
- code judged slow at its entries (`entrySlow`), not due to be compiled
  again, whose retry is not due: the call counted toward the retry as
  Go counts the calls it declines (`jitRegDeclines`),
  once its frame is made, so that a call the frame's making leaves to Go
  is counted once, by Go; the retry's call is Go's. Code for native
  callers alone, which Go declines uncounted, runs uncounted. A
  built-in's callback, which Go runs, asks for the verdict once in
  `jitSSAProbe` calls and counts those in between once made, as it asks
  again or ends (`jitCallbackDeclined`).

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
A call of an operation that reads its operands alone and runs no script
(`jitGoOperandsOnly`: a read or a write by a key, a search, `in`,
`delete`, a string's `+`, BigInt arithmetic, the Math functions, ...)
takes nothing: it reads no level's words, and refuses, to an exit that
takes the level, what would run script, throw or pass a limit, so the
level's frame may stay unmade as a native callee's of a run of Go's
does. The one read of frames such a call can make is the memory meter's
walk (an array search's interrupt check, a typed array's reservation),
which reads the frames below the level and finds what the level holds on
the stack and the argument stack; nothing makes the level's frame from
its bridge stack entry later than its take (`TestBridgeOperationsMeterWalk`). Taken at such a call, a level had cost a call of a
function the bridge entered that read a property by a key Go reads
about 1,900 instructions more, and these calls had been three takes in
five over Web Tooling.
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
The bridge's entries cost no round trip, and are judged by nothing: the
bridge enters the code at every call its check lets it, from the first
call after its link is given, none left to Go to judge it at its entry.
What a level the bridge entered makes Go do is judged as any of the
code's stretches:

- a call of Go or an exit, where Go takes the level over
  (`jitBridgeTake`), is a stretch, and every one after it; the take
  counts no entry of the function's -- the bridge's entry counted the
  call in the link (`LinkIn`), how often its code ran -- and no stretch
  it is judged by (`judgedStretches`), so that a body the bridge entered
  that makes a call of Go at each call is one stretch a call, not two,
  and one invocation, not two or three;
- code judged slow so the handlers run in place until its retry, as Go
  declines it (the check's `inPlaceCheck`); the retry clears the
  judgment, and the bridge enters the code again from its next call;
- the work a bridged level did -- the fall of the clock of back edges
  (`edgeClock`; internal/jit/README.md, "The clock of back edges") from its
  entry, which the entry's `edges` keeps, to its return, at its code's
  loops' mean length -- counts toward its function's next compile
  (`jitEntry.bridgeWork`, in `jitRegSpent`), as a stretch's work does,
  so that the code is compiled again when it would have been.

A stretch Go began at an entry of one function's code, whose frame native
code then gave to another function's code by a call in tail position
(`jitRegTailTo`), judges the code it began at by all its work, in its own
code and in the code it gave the frame to (`jitEntry.gaveWork`): the one
crossing bought it all, and only declining that entry declines the
stretch. The code given the frame is judged by its own code's work, as
any.

## Optimized code's calls by the handlers

The bridge's other way: optimized code's call of a function that has no
optimized code -- one the interpreter's handlers run, or its baseline
code -- is made by the handlers with no call of Go, as V8's optimized
code calls a function's interpreted or baseline code through the Call
builtin. Such a call is a call of Go in the code: a site the feedback
gave no optimized callee (`ssa.GoCall`, through the call's own routine,
`abi.GoStubCall`), or a native
call whose link has no entry (its call of Go, through the routine that
saves every register). mir sends either, where the level's context names
the runtime's word for such calls (`abi.Context`'s `Region`), to the
feedback block's `jitIn` (`abi.Encoding`'s `JITIn` and `JITInFast`), one
compare of the context's word at each; where it is 0 -- the Go table, no
native handlers -- it goes to Go as before. A site that learned a
built-in, whose operands the code writes to the callee's window
(`abi.GoOpWindow`), goes to its own routines alone -- `GoStubBuiltin`
where its function is the built-in the code compiled in (`ssa.CallSite`'s
`Builtin`), `GoStubCall` otherwise -- which read them back to the
context for any call they do not make on the window.

`jitIn` takes the call where a call handler would make it the same way:

- a call of a function, plain or a method's, of the level's own code
  or of a callee it inlined (`jitInline`), whose operands the context
  holds;
- a closure's function, not bound and with nothing of what only some
  functions have, of this realm, which the JIT does not take
  (`jitEnters`), with no typed code;
- register code a call handler enters as it is (`regCode`'s `jitIn`):
  no class constructor, no arguments kept, no `new.target`, no
  suspension, no direct eval, not a leaf (a body a call may answer
  without a frame, whose runs count nothing toward its compile: a native
  caller's call of Go compiles it at once, and calls it natively from
  then on). A call with more arguments than the parameters its callee
  keeps (`regCode`'s `keep`) is taken, as the call handlers' `enter`
  takes it, the arguments past them read by nothing but `f.arguments`;
  under `WithNodeQuirks`, where `f.arguments` reads them as passed
  (`regKeepWindow`), Go makes it ("left: kept arguments"). A plain call
  of a function that coerces its `this` gives it the global object, and
  a method's call of one must have an object receiver, as the call
  handlers' caches give them (`regCallThis`, `regCallObjThis`);
- room for the callee's registers, a Go frame within the limit in a
  block Go has made, no interrupt due.

It then writes the callee's window past the stack's top from the call's
operands, with plain stores, makes the callee's frame past the level's as
a call handler's
`enter` makes it -- its record's continuation `jitBack` -- marks the
level (`abi.ExitNative`) and runs the callee in its tier: its baseline
code, entered at its entry word (`closureCode`'s `jitBLEntry`) with the
baseline table the context's, as the owned variant's calls enter it, or
the feedback dispatcher's handlers where its template has none
(nativegen's `jitEnter`). The table is set at each call: left as a
return's dispatch made it (`blCallerAMD64`, `blCallerARM64`), it had been
the calling level's template's tier, whatever the callee's. Baseline code's returns are the
feedback dispatcher's handlers, and count the callee's runs toward its
compile alike (`TestBaselineReturnsCountRuns`). Anything
it refuses goes to Go as the call of Go it was, with nothing written
that Go reads. `jitBack`, where the callee's return comes, makes the
record's caller the native context's top frame again, as a return's
continuation does (`callerState`), gives the level its stack top and the
runtime its budget back, puts back what `jitIn` raised, writes the
result to the call's keep cell, clears the mark and goes on where the
call of Go goes on (`GoResume`, which `jitInFast` sets for a call
through the call's routine): the code after the call cannot tell the handlers' return from
Go's.

**A native call by the handlers: `linkIn`.** A native call -- register
code's call of a function, plain or a method's, made from the level's own
code -- whose callee's link has no entry (no optimized code native callers
may call: a function not compiled yet, one whose code the cache let go of,
a generic call's function that has baseline code alone) makes the call
itself, with no call of Go, where the level's context names the region
(`Region`): out of line, the call's cold path (mir's `linkTo`) writes the
callee's function to its window's register 0 where the window leaves it
out, the level's window and operands' first to the context (`frameOut`),
the call of Go it was to the In words' `InLinkFail`, and jumps to the
feedback block's `linkIn` (`abi.Encoding`'s `LinkInRoutine`) with the
call's continuation and a description of the call (a `GoCallState`: its
kind and arguments' count, its PC, the functions Go has made the call of
there), as V8's `Call` builtin jumps to a function's baseline code or the
interpreter's trampoline. The window is the native call's own, past the
VM's stack's top, its record's four registers the level's frame's last
four: nothing is copied from the context's operands, and no register is
saved past the frame (`savingCall`), the native call having saved what
lives across it. `linkIn` keeps the allocatable registers in the In
words (`InSave`), where the barrier's routine, a call of Go, and its
checks may change them, and makes the checks and the frame `jitIn`
makes -- the level (`jitLevel`), the callee (the same as `jitIn`'s, read
from the window, with no limit of operands), room, the frame limit, no
interrupt due -- the call's state kept as `jitIn` keeps it (the context's
`GoState`, the In words), with the continuation in `InLinkRet`; the
callee's frame record returns to `linkBack`. A level the bridge entered is
the call of Go's, which takes it over; anything refused is the call of Go,
every register as the call left it. `linkBack` puts back what `jitBack`
puts back and returns as every native callee returns (mir's
`returnTail`): the value in its register, the window that ended in
R8 (X4), the level's window and operands' first, the stack's top the
window's start, on at `InLinkRet`. A frame of the callee Go ends
(`nativeEndFrame`, its record's continuation `linkBack`) ends the call as
the native return would (vm's `jitLinkInEnd`): what `linkIn` raised put
back, and the level's code entered by the loop at its resume routine
(mir's `resumeCall`), the answer in the context's `RetValue`; a throw, a
run stopped or code made invalid meanwhile sends it to the call's lazy
prefix instead, whose exit finishes the call in the interpreter with the
answer or the throw (`jitLazyLeft`, the jitState's `linkThrow`), and
`jitLazyFrames` rewrites `InLinkRet` as it rewrites a record's
continuation. `JITLinkCounts` counts the calls and the frames Go ended;
`-jitreport` prints them. A callee whose code Go has not learned for its
native callers (`jitInKnown`) is still the call of Go's, which decides,
as before, whether to compile it for them now.

**A call in tail position by the handlers: `linkTail`.** Deep in the
stack, where the interpreter gives a frame up at a call in tail position
(`regTail`, past `tailCallDepth` frames), optimized code jumps to its
callee's code in the frame (mir's `tailDeep`); a callee it cannot jump
to -- one with no code, a link with no body, whether the call's site
learned it or not -- had been the call's exit. In a native callee's
level whose context names the region, the call goes instead (mir's
`tailLink`; from a learned callee's jump, `windowTailJump`, where its
link has no body: it had left at the jump's guard, never reaching it,
some 140,000 times a run of Web Tooling's tools) to the feedback block's `linkTail`
(`abi.Encoding`'s `LinkTailRoutine`), its operands staged in the
context's `GoArgs` (the function, the receiver, the arguments), the
level's words in the context (`frameOut`), the call's kind and argument
count and the level's depth word in the scratch registers, and the
call's exit in `InLinkFail`. `linkTail` gives the level's frame up as its
return would and makes the call as `linkIn` makes its caller's call of
the level, in that call's place: the caller's call is the one the
level's frame record's continuation names, whose marker is linked (the
call went to `linkIn` where its callee had no code), its description
the context's `GoState`, the continuation `InLinkRet`; the context's
`Code`, `Locals` and `Stack` the caller's (the marker's id, the record's
words), the stack's top the level's window. Then `jitLevel` takes the
caller's level, the level's depth must be one past it (no frame the
caller inlined between), and the callee is checked as `linkIn` checks it
and as the interpreter's `regTailGives` does (strict, the register
form's frame, no locals apart). The callee's window lies past the given
up frame, so that nothing of the level is written until the callee's
frame is made: anything refused goes to the exit with every register,
the float registers too (`InSaveF`), and the context's words as they
were. The callee's record returns to `linkBack`, which returns to the
caller's continuation as the level's return would have, the window that
ended the level's; Go's end of the callee's frame goes on there too
(`jitLinkInEnd`). While the call is under way Go reads the caller's
call from `InLinkRet` (`jitTopCall`), the run's `CallState` being the
given-up level's last call's. `JITLinkCounts` counts these calls apart.
Where `linkTail` does not make the call and the call is one the code
makes by a call of Go where the stack is shallow (`ssa.TailGo`), the
call goes on to that call of Go -- from a native callee's level; a level
Go entered leaves -- which Go makes, for a built-in, with the level's
frame given up as the interpreter's `regTail` gives it up: the levels
below put off without it, the built-in's frame at the level's depth
(the VM's `jitRegBuiltinPutOff`, `jitRegGivesUp`); for anything else it
refuses at once, the call leaving at its exit. A call in tail position
of a frame that keeps its arguments, which the code does not jump from
(`ssa.OpTailRoom`), makes that call of Go the same way.

A call in tail position in an inlined frame is made natively with the
frame left out deep in the stack (internal/jit/README.md, the frame's
`tailDeep`) only where a run has made the call deep, which every tier
notes alike: Go's giving the frame up (`regTailRan`, `regTailCallW`) on
the site's feedback, and the native handlers on the site's call count,
its top bit (the VM's `jitCountDeep`) -- the feedback dispatcher's own
part of the call at any arrival deep, before plain's handler gives the
frame up or leaves it to Go, and the owned variant's `tailTo`, baseline
code's, which counts its calls itself -- so that the plain handlers are
the same in a build without the JIT. Code compiled before any
run went deep there deoptimizes at the call's first arrival deep, in the
frame's state at the call, which notes the site and invalidates the
code; the interpreter gives the frame up, and the code compiled again
plans the path.

**A frame the loop has given up.** A frame deep in the stack goes from
function to function by calls in tail position, and Go may have to run it,
or the call it ended in: where its new function has native code of its own,
or none the loop may enter. Go then runs it outside the loop, which waits
with the frame's words in its context (`nativeCtx`'s `nf`, closure, code
and window) -- the words of the function that had it when the loop ended it,
or of the level that called it, while the frame goes on to others without
the loop. The loop therefore names no frame meanwhile: `jitGoesOn`, through
which every end of a loop's frame but `nativeEndFrame`'s own has Go run
either, sets `nf` 0 first. What the frame runs may throw, leave native code,
stop at the host's interrupt or give the frame on: the loop is not asked,
and whichever way Go comes back, the end that called `jitGoesOn` makes the
loop's top frame and its state again -- `jitInEnd` and `jitLinkInEnd` the
level's, `jitLevelEnded` its caller's or the run's (`jitUnwindCaller`,
`jitUnwindTopEnd`, `jitUnwindRoot`) -- before the value or the throw goes
on. `nativeEndFrame` pops the frame first, so that the loop's words are its
caller's as Go runs it. The other ends of a given frame go on in the loop
with the new function's words: `nativeRestart` and `nativeRestartDeep`, and
Go's give of a level's frame (`regGive`'s `nativeGiven`). A loop of a frame
at a loop's header (`jitRegLoopNest`) runs the top frame of the loop it was
begun in, which has words of it too: given to another function, the frame
ends the inner loop (`nativeCtx`'s `nested`), and goes on in the outer one,
whose words `nativeRestart` makes the new function's. The package's tests
check, each time Go runs a given frame or a call a frame ended in, that no
loop names a frame with another function's words (`givenRunCheck`).

**The native context: the loop's.** Every level that makes calls by the
handlers runs in a native loop -- a run Go enters is the base frame of a
run of the handlers' own (`jitRegRunLoop`) where its code makes a call a
loop serves (above), a frame at a loop's header
the base frame of one (`jitRegLoopNest`), a level the bridge entered a frame of
the loop of the handlers that called it (`nativeLevelGoOn`) -- and the
callee `jitIn` runs is a frame of that loop, pushed past the loop's top
frame on its native context. The runtime keeps the innermost run's
loop's native context (`jitState`'s `inNC`), set as the loop enters a
stretch of the run (`nativeLevelGoOn`, `jitBridgeTake`), 0 while Go's
loop runs one or Go finishes a stretch, and put back as the stretch
ends; every context names the runtime's word for it (`abi.Context`'s
`Region`, the jitState), set as the context is made, so that no level is
given anything at its first call and nothing goes stale between runs.
`jitIn` checks, before it takes the native context (`jitLevel`): a run a
native loop runs; no level the bridge entered that Go has not taken over
below the level (`jitState`'s `bridged`); the level the run's own -- the
loop's top frame, its frame's state the native context's, its window
the run's context's `Base`'s -- or a native callee's level of it on top,
its window the one its call of Go's routine wrote in the run's context
(`Locals`), with no generator's resumption from it down to the run's (its
depth word's `abi.DepthGens`), of a closure whose register code is not typed; and the
loop's top frame's Go frame made (the
callee's is then the first past what Go has made, `nativeMake`). A level
the bridge entered calls on the native context of the handlers that
entered it (its bridge stack entry's), whose top frame its frame is, as
its own run's root: its frame's depth the runtime's, and its Go frame,
which a call's is that Go makes from its record and has not made where
the bridge entered it, counted made while the call is under way (`In`'s
`InFramed`), so that the frames Go makes from the records past it are
the callee's alone, and made where Go reads one (`jitInMakeFrames`): a
stack trace, `Function.caller`. `jitUnlevel`, `jitBack` and Go's end of
the call put the count back. Before, each such call of Go took the level
over (`jitBridgeTake`), a run of Go's from there on; a frame of the
callee's that Go ends (`jitInEnd`) still does. A run whose frame
was given to another function's code names no native context
(`jitInNCFor`; `jitRegTailTo` sets none for the rest of the stretch in
which Go gives it). A level whose function makes calls in tail position
is taken as any other: a native callee's frame given to another
function's code natively has that function's header, which its tail
entry lays (mir's `tailEntry`, of the closure the call's checks found),
the core `jitLevel` reads the closure from, and a run's own frame is
given to another function's code only by Go, as above. Before, `jitLevel`
refused such levels -- in Web Tooling's recursive descents nearly every
caller -- 54,800 of their calls of Go a run of the tools left to Go, and
`linkTail` refused a call in tail position whose caller's function was
one (51,900 with the step before). The level's
frame's depth is the runtime's frame depth for the run's own level, and
for a native callee's its depth word's (`abi.LevelDepth`): past the run's
frame, the frames of the calls inlined below it, and one for a level a
built-in's loop calls -- forEach's callback, below which Go puts the
built-in's frame -- which the frames Go makes for the level are checked
against. Go reads such a level from its view (`jitLevelViews`) at the
call's end (`jitInEnd`) and where it makes its frames
(`jitInMakeFrames`), and puts the run's context back as native code left
it, which the level goes on from; `jitIn` raises the next free context
past the views Go may make, by the frames from the run's to the
level's. A call of Go `jitIn` does not make is
counted by why (`JITInRefusals`, `-jitreport`): `no loop`, `bridged` (a
native callee of a level the bridge entered),
`nested`, `generators`, `typed`, `frame not made`, or, where it
may, what it found (`left: ...`).

One native context serves the calls of every level of its loop's runs,
nested: a callee's frames may call by the bridge a level that calls by
the handlers again. So a call's state is kept with the calling level's
context, in its `In` words (`abi.InWords`, whose address the context's
`In` holds, made with it and held for the collector by `jitState`'s
`inBlocks`, a plain word so that native code may point it at another
block without the barrier: apart from the context, so that the contexts,
which native calls run in one after another, keep the stride a native
recursion's speed depends on -- the words in the context had made each
112 bytes longer, and asm_fib's recursion 5% slower): the native context
it was made on, the native context's level of the call before (its
`jitL`, which `jitBack` and `jitUnlevel` put back), the frame depth, the
depth below which Go makes frames, the next free context, the stack's
top, the native context's level of its loop and its `retDone` (0 while
the callee's frames run, so that what leaves for Go from them is the
handlers' to the loop, 3 again at `jitBack`), the contexts' generation,
the level's frame depth, the run, a native comparison's description
and stage, whether a bridged level's frame was counted made, and the
level's own words that code beneath the call may write in its context
(`InLevel`: `GoState`, `GoResume`, `GoSite`, `GoStatus`, `Locals`,
`Stack`, `Code`, `CallState` and `ExitKind`), copied in as the call is
set up (`jitSetUp`, shared by `jitIn`, the native Call and `linkIn`)
and written back as it ends (`jitRestore`, Go's `LevelBack`). `jitIn` raises the runtime's frame depth to the level's
frame's past any inlined frames the call is made from, the next free
context to the one past the level's, which a bridge in the callee's
frames takes, records the level as the one whose callee `jitIn` runs
(`jitState`'s `jitInL`, an integer word, the address of the level's In
words, the one before in their `InPrevL`; Go finds the level's context
from its In words' slot, `jitInCtx`) and has Go keep regexp results' arrays
(`Runtime`'s `reuseQuiet`), each put back by `jitBack`, a refusal and
Go's end of the call.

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

**Where the callee's frames leave native code.** An exit in them is the
loop's, as every exit of a frame of the loop is: Go runs the instruction
or ends the frame (`nativeDrive`, `nativeEnd`), and the loop enters the
code again where the top frame is. A frame Go ends whose record's
continuation is `jitBack` (`nativeEndFrame`) ends the call as Go's call
of the callee ends (`jitInEnd`): first the stack's top the level's own,
where `jitIn` made the callee's frame (`InBaseTop`) -- the frame's pop
gives the loop's, below the level's scratch, homes and its native
callees' windows -- so that a frame given away in place run again, or
the call in tail position the callee ended in, is made past the level's
registers, not over them; then what `jitIn` raised put back, the
record's caller the top frame again at the frame depth `jitIn` found, and
the level going on as after Go's call of the callee (jit's `goCall`): its
result in the call's keep cell, a throw its frame's handler's where the
code catches it at the call (`jitRegCaught`) or the call's to finish at
the exit its refusal goes to (`regPending`), and the level's code entered
again by the loop where the call of Go goes on (`jitLevelEnter`, the
loop's level's context's `LevelAt`). Since the callee has already run,
`jit.ResumeGoCall` restores the call's location and keep cell without
reading its operands again. For a native callee's level Go makes
first what its call of Go made of the levels below it -- their depths,
the level's frame (`jitRegNestedBegin`, which `jitRegGoCallNested`
shares), the level itself made in the call's record (`jitNestedCall`),
which the frame's making and its end use -- and ends them after
(`jitRegNestedEnd`). The call's dispatch (`jitRegGoCallOn`) is given the
run it is made on by its address: a native callee's, made on Go's stack
for the call, and the run's own a copy of its entry in `regRuns`, which
a callback the call runs may grow and move. A throw never enters
the level at its record's second address: Go meets every throw of the
frame `jitIn` made.

**The frames below the callee's, where Go reads them.** A run's own level
has its frame, Go's; a native callee's level has none, nor have the
levels between it and its run's, whose room holds what earlier frames
left. So `jitIn`, for a native callee's level, raises the depth below
which Go makes frames when it reads one (the Runtime's `jitLazyTop`,
`frameAt`, as a call of Go from a native callee puts its levels' frames
off) past the level's frame, keeping what it found, which `jitBack`, a
refusal and Go's end of the call put back. A call of Go from a native
callee keeps what it put off in a record of its own (`jitLazyLevels`),
which holds no pointer: the levels are made in their run's realm, the
realm of the function the run's frame runs (`jitLazyRealm`), since native
callers call no function of another realm (`jitRegTarget`). So the call
writes the record in place, with no write barrier, and its end only
shortens the list (`jitPushLazy`, `jitLazyDone`). Go makes the levels'
frames from their frame records where a frame is read (`jitRegMakeLazy`):
each level's, below it those of the inlined frames its call is made
from, and, where its caller calls it from a loop the caller's code makes
of a built-in's call and from no inlined frame, the built-in's frame
("at Array.map"), which the call counted in the room it left (the
level's depth word, `jitInLoopBelow`) and which the caller's header,
found by the record, names (`jitRegCallerLoop`). The frames made end
where the room does, which the package's tests check
(`jitLazyMadeCheck`). The built-in's frame has the prototype of the loop's
kind for its receiver, which a stack trace names it by, here and where an
unwinding makes it: while the code below runs still, a slot whose value it
keeps elsewhere -- the loop's among them -- holds what was there before, so
no frame is made of one. A level's function is the one its caller's call
names or its window's register 0, its receiver the window's register 1,
its arguments its argument area's or its context's, its new.target and a
derived constructor's words its header's, all written by the call; the
tests write an object of their own to the other slots while Go makes the
frames and refuse a frame that has it (`jitHeldSlots`). A built-in's call
whose levels no frame was read of -- and so of no call under way, since
a read makes them all -- ends by dropping the record and putting the
depth back as it was before the call, as `jitIn`'s end does, with no walk
of made levels (`jitRegBuiltinPutOff`); the package's tests check that
depth against `jitLazyDone`'s (`jitCheckLazyTop`). Go finds the calling
level from what the code already leaves in the context at every call of
Go -- its window, its operands' first and its code's id (mir's
`frameOut`) -- and from the level's header, so the call's sequence in
mir writes nothing more for it. A read below it makes them
(`jitInMakeFrames`): for each level whose callee `jitIn` runs, from
`jitInL` through each one's In words' `InPrevL`, that is a native callee's,
what a call of Go from it makes (`jitRegNestedBegin`), at the depths
`jitIn` made the callee's frame past, left made. Every reader of a frame
below the top goes through `frameAt`; the code that indexes the frames
itself pushes the top frame or reads the top frame or the one past it,
which is never among them. The levels' code stays open meanwhile: their
contexts name it, which keeps the cache from closing it (`regInUse`).
Making them pins nothing (`jitRegNestedEndPin`):
`goPinned` is the running run's, cut back to where its pins began as the
run leaves, and an outer run's pins put past an inner run's would be
cut with them; the call's own end pins its levels, in the order the runs
end.

**What a call of Go did besides the call.** Go's call of a function from
a level (`jitRegGoCallMade`, `jitRegGoCallNested`, `jitRegGoCallInlined`)
did bookkeeping beside it, which a call `jitIn` makes does not:

- Learning the site's target (`jitRegCallSeen`, the site's "made" mark,
  a generic site's link): kept by leaving to Go the first call of each
  function at the call site (`jitInLearn`; "left: learning"), as many as
  a site learns targets, then any. The functions Go has made a site's
  calls of are the site's, kept on its template (`closureCode`'s
  `jitCallFB`, its slot's `seen`, an `abi.JITInSeen`), which the call
  state of every copy of the site points to (`abi.GoCallState`'s
  `JITInSeen`, set as the code is placed, `jitWireInSeen`) -- a loop's
  peeled copy, a callee's inlined in any caller, an on-stack
  replacement's, the compiles after -- so that each function is learned
  once at a site, not once for each copy and each compile; a call state
  no site is found for has a table of its own. `jitIn` loads the pointer
  from the call's state and compares the callee's function with the
  table's four words, a nil pointer an answer of no. Both are Go's
  memory: the table is kept by the call states that point to it, which
  their code keeps, and native code only reads them, whether the
  collector marks or not. A call of Go of a
  function whose code native callers no longer call, or of one with no
  code yet, still learns at each call, since a site of a script function
  never settles; a target it has learned is answered without the site's
  cache or the callable checks (`jitRegCallKnownTarget`): only its known
  callee's answer and its link.
- Deciding whether to compile the callee for its native callers
  (`jitRegNativeCalleeN`): asked again while the caller's frequency is not
  known (above).
- Compiling the level's code again when due (`jitRegCompileDueNow`): its
  exits check it as before; a reopt for an inlined callee that leaves at
  every call is due at once (`jitRegInlineDue`), not after the learned
  budget, which only settles new feedback.

What stays with calls of Go, deliberately: the judgments of what calls of
Go cost (`ssaStats`' calls of Go as stretches, `jitRegCalleeProfitOf`,
`jitRegRunGoProfit`, a native callee's work), which a call by the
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

- **The frame.** As jitIn makes a call's: on the level's loop's native
  context (`jitLevel`'s, as jitIn takes it), past the loop's top frame,
  the callee's window at the stack's top past its record, its this
  the builtin's operand, and its frame made by a copy of the call handlers'
  `enter`, its record returning to `jitBack`. `jitBack` writes the answer
  to the builtin's call's keep cell and goes on where the builtin said
  (the context's `GoResume`): past its call, in the builtin.
- **The callee, whatever its code.** Its register code, run by the
  handlers. Where its calls go to the JIT (`jitEnters`): its optimized
  code, entered by the bridge from the frame the Call made where the
  bridge may (`bridgeCheck`); else, where Go would decline the code to the interpreter -- judged
  slow, not due to be compiled again, its retry not due -- its register
  code run by the handlers in place, the call counted toward the retry as
  Go counts the calls it declines (`jitRegDeclines`), code
  for native callers alone uncounted (the bridge's `inPlaceCheck`); else
  the builtin leaves the call to Go. A leaf whose answer the handlers read
  from its code, a constant, is answered by the builtin with no frame.
  A callee may be a leaf (`regCode`'s `callIn`, jitIn's `jitIn` without
  its refusal of leaves): what jitIn refuses for a call site's sake -- a
  leaf, a callee the JIT takes, one Go has not learned as the site's --
  it refuses so that the site's code is compiled again for its callee,
  and a builtin has no site to compile again.
- **Where its frames leave for Go.** They are the loop's frames, as
  jitIn's callees' are; where Go ends the callee's frame (`jitInEnd`) it
  goes on with the builtin's work from where it stood, which the builtin
  says in words of the level's context (`jitCallSpec`'s stage and way,
  `abi.Context`'s `InCmpStage` and `InCmpWay`): a comparison's or an
  operator's, its operand whose method was called and which method
  (`jitInCompared`). A throw from the callee's frames
  always ends in Go there, as jitIn's do.

**The comparison's builtin.** A branch's comparison that may run script
(`abi.GoCallCompare`), and an operator whose site met an object
(`abi.GoCallOperate`; internal/jit/README.md, "Calls of Go"), are made by the
feedback block's `jitCompare` where the level has a native context, as V8's
optimized code calls its `LessThan`, `Equal` or `Add` builtin, whose
`ToPrimitive` calls the method through `Call`. It converts each object
operand, in order, by the *way* its caches say objects of its shape convert
(`jitCmpCache`, kept in the description's `LeafForm`; `jitCmpOperand` for
each operand's position):

- `valueOf` (`jitCmpValueOf`): a chain's cell says the object finds no
  `Symbol.toPrimitive`, and a site's cache where it finds `valueOf`;
- `Symbol.toPrimitive` (`jitCmpToPrimitive`): called with the operator's
  hint, its one argument. Not under `WithNodeQuirks`, where `f.arguments`
  reads the hint, which nothing would tell of a method the routine calls: Go
  calls it, and keeps the hint;
- `toString` (`jitCmpToString`): no `Symbol.toPrimitive`, and `valueOf` the
  realm's `Object.prototype.valueOf`, which answers the object;
- a Date whose two methods are the realm's own, under the number hint
  (`jitCmpDate`): its time value read from the object, no method called.

The method is called by the native Call, or, a leaf -- a constant, a
parameter, an own property of `this` -- answered from its code with no frame.
A frame not made is still counted against the frame limit, so that the
RangeError comes where the interpreter's does. A level's depth is one while it
lives, so the code asks once, at its start, for every conversion it may make
(`roomAtStart`, `FrameLevels`), and Go where it enters the code elsewhere; the
routine asks at each operation (`cmpDeep`) only for code that cannot, a
generator's or an async function's, which is resumed past its start
(`abi.GoCallState`'s `Room`). Two numbers are compared, or computed with (`cmpArith`),
the answer to the call's keep cell; a remainder, a power and anything but two
numbers are left to Go.

What it does not make it leaves to Go (`jitCompareRestGo`) with what it did:
the operands it made numbers, and, past a method that answered anything else,
that answer, which Go goes on from in place of that operand's conversion
(`jitCmpApply`) -- no method is ever called twice. The answer made, Go asks
whether the level's code is still valid, which a conversion may have broken;
the level goes on in it, or leaves it at the call's refusal with the answer.
What is left runs on the calling frame, which its throw and its calls read.
Where Go finds no such frame -- the level's record not found, or an inlined
callee's call whose state names no callee -- it runs nothing: the level leaves
at the call's exit, given the operands as converted so far and the conversion
still to go on (`jitCompareLeft`), and the exit, which writes the frame, makes
the rest on it (`jitCompareRest`).
Go fills the caches at the comparisons and operators it makes
(`jitCmpLearn`).
`JITCompareCounts` counts what the builtin made, its calls, and what Go
finished for it with no frame (`jitGoStagedPlain`), as a string's addition of
a converted object, and a comparison of an object that converts by
`Object.prototype`'s own `valueOf` and `toString`: ordinary, with no
conversion nor `Symbol.toStringTag` of its own or on its prototypes
(`jitConvertsPlain`). It reads as `"[object Object]"` with no script run, two
of them as equal strings that are not made. This is asked of the objects at
each comparison, before Go looks for the level that calls; where memory is
metered or the frame limit is near, the methods are called as any are.
