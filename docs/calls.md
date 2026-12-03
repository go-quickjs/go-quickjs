# Calls

How a JavaScript call runs in native code, between the register
interpreter's native handlers, the baseline tier's code and the
optimizing tier's: the frame record every call writes in the value
stack, the handlers that make calls, how Go makes the frames it needs
from the records. docs/register-interpreter.md describes the
interpreter's call path in Go and the native handlers in general,
internal/jit/README.md the baseline and optimizing tiers' code; this
document is the design of the calls they share.

## Contents

- [The frame record](#the-frame-record)
- [The plain call handlers](#the-plain-call-handlers)
- [Go's frames from the records](#gos-frames-from-the-records)
- [Exits during calls](#exits-during-calls)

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
