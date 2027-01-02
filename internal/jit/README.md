# Native JIT tier

This package is the optional native tier's machine-code side; the VM's side
is `internal/vm/jit.go` and `jit_*.go`. The tier compiles a hot function's register
code -- the register interpreter's instructions (`bytecode.RegCode`,
docs/register-interpreter.md) -- to amd64 or arm64 machine code that runs on
the register interpreter's own frame. As V8's optimizing compilers do over
Ignition, it compiles what the interpreter has seen run, speculates on what
the interpreter's caches and native code's own exits recorded, and leaves to
the interpreter, deoptimizing, where a speculation fails.

The tier is **experimental and opt-in**, and it needs two things:

1. a build with `-tags quickjs_jit` on `linux/amd64`, `windows/amd64`,
   `darwin/arm64` or `linux/arm64`;
2. a runtime made with `quickjs.WithJIT()` (or `qjs --jit`,
   `-conformance.jit`, `v8bench -jit`).

Without either, nothing of it runs: a function runs in the register
interpreter (see [Zero cost when off](#zero-cost-when-off)).

The front end compiles each function to register code alone
(docs/register-interpreter.md, "The compiler"), which is what the JIT
compiles: its lowering, its feedback and the VM's helpers native code calls
read register code and its tables, positions included (`RegCode.Lines`).

This file states the design and the contracts the code keeps.

## Contents

- [The pipeline at a glance](#the-pipeline-at-a-glance)
- [Layout](#layout)
- [Register code and its lowering](#register-code-and-its-lowering)
- [Feedback](#feedback)
- [Tier-up and on-stack replacement](#tier-up-and-on-stack-replacement)
- [The SSA build](#the-ssa-build)
- [What the builder makes](#what-the-builder-makes)
- [The backend](#the-backend)
- [Native code on the register frame](#native-code-on-the-register-frame)
- [Calls of Go](#calls-of-go)
- [Native calls](#native-calls)
- [Inlining](#inlining)
- [Exits and deoptimization](#exits-and-deoptimization)
- [The execution boundary](#the-execution-boundary)
- [The code cache, budgets and memory](#the-code-cache-budgets-and-memory)
- [What a compile allocates](#what-a-compile-allocates)
- [The write barrier and the marking
  rule](#the-write-barrier-and-the-marking-rule)
- [Regular expressions](#regular-expressions)
- [The baseline tier](#the-baseline-tier)
- [Native code in the VM's loop](#native-code-in-the-vms-loop)
- [Typed code](#typed-code)
- [Zero cost when off](#zero-cost-when-off)
- [Validation](#validation)

## The pipeline at a glance

```
register interpreter --(samples)--> jitRegFor
  ^    fills the caches                |
  |                                    v
  |                       compile.LowerReg --> ir.Program
  |                                    |
  |      jitRegFeedback --------> ssa.Build --> ssa.Optimize
  |      (the caches, what               |
  |       exits learned)                 v
  |             ^              mir: amd64 | arm64 --> arena
  |             |                        |
  +--------- exits <----- native code on the register frame
```

| Step | Where | What |
|---|---|---|
| Count | `jit_tier.go` | A function's returns count its runs, and its backward jumps their distance, against its budget (`jitCallThreshold` invocations of its length); the check that spends it compiles the function. |
| Lower | `compile.LowerReg` | Register code to the slot IR: a register is a slot, a register instruction one or more IR instructions of its origin, under the atomicity rule. |
| Build | `ssa.BuildIn`, `jitRegFeedback` | Typed SSA, speculating at each site on the feedback its register pc has. |
| Optimize | `ssa.Optimize` | Numbers unboxed, int32s, guards merged, escape analysis, facts across the graph, values numbered, dead code removed, references kept. |
| Encode | `mir.CompileWith` | Linear-scan allocation; amd64's or arm64's code. |
| Place | `jit.NewSSACode` | The runtime's arena, written, then sealed read/execute. |
| Enter | `bridgeIn`, `jitRegEnter`, `jitRegLoop` | At a call -- the handlers' or baseline code's by the bridge, natively, or Go's -- or by on-stack replacement at a loop's header, on the register frame's window in place. |
| Exit | `nativeJITExit`, `jitDriveRest` | Records write the live registers; Go runs the instruction whole and native code goes on, or the interpreter runs the rest of the invocation; what the exit taught is kept by register pc. |

Native code of every tier runs inside the register interpreter's one loop
(`nativeDrive`): an optimized function's run is a frame of that loop,
entered by it a stretch at a time and coming back to it at each exit, and
its calls of callees with no optimized code are frames the loop runs past
it ([Native code in the VM's loop](#native-code-in-the-vms-loop)).

## Layout

| Package or file | Role |
|---|---|
| `ir` | The slot IR: one or more instructions per register instruction, each with its register pc (`Origin`) and a state map. `Validate` checks a program, the atomicity rule included, and `Evaluate`, a Go interpreter of the IR, is the oracle the SSA tests and the VM's evaluator compare with. |
| `compile` | Lowers register code into the IR (`LowerReg`; `LowerRegHot`, `LowerRegInline`), and typed code (`LowerTyped`), or refuses it (`Refusal`). It never imports the VM. |
| `ssa` | Builds SSA from a program and the VM's feedback (`Feedback` and its optional interfaces), and optimizes it. `eval.go` runs SSA over a heap model, for tests. |
| `mir` | Selects instructions, allocates registers and encodes amd64 and arm64 machine code (`CompileAMD64`, `CompileARM64`, `CompileWith`), both on every target. |
| `abi` | The contract between the code and the VM: the context block (`Context`), the exits, and the value encoding (`Encoding`), given as data. |
| `asm` | The two assemblers. |
| `ssacode.go`, `arena.go`, `exit.go`, `workspace.go` | Placing code (`SSACode`, `Arena`), entering it, reading its exits (`ExpandCall`, `ExpandGoCall`, `ApplyExit`), and the compiles' reused storage (`Workspace`). |
| `raw.go` | Placing and entering machine code another compiler made, a regular expression's (`RawCode`, `enterRaw`). |
| `barrier.go` | The Go runtime's write-barrier flag, which native code tests where it stores a Go pointer (see [The write barrier and the marking rule](#the-write-barrier-and-the-marking-rule)). |
| `verify` | A module of its own that checks the code `mir` makes for both targets against `golang.org/x/arch`'s disassemblers, and `jitprof`, which joins a CPU profile with the code. |
| `entry_amd64.s`, `entry_arm64.s` | Entry from Go (`enterSSA`, `enterRaw`), the calls of Go native code makes (`callGo`), and the store of a Go pointer through Go's barrier (`storeRef`). |
| `memory_unix.go`, `memory_windows.go`, `memory_windows_amd64.s` | Executable memory: `mmap` and `mprotect`, `VirtualAlloc` and `VirtualProtect`. |
| `fault_windows_amd64.go`, `fault_windows_amd64.s` | Windows' handler that gives Go a fault near address zero in native code as the program's own (see [The execution boundary](#the-execution-boundary)). |
| `cache_amd64.go`, `cache_arm64.go`, `flush_darwin_arm64.s`, `flush_linux_arm64.s` | The instruction cache's maintenance (darwin's by `sys_icache_invalidate`, `memory_darwin.go`). |
| `fetchsync.go`, `fetchsync_linux.go`, `fetchsync_darwin_arm64.go`, `fetchsync_windows.go`, `fetchcheck_on.go` | What placed code waits for before any thread may fetch it: the pages that never ran, the process's threads synchronized (`membarrier`, `thread_get_state`), and the record the `quickjs_verify` tag checks it against ([docs/instruction-sync.md](../../docs/instruction-sync.md)). |
| `coderange.go` | An arena's code ranges: reserved for its budget, committed and decommitted a chunk at a time, the chunks' liveness words the walk reads (`CodeWord`), the spare chunks. |
| `memory_darwin.go`, `libsystem_darwin_arm64.s` | darwin's code in MAP_JIT memory, written in a thread's window (`pthread_jit_write_protect_np`), reached without cgo; a megabyte a chunk. An ad-hoc-signed binary needs no entitlement; a hardened-runtime process is refused, entitled or not (`policy_darwin.go`). |
| `policy_darwin.go`, `policy_linux_arm64.go` | Each OS's policy for executable memory. |
| `jit_disabled.go` | The stubs for builds and targets without the tier. |
| `internal/vm/jit_tier.go` | Tier-up from the register interpreter: sampling, entry at calls and by on-stack replacement, invalidation, what exits teach. |
| `internal/vm/jit_native.go` | The compile (`jitRegFor`), the register code's cache, running code on a register frame and its exits (`jitRegRun`), the calls of Go made on it. |
| `internal/vm/jit_feedback.go` | `jitRegFeedback`, the builder's feedback by register pc. |
| `internal/vm/jit_call.go` | Native calls between register functions: links, call sites, levels, unwinding. |
| `internal/vm/jit_inline.go` | Finishing inlined register callees at an exit. |
| `internal/vm/jit_frame.go` | What Go makes on a register frame for native code: cells, closures, rest parameters, arguments. |
| `internal/vm/jit_runner.go` | The IR's evaluator over a register frame, the VM its runner (`RegLowerCall`), and running a register instruction whole (`regWhole`). |
| `internal/vm/jit_args.go` | Callees that keep their arguments, inlined with their call's arguments, forwarders' `apply` among them. |
| `internal/vm/jit_bg.go`, `jit_snap.go` | Compiling register code in the background, and its feedback asked ahead (`jitRegSnapshot`). |
| `internal/vm/jit_bigint.go` | BigInts' operators learned at exits and made natively or by calls of Go. |
| `internal/vm/jit_elem.go` | Elements' kinds learned at exits: typed arrays, strings, reads by name. |
| `internal/vm/jit_freq.go` | Call frequencies from the feedback dispatcher's counts (`Frequency`). |
| `internal/vm/jit_gen.go` | A loop's step over a register generator, and calls of its `next`, natively. |
| `internal/vm/jit_loop.go` | Built-ins' callback methods made loops of the code's own (see [Array loops](#array-loops)). |
| `internal/vm/jit_ops.go` | Other operations native code makes from what the feedback answers of them. |
| `internal/vm/jit_typed.go` | Typed code's twins, compiled at their module's link, and their feedback: the heap, Math (see [Typed code](#typed-code)). |
| `internal/vm/jit.go`, `jit_ssa.go` | What the register pipeline's files build on -- the JIT's state, the code cache, budgets, links, contexts, calls of Go, the pools, and the feedback's sites and seen cases (`jitFeedback`'s state, which `jitRegFeedback` reads). |
| `internal/vm/jit_leaffast*`, `jit_bigleaf*` | The VM's routines native code jumps to for leaves and BigInts' operators (`LeafFast`, `BigFast`). |
| `internal/vm/jit_background.go`, `jit_snapshot*.go` | Compiling in the background, and the snapshot of the feedback that `jitRegSnapshot` answers from; `jit_snapshot_gen.go` is generated from `jitRegFeedback`'s methods. |
| `internal/vm/native_feedback*` | The native handlers' feedback dispatcher, which a runtime that runs the JIT is given (generated by `internal/vm/internal/nativegen`). |
| `internal/vm/jit_disabled.go` | The stubs for builds without the tier. |
| `internal/regexp/native_*.go` | Regular expressions' machine code: the generator (`native_gen.go`), its macro assembler for both machines (`native_masm.go`), character sets (`native_sets.go`), what the RegExp routines read of a pattern (`native_fast.go`), and entering and placing it (`native_jit.go`); `native_off.go` without the tag. See [Regular expressions](#regular-expressions). |
| `internal/vm/jit_regexpnative.go` | The VM's host for pattern code: the arena and the budget. |
| `internal/vm/jit_regexpglue*.go`, `internal/vm/regexproutines`, `internal/vm/internal/regexpgen` | The routines of RegExp's built-ins -- exec, test, and String.prototype's replace, replaceAll, match, split and search of a RegExp -- laid for amd64 and arm64 by `regexpgen` and linked into the binary, and their state: a runtime's scratch (`jitRegExpScratch`) and a realm's pools of results (`jitRegExpRealm`). See [Regular expressions](#regular-expressions). |
| `internal/vm/jit_stringroutines*.go`, `internal/vm/stringroutines`, `internal/vm/internal/stringgen` | The routines of a string's `+`, of its search and its cuts, and of Array.prototype.join, laid for amd64 and arm64 by `stringgen` and linked into the binary, and their state: a runtime's scratch and pools of strings (`jitStringScratch`). See [Calls of Go](#calls-of-go). |

**Where the VM's files sit.** Package vm's functions are laid out in
file-name order, then all its closures (AGENTS.md), so the JIT's files,
`jit.go` and `jit_*.go`, move every function after them: the native
handlers' Go side (`native_*.go`), the register interpreter's
(`reg_*.go`) and the call path's (`vm_*.go`). The names do not keep that
code in place; the layout lock does: its pad J sits before
`jit_leaffast.go` and anchors the JIT's calls of Go (`jitGoDirect`), and
JL before `jit_leafgo.go` its leaf calls (`jitLeafGo`), in the
configurations with the JIT, pads Q and W hold the register
interpreter's loop (`runReg`) and its calls (`rhCallW`), and B holds
`callObject` (`layoutlock.txt`). Every function comes before every
closure, and the package's assembly -- the native handlers' block among
it -- after the closures, so a function added to any of them moves those
too, which only H's pad holds for the handlers' block. A change to a JIT
file is therefore followed by `go generate ./internal/vm`, as any change
to package vm, and `TestLayoutLock` fails until then.

## Register code and its lowering

A register function's frame is a window of registers in the VM's stack:
register 0 holds the function, 1 its this, and the parameters follow from 2.
Its instructions name registers as their operands
(docs/register-interpreter.md, "Instructions"), and a call's operands are a
run of registers, a window of the callee's, which the interpreter's call
makes the callee's frame. `compile.LowerReg` lowers a function's register
code into the slot IR; `LowerRegHot` lowers one its callers have shown to be
hot, and `LowerRegInline` one for native callers or for inlining; each
has a form with hints (`LowerRegWith`, `Hints` by register pc), what the
function's code learned at its exits (see [Feedback](#feedback)). Code
compiled at a function's first call (`bytecode.RegLater`) keeps the names,
constants and property sites it adds in its `RegCode`, which the lowering
reads in place of the function's (`regView`). The three kinds differ only in
what they refuse -- a callee's refusals are an entry's and more, and an
entry's program of host operations alone is refused where a callee's is not
-- a method call whose cache has held a built-in the build makes a loop of
(`Hints`' `LoopCalls`, which the VM takes from its call caches,
`jitLoopCallsTake`) counting as a loop, so that a function whose work is a
forEach's or a map's callbacks is compiled and learns the loop at its calls
of Go -- so `LowerRegKindsWith` lowers a function once for all three, each kind's
refusal the one its own lowering gives, at the same check, and the program
the kinds that take it share the one each would have been lowered to alone
(`LowerRegForwardWith`'s, which a forwarding callee is lowered to, differs,
and is lowered apart). The VM lowers a function's program once for the
kinds that share it and keeps it (`jitRegLower`, `jitRegLowerKinds`,
`regLowered`, a `jitLowering` by the function's key, which counts a
program the kinds share once), checked
once as it is lowered (`ir.Program`'s `Validate`, which marks it `Checked`:
the builder checks such a program no more, neither at each build nor at
each ask to inline it, `InlineCalls`): its own compiles and every
caller that inlines it take the same program, never changed once lowered,
until its code learns a hint, whose lengths the lowering compares at each
ask, and it is lowered anew (`regLowering`, `relower`).

**Slots.** A register is a slot: the program's first `Regs` slots are the
frame's window, register 0 the function, 1 its this and the parameters from
2 (`ParamBase`). The captured bindings' slots follow them (`UpvalueBase`),
and then the scratch slots the expansions below use, which no state holds.
There is no operand stack: every state's `Depth` is 0 and `StackSize` 0. An
exit's records write registers, and its PC is a register pc. `Live` is a
backward liveness over the registers -- each Host's by its register
instruction, a register a closure captures live throughout, a handler's live
registers live at every instruction it guards but the register a throw gives
what it throws (the handler's `Reg`, which `regCatch` writes on the way, as
V8's liveness kills the accumulator, the exception's register, on a handler's
edge -- a catch's binding counted live had been merged at its try's loop's
header for the states alone and boxed there at every turn), a loop's step's register not
written at the loop's end, and every instruction of a register instruction's
lowering live as its first, where an exit inside it runs it again -- so an
exit writes only the registers the interpreter may read. Each instruction's
set is a persistent bitset (`ir.Liveness`), a tree of 64-slot leaves under
nodes of 16 that the instructions' sets share: an instruction's set is the
next one's with what it writes taken out and what it reads put in, which
copies only the nodes on their paths. The dataflow runs over blocks, each
block's set at its start found again from its successors' with a worklist
until none changes, then each instruction's from its block's end
(`liveRegs`). A program keeps the dense rows instead where they are the
smaller, as they are for most functions of a few hundred registers or
fewer; a dense row at every instruction would make the liveness of n
registers and m instructions n·m bits. The builder asks a set's slots
(`Liveness.Slots`) and the slots two sets tell apart where their trees
differ (`Liveness.Changed`). Under `WithNodeQuirks`, a sloppy function's
parameters stay live throughout too (`Hints.KeepParams`): legacy
`Function.arguments` can read them at any call, even when its body never
reads the parameter. Native and inlined frames therefore reconstruct the
current parameter values before reflection runs. A call that does not
exit runs reflection too, while the parameters are in machine
registers: where such a function assigns a parameter
(`ir.Program.HomeParams`), each assignment is written to the
parameter's frame slot as well, as a captured local's is where it has no
cell of its own, and Function.arguments reads it there. How many arguments
the function was given is read from its caller's call (docs/calls.md, "What
`f.arguments` reads"). An entry reads such
a parameter as it does such a local too, from its slot as from a cell
(`loadHome`): a reference read there is held by the slot, and
one copied before the assignment and still used after it is kept
in a keep cell, as any whose cell a store may write is. An entry's plain
load of a slot is held there for good. A `quickjs_verify` build
panics where a value read so is in a slot the code writes
(`checkSlotStores`).

**One register instruction, one or more IR instructions.** Most register
instructions are one IR instruction with their operands named: `add r4, r2,
r3` is a `Binary`, a compare-and-branch a `Branch`, a property's read a
`PropertyRead` of its register. The fused ones are several, of the same
origin (`ir.Program.Origin`):

| Register instruction | Its expansion |
|---|---|
| `add_prop` | the property's read, the addition, or the step of a `++`, and the store |
| `add_index*` | the element's read, the addition, or the step of a `++`, and the store |
| `get_index_pre`, `get_index_post` | the step and the read into scratch slots, then both registers written |
| `get_method_w` | the method's read, then the receiver and the method copied into the call's window |
| `char_code_at` | the method's permission and the code unit |
| `new_object_lit` | the object and its fields |
| a compare with a captured bound | the bound's read and the compare |
| `jtypeof`, a switch's cases | the tests and their branches |

`get_prop_next` and its following `get_prop` lower as two independent
property reads, each with its own origin, feedback site and frame state.
Their combined dispatch and omitted intermediate store belong to the
native interpreter; an exit from compiled code can resume at either read.

A property's value is read as a number where what uses it asks for one --
arithmetic, a comparison, an element's index -- which the lowering finds
by a scan back over the code (`selectNumericProperties`), and as a
reference, tagged, elsewhere. A store, an element's as a property's, takes
its value as it is: a property read only stored stays tagged, where read
for a number it would leave native code at every other value it met. An
element read only stored keeps its numeric read, which reads the element
by its cell once its guard has failed (ssa's `referenceReads`).

Where a register instruction's operands are a run of registers that is not
where its result goes -- `new_array`'s elements, `concat`'s parts -- they
are copied to scratch slots first, which the operation reads as a run of
operands. A part's conversion where it is -- `to_string`'s, `str_part`'s -- that
only a concat of more parts reads, itself or a copy of it in the concat's
run, and that is not live past the concat, is a `StringPart`
(`regStringParts`): a check that it is a
primitive, which the concat converts the same, not a call of Go of its own.
What the lowering leaves to Go whole -- a call, a cold operation
-- is one `Host`, alone in its origin: Go runs the whole register
instruction. Where Go can run it on the frame and the registers it reads
and writes are known (`compile.RegAccess`: up to four read, the fourth at
`ir.Instruction`'s `Fourth`, one written; a plain call's receiver register
written by the call, not read)
-- a for...in's or a for...of's cursor, an object's or an array's spread, a
spread call, a computed key's definition, a private name's making and its
methods', a private member's definition, super's reads and writes by name
and by a computed key and super's base (their receiver register 1), a derived
constructor's result -- it is a whole Host (`ir.Instruction`'s `Whole`), its
operands the registers it reads and its result the one it writes, which
native code calls Go for and goes on after (see [Calls of
Go](#calls-of-go)). So is what the builder leaves to Go of an operation
whose operands are its register instruction's own, the only instruction
of its origin (`ir.Instruction`'s `WholeOperands`): a literal's field
whose definition the feedback does not plan, a destructuring's step or
rest, a private member's read or write its site's cache holds neither a
field nor an accessor of, a `get_length` whose guard has failed -- a getter's, an arguments
object's of a shape the realm's arguments objects do not have. A private
member's read or write (`get_private`, `set_private`) is a property's read
or write of the key its register holds (`ir.Instruction`'s `Private`), made
natively for the shapes its site's cache holds of the key. A call,
`call_w`'s, `call_method_w`'s or `new_w`'s, and a `typeof` are Hosts of
their own kind (`ir.Instruction`'s `Window`), which the builder makes
natively from what the feedback says (see [Calls of Go](#calls-of-go) and
[Native calls](#native-calls)). So is a call in tail position
(`tail_call_w`, `tail_call_method_w`, `ir.Instruction`'s `Tail`): made as
the ordinary call while the stack is shallow, natively or by Go, as the VM's
`rhCallWT` makes it, native code going on after it. Its built-in target is
read from the same call-site cache as an ordinary call's, so intrinsics
and leaves use the same specialization and target guards in tail position.
Deeper, where the interpreter gives the frame to the callee in place
(`regTailTo`), a call of
the function the frame runs (register 0's object: the closure is one for all
the functions of a template) is a jump to the code's start (`ssa.OpTailSelf`,
`ssa.TailWindow`): the window's function, receiver -- a method call's,
undefined for a plain call -- and arguments written to the frame's
registers from 0, undefined in the rest, the receiver to the VM's frame too
where Go entered the code with it (`abi.Context`'s `FrameThis`), which
`load_this` reads. An arrow's register 1 is the this it captured, which a
call of the arrow itself keeps, the VM's frame's receiver with it
(`ssa.TailArrow`); the receiver staged is the call's all the same, for a
jump to another function's code (below), whose receiver it is: an arrow's
own staged there had a method an arrow called in tail position, deep in
Babel's traversal, run with the arrow's this. The jump goes to the
start's poll (`ssa.TailPolled`), so that a recursion through such calls is a
loop in the frame, as many calls deep as it likes. That is strict code of a
plain function, a method, an arrow, a getter or a setter (`ir.Program`'s
`TailOwn`) -- not a sloppy function's, whose frame the interpreter gives up
for one of the callee's own, its `f.arguments` reading its count from its
caller's instruction -- that keeps no arguments and whose registers no
closure captures, or captures in cells of its own (`ir.Program`'s `Cells`,
`ssa.TailCells`) in a native callee's frame -- whose cells are closed, no
slot of the frame shared, and which its start makes anew, the jump going
to the entry block that makes them; one Go entered has them open on the
frame, and Go makes that call; nor in a build that inlines the closures
the root gives its callees (the builder's `provisional`, `given`) where it inlines the call's callee, whose
plan a jump taking such a closure made would break -- in a frame the
interpreter would give up: Go's entry says
whether, by the frame's kind (`abi.Context`'s `TailFrame`), and a native
call of such a function sets it at every call (`ssa.CallSite`'s `Tail`), not
for a construction, so that no frame reads a flag an earlier one left in the
context. In a native callee's frame, a call there of another of the
functions the call has (its native call sites, `OpTailSelf`'s `Calls`) is a
jump to that function's code with its window in this one's place (`mir`'s
`tailJump`): its registers the call's function, receiver and arguments up to
its parameters, undefined past them, as a native call writes its callee's
window -- its temporaries, which it writes before it reads them, left as
they are -- the context this one -- its closure, its captured bindings
(those of the window's function), `TailFrame` for its own calls -- its room the callee's window's, a constant,
as a native call's (below); the jump goes to the callee's tail entry
(`ssa.Func`'s `TailEntry`, `mir`'s `windowTailJump` and `tailEntry`, its
link's body), a routine that makes what its call entry makes past the
window, of its own code's constants -- its operands' address, the VM's
stack's top and high water -- and its bindings past its parameters
undefined, as its call entry does, then goes on at its start, returning
where this frame would have: two functions calling each other in tail
position run as deep as they like in one frame, natively. A learned
function whose link has no body -- not compiled yet, or let go of by the
cache -- is made by the handlers in the frame's place (`linkTail`, as a
callee no site learned is; docs/calls.md), where it had left at the
jump's guard. A call of the
function itself writes its bindings and leaves its temporaries so too. A
register callee that keeps its arguments (`ssa.CallSite`'s `FrameArgs`) is
given all of them and their count in the context, now its own, as a native
call gives them (`abi.Context`'s `Args`), copied from the operands staged
past its function and receiver: left to the interpreter, a React render's
`createElement` called in tail position deep in the stack had left native
code at its every call, 4,492 times a render. A call there through
`Function.prototype.call` of a function the site learned (`ssa.CallSite`'s
`Via`) jumps to that function's code too, its window one register on --
`f.call(x, ...)`'s function given up, `x` its receiver -- as does one at a
site that met several (`genericVia`), through `f`'s link, the operands
staged one down so that `f` is the call's function and `x` its receiver;
`f` is given its link (its hint) at a call of Go through `call` and at a
host exit at one (the VM's `jitRegViaLinkAt`), which no call of `f`
itself may have given it -- and a call of
any other function, past those the site learned, generic or not, or at a
site that learned none (its call of Go's site, which the feedback gives
the caller's environment and realm, `ssa.CallSite`'s `GenericEnv` and
`GenericRealm`), jumps through the callee's link as a generic call finds
it (`genericWindowTailJump`): the hint table's link, to its tail entry
(`LinkBody`), where the link allows a generic call and no arrow's this, and
Go's way otherwise -- as V8's code calls what its feedback has not seen
through its `Call` builtin. In a frame Go entered, Go gives the frame to
such a callee first, as below, and writes back to the context the closure
and the link its checks found, which the jump goes on with
(`CallClosure`, `CallLink`): left to Go there, a chain that one exit had
sent into a frame Go entered left native code at each of its calls after.
A call through `Function.prototype.call` in such a frame is given to its
`f` the same way, its operands staged one down for Go's call and back up
for the window's writes (`goArgsShift`). With the generic call through
call (above), Web Tooling's espree left native code at 28,091 calls in
tail position a run where it had at 40,890, acorn at 23,697 for 30,137. Such a call had been a host exit at every
call, which a compile for what it learned did not end: Web Tooling's
esprima made 98,000 a run, 600 now. A call there of a built-in native code answers itself
-- an intrinsic, `charCodeAt`, `fromCharCode`, a substring's, a leaf's or a
via-leaf's -- is made as an ordinary call, at any depth, its result
returned: it runs no script and makes no frame, so the code keeps none the
interpreter would give up, and a guard's failure or a refusal leaves at
the call for the interpreter's tail call. Any other built-in, which a
native callee's frame calls by Go where the stack is shallow, it calls by
Go deeper too, Go giving the frame up (`ssa.TailGo`,
`jitRegBuiltinPutOff`, [Calls of Go](#calls-of-go)). Not a stack code callee that
keeps its arguments, an arrow reading its this, a sloppy one given the
global object, nor, in the stack form's code, a call in a frame Go
entered (its context not `LiveCall`), which the interpreter gives up. Register code's call in a frame Go entered -- the
VM's frame, which names its function, receiver and code for Go at every
call of Go the code makes, at its exits and in a stack trace -- makes one
call of Go first, past the room's check (`ssa.GoTailTo`, the VM's
`jitRegTailTo`), which rewrites that record as the interpreter's own call
does (`regTailTo`, `regTailGives`): the frame's captured registers closed,
its function, receiver and code the callee's, the run's code the callee's
from then on (the run's `given`, which nothing else sets: a
deoptimization, a loop's code replaced, a reentry, a nested run leave it
alone), the context the callee's code's (`jitRegContextFor`, which the
run's entry writes too, the window's base among it), the frame's
function's run counted as ended at the call (`regTickTail`) and the work
to the call its code's -- no stretch of its own, as no exit and no entry
ends or begins one; then the jump is made as in a native callee's frame
-- but for the window's function, which it takes from the operand it
staged for Go, not from its own header's `CallCallee`: Go has laid the
callee's frame there, its operands' first the callee's, and the caller's
header words are no longer where its code would read them.
As V8's callee pushes its function into its frame as the jump
enters it, the record is rewritten at the jump, not found later from the
context. Go refuses where its own call would not enter the callee's code
at once (`jitRegEnter`: invalid or not cached, due to be compiled again,
not called natively, a compile to install, too few contexts) -- but not
for code judged slow at its entries (`entrySlow`), which prices Go's
entering code from the interpreter, and which the jump, like a native
caller's call, does not do -- where the interpreter would not give the
frame in place, for a run Go did not begin at an entry its continuation
runs (`jitRegRun`), one
begun at a loop's header, and for a call due to check the interrupt: the
call then leaves at its exit, as before. Any other call
there leaves for the interpreter (`ssa.OpTailRoom`'s, or `OpTailSelf`'s
exit), so that native code keeps no frame a tail call gives up, and the
frame ends after it. A call of Go native code makes (`jitRegGoCallOn`) whose
callee's frame the interpreter gave to the callee's callee in place runs
that frame again there (`regRerun`), as the interpreter's own call does
(`regMissEnd`), never leaving it to a frame further out. A `wrap` -- `x op
y`, the second argument of the `asUintN` or `asIntN` call right after it,
which the interpreter makes with the call at once -- is the operator alone,
the call made after it as any call, which native code makes of the
operator's low bits (see [BigInts](#bigints)). A return, a suspension and a
throw the function does not catch are plain Hosts.

`regexp_lit` that calls -- `/x/.exec(s)`, `/x/.test(s)` -- is the literal's
RegExp from its pool, its method read, both in scratch slots, the argument
copied past them, and the call of the method in that window of scratch
slots, a `Window` Host ending the origin (`compile`'s `regexpLit`); the
window's registers, R[A] and R[A+1], are not written, and where they are
live past the instruction it is Go's whole. One that does not call is the
literal and the read, copied to R[A+1] and R[A] last, for the
`call_method_w` after it, a leaf's call of the realm's `exec` or `test`.
A `call_method_w` that makes its first argument a RegExp literal
(`RMarkLitArg`: `s.replace(/x/g, "")`, `split`, `match`) is lowered the
same way (`compile`'s `litArgCall`): the literal's RegExp from its pool
into a scratch slot, as `new_regexp`'s, the rest of the window copied
around it, and the call in that
window -- a replace's leaf where its template is a string constant, the
call of Go otherwise -- each giving the RegExp back to the pool where the
built-in kept nothing of it (`jitRegLitArgMade`, `jitRegExpLitDone`).

**Loops, one header each.** Register code's loops test at their end: a
jump to the test, the body, the test and its branch back to the body, one
branch a turn for the interpreter, whose back edge -- where on-stack
replacement enters -- is that branch's, to the body's first instruction.
Lowered as it is, such a loop has two ways in, the jump's into the test and
the entry's into the body, and no header every turn passes: what it carries
was merged at the test too, in phis of no loop's header, which no loop pass
treats as the loop's. So the lowering puts a copy of the test in place of
the jump (`compile`'s `loopTest`, `lowerLoopTest`), its branch the other way,
to the loop's end, as compilers rotate a loop: the body's first instruction
is the one header, its ways in the entry's and the copy's. The copy's
instructions keep the test's origins, each origin's together after a `Nop`
of the jump's, and `ir.Program.Starts` maps a register pc to its own
lowering, not the copy (`At`). A test that suspends, steps an iterator or is
in another handler than the jump is not copied.

The test is what the jump reaches up to the last instruction that goes
back to the body (`lastBackOf`), each instruction going on only forward
-- or to the body, as an `||` in the test does, which had been copied to
its first branch to the body only, the copy going on into the test's
rest, a second way into the loop. It ends in one of three ways into the
body: a branch back to it, made the other way in the copy; a far branch,
where the body is past a branch's 16 bits of offset -- taken to a jmp of
32 bits to the body, past a jmp to the loop's end -- made the other way
to that jmp to the end; or a jmp to the body that the test goes on to,
where a loop has no test (`for (;;)`) or its test ends in a branch out of
the loop, which the copy goes on into the body as the test did. A jump of
the copy's to that jmp goes to the body. Typed code's loops are rotated
alike (`LowerTyped`). So the builder's mark of a loop's header, a
backward branch's target, as V8's `BytecodeAnalysis` takes a `JumpLoop`'s
target, names a header that every way into the loop from the code before
it passes, as V8's bytecode generator lays every loop
(`LoopBuilder::LoopHeader`: "The only entry into a loop must be the loop
header"); an entry block inside a loop's body -- where Go goes on after
an instruction it ran, a handler's, a generator's -- is a way in of its
own, which V8's code has no counterpart of. Before the far branch and
the other two were taken, a loop of 8,000 statements, its body past the
branch's reach, had been entered at its test after its body and at its
body by the back edge, neither on every way into the other: no loop pass
saw it, and its 16,000 string additions were calls of Go, not a string
builder's appends.

**Comparisons' booleans.** Register code makes a comparison's value a
compare-and-branch to two loads of the booleans, which the interpreter
runs as one branch; lowered so, the value was a phi of two constants that a
test of it -- an inlined callback's result -- branched on again. Where
nothing else jumps into the loads, the lowering makes the compare-and-branch
the comparison's `Binary` to the register -- or, where the branch's way
says to negate it, to a scratch slot and its `Not` to the register, the
origin's one write last, as the atomicity rule below has it -- and the
loads and the jump past them `Nop`s that native code falls through
(`boolBranch`): a branch on
the value is a branch on the comparison, and the comparison, the moves of
its register and what reads it are one block, where an arithmetic
operator takes the boolean as its number natively (`Instruction`'s
`Bools`, `markBools`) -- a jump past the loads
began a block at their end, and Emscripten's `(a < b) | (c < d)`
deoptimized at the `|`.

**A branch of a known condition.** Where the build finds a branch's
condition, a negation, a comparison or a `typeof` test known
(`ssa/known.go`), it goes the one way: the edge not taken is cut and what
only it reaches is not built (`foldBranch`, `reached`), so that where the
ways meet a variable is the taken way's value and no phi. Known are
constants and what is boxed from one, an inlined construction's receiver
and its `new.target`, both objects, and a phi whose operands all answer
alike; a phi of a loop's header, whose way around is not built yet, is not.
It is inlined callees that have such branches: a parameter not given
(`b === undefined`), an argument given as a constant, a parent that returns
nothing in
`Parent.call(this, x) || this`, or that with
`_possibleConstructorReturn(this, ...)` around it, after which the
constructor's variable is the receiver again and not a phi of it and the
parent's result. A loop's test before its first turn that lets it in is
kept: nothing is left out with it, and a loop that follows would find its
guards made on every way to it and not be peeled, losing the loads its copy
takes out. A peeled loop's own blocks are filled before its copy: where the
copy never goes on to them, their header has its own way around as its one
predecessor, and they are dropped there, with the edges out of them
(`leaveLoop`), so that no read past the loop asks a slot of them, around and
around. Any other block filled before its entry was found cut is taken out
once all are filled (`leaveUnreached`).

What is boxed from a number is neither undefined nor null, and `a[i] ===
undefined`, `a[i] == null` or `typeof a[i]` of an element read for its number
folds by that. The read is what makes it so: it leaves native code for
anything but a number (mir's `elemread`: the index in range, the element's
bits a number's), a hole, an element of another kind and a read past the end
included, so that the value past it is a number whatever the array holds
since. A read whose array has given another kind of value is a load of the
element's cell and nothing is known of it, nor of an element Go reads, of a
parameter, of a slot of the frame. Code entered at a loop builds nothing
before it and takes its slots from the frame: a condition asked there before
the loop is not folded in it, as the frame may come from the way the first
build cut (`TestJITFoldsElementReads`, `TestJITFoldsNotWhereALoopIsEntered`).

**What a call writes.** A register call, and an instruction Go runs whole,
writes its result to a register, not to the operand stack: the choice of
the element reads made as numbers (`selectNumericProperties`), backward
from their uses, takes that register as written there, so that the
result's uses are not the uses of what the register held before -- a
function table's element, called and its result ORed with 0 in the same
register, was read as a number and deoptimized at.

**The atomicity rule.** An exit anywhere in an origin's instructions runs
the register instruction again from its start, in the interpreter. So
nothing may leave once something of it has committed (`Program`'s
`CommitsAt`): a register written, memory changed, code run -- a property's
read may call a getter, a store a setter. A field defined on, or a write to,
an object the origin itself made in a scratch slot commits nothing: an exit
before the object reaches a register makes another. An expansion puts what
may leave first and writes its registers last; where a commit cannot come
last, what follows it is `Generic`: it never leaves, what it does not expect
being Go's to make. `add_prop`'s addition and store are Generic after its
read. `ir.Validate` enforces the rule -- a jump only to an origin's first
instruction, a Host alone, every instruction that may leave before any that
commits but the Generic -- and `Evaluate` checks it as it runs: a Generic
instruction whose check fails after a commit is `ErrGeneric`, unless a
`Runner` makes it. The builder keeps the rule too, as it builds (see [The
SSA build](#the-ssa-build)).

**What the tier takes.** The VM compiles plain functions, methods, arrows,
getters and setters, and classes' base and derived constructors, whose
register code is of the form's own layout (`jitRegTakes`): their frames are
the call path's, an arrow's this, a constructor's object or a derived one's
uninitialized this in register 1, as the interpreter has them. A leaf's
body, which the interpreter's calls answer without a frame, is compiled for
the calls that make one. A generator's, an async function's and top-level
code's are compiled too, and entered only where they can be (see [Tier-up
and on-stack replacement](#tier-up-and-on-stack-replacement)).

**Refusals.** `LowerReg` refuses a function kind it does not take, direct
eval, a function that needs the scopes it was made inside -- the objects of
`with` statements, the variables a direct eval declares -- which no native
frame has (`bytecode.Function`'s `NeedsScopes`: it looks a name up in them,
or makes a function that does; no link lets a generic call make it, and it
is no call's target, known by its object or by its code alone:
`jitRegLinkFlags`, `jitRegTargetFree`), an arguments object the frame cannot own (`compile`'s
`argumentsOwn`), an instruction it has no lowering for, a function of host
operations alone at its entry (`HostOnly`) -- a call in tail position
counts as a loop, since native code may make it
a jump to the start -- and a program past the slot budget: registers,
captured bindings and scratch slots together within what a slot's number
names (`abi.MaxSlot`). A function of host operations alone is lowered all
the same for native callers (`LowerRegInline`) or where a call it makes
would be native (`LowerRegHot`, `jitRegCallsNatively`): compiled for that
alone, it is worth its code. A call is native where its callee is the
function itself, has no code and is not warming (its native callers' first
call compiles it), or has code native callers call -- not code they call no
more (`notNative`), whose calls native code Go entered would make through
Go. A register function has no parameter prologue -- its defaults are
ordinary code over its registers -- so none is refused for one. A panic in
the lowering is a refusal (`lowerRegRecovered`). `v8bench -jitreport`
prints, after each benchmark, what the JIT refused or never tried, with why.

**The evaluator on a register frame.** `vm.RegLowerCall`
(`jit_runner.go`) runs a call's register frame by the IR's evaluator
over its program, `EvaluateHost` given a `Runner` backed by the VM
(`regRunner`): what the evaluator would leave at -- a host operation, a
guard that failed, a Generic instruction's slow path -- the VM runs on the
frame's real registers, the whole register instruction, by the interpreter's
own handlers (`regWhole`: its handler from `regTable`, and its slow function
from `regSlowTable` where the handler leaves it that), exceptions to the
frame's handlers by `regCatch`; where the evaluator leaves for good -- a
return it cannot make, the budget -- `runReg` goes on with the frame from
that register pc. Inside an expansion it runs the instruction whole only
where nothing of it has committed; and where the program's lowering of the
register pc it goes on at is a lone `Nop` of an instruction another's
lowering did the work of -- `boolBranch`'s loads and jump, which a
compare-and-branch run whole goes on to without its value written -- the VM
runs those too, as the interpreter does, to where the program does its
instruction's own work. That is what native code's exits do too
(see [Exits and deoptimization](#exits-and-deoptimization)), so the IR's
evaluator with the VM as its runner (`RegLowerCall`) checks the lowering
and the exits' contract without a backend
(`TestJITRegBoolWholeRun`).

## Feedback

The builder asks its feedback (`ssa.Feedback` and the optional interfaces
beside it) at each site, by the program's PC; the VM's answer for register
code is `jitRegFeedback` (`jit_feedback.go`), which reads each
instruction's origin, its register pc, and answers from two sources.

**The interpreter's caches.** The register interpreter fills them as it
runs: a property site by its register instruction's C (`add_prop`'s read and
store share the store's site), a global's by its name and C, a call's shape
by its operands and its target by its C (`regCalls`), a literal's site,
`instanceof`'s. With the JIT on, a property site's cache also keeps the
shapes it held before the one it holds (`propCache.seen`, `jitNoteSeen`),
which a compile takes for up to `jitPropertyCases` (4) cases
(`jitRegSeenFeedback`). `Property`, `Accessor` and `StringProperty` answer
from the cache and what the code learned (`megamorphicOf`, `deepCasesOf`,
`accessorOf`, `stringPropertyOf`). A call's site answers its callee from its
first compile, a leaf's (`Leaf`) included.

`instanceof`'s site is its read of the constructor's `Symbol.hasInstance`,
and `InstanceOf` answers from it as `Property` does from a read's, where no
global or captured binding names the constructor (`regDefined`): a
parameter's, as in the `_classCallCheck` of a class compiled to a function,
or a captured binding's in code that several functions of one template run,
which each captured their own (`jitApart`). It gives the layouts the site
has met, up to `jitPropertyCases` (`instanceOfLayouts`), each of a
constructor with a plain `prototype` of its own and the realm's
`Symbol.hasInstance` found on its prototypes. An ordinary function owes its
`prototype` until something asks for it: the operator makes it before the
site notes the layout (`instanceOfAt`, and `jitRegInstanceOp` at an exit),
so that no site holds the layout of a function that owes it still, which
would leave the site to Go. The code checks the
constructor has one of them and is a function not bound (`OpUnbound`, which
no layout says: an object made on `Function.prototype` and a bound function
may be laid out as a function is), that the function found is still the
realm's, reads the prototype property anew, and walks the value's
prototypes. A check that fails deoptimizes, as a property read's of its
receiver's layout does (`jitRegInstanceOp`): the site learns the layout, or,
past `jitPropertyCases` of them, for a layout it had, or for a constructor
that is no function or is bound, is Go's, called from native code, from the
next compile on. A site compiled before it met anything is Go's too, and
compiled again once its cache holds a layout it answers for
(`jitInstanceOfLearned`).

**What a function captured.** The functions of a template share their
closure and their feedback, but each has captured bindings of its own. An
answer read from one -- an `instanceof`'s constructor, a construction's or a
`G.call`'s function, the receiver of a read not yet run, a typed array's
element type -- is of the function the inlined call checks it calls
(`jitFeedback`'s `callee`, `jitCaptures`), so that two of a template's
functions inlined in one caller are each compiled for what it captured
(`TestJITBackgroundInlinesAsOnTheSpot`'s `jitCapturePrograms`). Where no call
says which function runs -- a function's own code, a callee known by its code
-- it is of the one that ran last as the code was asked for (`someCaptures`):
a guess, which the code checks. A constructor, a function or a receiver's layout that is another
leaves native code or takes the call's next case, and an element of another
type is read as its array's type says or by Go.

**Call caches across turns.** A call site's cache holds its callee strongly,
and so a turn's end, and the first back-edge check after each of the
collector's cycles (`releaseRegCallsAtCycle`), empties the call caches of
the templates filled since (`releaseRegCalls`; the paths that fill one put
its template on the list, `regCallsHold`), keeping each site's callee as a
weak pointer on its template (`regSeen`), as V8 holds call feedback weakly
(docs/register-interpreter.md, "Inline caches and feedback"). The JIT reads
a template's call sites through `regCallsRestored`, which fills an empty
entry again, once, from a callee still alive, and puts the template back on
the turn's list: a function warmed in one turn and compiled in the next is
compiled for the targets it called.

**Property caches of functions that no longer run.** Without the JIT a look
as a turn ends, once each of the collector's cycles, takes a function's
register code back to see whether it runs again
(docs/register-interpreter.md, "Inline caches and feedback"). With it, the
look (`jitIdleLook`) compares each template's counts with the last look's:
the budgets' work left, which each return and back edge of the feedback
dispatcher takes from, and the runs counted (`jitRunsOf`). Where nothing is
counted a mark says that the function ran (`jitRan`): a body answered
without a frame. A function with code of either tier, and one inlined in
code the cache holds, whose runs count for that code's function, is left
alone: the flush lets go of code unused, and the look after it empties the
caches. Until then code compiled for a layout holds it, as V8's code holds
none. What the JIT learned of the function then keeps only what holds no
object (`idleForget`, `regForget`). The flush does so sooner where it looks
(`regFlush`), for a function whose code it lets go of and for one that has
none, having run inlined in its callers' code, which learns of its sites too.
What was learned is kept by the function's key, for
all its templates, of which code a host evaluates makes one each time it is
run, and a Program one at its first runs and when it runs again after a
while: it is forgotten once none of them runs or is inlined. The rule is the
interpreter's: a function that ran between two looks keeps its caches. But
where the interpreter looks at each of the collector's cycles, the JIT's looks
are a minute or more apart (`idleAge`): a program that does one kind of work
after another comes back to a function after many cycles, its code flushed,
and what the function learned decides what it is compiled for. Were that let go
of meanwhile, each round's code would be left, and compiled again, for the
layouts of the round before (`TestJITIdleLookWaits`,
`TestJITIdleRoundsKeepLearned`).

The minute is this engine's own. V8 lets go of a function's bytecode, and of
its feedback with it, once the function has not run for 180 seconds, added up
at the major collections (`bytecode_old_time`); its feedback holds layouts
weakly, so that what stays so long is small. A site's cache holds its layouts
weakly here too, but those of the realm's own prototypes, and a major
collection of the engine's heap empties an entry whose layout or object died;
what the look lets go of is the caches themselves and what was learned, which
are Go's memory, and what the function's code holds.
It is time and not a number of cycles, which come ten in a second
where a program allocates much and none in a minute where it allocates
little. The clock is each runtime's own (`jitIdleClock`), read once a cycle
as a turn ends, and a look walks that runtime's templates alone.

Where memory is short what is held is not kept so long. A runtime's own limit
(`Config.MemoryLimit`) does not count what the caches hold, which they hold
weakly, so that a script does not fail for it (`TestJITIdleLimitLetsGo`).
Where more than a quarter of that limit is used, or half of the process's (`GOMEMLIMIT`, `debug.SetMemoryLimit`), looks
come at each cycle, as the interpreter's do (`jitMemoryShort`,
`TestJITIdleShortMemoryLooks`): the less of its limit a runtime has left, the
sooner its heap is measured again, and what idle functions hold is neither to
bring that on nor to be walked each time. The JIT's own budget needs no look: what it counts of a
function without code `makeRoom` may take whole.
`QJS_JIT_STRESS=looks=N` empties, at a poll every N counts, the caches of
every function that has no code and is not running, whatever the last look's
age (`jitLimitLook`, `TestJITIdleLimitKeepsRunning`,
`TestJITIdleLimitWaitingLevels`).

A function's count toward its compile is of all its runs, those before its
caches were emptied too; its feedback is of the runs since (`idleRefeed`).
It is compiled -- at its next call, at a loop's check or for a native caller
(`jitRegFedOwn`) -- once its caches are fed again (`jitRegFedAgain`): once
they hold as many layouts as when they were emptied, or it has run the
feedback's budget since (`jitBudgetForFeedback`). What they learn until then
is no change its compile waits for. One due for its compile keeps its caches
for the call that makes it where it is known to come back: until it has not
run for twice as many looks as it ever did before it ran again. A function
called in bursts, however short, idle between them, is so compiled at the
run at which one that never idles is, or, its compile due as it first
idled, a call later.
There is no look while the cache's clocks are held (`seesCollections`).
`TestJITIdleFunctionsLetGo`, `TestJITIdleLearnedLetGo`,
`TestJITIdleBusyFunctionsKeep`, `TestJITIdleLearnedKeptAcrossRuns`,
`TestJITIdleBurstsCompile`, `TestJITIdleDueLetsGo`,
`TestJITIdleLongRunCompiles`, `TestJITIdleManyFunctions`.

**What native code learns at its exits.** What a function's code learned is
kept by register pc across its compiles, in an entry of its own
(`jitState`'s `regLearned`, a `jitEntry`, by the function's key): what its
code learned (`jitLearned`), beside its budget, deoptimizations and runs
(see [Tier-up](#tier-up-and-on-stack-replacement)):

- the register pcs whose guards failed (`Generic`): the next compiles build
  the instructions of that register pc generic, but `regexp_lit`'s
  expansion, which Go makes whole from then on (`regLitFed`);
- the entries whose speculation failed -- at a loop's header or the start, a
  register loaded not of the kind compiled for -- which the next compiles
  enter generic (`jitRegEntrySeen`, `EntryGeneric`);
- a property site's cases, accessors, primitive receivers and megamorphic
  mark, learned at a guard's failure before the interpreter runs the
  instruction (`jitRegDeoptSeen`), and at a host exit that leaves a
  property's read or write to Go (`jitRegHostSeen`, `jitRegWriteSeen`), by
  the functions of the operation (`jitPropOp`: `jitDeoptSeenOp`,
  `jitPolySeenOp`, `jitPolyWriteSeenOp`): the site's cache learns the shape
  as the interpreter makes the operation, and what the cache cannot hold the
  entry notes;
- the functions a call was seen to call at its calls of Go and at its exits
  (`jitRegCallSeen`) -- read from the site's cache, which Go's call filled,
  but an arrow that shares a derived constructor's this binding, which no
  cache holds: from the call's own register, at an exit before Go makes the
  call (`jitRegArrowSeen`) -- and the constructions: asked at a call of Go while
  its site is unsettled (`jitRegCallUnsettled`) -- after `jitCallsToInline`
  calls of built-ins (`jitRegCallSettle`) a site is settled as one Go makes
  (`jitCallDone`), and its calls ask nothing more; a construction's, or a
  call of a function with code, keeps it unsettled. A construction nothing
  taught yet, of the function a global's or a captured binding's read before
  it holds now, or a data property of an object such reads give -- `new
  NS.A.B(...)`, each read of the register the one before it wrote, followed
  (`regConstructorNow`, `regDefined`) -- is seeded at a compile
  (`jitRegSeedConstruct`), in the code's own frame and in a callee inlined,
  whose own code may never be compiled; the construction checks its
  function. Its site is compiled with its pool whatever the pool holds, the
  code having Go fill it again when it runs out (`ssa.GoRefill`); a
  construction Go makes refills it, run out or made for another prototype
  (`jitRefillPoolsOf`). A forwarding constructor's construction inlined
  (`this.k.apply(this, arguments)`, `bytecode.LeafForward`) reads `this.k`
  and k's `apply` as the construction's object and k find them
  (`forwardProperty`), not as the forwarder's own caches, which met every
  class it constructs, do;
- the literals' pools by register pc (`Literal`: `new_object`'s,
  `new_object_lit`'s, `new_array`'s, `new_array_k`'s and `new_regexp`'s,
  made by `jitObjectLiteral`, `jitArrayLiteral`, `jitRegSharedLiteral` and
  `jitRegExpLiteral`), and `new_object_lit`'s fields defined along their
  shapes' transitions (`Define`), those objects have taken, a sweep's weak
  ones among them (`takenTransition`). An object literal's pool is kept
  across its function's compiles, but a compile plans it from the root its
  site's cache holds then (`literalRootMoved`), as V8's compile reads a
  literal's boilerplate from its feedback slot: a literal whose keys are
  known keeps its root while it lives, but one that names no list of keys
  -- a computed key, a spread -- has a root of its site's own, and a
  program run again has new sites, where what its functions' code learned
  is kept; planned from the kept root, the code made objects of a layout
  the interpreter's no longer had. `new_array_k`'s arrays share its
  constants, made as the interpreter makes them, where its site does
  still, and are written from the constants loaded to scratch slots where
  it has given sharing up;
- the operators that met BigInts at a guard's failure or a generic one's
  host exit (`BigInt`, `BigIntWide`, `jitRegBigIntSeen`,
  `jitRegBigIntExit`, `jitBigIntNote`), which the next
  compiles make natively or call Go for (see [BigInts](#bigints)). The
  operands are read as the exit left them (`jitRegOperand`): a captured
  variable that a comparison reads from its cell, and one the program had in
  a scratch slot, which no exit writes back, is not known, and taken for a
  BigInt where the other is one. And,
  for the first compile, those the register interpreter made in Go -- its
  slow paths', which make every operator on BigInts the native handlers
  do not: division, remainder, powers, shifts, bitwise operators, those
  past the int64 range, a wrap's operator (`wrap`), whose passed-over
  call's site cache it fills -- marked by register pc (`regBigOf`,
  regCode's `bigSeen`, `regBigSeen`): BigInts in the int64 range, from 0
  to 2^64-1, or others, on the heap, which `Generic` answers. An addition,
  subtraction, multiplication or comparison of two BigInts held in their
  Values, which the native handlers make themselves, is marked so too: in
  a runtime that runs the JIT, the feedback dispatcher's handler of it
  leaves such a site to Go until it has a mark (below). An update of a
  property or an element by one instruction, `o.k += v` or `a[i]++`, is
  marked as the operator it makes. The lowering takes the marks as well
  (`Hints`' `BigInts`): what such an operator takes is read as a value, not
  for a number, which the first compile would fail at. Where a guard
  fails at an update of a BigInt, the site is not built generic
  (`jitRegUpdateMet`): the interpreter makes the instruction again and marks
  it, and the next compile is for BigInts, or for those past the int64 range.
  The read and the operator are of one register instruction, and generic, the
  addition is a call of Go for good. A site that has met BigInts and numbers
  is, at its second failure, and one that fails for the fourth time;
- the register pcs after calls and element writes Go went on at, which the
  code had been built with no entry at (`Resumed`, `jitRegResumeSeen`);
-  the elements' kinds (`jitRegElemSeen`, jit_elem.go): at a host
  exit, an element read by its cell that met a typed array's, a BigInt typed
  array's or a string's element, or an object's property by its name
  (`TypedRead`, `TypedBigRead`, `StringRead`, `KeyedRead`), and a write to
  an object native code does not store to (`KeyedWrite`) -- an Array's
  among them whose elements are sparse or that the write would make so,
  far past its end, which Go stores as the interpreter does where nothing
  runs or throws, a plain index of its table written over or a new one
  added (`jitStoreSparse`), as V8's keyed store of a dictionary's elements
  calls its stub -- and an ordinary object's plain index, which it keeps in
  a record of its own rather than its table, its layout saying none of its
  indices (the VM's ordelems.go), Go reads and writes so too (`indexData`,
  `jitKeyedWrite`): native code's store leaves to Go (`GoElemStore`) what
  its dense storage does not hold, a call that changes no shape, and an
  array filled from its end down had left native code at each of its
  first 3,072 stores -- the code to be
  compiled again from there (`jitRegReopt`); at a deoptimization, an element
  read made as a number that met what is none, and a write by a name that Go
  is to store (`KeyedWrite` again), since the site's cache may have no case
  left at the next compile -- a write by a number, an update's `a[i] += v`,
  is generic alone there, its other receivers perhaps Arrays or typed arrays,
  which native code goes on storing to; and at a deoptimization or a
  host exit, of the code's own or of a callee inlined in it, an addition
  that met a string -- these every lowering of the function's register code
  is made with from there (the hints, `jitLearned`'s `regHints`, by register
  pc, `jitRegLower`): the read made by its cell (ir's `Reference`), the
  addition Go's (`StringAdd`), the additions of an element read of strings
  too (`stringConcats`), but those reached where typeof has said the
  element is a number (`numberPast`), which add numbers. The interpreter's
  slow paths also mark the additions of a string of `add`, `add_imm` and
  their int32 forms, before the first compile (`regCode.stringAdds`): by an
  operand, not by a string an object's conversion made, which says nothing
  of the site's other values. They gate the feedback call with
  `jitOn`, which inlines to false in a build without the JIT. The marks
  are atomic and shared by runtimes running the same code. `jitRegLower`
  takes them into the hints before lowering, including an inlined callee.
  They select general addition without proving either operand's type, so later
  numeric operands still add as numbers. An addition the compiler marked
  an append to an upvalue (`add`'s `RAddAppend`) is Go's with its result
  its own (`Owned`, `abi.GoOpOwned`): Go grows the string the binding alone
  holds in place (`jitStrAppend`), as the interpreter's `add` does, rather
  than making a new string at each `s += x`.

A guard's failure invalidates the code; anything else learned marks it to
be compiled again, valid meanwhile, without a deoptimization (see
[Tier-up](#tier-up-and-on-stack-replacement)).

**A computed member's key.** `x[k] += v` and `x[k] ||= v` convert their
key once, before the read (`key_of_base`, ir's `ArrayKey`): a number, a
string or a symbol is its own key, whatever the receiver, which the read
after it checks. The key is speculated a number, as the read takes it,
until that has failed or the read's lattice says it met keys or receivers
Go reads (the builder's `keyAny`); from then on it is told by its word, and
only a key to convert -- an object, a boolean -- is Go's, a call on a branch
of its own that native code goes on after (`TestJITKeyOfBaseLearns`,
`TestJITKeyOfBaseEffects`).

**The operand lattice.** What the interpreter saw an arithmetic,
comparison or bitwise site's operands be -- the byte the feedback
dispatcher ORs into the function's lattice (below, "The feedback
dispatcher"; jit_lattice.go) -- is `Operands` (`ssa.OperandFeedback`), by
the program's instruction, for an operator but `==` and `!=`, a
relational comparison or branch, an update and a unary operator but `!`;
where the function has no lattice (the Go table runs it) or the site is
none of the lattice's, it knows nothing, and the builder speculates as
before. Where it knows, the builder speculates exactly what was met, as
V8's optimizer does on its BinaryOperation and CompareOperation hints:

- **nothing** -- the site never ran: its block ends at it with a host
  exit (`unseen`, which `unfed` takes in), Go making the instruction whole
  and native code going on after it, with no invalidation; the host exit
  ORs what Go meets there into the lattice (`jitLatticeWiden`) and marks
  the code to be compiled again (`jitRegReopt`). In a callee inlined it
  deoptimizes instead, as V8's code does for insufficient feedback (its
  type hint lowering's unconditional `Deoptimize`, an eager
  deoptimization, which invalidates the code): an exit there has no entry
  to go on at, Go finishing the inlined frames and the caller's
  invocation in the interpreter, so that a host exit ended the run at
  every arrival until the code was compiled again on the learning's
  budget -- source-map's comparator, inlined in its quicksort, at the
  subtractions of fields that run only where the fields before them are
  equal, 541 runs a process. The deoptimization's site learns in its
  lattice what the interpreter meets there (`jitRegSiteDeopted`), not
  built generic for it (`jitLatticeUnseen`), and the code invalidated is
  compiled again for it. Only the first instruction of its register
  instruction, and none after a commit;
- **numbers** -- numbers, guarded, as before;
- **numbers and oddballs** -- a number or an oddball, each converted
  natively (`OpOddballF64`, the builder's `oddballSite`), anything else a
  guard's failure, as V8's optimizer speculates on a kNumberOrOddball
  hint: an addition of them is a float addition, a postfix update's old
  value the oddball's number. Speculated on numbers alone, as it had
  been, the oddball the lattice already held failed the guard at every
  compile, each failure widening nothing, until the site's
  deoptimizations (`jitSiteDeopts`) built it generic, its addition Go's;
- **BigInts**, alone or beside numbers and oddballs -- what the BigInt
  feedback says, below, which knows the operation's results;
- **a string or anything else** -- an object, a symbol
  (`abi.Operands.Generic`) -- generic (`generic`), Go making what native
  code does not, an addition by `GoAdd`, a comparison by `GoCompare` where
  it is not of two numbers ("Two numbers first", below).

When either operand of an addition is the constant empty string, a string
operand on the other side is already the result. A boxed floating-point
result goes straight to the conversion call. For an operand of unknown
type, native code checks the tag before choosing either path.

A loop that builds a string, `s += x` each time round, grows one string in
place (`ssa`'s stringBuilders): the additions are calls of Go that append
(`GoAppend`), and the string is frozen where the loop hands it on. The
values that carry it are a web -- the header's phi, the additions' results,
the phis that merge them -- and any two of them may be the same string, so
no value of the web but the append's own result may be live past an append
(`appendsLast`), counted by its uses and by the frame states that name it,
an inlined callee's and a handler's among them. A phi that is -- `t`'s, in
`if (c) t = s; s += x` with `t` used later -- is taken out of the web, and
takes the string frozen on the edge where `t` is assigned: the next append
makes another string, which the loop builds on in. Any other value that is
makes the web no builder's, and each of its additions a string.

A binding prepended to, `s = x + s`, needs no loop and no web: the compiler
knows that the binding alone holds its string, and freezes it at each read
(`str_freeze`). Its additions are calls of the VM's routine for them
(stringgen's `RoutineAdd`), which copies x before the text in place where the
string has a head with the room, and leaves the first ones and each doubling of
the buffer to Go (`prependString`).

Native code converts a number to a string itself, as V8's NumberToString
does, wherever a script converts one: `x + ""` and `"" + x`, `String(x)`,
`x.toString()`, a template of one part, and a string's append of a number
(`s += x`, a loop's builder or a binding's). The builder marks the
operand such a call of Go converts (the call site's `Numbers`). mir tests
it in line -- no number, and the call is made as before; where its string
is the call's result, no int32 either, a fraction among them -- and
converts an int32 out of line, after the code's hot path, through one
routine the code's sites share (`numberStringCall`, entered and left by a
jump, its operands' offsets in the context's `NumberSlots`); an append,
whose operand is seldom a number, tests the rest there. An int32 that is
not -0 takes its string from the runtime's: of 0 to 1023
from its table of their strings, of any other from the number string
cache's entry at its low bits, its key the number's bits, as V8's
SmiToString takes its preallocated table's and its SmiStringCache's. Where
the runtime has not made it yet, the routine makes it, as V8's code makes
a Smi's string on a miss: its digits by the reciprocal of ten into a blank
string of the runtime's pool (`jitNumbers`, filled by a call of Go when it
runs out, as an object pool is), its lengths written -- its bytes follow
its header, so that it holds no reference -- and keeps it as Go's
`numberString` does, in the table, or in the cache's entry where the number
missed there last too. An append's operand is given to Go in the context's
`GoArgs` alone, which a collection does not read in such a call: Go is done
with the operands before anything collects (`jitGoArgsHeld`). The table and
the cache name their strings by 32-bit references and are roots of the
engine's heap, so that its stores need no barrier. The tables, the cache and
the pool are the Runtime's own, reached through the context's `Host`
(`abi.Encoding`'s `HostIntStrings`, `HostNumberStrings` and
`HostNumberPool`). The string is the call's result, or, for an append, the
operand Go appends. Anything else is the call of Go as before: no number,
-0, NaN, an infinity, a fraction, an integer past int32 -- which V8 sends
to its double cache and its runtime too -- and a runtime a memory meter
counts, which has no pool. A template of several parts is left to its
join, which writes a number's digits into the join itself: converting its
parts first costs a call of the routine each, and a string the join
copies.

Any other addition Go makes, of two operands neither of which is the empty
string's constant, native code makes where its sum is short, as V8's
StringAdd_CheckNone copies two short strings into one it allocates: two
flat strings, or a string and an int32, whose bytes fit a blank string of
the runtime's pool (`abi.NumberStringRoom`, 16 bytes). In line, only the
operands' words and the strings' lengths in code units are tested -- a
string's constant's known at compile time, a rope's always past the room
-- and anything else is the call of Go as it was, in line, with no jump.
The sum is made out of line (mir's `stringAddCall`), through one routine
the code's sites share (`stringAddRoutine`): each string flat, or a rope
made flat, whose string takes its place, and not a loop's builder's, the bytes'
sum within the room, neither operand empty, no surrogate pair split across the
join -- which Go's `Concat` joins -- then a blank string taken from the pool
(`blockTake`), the strings' bytes copied by moves that never read past a
string's end, an int32's digits written into it as Go's `concatInt` writes
them, without its own string, and the lengths and flags written as `Concat`
writes them. Anything else -- a longer sum, a rope, a fraction -- is the call
of Go, which makes a rope or a longer flat string.

Two numbers at such a site are added in native code too (mir's
`addNumbers`). An addition is made Go's for a string its site met once
(`StringAdds`, which another runtime of the same code may have met), or for
an element read that met strings or named keys (`stringConcats`), and may
meet numbers alone from then on: `this.indexes[id] += 1` is one. Out of line,
where the left operand is no string, the operands' words are added as
doubles: a value that is no number has a NaN's word, so the sum is ordered of
two numbers alone, and one test does for both operands. A string's site
tests nothing more than it did: the left operand's test for a string leads
there, or, where nothing in line asks what the operands are -- an append, a
string put before a binding's --, the test the call's operand writing makes
anyway (`goArg`). The sum is a value of either kind to what follows, as Go's
was: it is written to the call's keep cell, over a string a turn before may
have left there. A NaN sum, an object, a boolean or null is the call. A
BigInt's site is Go's, and an addition that met an object is the comparison's
routine's (`WholeOps`; "Operators that met an object", below).
`TestJITAddNumbersOfStringSites` compares every form with
the interpreter in each tier, and `TestJITAddNumbersCallNoGo` counts the
calls: none.

A pure body's runs pureCall answers without a frame, numbers alone,
which the dispatcher never sees: its sites answer numbers besides what
their bytes hold. The BigInt marks (below) stay beside the lattice: they
know the operation's result, as V8's BigInt64 hint does, where the
lattice knows its operands only. A lowering takes the lattice's strings
and objects as hints too (`jitLatticeHints`): an addition that met a
string Go's (`StringAdds`), an operator that met an object made by its
routine (`WholeOps`), as the interpreter's marks and the exits had taught
them.

A compile made before the interpreter has run the function to a return
`abi.OperandRuns` (8) times -- at an early call, entered at a loop of its
first, inside a recursion's first run -- takes a site that met nothing for
one it knows nothing of, numbers, as without a lattice; and from then on
every compile does, since that code runs those sites natively and records
nothing of them (`jitLatticeRan`, the lattice's two bytes past its
instructions': the runs the dispatcher's returns count, and the one such
a compile sets). V8 compiles only a
function whose feedback the interpreter has had a budget to fill.
`TestJITLatticeSpeculates` compiles functions whose operators met
strings and objects, which run with no deoptimization, and one whose
arithmetic met nothing, whose first run is a host exit that
invalidates nothing and teaches the lattice; and the same inlined,
whose first run deoptimizes the code inlining it, which is compiled again
for what the lattice learned.

**The element lattice.** An element read's byte of the same lattice
(bytecode's `ElemLattice`: `get_index`, `get_index_imm`, `get_index_pre`,
`get_index_post`) holds the kinds of receiver it met -- an Array, a
typed array, a string, an ordinary object, anything else -- and whether
a key was a string (`abi.ElemSeen`), as V8's keyed load records the
elements kinds and keyed handlers it met. A first compile reads natively
what it says (`jitElemReadOf`): a typed array's element where the site
met typed arrays, Arrays besides (`TypedRead`); a string's character
where it met strings alone (`StringRead`, the lowering's `StringReads`);
a property by its key, Go's from native code, where it met ordinary
objects, or Arrays by strings (`KeyedRead`, `ElementReads`); and a BigInt,
where the typed arrays were BigInt64Arrays alone or BigUint64Arrays alone
(`TypedBigRead`, `ElementReads`). These had
been learned only at a host exit at the site (`jitRegIndexSeen`), and
read so only once the function had spent a budget more: Octane's
Gameboy, Typescript and PdfJS left native code at such sites some
thousand to two thousand times a run, at small functions' reads of typed
arrays, strings and objects by key, each finished in the interpreter. A
site that met anything else, or a string or a typed array beside other
kinds, still learns at its exits. `TestJITElemLatticeFirstCompile`.
An update in one register instruction, `a[i] += v` or `a[i]++`, has no
feedback handler; Go makes every one of a BigInt for the interpreter, and
writes the BigInt type into the instruction's byte (`jitElemUpdateSeen`),
from which the read and the store of the update take it. What an exit
taught of a site goes before its byte, and an exit marks a site known by
its byte as learned of that type (`jitRegBigReadLatticed`), so that one odd
receiver is no more than one exit (`TestJITBigElementOddReceiver`). So a
loop over a BigInt typed array is compiled for its elements at the first,
where it had learned one site a turn: ten reads left the code 640 times and
had it compiled ten times more, and a loop of updates compiled in the
background was judged slow before its second compile, the interpreter's for
good. `TestJITBigElementsFirstRuns`.
After a dense element misses, `indexData` walks ordinary objects and
arrays for an index that fits an atom. It checks each record or array
before the property table and skips tables whose shared shape rules
out index keys. The interpreter uses the same walk for ordinary objects.
A getter or proxy leaves the read to the full lookup with its original
receiver. `TestJITTableIndexKeysAsked`.

Go's read by a key for native code (the VM's `jitKeyedRead`) answers
what reading runs nothing for, by a number, a string or a symbol: a data
property of an object's table or none up its chain, a dictionary's loose
table among them, and a string's, a number's or a boolean's property by a
name that is no index -- a string's length, or what its realm's prototype's chain holds
(`jitPrimitiveKeyedRead`); what it refuses leaves at a host exit. Refused,
a null-prototype object used as a map (Web Tooling's chai, lebab) and a
name read on strings (source-map's `aChunk[isSourceNode]`) had left native
code at every read, 7,700 to 32,000 times a run. The realm's shared cache
answers such a read, but its key goes in no megamorphic entry
(`fillCacheOf`): native code looks there only for the names its sites have,
and the words a tokenizer looks up in its table of keywords had been two
thirds of what espree put there. `TestJITKeyedReadLeavesMegaAlone`.
`TestJITKeyedReadTablesAndPrimitives`.

What a site is not learned for at its first exit, since Go's making of it
would cost every other access there, is learned once it is met often
(`jitRegOddKeySeen`): an Array's read by a number that native code leaves
and `jitKeyedRead` answers -- a sparse Array's element, or a hole its
prototypes have an index for -- and an Array's write by a name or a symbol
(`jitKeyedWrite`, `jitArrayName`), which is stored as an ordinary object's
is: not `length`, nor an index however it is spelled, nor what a setter, a
property not to be written or an Array that may not be extended has a say
in, which leave. The code counts its exits at each such site
(`jitRegEntry`'s `odd`, sorted, a site each), and learns the site as a
`KeyedRead` or a `KeyedWrite` at the 16th, or, where that one met nothing
to learn, at each 17th from there, if it was reached at most 128 times for
each. How often it was reached is counted no lower than it was: the runs
of the function since the count began, and, for a site in a loop, every
back edge the runtime ran meanwhile. A count past that begins again, so
that a site that meets one odd key in a thousand makes the others natively
however long it runs. The site is not learned back.

What learning costs is the Array's dense elements, which native code still
reads at the site but as part of a call of Go: 8 to 10 instructions more in
a function a loop calls, 32 to 52 in the loop itself. Of the 52, in a loop
of 85 a turn, 31 are the read's -- the key made a value and an index again,
the receiver taken from its slot and its class checked, which the loop had
done once before it, and the element carried through the call's cell -- 12
the check of the global `undefined`, made at each turn since the call may
have written it, and 9 the loop's own, most of them its counter's, checked
for overflow and compared as a double. An exit there costs 10,900, and the
read Go makes in its place 460, so that learning pays from one exit in 200
(10,440 over 52), and from fewer in every other loop measured; 128 is the
power of two below. A site whose odd keys stop once it is learned loses the
52, six tenths of that loop's turn; the most measured is 36 on 46, in a loop
of the read alone. A write costs less: 2 to 4 more in a function a loop
calls, 24 on 75 in a loop of the write alone, 18 of them the write's, for
exits of 8,300.

An exit asked that teaches nothing, in a code compiled after the function's
first, is counted (`RegNativeStats`' `ElementsUnlearned`).
`TestJITOddKeySeldom`, `TestJITOddKeyOften`, `TestJITOddKeySites`,
`TestJITOddKeyUnlearnedCounted`, `TestJITOddReadAnswers`,
`TestJITOddWriteAnswers`, `TestJITOddWriteSeen`.

An element write's byte (`set_index`, `set_index_imm`: bytecode's
`ElemWriteLattice`) holds the element type of the typed arrays it stored
into, its type plus one, or that it met several (`abi.ElemWroteTyped`,
`ElemWroteSeveral`), as V8's keyed store records the elements kind: the
first compile's site cell (`TypedKind`) knows that type, and the write is
inline for it, where native code had learned it at its first typed array and
had the function compiled again -- Octane's Gameboy's DMAWrite among them.
`TestJITElemWriteKindFirstCompile`.
The byte also says that the write stored what native code has Go store
(`KeyedWrite`) -- an object's property, an array's element far past its
end -- or that its key was a string (`abi.ElemWroteKeyed`,
`ElemWroteName`), marked by the interpreter's slow paths as they make the
store (the VM's `jitElemWroteSeen`), so that the first compile calls Go
there, where each such site had been learned at an exit of its own; and,
as at a read whose byte says its receivers were objects, the key is read
as it is (`Hints`' `ElementReads`): `map[T.x]`, a property read only for a
key, had been read as a number, which failed, and the function was
compiled again, once a site.
A read records its typed arrays' element type in its own byte, as V8's
keyed load records the receiver maps, whose elements kind is the type:
while the byte has met typed arrays, and Arrays at most, with no string
key -- what a typed read is made of -- the bits the other receivers and a
string key would set are free, and hold the type plus one
(`abi.ElemSeenKinded`, `ElemSeenKindMask`), or that it met several
(`ElemSeenSeveral`); anything else the read meets clears them, the type
no longer read. The first compile's cell knows the type (`TypedKind`, the
feedback's `elemReadKind`), where native code had learned it at its first
typed array and had the function compiled again: Gameboy did so 104 times
a run. `TestJITElemReadKindFirstCompile`. A known difference: V8's load
keeps up to four maps, and so compiles a site that met two or three
types for them all at once; a byte records one type or several, and a
site that met several learns each natively, one compile again for each
type it meets (microbench_extra.js's `typed_read_mixed`).

**What it answers.** `jitRegFeedback` answers every question the builder
asks; nine of its answers it takes from the shared state's own methods
(`jitFeedback`'s `ArrayProtos`, `GenNext`, `HasCache`, `KeyAtoms`,
`LeafKind`, `MapNexts`, `TypeofCells`, `VirtualRoot` and
`WalkedCloseCell`). Where its answer at a site is nothing, the builder
speculates nothing: it builds the site generically, or leaves it to Go.

| Answered | Methods |
|---|---|
| property sites, accessors, string receivers | `Property`, `Accessor`, `StringProperty` |
| globals | `Global` |
| calls: targets, inlining, calls of Go, leaves, built-ins it makes itself | `CallShape`, `CalledClosure`, `NativeCalls`, `Inline`, `GoCalls`, `Leaf`, `LeafKind`, `Intrinsic`, `CharCode`, `Substring`, `FromCharCode` |
| array loops | `ForEach` |
| objects escape analysis leaves unmade | `VirtualRoot` |
| literals, appends | `Literal`, `Define`, `ArrayProtos` |
| constants | `StringCell`, `StringContent`, `BigIntCell`, `BigIntSole` |
| call frequencies | `Frequency` |
| what exits taught | `Generic`, `EntryGeneric`, `Resumed` |
| what an arithmetic, comparison or bitwise site's operands met (the operand lattice) | `Operands` |
| steps, `in`, `typeof`, scopes' ends, typed arrays' kinds | `GenNext`, `MapNexts`, `KeyAtoms`, `HasCache`, `TypeofCells`, `WalkedCloseCell`, `TypedKind` |
| elements' kinds learned at exits or met in the interpreter (the element lattice), captured typed arrays | `TypedRead`, `TypedBigRead`, `KeyedRead`, `KeyedWrite`, `StringRead`, `UpvalueTyped` |
| a pure body (`bytecode.LeafPure`, the compiler's fact), whose operators take BigInts native code holds as such | `PureBody` |
| closures and captured registers' cells from pools, an arrow's this its maker's register 1 (`ssa.ClosureSite`'s `LexThisReg`) | `Closure`, `CellsPool` |
| `instanceof` of the constructor a global or a captured binding read just before holds, or of those of the layouts its site has met, the searches, `parseInt`, BigInts' strings, by the built-in its site's cache holds | `InstanceOf`, `IndexOf`, `ParseInt`, `BigString` |
| generators a loop's step or a call of `next` resumes natively, learned at the calls of Go that stepped them (`jitRegGenSeen`) | `GenSteps` |
| a loop's step's iterator's `next` written in script, called natively, and its results' layout, learned at the calls of Go that stepped it (`jitRegStepNextSeen`) | `NativeCalls` |

**The feedback dispatcher.** The native handlers come in variants, each a
dispatch table over the same handlers (`internal/vm/internal/nativegen`,
docs/register-interpreter.md's "Native handlers"): plain, the only one in
builds without the JIT and the one a runtime with the JIT off runs; and, in
builds with the JIT alone, feedback, which a runtime that runs the JIT is
given (`nativeDispatch`, `nativeFeedback`). A feedback handler overrides a
plain one only where the JIT needs what no cache holds: it does its part and
goes on in plain's handler of its operation, through a slot of its table
that holds it (`nativegen`'s `slotPlain`), made by the variant's own emitter
(`nativegen`'s feedback.go), so that plain's emitter and handlers know
nothing of it; every other entry is plain's handler. A fused operation
whose partner is a jump that plain's handler takes itself,
`instanceof_next`, has for its feedback handler plain's handler of the
operation unfused, `instanceof`, through that operation's entry
(`nativegen`'s `feedbackUnfused`): the partner then runs as its own
instruction and counts its back edge (below). Its calls -- `call_w`,
`call_method_w` and those in tail position -- count the calls made at each
call site, and its returns the function's runs, into the counts of the
function's closure's code (`jitRegCounts`: slot 0 the runs, 1+C the calls at
call site C), made with the call sites' caches where the runtime runs the
JIT (`jitRegCountsMake`). A callee that missed the site's cache counts
once: `nativeCallMiss` makes the cache the callee's and has the handler
make the call again, whose instruction dispatched again counts again, and
takes back the first count (`jitRegUncount`,
`TestJITRegFramedMissCountedOnce`). `Frequency` is a site's calls over the
runs, once `jitCountsEnough` runs are counted (jit_freq.go); not a leaf's,
whose calls the call path answers without a frame and so without its
returns, nor a generator's or an async function's, whose runs end at
suspensions too, nor a construction's, which Go makes. Native code counts
nothing, as V8's optimized code counts nothing; a run that on-stack
replacement took into
native code ends at a return of the interpreter's (`jitRegLoop`), and
counts. Nor does Go's dispatcher count, where it runs register frames in
place of the native handlers (`QJS_NONATIVE`, a verifying build): no
frequency is known there. Its binary operators of BigInts and
compare-and-branches of two registers (`nativegen`'s `feedbackBigOps`),
which plain's handlers make of two BigInts of up to 64 bits with no
Go, look at their operands first: two BigInts at a site with no mark
of any kind in its register code's `bigSeen` leave the instruction to Go,
the exit stub through the table, whose handler makes it and marks the site
by what it met (`regBigOf`); anything else goes on in plain's handler. A
site is left so once, and the JIT's first compile makes it natively
(`regBigSeen`) rather than learning it at a first exit from native code,
deoptimizing. Plain's handlers do none of it. Its arithmetic, comparisons and bitwise
operators (bytecode's `LatticeOps`: of two registers, of a register and an
immediate, of one register, and the compare-and-branches of two registers
and of a register and an immediate) OR the kinds of their operands into
their instruction's byte of the function's operand lattice (the closure
code's `jitRegOps`, jit_lattice.go; nativegen's lattice.go), made at the
template's first run where the runtime runs the JIT on the native
handlers: an int32's number (not -0), another number, an oddball, a
BigInt in the int64 range, another BigInt, a string, anything else
(`abi.Operands`), an immediate an int32's. As V8's feedback update, a
handler tests the byte for what its operands are and branches past the
store where it has it, a kind it lacks learned out of line, operand by
operand: numbers, below the least tag, take one test of the byte for
both operands, and BigInts in the int64 range, out of line, one compare
of the two words ANDed and one test, so that a stable site costs a
load and a compare an operand and a test, never a store (`feedback`'s
`jnlt` on two int32s 26 instructions, plain's 12). An operator that
marks BigInts looks at the words the lattice loaded, and at none where
the lattice found two numbers: its `jnlt` on two BigInts of a marked
site 54 instructions, the marks' alone 42 -- a comparator Go's sort runs
in the interpreter, as `typed_i64_sort`'s, pays it at every comparison.
A number is in the byte where it has any number's bit, so that only a
site's first number is converted to tell an int32; an int32's site that
meets a double later learns it at the deoptimization that follows
(`jitLatticeWiden`, which classifies exactly). It is reached through the
frame's cc, as the counts are, not a pinned register, which plain's call
and return handlers would have to switch: the native context's `fv` is
baseline code's, for its global sites (`CtxFV`). `TestJITLattice` runs
every form on operands of every kind, from
bytes that hold nothing and what the handlers' tests find, and checks
each byte against `jitLatticeKind`; `TestJITLatticeBigMarks` that a site
whose byte has met BigInts is still marked at its first two.
`TestRegNativeFeedbackSelected` checks a runtime picks its table, and
`TestRegNativePlainSameWithJIT` that a build with the JIT makes plain's as a
build without does.

## Tier-up and on-stack replacement

A function is compiled once the interpreter has spent a budget on it:
`jitCallThreshold` invocations (400), each the work of a run that returns
at its end (`jitRegBudget`, `regWork`): the length of the code a run can
reach (`RegCode`'s `Reach`), which leaves out the `ret_undef` that ends
every body after a `ret`. Each is counted -- V8's interrupt budget is a
function's too (`jit_tier.go`):

- a run that returns spends its function's budget by its return's
  position plus one: the feedback dispatcher's `ret` and `ret_undef`
  (nativegen's `feedback.go`; the Go table's `rhRet` and `rhRetUndef`,
  `regTickRet`) take it off the work left of it (`closureCode`'s
  `jitRegTick`, armed by `jitRegArm`), and once none is left set the
  function's `jitEnters`, which every call of it reads: its next call
  goes to the JIT (`jitRegEnter`), which spends the work counted since it
  was armed (`jitRegCallTier`) and compiles it if the budget is spent, or
  arms the count again. A run that ends early spends less: a function
  that mostly returns at an early check reaches its budget in more runs.
  A run that ends at a call in tail position spends the call's position
  plus one (`tailTo`, `regTickTail`); one the call path answers without a
  frame, a whole run's work. The runs a function made since the arm are
  its counts' (`jitRegCounts`' slot 0) where it has them, else the work
  over a whole run's (`jitRegRunsSince`). The baseline tier's budget
  (`jitBLWork`, eight runs' work) is charged the same work. A run that
  ends in native code, or a throw, counts nothing;
- an exit of native code made at a call because the callee has no code yet
  spends `jitTailExitWork` of the callee's budget
  (`jitRegExitCredited`): only one at a tail call inlining left out a
  frame for, where the exit counts nothing against the inlining
  ([inlining](#inlining)). It is no run of the callee's, nor work that
  feeds its caches; the budget's end sends the callee's next call to the
  JIT as a run's does;
- a backward jump spends its function's budget by its distance, as V8's
  `JumpLoop` spends its bytecodes' distance: the feedback dispatcher's
  jumps, the step-and-branches' among them, which jump as their partners
  do, and `jbool`, and the partners of the `instanceof_next` it runs
  unfused (nativegen's `feedback.go`, `feedbackEdgeAMD64` and
  `feedbackEdgeARM64`; the Go table's `regJump`, `regJumpSlow` and
  `regStepTaken`, `regEdgeTick`) count down the work left of it for back
  edges (`closureCode`'s `jitRegEdges`, armed by `jitRegArmEdges`), and
  once none is left end the interrupt budget, so that the jump, taken,
  leaves to its Go slow function's check (`regBackEdge`), which spends
  the work counted (`jitRegLoop`, `jitRegEdgeWork`) and arms the count
  again. A check where the interrupt budget ended by itself spends what
  the count has so far, so that where a loop is compiled is the same
  whatever the interrupt budget, varied from one expiry to the next
  (`backEdgeBudget`), did.
  Counted so, not sampled, a loop whose turns call native code with loops
  of their own, as Crypto's `bnModPow` does, is compiled when its own work
  has spent the budget, not as samples of the interrupt budget happen to
  land on it. A template's count starts at 0, so that its first back
  edge's check arms it with V8's interrupt budget for feedback allocation
  (`jitBudgetForFeedback`, 940, or the budget where that is smaller),
  whose end begins the budget, as V8's feedback vector, made then, holds
  it: a function is not compiled after one turn of its loop, on that
  turn's feedback alone. Code that runs counts its OSR budget
  (`jitRegOSRBudget`), whose end is a check that may raise a loop's
  urgency (below), as V8's budget on the function's own feedback cell
  does once it has code; code whose calls do not pay (`entrySlow`), which
  Go leaves to the interpreter, counts with no end (`jitRegCounted`).
  What the interpreter did in its loops counts toward its code's work
  (`jitRegSpent`'s `osrWork`) at every check. A function never compiled
  counts nothing more, nor does any in a runtime that runs no JIT
  (`regEdgesOff`).

Every call the interpreter makes of a function whose `jitEnters` is set
goes to the JIT: `rhCallW`'s hit and `regEnterW`, `regEnterScoped` (a
host's call) -- whose frame with a this binding, a derived constructor's
or an arrow's that shares it, Go enters no code with: its check alone
(`jitRegScopedTier`), the call the interpreter's, the code its native
callers', which construct with the binding in their context; one in a
with or an eval's scope takes none, its code entered by no caller -- and
the native call handlers', which enter a callee's optimized code by the
bridge where its flags allow, natively ([Native code in the VM's
loop](#native-code-in-the-vms-loop)), and otherwise call Go for it with no
exit, as they call a built-in (`nativeJITCall`, by the exit's protocol
through `callH`), whose check compiles a callee with no code once its
budget is spent. A site's
cache holds a callee with code as any other (`nativeCallMiss`,
`regCallSlow`); no site is marked for it.

**Compiling.** A function's first check -- a call's, or its first back
edge's -- begins its budget, notes its caches' feedback
(`jitFeedbackMark`), and spends its own work of it at once: a call's
first, the run its return counted. The feedback's mark is a count of what
the template's caches have learned (`closureCode`'s `jitLearned`): a new
entry, an entry's holder or index changed, an entry forgotten, a named
site taken past its cases, a keyed site given up, a read or an addition
noted past what an entry holds, an object literal's site's root or
layout (`siteLearned`), from which a compile plans the literal: compiled
without them, the code makes the site's objects through Go. A fill
compares what its cache holds before and after it (`jitHeld`,
`jitFillCache`), a hit and a fill with what the cache held being none. A
named site past its cases (`jitCacheMegamorphic`) is compiled megamorphic
whatever it holds: a fill there changes which shapes the code checks
before the megamorphic cache, never whether the code leaves, and is no
learning; a private member's site, compiled from its entries at any count,
learns at each. The learnings are counted on the
runtime (`jitLearns`) and told to the function at the fill's caller
(`regFilled`), which read the count before the fill and puts it back, so
that what a getter or a setter run meanwhile learned is its own
function's. Native code fills no cache: its exits to Go do, and tell
(`jitRegPropertyMade`, the instanceof call, a deoptimization's site,
`jitRegDeoptLearn`). Read in constant time where a sum of the caches'
entries had been a walk of them all, the count cannot stand still for a
change: the sum of entries' addresses had, three layouts at a uniform
stride, as the allocator lays them, swapped for three summing alike, and
the compile came a budget early, at random as the collector placed them. It is compiled (`jitRegFor`) at the check
that spends the budget, its caches' feedback unchanged since -- a change
raises what is left to `jitICThreshold` invocations' worth (`jitRegWarmUp`),
as V8's `NotifyICChanged` delays a tier-up -- or at its first sample where
the runtime compiles at a first call (`QJS_JIT_STRESS`'s threshold): a
call's, its second call, the first run's return having counted it. What
outlives a function's compiles -- what its code learned, its budget, its
deoptimizations, what its runs did -- is its `regLearned` entry
(`jitRegEntry`'s `life`); its code is kept on its template's `closureCode`
(`jitReg`). A callee native callers call that has no code is compiled at
their first call of it through Go (`jitRegNativeCallee`) once its own
runs in the interpreter, each its work, are past V8's budget for
feedback allocation (`jitBudgetForFeedback`, 940, `jitRegFedOwn`): before
it, a callee had next to no feedback of its own, and Typescript's
`ForStatement.prototype.emit` was compiled at its third run. Until then
it is known to its native callers (`jitInKnown`): their calls of it are
jitIn's, natively, its returns counting the work left of that budget
(`jitRegArmFed`), whose end sends its next call to Go, which asks again;
turned away unknown, each call of it had been a call of Go, 4,600 of
Gameboy's opcodes' functions' a run. A call Go makes for native code of
a callee with no code asks the same (`jitRegCalleeAsk`, from
`jitRegGoCallMade`), whether the site's cache holds it or not and
whatever the caller's level, so that a callee reached through Go from a
level with no native context counts toward its compile as one the
handlers call does: its tier-up is decided by its own runs, not by
which calls of Go happened to be made. One with code is left to the
call's learning: asked here too, the calls of code native callers no
longer call (`notNative`) had their callers compiled again to call it,
found it did not pay, and back, every few renders of the server
rendering. But one too long to inline (`ssa.MaxInline`, against its
register code's size, `jitRegInlineSize`, the bytes of V8's bytecode it
estimates, which the limits count) that
is warming up, its budget begun and
not spent or not begun -- run fewer times than its first compile takes --
and not refused for host operations alone (`jitRegLongWarming`), is compiled
once its budget is spent, as any function -- the interpreter's runs of it
that Go makes for its native callers count it down -- unless its caller
calls it often: no longer than a function inlines in all
(`ssa.MaxInlineTotal`) and invoked at least 5 hundredths as often as the
caller, V8's `min_inlining_frequency`, each counted by its runs while it had
no code (`jitRegInvoked`, the budget's ticks) and the caller's since by its
entries at its start, its link's calls and Go's calls of it
(`jitRegCalledOften`). So a set-up function run once an iteration, as
Mandreel's is, is compiled once its runs have spent its budget, not at every
call of it through Go.

**Compiling in the background.** A runtime made `WithJIT` compiles in the
background by default where GOMAXPROCS is more than 1, and on the spot where
it is 1 (`SetJITBackgroundAuto`, `jitBackgroundNow`, decided at each compile):
with one P a worker runs only when the runtime's goroutine is preempted,
which native code never is, and the code came late -- Typescript 27% slower,
the V8 suite's first runs 1.5 to 4.8 times as long -- as the WebAssembly
engine's optimizing tier decides too. `WithJITBackground(true)` compiles in
the background whatever GOMAXPROCS is, `WithJITBackground(false)` always on
the spot, which keeps a run's tiering the same from one run to the next, as
a `vm.Runtime` New makes does unless told otherwise: the VM's tests, and the
tools, `v8bench` without `-jitbackground`, `-jitcompile`, `-jitheld`,
`compilediff native`, compile so. Such a runtime, or `QJS_JIT_STRESS`'s
`background=K`, compiles register code in three steps
(`jit_bg.go`): the runtime's goroutine takes the code's register code, its
program lowered on the worker (below), and asks its feedback ahead (`jitRegSnapshotOf`) -- every question the build may ask,
at each instruction the methods the build asks of its op (`jitSnapOps`),
those asked by a state's PC (`Resumed`, `EntryGeneric`) at the learned
resume and failed-entry positions and after cached recursive calls,
with unlisted positions inside the register code answered false,
of the function and of the callees it may inline, each a snapshot of
its own, kept once a compile by what its answers depend on -- its closure,
which all the functions of a template share, its function, the function
object called where the template made several that capture something --
which share a snapshot where what was asked of one's bindings the other's
answer alike (`jitWalkNode`'s `alike`;
`TestJITFunctionsAlikeShareASnapshot`) -- and,
of a forwarder inlined with its call's arguments, the constructor the call
constructs with and its count of arguments (`jitSnapCallee`;
`TestJITBackgroundInlinesAsOnTheSpot`) -- to `jitSnapDepth`, nothing of a
callee no site inlines whatever its feedback (`ssa.NeverInlined`: too long,
or of what `InlineCalls` refuses before it reads the callee's feedback), and
of each leaf an answer names its kind and, at its call, its pool and its
array made again (`askLeafCalls`) --
into a `jitRegSnapshot`, which has
`jitRegFeedback`'s methods alone, generated from them (`snapgen`,
`jit_snapshot_gen.go`), so that the build finds the same optional
interfaces it would. Each method's answers are kept as its results, unboxed,
in a table of its own by argument (`jitSnapTable`, put in the order of the
PCs and searched by halves, the questions put out of order sorted once the
asking is done), made at the method's first answer, its first answer's
room with it, and sized then to the PCs that ask the method (`roomOf`): a
callee's snapshot answers some eight of the sixty-four methods. What a
question appended to the feedback's lists, taken back, is a slice of the
compile's own lists (`jitSnapRoot`'s `gained`), found by its index in the
answer; boxed in a map by question, an answer's keeping had cost about as
much as its asking. What a compile's snapshots keep once -- the callees'
snapshots, the effects' lists, the closures' copies, the links, pools and
leaves its gathers found, the realm's built-ins the calls' answers compare
with -- is the root's alone (`jitSnapRoot`), each snapshot pointing at it:
a node holds what a build reads of it, about 3.3 KB with its feedback
where it was 5.9 (`TestJITSnapshotNodeSize`). A method of no argument whose
answer is the runtime's (`snapgen`'s `compileWide`: the realm's array
prototypes, the generators' `next`, the caches native code reads) is asked
of the compile's own function's snapshot alone, and its callees' answer
from its table, its effect used as its: each had asked them again, about
0.2 µs a question of the asking itself. A method may instead be
derived on the worker (`jitSnapDerived`, `jit_snapderive.go`): the
goroutine does not ask it at the PCs, but gathers once a snapshot -- the
function's and each callee's -- a copy of what its answers are made of that
the interpreter or the goroutine may change meanwhile (the caches, what the
code learned), and the worker, before it builds, derives the answers from
that copy into the same tables, their effects appended to a feedback of no
runtime's (the snapshot's sink) so that they are put back at the install as
the asked ones are. A derivation reads only the copy and what does not
change once made -- the register code, the closure's names, the fields of a
shape a cache remembered or of a shared one -- writes nothing of the
runtime's, and is the feedback's own: the feedback on the spot derives from
the live caches as the worker does from their copy. The property and
inlining walks pass one source per walk through the feedback interface.
Only a test listening for the answers boxes them for the listener.
`Property` is derived so
(`jit_snapprop.go`): its gather copies the closure's caches whole, each
one's earlier entries with it, and what the code learned of its sites,
makes the caches the feedback makes of its own -- a `regexp_lit`'s, a
known read's -- and copies them, and asks the heap the little the answers
need of it: a private key's symbol, whether an addition's next shape wants
its index built, a chain cell's addition; it remembers the prototypes'
shapes a learned addition along a chain names, which may be unique and
changed in place until remembered. Every other shape an answer names a
cache remembered when it filled, or is shared, so the worker reads its
fields as they are (`jitPropSrc`, live on the spot and copied in the
snapshot). `Accessor` and `StringProperty`, whose answers read the heap --
the accessors' pairs, a getter's code and its lowering, the primitives'
prototypes -- are asked on the goroutine still, but by the family's gather,
by register pc, and only at the sites the copy says may answer
(`jitSnapAskedAtGather`): an accessor's site whose cache, its earlier
entries or what the code learned holds an accessor, a method's read that
learned primitives or knows nothing; every other PC's answer is none, as the
asking gave it. They are asked after the gather's takes of the heap -- the
caches the feedback makes of its own, the additions' facts -- since a
getter's case reads prototypes' shapes those takes may change. A gather
reads the register code and the copies, never the program (`jitSnapshot`'s
`rc`, not its `p` or `ops`), which is bound to the snapshot after
(`bindProgram`): what a gather asked of the heap it keeps by register pc,
and the family's binding (`jitSnapBinders`) puts it at each PC lowered of
that pc whose op asks the method, so that a callee's state may be gathered
before anything lowers it. The constants a program reads, the typed arrays
its captured bindings hold and `RawMath` are derived so too
(`jit_snapconst.go`): of the closure's constants, whose slice is never
written, of what each captured binding held when the gather read it, and of
the code alone. The methods that
answer from what the code learned at its exits and from what the interpreter
marks of its code (`jit_snapnative.go`: `Generic`, the BigInt and
element-read methods, `CallShape`, `Frequency`, `Operands`, `InlineExit`,
`BigIntSole`, `PureBody`, `GoCalls`) are derived so, from a gather that
takes each list of the learning by its header, an O(1) copy that is the list
as it was: a list of it only grows, appended past every header taken, or is
made anew -- `ssaHostsLeft` at each install, `regCallsMade` at a pc's first
call -- never written within a header's length
(`TestJITLearnedListsPersist`). The learned property sites (`poly`), whose
sites the exits write in place, are taken so too (`jitPolyTake`): taken, the
list is made anew at the next write of a site, which every writer gets
through one helper (`jitPolySiteAt`), and the one rewrite of a site's cases
in place makes them anew, so that a list taken never changes under its
header (`TestJITLearnedPolyPersists`). The gather copies whole what the
interpreter writes in place, the operators' BigInt marks, the operands' lattice and the calls'
counts. The methods that compare a call's callee, as its site's cache holds
it, with the realm's built-ins (`jit_snapcalls.go`: `CharCode`, `Substring`,
`FromCharCode`, `Intrinsic`, `IndexOf`, `ParseInt`, `BigString`) are derived
from the closure's call caches copied whole once a compile, in its copy
(`jitClosureCopy`'s `calls`, restored first where a site is empty, as
`regCallsRestored` restores them), and the realm's built-ins, a few words
copied once a snapshot; a native function's data, which the answers read of
a callee, is fixed when it is made. `NativeCalls` is derived from those
copies too (`jit_snaptargets.go`), with `ViaLeaf`, `Resumed` and
`EntryGeneric`, which read what it learns, through one implementation with
the spot's (`jitCallSrc`: `jitCallLive`, `jitCallCopy`), at every PC; only
typed code's are asked on the goroutine, at their PCs in the methods'
order (`jitSnapAskedAt`). The goroutine's part is to copy, look up and
make, by register pc, never reading the program the function is lowered
to (a callee's may not be lowered yet). It copies the call caches and the
learning's headers; the latter are taken once the PCs are asked, so that
they hold what the questions still asked on the goroutine appended, cut to
their lengths so that an append makes a list of its own, and the learned
calls' entries are never written in place either -- a target marked called
by its code, an inlined call's exits counted, a step's generators grown --
each such write a list made anew. It looks up the facts of each target the
copies name (`jitCallFacts`: what of `jitRegTarget` no argument count
decides, an arrow, a shared this; a learned construction's
`jitCallConstruct` and its pool's room), each call site's, once a closure
a compile, in one pass forward over its code (`jitCallSiteFacts`,
`jitClosureCopy`'s `sites`, which the inliner's callee walk reads too: the
function the binding before a call the interpreter has not made holds now,
a method call's seen callees), what `super()` and a push read of the heap,
and the realm's built-ins. And it makes what an answer must find made, as
the asking would: the links of the targets native callers may call, kept
in the snapshot's gained links (`gatherLink`), the only links a
derivation's effects may name; register code a binding's function has
none of (`regOf`); a RegExp literal's pool, a step's result objects' pool,
a generator function's call's pool, the copied layouts' cache; and the
pool of a construction no question has learned one at
(`jitRegSeedConstruct`), which the asking's `NativeCalls` did not see where
it looked for an array's pool before learning it, unless `Inline`'s
question there learned it first -- so the derivation does not see it either
(`allocHidden`). The pools and leaves a derived answer may name are kept
(`jitSnapData`'s `pools`, `leaves`), their roots and kinds asked ahead with
the answers'. The worker derives every answer from these, the program in
hand: a call's window, a whole instruction's operands. A derivation appends
to its copy of the learned calls, as the asking appended to the live list,
and the runtime's goroutine writes the appends when the compile is done
with, installed or thrown away (`jitSnapFinishers`, `jitTargetsFinish`),
from a list the worker prepared (`jitLearnedPrepared`). A compile thrown
away before a worker derived it is derived there first. A concurrent
compile writes no feedback until it is done, as V8's does not. The merge
puts a call's appends after what its list had when copied and before what
exits learned meanwhile, as the asking had placed them: a call's targets
are read in the order of its entries (`jitLearnedMerge`). The families'
derivations run by stage (`jitSnapDeriveStage`), so that `Inline`'s and
`NativeCalls`' appends are there for `Resumed`; their finishes too
(`jitSnapFinishStage`), so that a callee's entry is made before what it
learned is written into it.

The inline sites -- `Inline`, `ForEach` and `CalledClosure`
(`jit_snapwalk.go`) -- are derived on the worker through one
implementation with the spot's (`jitInlineSrc`: `jitInlineLive`,
`jitInlineSnap`; `jitInlineOf`, `jitForEachOf`, `jitCalledClosureOf`), as
Warp decides its inlining from what its serializer copied. Which callees
they may take is decided on the goroutine by `Inline`'s own decision as far
as it goes before it lowers (`jitInlinePrefix`: one native target, not a
cold call of the function's own, no megamorphic getter, no parent's
constructor, arguments only read), asked once a snapshot's gathers have run
at each call by its register pc (`discover`; `jitCallCtx` without a
program, its window the call's own registers), of the gathers' copies; the
calls' targets it finds are kept, with what finding them appended to the
keep, for the derivation, which finds them no more (`jitKeptTargets`) but
where a call's window is another (a literal's copy): as many as it found, a
run of the node's (`keptTargets`), found in a room the runtime keeps from one
compile to the next (`keptFound`) and copied out at their count, so that the
worker reads nothing the next compile's walk writes
(`TestJITSnapshotHoldsNoLiveFeedback`). A loop's callback and
a template of a closure the function makes are taken as they are. Each
callee taken is a node: what an answer reads of it taken there, what its
caches have seen taken into its learning, as an answer inlining it takes it
(`jitRegSeenInlined`), the hints its program is lowered of copied
(`jitRegHintsCopy`), and, of one its register code does not refuse to
inline, a snapshot of its own, gathered of its register code alone, nothing
of it lowered, its calls asked so in turn as deep as the builder inlines
(`ssa.InlineDepth`; a snapshot that deep is asked no inline site's
question) -- where the inliner's budget would take it. The calls of each
snapshot gathered are candidates (`jitWalkCandidate`), taken in the
inliner's own order (`ssa.InlineRank`: a small callee first, then the
call's frequency over the callee's size, the loops holding it, a
construction, the order offered), a call's frequency its count times its
caller's (`compile.LoopNesting` where it has none counted), one made too
seldom to inline offered not at all (`ssa.TooSeldom`, the inliner's own
test), nor a callee the build refuses for its program where the walk has
the program the asking lowered (`refusedByProgram`: `ssa.NeverInlined`,
`ssa.InlineCalls`), and admitted by the inliner's own bounds (`jitWalkBudget`:
`ssa.MaxInlineSmallTotal`, `MaxInlineTotal`, `MaxInlineAbsolute`,
`InlineReserve`). A callee past the budget is a node, its facts taken for
the derivation to offer it (`prepareNode`), but no snapshot of its own
gathered (`gatherNode`); a loop's callback and a template of a closure the
function makes are gathered as they are met. The walk does not see the
callees the build turns away -- one whose program it refuses, a callee
whose feedback does not hold -- which spend its budget all the same, so
that it may run out before a callee the build would inline: the build
does not inline that one, what a background compile has to inline being
what its walk gathered (`jitInlineSnap`'s `take`, counted as "not
inlined: not gathered" by `-jitreport`), where a compile on the spot,
asking the live state, may. The walk had gathered every callee its calls
reached, to the builder's depth: Web Tooling's typescript some 126,000 to
158,000 callees' snapshots in a run, of which its builds took some 6,500
to 7,800. What a function's register code alone decides of its inlining
(`ir.Inlineability`, `compile.InlineabilityOf`) is one predicate the walk
and the build both apply, as V8 decides a candidate's inlineability of its
bytecode when it collects a call's candidates (js-inlining-heuristic.cc
75-120, `GetInlineability`): too long (`ssa.MaxInline`), exception
handlers, a derived constructor, or a loop that its start reaches in code
longer than a callee with a loop may be (`ssa.MaxInlineLoop`) -- the
refusals of its program the code decides exactly, its size, handlers and
reach being the program's. An answer gives it the build with the callee
(`ssa.InlineSite`'s `Inlineability`, kept on the function's state for its
register code, `jitRegInlineabilityOf`), which refuses such a callee before
its size is admitted and its feedback made; the walk gathers no snapshot of
it and discovers none of its calls. The loop's refusal is the build's only
where a callee's own calls decide it (`InlineCalls`), not in a build that
inlines the calls of what callees are given (`InlineCallsGiven`): of a
function that makes a closure (`jitRegMakesClosures`) the walk gathers such
a callee. What needs the program -- globals, captured locals, the
operations an inlined frame cannot make -- the build decides after it
resolves the callee, and the walk does not prune on it. A callee that has
learned nothing is gathered of an entry made for the snapshot
(`jitLearnedScratch`), which the finish adopts as the function's where a
derivation read it (`regLearnedAdopt`, `jitFinishEntries`). The worker
lowers a callee's program of those hints, or takes the runtime's where it
is lowered of them, and the install keeps what it lowered
(`regKeepLoweredAt`); a node's answers are derived where a build first
takes it to inline it (`calleeOf`), its program bound then, as the
asking had asked a callee where an answer named it (`nestReg`). An inline
site's answer leaves its callee's feedback to the build (`ssa.InlineSite`'s
`Late`, `jitLateCallee`), which resolves it once its budget has admitted
the callee by its size (`Size`), as a callee is planned: a callee offered
and turned away has no feedback made, nor, from a snapshot, its answers
derived on the worker -- every answer had made its callee's, Typescript's
first run in the background deriving 3,749 callees' snapshots for the
2,227 its builds took. The asking on the goroutine nests every callee an
answer names, a call of several functions' targets among them
(`nestRegs`), so that the build on the worker asks no live state. The
gather's decision differs from the worker's only where it cannot know the
order the derivations take callees in, a megamorphic getter's answer
before or after the seen feedback, and there it takes the callee; a callee
a derivation takes that the gather did not is a miss (`CalleeMisses`),
which `TestJITSnapshotCalleeWalk` holds to none over Octane's functions. A
compile whose asking meets what a worker cannot decide -- a forwarder
inlined with its call's arguments, which reads its frame's receiver; a
parked callee, which the asking unparks; the function's typed code, or a
call site whose facts do not hold what its derivation reads -- asks its
inline sites on the goroutine as before, its callees lowered there, each
kind counted (`JITGoroutineTimes`' `Eager` counts); a callee's typed code
or such a site has the callee lowered and asked there alone
(`EagerLate`). So does a compile while any method the build asks at a PC
is neither derived nor asked by a gather (`jitSnapNodesBlocked`), which a
node, its program not lowered on the goroutine, could not answer.

A compile's own function may be gathered so too, of its register code
alone (`jitRegSnapshotOf` of no program), for the worker to lower it and
bind its program before it derives (`program`): no question then asks
the program on the goroutine. Its `CellsPool` is derived of the program on
the worker, of the learning's pool copied, a pool made there where it had
none -- allocations of its own, nothing of the runtime's -- which the
finish gives the learning where it still has none. Where the asking asks
the program after all -- the function's typed code, a call site whose
facts do not hold, a forwarder or a parked callee taken -- the snapshot is
none, and the caller lowers the function on the goroutine and asks again
of the program (`ProgramsAgain`); a snapshot of no program is bound
before any finish (`finish` panics otherwise). A worker builds, optimizes and compiles
from the snapshot
(`jitRegJob`), touching nothing of the runtime's; and the runtime's
goroutine installs it at a later check -- a sample (`jitRegHot`), at a call
or a back edge, or any call Go makes of a function with code or a compile
pending (`jitRegEnter`), or a native caller's ask for a callee's code whose
compile is done (`jitRegForAs`, outside `QJS_JIT_STRESS`'s schedule), or a
call of Go the function's own code makes with its compile done
(`jitRegCompileDueNow`, outside that schedule too): a
compile handed to the workers marks its function's closure (`closureCode`'s
`jitEnters`) so that its calls go to the JIT -- but for a function with
no code its native callers call by jitIn (`jitRegQueuedByJitIn`: a
callee's compile for them, or one they know), whose calls stay jitIn's
while it waits, its returns counting `jitQueuedPeriod` runs between
calls of Go that look at the compile, count the work toward it
(`jitRegWaited`; `jitRegDropStale` counts a period begun) and install it
once done (`jitRegArmQueued`): each call of Go had cost about 250 ns,
24,500 of them in Typescript's first run in the background -- and a call of code compiled again in the background installs the
replacement as one of its first code does, taking the code its worker
placed into the cache as the compile on the spot does its own
(`jitRegPlaceWith`, below). What the questions the build asked appended to
the feedback's lists, taken back, the worker puts back once it has built
(`replay`): the lists are the compile's own feedback's, its root's, its
keep's and its callees', which the runtime's goroutine reads nothing of
until the install but the links a compile under way holds (`holdsLink`,
`regUnlink`), and those it reads as the keep held them at the hand-over
(`jitRegJob`'s `links`) and as the questions took them back -- a link is
made on the goroutine alone, never by a derivation. Put back at the
install, they had been about 12 of its 40 us on Octane's Typescript. A question the snapshot was not asked
is a miss (`jitSnapMiss`): the compile is built at the install instead
(`regSnapMisses` counts them). A compile done while a native call under way
stands in a context that names no code of its -- a breach of the rule that
every one does (`jitRegCodeNamed`, below), in which Go knows neither the
level's function nor its code, which may be the code the compile replaces
-- waits (`jitRegInstallWaits`, `regUnnamedLevel`, asked once a drain
whatever the function): kept, no
longer one of the `jitJobsMax` compiles the background has room for, it is
installed at the first check after the breach is gone, as a compile on the
spot is not made meanwhile (`jitRegForAs`), rather than thrown away and asked
again. A native call whose context names the code it runs (`abi.Context`'s
`Code`) holds no install back: it goes on in that code, which is kept until
it returns (`regInUse`), and the calls after the install run the new code.
A function with a compile under way or waiting is not asked for
another (`jitRegCompile`). Meanwhile the function runs in the
interpreter, or in the code the compile replaces, valid and called by its
native callers, and is not compiled again (`regPendingJobs`). A run of the
code an install replaced goes on in it, valid (`jitRegReplacedBy`), as a
frame in code that newer code replaced goes on in it until it returns or
deoptimizes: its calls of Go do not leave for the new code
(`jitRegCompileDueNow`), nor its exits, where its code has an entry
(`jitRegGoOnAt`); the new code runs from the function's next call, and
the frame enters it at a loop's header -- a poll there exits where the new
code has code for the loop, or it can be compiled at once, and the exit
goes on in it, as newer code is entered by on-stack replacement at a loop
(`jitRegPollOSR`); in the background that code is asked for at the poll
and entered at a poll after its install. Only an exit the frame's code
cannot go on after -- no entry there (`jitRegResumeSeen`), no room on the
stack -- has it go on in the new code at once. So a compile in the background makes the code the compile on
the spot makes from the same feedback, and the frames that ran the code it
replaces go on in it where they would have gone on in that. What the code
it replaces learned at its exits meanwhile, after the feedback was asked,
the new code was not built for, and its exits there learn nothing more,
the learning done: the install leaves the function marked to be compiled
again for it (`jitRegJob`'s `asks`, `jitEntry`'s `reoptAsks`), as code
that learned is once it has spent a budget (`jitRegLearnedDue`). A compile
of a function deoptimized since it was prepared is thrown away at the install
(`jitRegJob`'s `deopts`), and so is one whose code in the cache a native
call still runs (`jitRegEntry`'s `levels`), that code asked to be compiled
again. Code for a frame waiting at a loop whose entry escape analysis
dropped (`jitRegLoopCode`) is compiled in the background
too, as V8's OSR compiles are concurrent: the job (`osrAt`) is the
function's (`jitEntry`'s `osrJob`), whose state the cache lets go of only
once the job is installed or dropped (`regLifeSpare`), the frame goes on in
the interpreter meanwhile, and the install keeps the code as the function's
(`regKeepOSR`), or its refusal, so that the loop asks for none again until
the function's code is compiled anew or let go of, as on the spot -- or
throws it away where the function deoptimized, its
code was let go of, or its code was compiled since from more than the job
learned (`jitRegEntry`'s `learned`), its loops then that code's to learn
of. Top-level code is compiled on the spot.

While a function's compile waits, its budget begins anew (`jitRegHot`), as
V8 begins a function's interrupt budget anew while its compile is under way:
its loops' back edges count it down, the interrupt budget's checks and its
calls installing the code meanwhile, and the next ask comes a budget later.
Its budget left spent, each back edge had been a check, a call of Go, the
waiting slower than the interpreter. A function the background had no room
for (`jobsFull`) keeps its budget spent and asks again at the interrupt
budget's checks (`jitRegArmEdges`). The work a function does waiting, its
samples' and its native callers' asks, is its job's (`jitRegJob`'s
`waited`), and the process's workers take first the oldest queued code
for a loop (`jitTask`'s `urgent`), a frame running the loop in the
interpreter for it, as V8's dispatcher moves a job to the front of its
queue for a frame still in its loop unoptimized; then the queued compile
whose function did most (`jitWorkerPool`'s `next`), as HotSpot's compile
queue serves the method invoked most since it was queued: one no longer run waits behind
those that are, and once it has done no work from one of the flush's ticks
to the next, an epoch or more of the program's running, its runtime drops
it unbegun (`jitRegDropStale`), as HotSpot drops stale tasks; it asks again
once hot again. A compile no worker has begun by its function's second ask,
two budgets of the interpreter's work after it was handed over, is taken
back (`jitRegTakeBack`, `jitTakeBackAsks`): made on the runtime's goroutine
and installed at once, a worker that comes to it after leaving it as it is.
A compile takes about as long as the interpreter spends on two or three of
its function's budgets, so that a process whose cores are all busy -- a
host running a runtime on each -- waits for its code no longer than about
twice what compiling on the spot costs. A worker places the code it compiled
(`jit.NewSSACodeApart`), apart from the code the runtime's goroutine runs
meanwhile: on pages none of the arena's code was ever in or ran from
(`PlaceRawApart`'s rule), so that the install takes it as placed
(`jitRegPlaceWith`), its pages sealed and the instruction cache flushed off
the program's time; an install that throws the compile away, or has no room
for it, closes it. Each batch placed so begins 27 cache lines further into its
page than the one before (`apartStagger`): functions compiled one by one would
else all have their first lines in the same sets of the instruction caches.

A compile in the background lowers nothing on the runtime's goroutine
where it can help it (`jit_bgroot.go`). A lowering is a function of the
register code, which is never rewritten, the function, the kind of program
and the hints the code learned, whose lists only grow; so a worker makes the
program the goroutine would. A compile whose snapshot is gathered of no
program (above) is handed over with the function's hints as they are,
copied, and the programs its lowering had made of them, if any
(`jitRegHintsCopy`, `jitRegRoot`): programs lowered with every one of those
hints, none of before the code learned one (`jitHintsSame`;
`TestJITHintsEachField` asks each field of `Hints`). The worker's first
step lowers the function, the kinds that share its program at once
(`jitRegLowerKinds`), or takes the programs made, chooses the kind as
`jitRegCompile` does on the spot -- an entry's, or, refused as host
operations alone, a callee's where it is compiled for its native callers or
a hot one's where a call it makes is native -- and binds the snapshot to it
(`program`), which derives. Its callees' programs are lowered as `Inline`
takes them, on the worker too (`regKeepLoweredAt` at the finish). The
install keeps the programs in the function's lowering, as one lowered on
the goroutine is kept, counted and trimmed the same; where no worker ran,
the drop of a stale job and the install lower it there first (`lowerRoot`
is done once), and a refused lowering finishes nothing, its compile refused
as one lowered on the spot is. A function whose lowering was refused before
is refused on the spot, not handed over, nothing gathered -- one of host
operations alone too where it is neither compiled for its native callers
nor makes a native call (`jitRegCallsNatively`, asked before its feedback,
as on the spot); typed code is lowered on the goroutine: its link asks for
its code once (`jitTypedLinked`). On Octane's Typescript, the root's
lowering and its callees' had been about 50 of the 254 us a compile in the
background spent on the goroutine.

**Compiling again.** Code is compiled again, in place, when:

- a guard failed: the code is invalidated (`jitRegInvalidate`): its link
  cleared, Go no longer
  enters it, and the interpreter runs the function until it has spent a
  fresh budget, a change of its caches' feedback meanwhile delaying the
  compile (`jitRegWarmUp`), as V8's deoptimizer resets a function's budget.
  The calls Go makes of it for its native callers spend it too, an
  invocation each (`jitRegNativeCalleeN`), a loop of a built-in's call an
  invocation for each element; a leaf's, which the interpreter's calls
  answer without a frame and so never sample, is compiled again at its
  native callers' next ask. However often a function deoptimizes, it is
  compiled again, as V8 limits no function's deoptimizations: each widens
  the site it failed at (below, "Deoptimizations end at their sites");
- its exits learned what it is to be compiled for -- a call's target, a
  site's case, a callee to inline, a loop of a built-in's call, an entry
  after a call: the code is marked (`jitRegReopt`, `reoptPending`) with
  no deoptimization, as V8 never invalidates code for
  feedback. It stays valid -- Go enters it, native callers call it through
  its link -- and is compiled again once it has spent a budget since it
  began to learn, with nothing more learned meanwhile
  (`jitRegLearnedDue`): its invocations, Go's entries and the
  runs it went on in after leaving, and native callers' calls, each its
  length, with the work its native stretches did -- their back edges, each
  its loops' mean length, and the instructions to where they left
  (`jitRegStretchWork`) -- and the
  interpreter's in its loops before Go entered them (`jitRegSpent`). A
  call of Go its native run makes counts the work the run's stretch has
  done so far (`jitRegRunWork`), as V8's optimized code spends its budget
  at each `JumpLoop`, not only where the stretch ends -- at an exit, or at
  a poll the varied interrupt budget makes, which would have a loop that
  learns at its calls of Go compiled again wherever a poll happened to
  come. What it learns after its budget began raises what is
  left to `jitICThreshold` invocations' worth from then, at the next such
  call (`jitEntry`'s `tierLearned`), as V8's `NotifyICChanged` raises a
  budget when feedback changes, not from where the budget was spent. It is
  compiled at a call that enters it (`jitRegEnter`), even judged slow, which
  would never be entered and never compiled for what it learned otherwise;
  at a call of Go it makes -- a property's read or write Go makes for it
  among them -- which then leaves for it unless a native call of
  it in an outer run runs it (`jitRegCompileDueNow`) -- a native callee's is
  compiled once the unwinding has let it go (`jitRegUnwind`), code only
  native callers call having been compiled again at none of these otherwise;
  at a sample, at an exit, or at a loop's poll, which leaves for it rather
  than calling Go while it learns (`GoPoll`), and a run goes on in the new
  code (`jitRegGoOnAt`, `jitRegReoptimize`). The compile is asked with the
  register pc the frame Go goes on with waits at, and the runs of the code
  Go is inside after their calls of Go, each learned as resumed first, so
  that the new code has the entries they go on at, as V8's compile for a
  frame carries its bytecode offset: the call the frame waits after is often
  the one just learned, which the new code makes natively, with no entry
  after it. Where Go goes on after a call or an element's write the code
  was built with no entry after (`unresumed`) all the same, the code is
  compiled again at once with the entry and goes on in it
  (`jitRegResumeSeen`). An element's write leaves only where Go refuses it
  -- an append is a call of Go that goes on -- so, as V8's code is entered
  only at a function's start and its loops, it has no entry after it until
  Go has gone on there: an entry after each had cut a loop of element
  updates into a block a write, joined by phis. A recompile refused
  keeps the code it has.

A change of a function's caches' feedback alone has its code compiled
again for nothing: its mark (`jitFeedbackMark`, `jitLearnedMark`) only
delays a compile, so that an exit the interpreter finishes, filling the
caches, does not drop the code and compile it again. Code
compiled before a site's cache knew a shape reads it by a scan, which never
leaves native code to learn one.

**What is entered where.** Of the code compiled (`jitRegTakes`), what
`jitRegCalled` says -- neither a generator's nor an async function's code,
nor top-level code -- is entered at its start by calls, native callers'
among them, and inlined. Top-level code, which runs once, is entered only by
on-stack replacement at its loops, as V8 enters top-level code: its
declarations before them run in the interpreter. A generator's or an async
function's frame, which the interpreter suspends at each `yield` and `await`
and makes again at each resumption (`regGenRun`), is entered at its loops
and where it resumes (`jitRegEnter` from `regGenRun`), a first run past
`gen_entry`, which does nothing there: the lowering gives the code an entry at
each resumption -- past `gen_entry`, past an `await`, past the jump after a
`yield` that a resumption by `next` goes on past, and at the return path
that jump goes over (`compile.LowerReg`'s entries). The suspensions -- `yield`,
`await`, `yield*`, the parameters' end, a delegation's step -- and
`gen_entry`, which reads how the frame resumed, are exits Go does not run
whole (`regWholeRuns`). At a `yield`, an `await`, a `yield*` or the
parameters' end, Go suspends the frame itself (`jitRegSuspend`), as the
interpreter would: the pc past it
kept for the resumption, the run not ended in the interpreter, so that a
`yield` of a generator Go resumed does not end a run there. An async
function's `await` the interpreter would go on from in place -- the frame
resumed by its await's job, no job queued, the value awaited settled, so
that the job the await would queue would be the queue's next, resuming the
frame with what the value settled to at once (the VM's `regSuspend`) --
native code goes on from in place too, with no exit (ir's `Await`, ssa's
`await`): `ssa.OpAwaitReady` reads the frame's kind, which Go gives each
run of an async function's code (`abi.Context`'s `AwaitJob`), and the job
queue's next index and length where the VM keeps them (`JobHead`,
`JobCount`), at the await -- a call before it may queue a job, so no two
are merged -- and exits to the await's state where the frame is to
suspend; a value no object is its own, and an object's is what Go finds it
settled to (`ssa.GoAwait`, the VM's `regSettled`), a fulfilled promise of
the realm's constructor's value, Go refusing anything else, which leaves
at the await. The interpreter's interrupt check there is its budget's;
native code's loops poll at their back edges. An async generator's awaits
never go on in place, the interpreter's rule. Go made each such await at
an exit before (`regAwaitsInPlace`, which an exit at one still asks), an
exit and an entry some 25 times the interpreter's await: `async_await`'s
loop, an await at every turn, was judged slow for its exits and left to
the interpreter, at 20.4 ns a turn with the JIT on a Ryzen 5 3600, and
runs natively now at 4.7; `async_busy`'s, an await every 256 turns, 5.9 to
4.3. A throw a resumption injects -- a
rejected `await`, a generator's `throw` -- that a handler of the frame's
takes Go catches before the frame runs (`regGenCaught`), the value thrown
in the handler's register as `regCatch` gives it, and the code is entered
at the handler, where it has an entry as for a throw Go catches at an
exit: left to `gen_entry`, the interpreter caught it and ran the rest of
the frame, an async function's loop that awaits a promise that may reject
natively in its first run alone. A delegation's step is left to the
interpreter, which goes on with the frame there; the steps after its first,
each a resumption's, `regGenRun` makes itself, before the code is entered
(`regGenDelegate`). A synchronous generator's
code a loop's step or a call of `next` resumed natively suspends it at a
`yield` itself (see [Control flow](#control-flow), "Generators' steps"). A
generator's or an async function's code is compiled at its loops' samples
and by the resumptions Go makes of it, each an invocation that spends its
length of the budget (`jitRegResumed`, `jitRegHot`): an async function whose
loop awaits at every turn is resumed at every turn, and its back edges may
be too few for a sample. Code refused for host operations alone is asked
again once its resumptions have done `jitHotWork` of it, counted up to 255
ahead (`jitResumeSkip`), so that the others are the interpreter's with no
look at the function (`jitResumeSkipped`). Its entries are
none OSR's -- none escape analysis may drop, for its resumptions' sake -- so
its loops' headers are found from the program (`jitRegShape`).

**Entering.** The code is entered:

- by a call from any site: the template's `closureCode` marks a function
  with code (`jitEnters`, set with it, `setJITReg`), which `rhCallW`'s hit
  and `regEnterW` test, entering the code (`jitRegEnter`), and the native
  call handler too, on both architectures, which calls Go for it with no
  exit (`nativeJITCall`) -- one test a call pays; no site is marked;
- by native callers, through the function's link (see [Native
  calls](#native-calls));
- by on-stack replacement at the loop whose back edge took the sample
  (`jitRegLoop`), from inside the dispatcher that runs the frame, in the
  code compiled for that loop (below);
- at an await the interpreter goes on past in place (`rhAwait`,
  `jitAwaitResume`): a resumption of the frame, as the job the await would
  have queued would make it, which goes on in the function's code where
  that has an entry after the await, as `regGenRun`'s resumption enters it
  -- judged as a run begun inside its loop where the await is in one. An
  async function whose loop awaits a settled value at every turn never
  resumes through `regGenRun`: its frame had run its whole invocation in
  the interpreter until code for its loop was compiled apart for it, a
  second compile, where V8, whose every await suspends, enters the
  function's code at the resumption. Code judged slow is not entered so
  either, and the await counts toward its retry (`jitResumeSlow`);
- at the next back edge of a frame whose valid code left it where it has
  no entry (`jitRegLeaveTo`), the interpreter's check made due there at
  once (`regGoOn`, `regForced`) and spending no budget: the interpreter runs
  the rest of that iteration, as from V8's deoptimizations, not the rest of
  the invocation. Code with a loop: a header it has no entry at
  (`unentered`), where the frame goes on in the code kept for it (below),
  or an entry at one, the code for on-stack replacement's; code with none, whose frame's invocation ends in the
  interpreter, does not spend its caller's check. Not where it left at a
  `ret`, a `yield` or an `await` (`regEndsFrame`): the frame's run ends or
  suspends there, and the next back edge is another frame's, whose budget
  the check would spend for no sample, and a generator's code leaving at
  each `yield` would keep its for...of loop's function from ever being
  sampled.

**On-stack replacement.** A function's code is entered at its start
alone, and at no loop's header: an entry there merges what comes round the
loop with what the entry loads, in phis, and loses what the code knows at
the header -- the shapes of what the loop does not change, `this`, its
arrays, its numbers unboxed. So the build gives a function's code no entry
at a loop (`ssa.Func`'s `Unentered`, every header but a generator's, whose
resumptions enter it inside its loops; the builder's `loopEntries`), and a
frame the interpreter runs in a loop goes on natively in code compiled for
that loop apart, as V8 compiles code for on-stack replacement: the function
built for its header (`ssa.BuildInAt`, `ssa.Func`'s `FrameAt`), entered
there alone -- no entry at the start, nor any other that no path from the
header reaches, so that the code before the loop is not built and nothing
merges at the header but the entry and the loop's back edges. Its entry
(`ssa.Entry`'s `OSR`) is by the instruction the header's register pc
lowers to first (`p.At`), the registers live there loaded from the window,
and escape analysis keeps it, the objects the loop carries made there. It
is the function's, one for each loop a frame waited at, by its header
(`jitEntry`'s `osr`, each with its header, `osrAt`; `osrFor`), as V8 keeps
a function's code for on-stack replacement in its feedback vector's slot
of the loop (`FeedbackVector::SetOptimizedOsrCode`), whatever code of its
own the function is given. The function's code installed -- compiled for
the first time, again for what it learned, or after a deoptimization --
lets go of the code for its loops built from less than it learned at its
exits (`jitRegEntry`'s `learned`, `jitLearnedCount` when it was compiled, a
count that never falls: a call learned by its object and called by its code
since, and one let go of as its function died, are in it too;
`regOSRAtInstall`), which would leave where the new code does not, and of
the refusals, asked again of the new code; the rest stays, and a frame at
its loop goes on in it from the new code. Code for a loop built from all
the function's code was had been compiled again, the same, once that
code's install let it go: NavierStokes' reset, its loop's code compiled,
then its function's for what both had learned, then its loop's again --
15 compiles in a run of the V8 suite and Octane. The function's code let
go of with nothing in its place -- flushed, parked, made room for -- takes
it along (`dropReg`, `regParkEntry`, `regDropOSR`); none of the three
happens while a run is in it, which uses the function's code and what its
callees learned as a run in that code does (`regLoopRuns`). Its bytes are counted
once, as the function's (`regHeld`), and an install counts as given back
those of what it lets go of (`regReplaced`); the cache's walk marks its
feedback through the function's state. A frame comes to it
(`jitRegLoopCode`):

- at the check made due at once for a frame the code left to the
  interpreter in a loop (`jitRegLeaveTo`): compiled at once if it is not
  there, the frame gone on in it -- the code it left for a frame there
  before, and the code a run of it leaves, which has an entry at its own
  header, gone on in at once. As every check, it first installs the
  compiles in the background that are done: a frame whose code leaves it at
  each turn of a loop comes to no other check, each of these giving it a
  whole budget of back edges again, and the code compiled for it, the outer
  loop's or its function's for what the exits taught, had waited, done, for
  the call's end;
- where the code left the frame at a loop's header it has no entry at --
  a poll that counted the loop's work toward a compile, a call Go
  finished there (`jitRegGoOnAt`) -- compiled at once if it is not there,
  the frame gone on in it rather than in the interpreter to its next back
  edge;
- at a sample, for a frame found at a header with no such code, once the
  function's code's urgency (`osrUrgency`) is past the loop's depth
  (`regLoopDepth`, the loops it is inside of): one more at each check
  that ends the OSR budget of the function's own frames
  (`jitRegArmEdges`), and at a check of the runtime's interrupt budget
  only once a budget of that work is done since the last raise
  (`jitRegEntry`'s `osrRaised` against `osrWork`), none for code compiled
  anew. Raised at every check of the interrupt budget that found a frame
  in a loop, the urgency had followed where other code's work left that
  budget's end: React's `Za`, in the server rendering, had its loop
  compiled at every render or never. An outermost loop's code is
  compiled at the first check; a loop inside another at a later one, and
  a frame that has left the inner loop meanwhile has the outer loop's
  compiled, which runs more of the function natively -- V8's OSR urgency,
  raised at each interrupt tick of a frame still in its loop once its
  function has code, against `JumpLoop`'s loop depth.

The code for a loop inside another is built from its header to the end
of the function, and a back edge to the header of a loop around it leaves
there (the builder's `jumpTo`): a block that exits to the interpreter's
state at that header as a poll does (`ir.BudgetExit`, `abi.ExitPoll`),
where the frame goes on in code compiled for that loop -- the second way
above. Nothing before the code's header is built, and the header is
reached by its entry and its own back edges alone: it is the code's
outermost loop, as loop peeling and the facts at a loop's header need.
Built too, the outer loops had been inside the inner loop's natural
loop, every outer turn and its calls with them. One more code is
compiled for each level of a nest a frame comes to, each entered once,
as Maglev's code for on-stack replacement leaves at an outer loop's
`JumpLoop` (`kOSREarlyExit`, maglev-graph-builder.cc 18035-18040).

The check of a frame whose back edges spent its function's budget in a
loop compiles nothing: it asks for the function's code (`jitEntry`'s
`requested`), which the function's next call compiles and enters at its
start, and the frame goes on in the interpreter -- as V8's tick that
decides to optimize requests the function's code, which its dispatch entry
then compiles at the function's next call. A call that finds the background
queue full keeps that request for the next call. Its own frame gets
a fresh compile budget of back edges, so that only a long loop can
take the next free place for itself. While the code is asked for,
the function's frames' back edges count a budget of
`jitInvocationsForOSR` (100) invocations, V8's budget for a function
with a request for Maglev, and each time they have spent it, a check that
finds a frame still in a loop raises the function's urgency
(`jitEntry`'s `osrUrgency`). A first raise at a header before
the one that asked for code (`osrRequestPC`) counts but waits one
more budget. An inner loop may have spent most of the work just as
the outer loop ends, leaving a call to replace the code at once.
Advancing to the next loop or raising urgency again costs no delay. Once urgency
is past the loop's depth and the check allows it, the code compiled
is the function's built at that loop's header for the frame
(`jitRegEntry`'s `frameOnly`), as top-level code is: entered there, and at
the function's other loops by code kept beside it, but not by a call,
whose check compiles the function's code in its place (`jitRegHot`,
`jitRegForAs`), nor by a native caller, whose call of it is Go's; a call
whose compile is not made at once -- in the background, or put off for
room -- runs in the interpreter with its first back edge a check, which
enters the code for the loop where the frame is at that loop. A frame
running in such code, or in the code kept for a loop, goes on in it when
its function's code is installed or compiled again meanwhile -- during a
call it makes, say -- as any frame goes on in valid code newer code
replaced (`jitRegReplacedBy`, above): only an invalidation and the code's
own exits -- a guard's failure, an exit with no entry to go on at
(`jitRegResumeSeen`), a leave for what the code learned at its own calls
of Go once that is due (`jitRegLearnedDueWith`) -- take the frame out, and
the code, retired from the cache, is kept until the frame leaves it (a
run's hold across its stretches, `regInUse`). Left for the newer code at
the return of a call it had Go make, the frame had no entry to go on at --
the function's code has none in its loops, nor its own after a call of Go
it had not gone on past -- and its function was compiled again and the
frame finished in the interpreter: NavierStokes' project at its call of
lin_solve, in 19 of 20 first runs in the background, and reset, in its
function's code for its loop when its function's code was compiled again
for what it learned since. In the
background, code for a frame's loop alone is code for a loop, as the
job kept beside a function's is: urgent in the workers' queue, never taken
back onto the runtime's goroutine; while it is queued or under way the
function's frames' checks raise no urgency and ask for nothing, and a call
keeps the function's code asked for, compiled at the call after its
install -- as V8's tick returns at once for a function whose compile, its
OSR compile among them, is in progress (`MaybeOptimizeFrame`). Asked
again at each raise, such a job had been taken back at the second, and a
call's ask had ended the request. And while the function's code is
queued or under way -- in place of code for a frame's loop alone, or
again -- a check compiles no code for a loop beside the code it has
(`jitRegLoopCode`): V8 resets a function's OSR urgency when its compile
is queued, and its ticks raise none while it is in progress, so that
`JumpLoop` enters only the OSR code it has. Compiled beside that code,
code for the loop was thrown away at the install, the code it was beside
no longer the function's: four compiles of NavierStokes' first run in the
background, beside its solver's code for its frames' loops alone. A
deoptimization of that code ends the request, as V8's deoptimizer resets
a function's tiering requests and budget: the check that spends the fresh
budget asks again, and a later one compiles code for the loop again;
compiled again for what it learned at its exits, it is such code again.
It is
counted as code for a loop, not as a compile of the function's
(`osrLearned`). So a function called once whose loop runs long -- an
emulator's set-up loop over its 65,536 addresses -- is compiled for its
frame alone: compiled at the check, its code had never been entered and
was compiled again, with the loop's, at each deoptimization of its loop's
code, 39 of Octane's Gameboy's compiles, 3.6 of its 9.6 MB. Compiled at that check
with the code for the loop too, the code for the loop was entered once, by
that frame about to leave the loop: 30 of Mandreel's 33 such compiles, 57
of Typescript's 63. A test whose one invocation's loop is to run natively
in the function's code makes both at the first check still (the VM's
`jitTestConfig.osrAtCompile`).

Compiled in the background, the job (`osrAt`) is the function's, and the
frame goes on in the interpreter until its install keeps it
(`regKeepOSR`). A refusal is kept too, so that the loop asks no more until
the function's code is installed again. A run in it stays in it at its
exits while the function keeps it (`jitRegReplacedBy`); what it learns is
the function's (`jitLearned`), and once that is due the function's code is
compiled again for it, the frame going on from there in the interpreter
and at its loop in code for it compiled anew, the old one built from less
than the new code learned.

The two codes are one speculation, compiled from one feedback: the code for
a loop fails where its function's code, compiled from no more learning
(`learned`), would. So a deoptimization of the code for a loop invalidates
the function's code too (`jitRegInvalidate`), and the function's code
compiled next has what the failure taught -- kept, the function's code had
failed at the same site at its next call, two deoptimizations, and two
compiles, for each change of feedback. A deoptimization of the function's
code inside one of its loops -- its exit's register pc, or the call an
inlined callee's is inlined at, from the loop's header to one of its back
edges (`regLoopHolds`) -- invalidates the code for that loop compiled from
no more learning, as V8's deoptimizer marks the code for on-stack
replacement of each loop that holds the exit
(`DeoptAllOsrLoopsContainingDeoptExit`, runtime-compiler.cc 352-397); the
code for its other loops stays, entered while the function warms up
again. A frame still running the other code may fail there all the
same, as a frame in the function's code fails where the code for its loop
already did: a deoptimization of code compiled no later than the site's
last one counted teaches nothing more (`jitSiteDeopt`'s `mark`,
`jitState`'s `siteStale`), neither widening the site nor counting toward
its top, so that one change of feedback is one, however many codes meet
it. The dispatcher goes on where
the code leaves the frame (`jitRegGoOn`): at the register pc of a
deoptimization or of an instruction with no entry after it; or, where the
code returned, at a `ret_undef` of the code's own, or at a `ret` whose
register no closure captures, given the value (`findReturns`). Code with
neither, where it has a `ret`, is not entered so. An exception no handler
of the frame's takes ends the frame (`regDone`). Top-level code, which
nothing calls, is compiled for the loop a frame of it waits at
(`jitRegFrameAt`, `regLoopAround` where it is compiled again in a run), as
the code for on-stack replacement there; its other loops' code is kept
apart from it the same way. An entry at a loop's header the build did not
mark `OSR` -- any header of a generator's code -- is a loop entry all the
same (`jitRegShape`).

**The clock of back edges.** Native code's work is counted by one clock
(`Runtime`'s `edgeClock`): the back-edge budget less the runtime's credit
(`edgeCredit`), which takes up every change of the budget that no back edge
made -- a check's new budget, and the budget a check made due at once throws
away, in Go (`setBackEdges`), in the native handlers (nativegen's
`feedbackEdgeAMD64`, `blDueAMD64`), where optimized code gives itself a budget
(mir's `edgeSpare`) and in the baseline tier's code that
counts its edges for its template (`laySpent`; typed code counts none, and
throws no budget away). So the clock falls by one at each back edge, whichever tier
runs it and whichever way its function was called -- by the handlers,
through the bridge, by `jitIn` or `linkIn`, natively, in tail position or by
Go -- and at each poll at a function's start or in a deep tail call, and
never otherwise; a loop the code tests at its end takes one back edge fewer
than it makes turns. `TestEdgeClockFallsByEdgesRun` holds it. Three accounts
are kept by it, each at the mean length of the function's loops:

- a stretch's work (`ssaStats`' `work`, and `bridgeWork` for a level the
  bridge entered that returned to it): the clock's fall from the stretch's
  start to its end, what ran beneath it included. A stretch begun beneath
  another holds its part and the outer one holds it too, once each;
- a native callee's before each of its calls of Go (`calleeWork`): the fall
  since the run's native code last went on from Go (`Runtime`'s `edgeOn`,
  set and put back with the run calls of Go are of, `jitRunMark`) --
  the stretch's start, the last call of Go any of its levels made, or a
  native callee Go finished. What Go ran there is no work of the code's.
  Edges other native levels of the run took since count, as a native call
  leaves nothing to tell them by, and those of functions the handlers ran
  for them (`jitIn`);
- a run's begun at a loop, before each of its own code's calls of Go
  (`runWork`): the fall since the run began or its own code last went on
  from such a call, judged or not.

**Profit.** Each native stretch -- an entry, the code entered again after
an exit, a call of Go -- costs what an exit and an entry would
(`jitSSAMinWork`), against the work the stretch did (`jitRegStretchWork`):
the back edges run in it, at the mean length of the function's loops in the
program's instructions (`irLoopMean`), and the distance to where it left
-- for a return, to the return its block ends at (`retAt`): a return's
exit site is its block's start. Both count each call the code inlines at
the instructions of what it inlines there, at every depth (`workAt`,
`ssa.Func`'s `InlineWork`): the callee's body is work the code does.
Every `jitSSAProbe` stretches, code whose work does not make up for
them Go no longer enters (`entrySlow`), native callers calling it still.
The interpreter's calls of such code run its register code in place,
from the bridge's check with no call of Go (`inPlaceCheck`; docs/calls.md,
"The bridge"), counted toward its retry as Go counts the calls it
declines, as do its calls of a leaf, which Go answers without the leaf's
code: each had been a round trip through Go to be declined, 230,000 of
them in Typescript's first run. What a stretch is charged
(`jitSSAMinWork`, 20 instructions' work) prices a call the bridge enters
about right. Measured on a Threadripper PRO 9985WX, such a call costs
about 20 ns more than the handlers' call of the same tiny body (34 ns
against 14), and native code pays for it from about 16 turns of a loop's
body on: the entries the bridge makes and those it could make are
charged what they cost, within the judgment's grain. A round trip
through Go, 600 to 900 ns, it charges far less than it costs
(docs/jit-design.md, "The baseline tier and calls").
The stretches are Go's entries and the calls of Go made in them; a call
of Go the code makes as a native callee's level (`jitRegRun`'s own -1)
is counted apart (`nestedGoCalls`, `nestedCaught`), its work being the
callee's, which `jitRegCalleeProfit` judges by `calleeGoCalls` against
`calleeWork`;
stretches begun at a loop are judged apart (`loopSlow`) -- and so are a
run's stretches after its host exits, where native code goes on at once,
a run that left at a
loop judged slow leaving to the interpreter after the instruction Go ran,
as one begun at the code's start does once its entries are judged slow
(`jitRegGoOnAt`): what Go no longer enters, it no longer goes on in after
an exit -- and so are the settled calls of Go -- not a call of a function it may come to call
natively, but an async function's, which native code never calls
(`jitRegGoSettled`) -- of a run begun at a loop (`jitRegRunGoProfit`), unless the compiled code contains native calls or has learned a native call
in or after the loop (`jitRegLoopCallsNatively`), and unless another compile's
code has replaced the run's, which goes on in it from its next poll
(`jitRegSuperseded`). A run begun at a loop's
header for a frame a run begun at the function's start left for the rest
of its invocation -- a deoptimization's, at a call no run had made say --
is judged as that run (`jitState`'s `regLeftStart`), as a frame valid code
left goes on judged as the run that left it (`regGoOnOSR`): judged as on-
stack replacement's, a loop the first run kept native was found slow for
its calls of Go once a deoptimization had sent its frame back through the
interpreter. Judged slow there,
the run leaves once that call is made (`jitRegRun`'s `leave`). A native
callee's calls of Go are judged too, beyond what its native callers' calls
in would cost declined, two and a half calls of Go each
(`jitDeclinedNum` / `jitDeclinedDen`, where the prices stand;
`jitRegCalleeProfit`), unless it calls functions natively, as for a run:
code that does not pay is neither entered nor called natively
(`notNative`). A call of Go the code learned to make natively since it
was compiled -- its function among the calls learned past the code's own
(`jitRegEntry`'s `learnedCalls`), or a generator a step resumes -- is left
out of all three judgments while the compile for it is pending
(`jitRegGoLearned`): the learning's price, which that compile removes, as
V8 starts a function's interrupt budget anew when its feedback changes;
from a refusal, a compile put off for want of room with none queued
(`reoptStuck`), or an invalidation on, it counts again. Go
enters such code again after `jitNativeRetry` calls of it, doubled each
time (`jitRegRetrySlow`), a loop's checks of code judged slow at loops
counting as such calls. Until the retried code's calls of Go are judged
anew, at the next `jitSSAProbe` of them, those of every run Go begins are
judged as they come, wherever the run begins (`jitEntry`'s `loopRetried`,
`jitRegRun`'s `judges`): a retry at the function's start, or at a loop that
ends before so many calls, would otherwise have the next run begun at the
start make every call of its loop natively, as no run begun there is judged
at its calls. Native
callers call it again after `jitNativeRetry` of their calls, doubled each
time it was found not to pay (`jitRegRetryNative`): each call a native
caller makes of it through Go counts, whether Go enters it or not
(`jitRegKnownCallee`, from `jitRegCallSeenOf`), as do Go's entries
of it at its start; and at a retry of code judged slow at its entries the
calls declined since native callers were kept from it are asked for the
same number (`nativeFrom`), since the handlers make those in place, where
Go does not count them. Compiled again, it is judged afresh: entered, and
called natively, until the new code is found not to pay in turn
(`jitRegCached`) -- at its loops too (`loopSlow`): judged there by the code
before, a loop whose first code left at an inlined callee's exit at each
turn, the inlining given up for it after 16 such exits while 64 stretches
found the loop slow, ran in the interpreter for the rest of its invocation.
But the function's code compiled in place of its code for a frame's loop
alone from no newer learning -- what its code learned at its exits and
its deoptimizations the same (`jitRegEntry`'s `fed`, `jitRegFed`) -- keeps
the verdict that code's runs reached: the two are one speculation, as a
deoptimization of either invalidates both. Judged afresh, a loop of
`JSON.parse` found slow in its loop's code had its function's code,
compiled at the next call and entered at its start, make all of that
run's 262,208 calls of Go natively (`json_parse_small`).
Its calls of Go as a native callee are counted afresh with its native callers' calls into it
(its link's `in`) wherever those are -- compiled again, compiled again for
leaving (`jitRegUnwound`), called natively again -- as its stats
(`ssaStats`) begin anew. What Go declines counts toward the work the function
spends for a compile for what it learned (`jitRegSpent`'s `slowCalls`), as
its native callees' work between their calls of Go does (`calleeWork`).
A resumption of a generator's or an async function's code judged slow is
declined the same way, and the next `jitSSAProbe` resumptions run in the
interpreter without a look at the code (`jitResumeSkip`), whichever way
they are made: by `regGenRun`, an async function's first run
(`regAsyncRun`), or an await gone on past in place. `JITReport` shows
it as slow, with the calls the interpreter made of it.

## The SSA build

`ssa.Build` (`BuildIn`, in a workspace) turns a program into typed SSA
(Braun et al.), asking the feedback at each site: a property's shape and
index from the site's inline cache, up to four shapes (polymorphic), the
prototypes a method was found on, a global's cell, the functions a call has
called, a literal's pool. `ssa.Optimize` unboxes numbers, computes in int32s
where the uses truncate, merges guards a dominating one already made
and values a dominating one of the same operands computes,
removes what escape analysis leaves unmade, removes dead code and keeps
references alive across stores and calls (`keep.go`). Its passes ask
dominance of the dominator tree (Cooper, Harvey and Kennedy's), each block
holding its interval of a walk of the tree, which an ancestor's encloses:
linear in the blocks, as a function of 65,600 statements needs. The builder
reads only the IR and the feedback: `ssa` and `mir` do not import
`internal/bytecode`.

Optimize ends by numbering the values left 0 to n-1 in the order of their
IDs (`compactValues`), a value's new ID its rank among those left, read
from a bit of each ID and a count by 64 of them: the backend's tables by
value ID and its liveness' sets are then as long as the function's
values, not as every ID the build and the passes made -- a third to
two thirds of them gone in the compile-work corpus -- and the order the
backend breaks its ties by is kept. The origins kept are numbered with
them.

**States and entries.** A state's PC is its origin's register pc, its depth
0, and it holds the registers live there: the builder leaves every slot past
`Regs` out of every frame state (`stateSlots`), so no entry loads a scratch
slot and no exit's record writes one, and the scratch slots' writes are no
captured binding's (`capturedUnchanged`). Code is entered only at a
function's start, at its loops' headers, and after what Go is sure to run --
an instruction left to it whole, a call, a site whose operands met nothing
yet, and a comparison's branch Go makes at a host exit, at its target and
after it -- where Go has gone on there
before (`ResumeFeedback`, `Func.Unresumed`): until then the PC has no
entry, and where Go goes on there the function is compiled again with one
(the VM's `jitRegResumeSeen`). A function is compiled so at most once for
each such place, each learned for good (`jitLearned`'s `resumed`), which
is one too many where the code knew it would leave: what the operation
itself or the interpreter's feedback says Go is to make is a call of Go
that native code goes on after, with no entry, from the first compile
(`TestJITCompilesOnceForManySites`). A place native code does nothing for, such as
a load of a boolean whose comparison the lowering folded into a value
(compile's `boolBranch`), never gets an entry, which would skip what the
interpreter has yet to do there: it is listed only until Go first goes on
there, so that the code is compiled again for what that exit taught. Go,
having made such a comparison at a host exit, goes on at either load, and
both are listed. Inside
a loop that has code of its own,
valid -- the code the frame was in, compiled for a frame at that loop, or
the function's code for that loop -- the frame goes on in that
code where it has the entry; where the exit taught nothing and Go has not
gone on there before, the entry is learned for the next compile and the
frame goes on in the interpreter to the loop's back edge, whose check
enters that code at its header (`jitRegLoopResume`), as V8's frame left
inside a loop goes on in the interpreter and enters the code cached for
the loop at its next `JumpLoop` (interpreter-assembler.cc's
`OnStackReplacement`, its first case), compiling such code anew only once
it is deoptimized; and where the exit taught what the code is to be
compiled again for, or Go goes on there again, code for a frame at a loop
is compiled again as such, with the entry, and the frame goes on in it.
Compiled again as the function's code, such code had been a compile no
call entered: Richards' schedule, called once. A call of Go that leaves
only because a compile of the function is due (`jitRegCompileDueNow`;
`jitGoPending`'s `due`), not for anything the call needs, learns no entry
where it is inside a loop the code peeled (`Func.Peeled`), past its
header: the frame goes on in the interpreter to the loop's back edge,
whose check enters the loop's code at its header (`jitDriveStepBegin`),
and the report names the run's end "left for a compile, in a peeled
loop". It holds however the frame goes on: from the loop that drove its
code; from a native callee's level, which Go finishes as the call left and
hands on with the reason (`regGoOnDue`, taken by the frame's next run, as
`regGoOnRun` is); and for a frame that waits, in a call of Go, while the
function is compiled again inside that call: the compile learns where the
waiting frames go on, but for a place inside a loop the code they ran
peeled (`jitRegReoptimize`). An exit, a throw or a call whose answer the
code cannot take has its entry learned as before. An entry there would
leave the loop's copy unmade in that compile and every one after
([The SSA build](#the-ssa-build), "Loop peeling", `peelGuard`), for the one
frame that left; the rest of that turn in the interpreter is the
cost, once for each such compile. Across the suites, at the change, such
leaves were 112 runs' ends, 110 of them micro-benchmarks' that ended in
the interpreter there before too, and the loops left unpeeled for an
entry inside them went from 1,272 to 1,266. An entry merges every value live there with
what it loads, and what the code knows of those values -- their shapes,
what was read from them -- is lost at every merge after it; of the V8
suite's, Octane's and Are We Fast Yet's compiles, a resume is taken a few
hundred times a run at most at any one place, and at none in most. Code
that suspends has its entries after what Go ran from the first compile.
V8's code is entered only at a function's start and by on-stack
replacement at a loop; a site native code leaves at every invocation is
to become a call of Go that goes on, as V8's code calls its runtime.

**States share their slots.** A frame state's slots are a persistent
array, a tree of 64-entry nodes that states share, as V8's frame states
share their StateValues (`ssa/slots.go`): a node holds a mask of the
entries it has and one value or child for each, and a change copies only
the nodes on its path that the edit making the state did not make itself.
The builder makes a state from the last one its block made, or, for a
block's first, from the last of its only predecessor, through blocks that
made none (`stateSlots`, `lastOf`): it reads again only the slots written
since -- every write to a block is listed for its next state -- and those
that the liveness at one PC names and at the other does not; a slot both
name that nothing wrote since has the value it had, which a read would find
again without making anything. A block of several predecessors, sealed,
makes its first state from its first predecessor's last (`mergeFrom`),
reading again the slots written in any predecessor since its last state
and those the predecessors' last states do not agree on, found where their
trees differ (`diffSlots`). A read finds a slot's value in its block's
definitions (`defTable`, by block and slot, of what there is), else in the
block's last state, which names it and which nothing wrote since, and only
then in the blocks before (`readVar`). In a sealed block of several
predecessors it marks the block, reads theirs, and makes a phi only where
they differ or a read came round a loop to the mark (`mergeVar`, Braun et
al.'s marker algorithm), numbered as it was when the phi was made before
the reads. A phi made for each slot a merge's first state names, however
alike its arguments, would take n·m phis for n values live across m ends of
branches, and as many definitions; and states naming every slot would name
n² slots for a function of n values live at once and an exit at each of its
n instructions -- 13,000 slots some seven gigabytes -- where they take what
the instructions change. The passes walk a state's set slots in order
(`FrameState.All`); those that do the same for each value wherever it is
-- the rewrites of replaced values, dead code's marking -- visit each node
once, a rewrite changing a shared node in place, as it replaces the value
in every state that has it; a pass that changes one state's slots alone (a
loop header's, `keep.go`) copies its path. A state's slots count as their
values' uses once for each value and block naming the state: `recount`
weighs each node by the states and nodes that have it, from the roots
down (`slotWeights`), and the builder counts no state's uses before it.
In the backend, `findLazy` counts ordinary uses exactly. A value needed
at any exit cannot be folded into its ordinary uses alone, so the first
visit to a slot node records one extra use per leaf entry. Shared nodes
are skipped thereafter. `allocate` puts a block's states off to its end
and meets each node once (`ssa.SlotWalk`), every value at the last
position, the last Go does not refuse and the first instruction's own of
the states naming it. An exit's description is its state's nodes too
(Exits and deoptimization).

**The atomicity rule, as built.** What an instruction commits depends on how
it is built (`atomicInstruction`): a property's read commits only where it
is built to call -- an accessor the feedback gives, or Go for a megamorphic
site's miss, which may run a getter (the builder's `readCalls`); an
arithmetic operation, a comparison or a string's addition, Generic or not,
has Go make only what runs nothing, leaving the rest to an exit. A build
that makes an exit after a commit in the same origin is refused, by its
register pc. The one call an origin may end in after other instructions
(`ir.Program`'s `windowLast`, `regexp_lit`'s) follows only writes of scratch
slots and a read whose feedback never makes it call -- the VM answers none
for an accessor -- so it commits nothing before the call, whose exit runs
the instruction whole again. A Generic instruction is built as one whose
speculation failed before (the builder's `generic`) only where what came
before it in its origin committed as built: after a read built to call
nothing, `add_prop`'s addition speculates on numbers, its exit running the
instruction again from its start. So that it may, a read its origin goes on
after with an instruction that may leave is never built to call Go at a
megamorphic site's miss, but leaves for Go there (the builder's
`originGoesOn`): built to call, its addition would have been Go's, which may
leave, and the program refused. Copies never leave: `get_method_w`'s read,
which the method's and the receiver's copies into the call's window follow,
calls Go at its miss as a `get_prop`'s does, Go reading the method as the
interpreter's method read does, through the site's cache by its data
entries (the VM's `jitRegPropertyMade`, `cachedProp`) -- a getter's entry
there the interpreter would take for the method itself. Each such miss had
left native code: Octane's Typescript, reading `typeCheck`, `emit` and
`isClass` of AST nodes of more shapes than the megamorphic cache kept,
about 330 times a run.

**Windows.** A call, `call_w`'s, `call_method_w`'s or `new_w`'s, and a
`typeof` read their operands from the window's registers, in order -- the
function, the receiver, the arguments -- and write the result to the
instruction's register (`windowCall`); the builder makes each a native call,
an inlined one, a built-in it makes itself, a leaf's call, or a call of Go,
as the feedback says. The calls the builder makes itself -- Math's functions
(`Intrinsic`), a string's `charCodeAt`, `substring`, `slice`, `substr` and
`charAt`, `String.fromCharCode` -- take their operands where the call's form
has them (`callSlots`), the feedback naming the built-in its site's cache
last called. A call of a leaf the feedback names (`Leaf`) is checked to call
that function and made natively where native code makes the leaf itself, a
call of Go of the leaf (`GoLeaf`) otherwise, its result to the call's
register (`windowLeaf`, `leafMade`). Where its check meets another
built-in, the exit teaches the code that the call is of several (the VM's
`jitRegLeafMissed`), and the code compiled again makes it a call of Go of
whatever it calls, as V8's code calls through its `Call` builtin once a
site's feedback is megamorphic: the methods of core-js's collections, one
template's closures each calling the `Map` method of its own name at one
site, `this._c[KEY](a, b)`, had left native code at nearly every call --
Web Tooling's prepack 25,520 times a run, 436 now -- until their function
was judged slow. One whose value nothing reads but its
truth is told so (`CallSite`'s `Unused`): the program's liveness
says (`windowResultUnused`) -- the register read by nothing after the call,
or only by a test of its truth or a not just after it, or kept where a
branch jumps where it is falsy, as `&&` keeps it. Exec's leaf then gives
back its dummy rather than making an array, replace's makes no string. A
leaf's call of `exec` at a site the register compiler marked for its array
to be made again in the memory of its last (`RMarkReuse`, the VM's
regexpreuse.go) is told the site by its register pc (`CallSite`'s `Reuse`,
from `ExecReuseFeedback`, `abi.GoCallState`'s `Reuse`, each in a word
another field leaves), with whether the
program's liveness has the pieces' local read by nothing after the call
before it is written: where the call is of the function's own code, not
an inlined callee's, the VM tells exec's leaf the frame's slot of the
result's local as the call's mark, and the leaf makes the array again only
where the same frame made the last -- the slots of a frame native code
runs say nothing of its locals, so none is read -- its pieces only where
the liveness says. Such a call is a store of any key to the analyses (`ssa`'s
allocOnly): it writes the last array's elements, index and input, and a
piece or an input read from it and used after the call is kept first, its
String its own. The calls are told a site of their own, so that the
arrays native frames made and the interpreter's are kept apart, and one
whose site's last array another frame made forgets it, making a new one. A
fresh invocation in the same stack window may reuse the previous invocation's
array: none of that invocation's locals remain live. Entering native code
partway through a frame, including a loop header at pc zero or a native
call's continuation, still forgets arrays held in that frame's slots,
because native registers may keep references the slots cannot show. A
leaf's call of `exec` or `test` on a RegExp literal's RegExp -- a calling
`regexp_lit`'s, or a `call_method_w` marked `RMarkLitRecv` after one that
does not call -- is told the literal's pool (`CallSite`'s `Give`, from the
feedback's `regLitPool`, `abi.GoCallState`'s `Give`): nothing but the call
reaches the RegExp, and the VM gives it back to the pool once the leaf has
returned (`jitRegExpLeafGive`), lastIndex 0, where reading the method ran
nothing, as the call of Go it stands for gives the literal its RegExp back
-- a loop's `/x/.exec(s)` had a RegExp made at each turn by the pool's
refills. So too a replace's leaf of the RegExp a `call_method_w` marked
`RMarkLitArg` made its first argument (`jitLeafForm`'s `giveArg`,
`jitRegExpPoolGive`).
`BigInt(x)` and
`BigInt.asUintN(n, x)` or `asIntN`'s are made natively too (see
[BigInts](#bigints)), the width the constant the program copies to the
window's register on the way to the call alone (the VM's
`regConstOperand`). A call in tail position is made as any call while the
stack is shallow (`ssa.OpTailRoom` guarding it), and leaves for the
interpreter deeper, which makes it in constant space. A call of more
operands than the context's operands hold (`abi.MaxGoArgs`) is a native
call all the same, and where it does not make its call natively -- a
callee with no code, one past those it calls, a context past the deepest
-- a call of Go whose operands it writes to the callee's window past the
VM's stack's top rather than to the context, the room checked first, the
window's layout the frame Go makes the call of (`mir`'s `windowGoCall`,
the VM's `jitRegWideCall`), the call's word saying so (`abi.GoOpWindow`).
Such a call with no native callee is left to an exit. Every native call
whose callee may have no call entry at run time thus goes on through Go;
one that may not call Go, which no register code makes, is not compiled
(`mir.ErrNoCallEntry`), a refusal the VM counts in `-jitreport` and its
tests panic at.

**Steps.** A loop's step (`iter_next`) writes its register only where the
loop goes on: the builder assigns the step's value in the block after it
(`stepOn`), so the done edge keeps what the register held, and the step is a
call of Go from native code; one whose next instruction something else jumps
to, or an inlined callee's, is left to Go.

**Speculation.** A guard checks what the code was compiled for -- a number,
a shape, a callee -- and exits at the guard's register pc if it fails,
before its instruction commits anything (see [Exits and
deoptimization](#exits-and-deoptimization)). Where the feedback says a
site's speculation failed before (`Generic`), the site is built so that what
it does not expect goes to Go, which goes on after it, rather than
deoptimizing: an element read by its cell, an arithmetic operation or a
comparison of what are not numbers by Go, a property read for a number that
met another value by its cell. An entry whose speculation failed
(`EntryGeneric`) loads its slots without taking them for numbers.

**Numbers.** A loop's phi of numbers is a float64 where a use unboxes it --
any use, where the phi merges nothing but numbers and unboxing it speculates
nothing, as V8's representation selection takes a phi of Float64 inputs --
its box made where a use outside the loop needs it, or by an exit
(`unboxPhis`, `sinkLoopBoxes`). A phi of boxes of float64s, numeric
constants and entry slots a guard unboxes already, each box used by phis
of numbers alone, it among them, is a float64 with no other evidence: its
box is made once where it is, not on each way to it -- a register loop ends
where the copy of its test ends too, and a sum it carries past its end had
been boxed at every turn for that phi. The box the loop header's phi takes
at its back edge is that phi's too, so both are unboxed in one round. A phi
of boxed BigInts is an Int64 or a Uint64 for the same two reasons
(`unboxBigPhis`), the second where a box it takes is used by such phis and
frame states alone.

A phi that merges an entry's slot needs a guarded unboxing as its reason,
with one exception: an unboxing inside a loop that leaves to Go is enough
where every other way into the phi brings numbers -- boxes, numeric
constants, and phis that do the same -- and no entry of the function has
failed its speculation before. `Func.entryFailed` checks this by asking
`EntryGeneric` at every state's PC, not only at this compile's entries. A
value the loop does not change, merged with its slot at a call's
resumption, had otherwise been unboxed at every use: Permute's n1 is a key
of `swap`'s elements. V8 takes a key's kind from its site's feedback, which
our element sites do not record. A failed guard therefore costs one
deoptimization at each entry of the code that speculated (one in
`TestJITEntryNumbersFail`), and the code compiled after it speculates in
this way on no entry.

**Integers.** The slot IR computes every number as a double, a bitwise
operator's ToInt32 of its operands and the conversion of its result back
included; where the uses truncate, the SSA computes in int32s, as V8's
representation selection computes in Word32 (`ssa/ints.go`). A constant's
ToInt32 is an int32 constant (`OpConstI32`), which no instruction makes
unless a phi takes it: an instruction that reads one has it as an immediate
where it can, a shift's count or a mask. The ToInt32 of a sum, a difference,
a negation or a product of int32s, uint32s and integer constants, exact as a
double -- its magnitude's bound below 2^53 (`exactInt`) -- is the int32
operation (`truncInts`), which wraps as the exact result's ToInt32 does:
asm.js's `(a + b) | 0` is one add. Where only plain property stores and
frame states take the boxed double of an int32, the store converts the
integer and writes the floating-point register directly. An exit makes the
same double from the integer. A comparison of two such integers --
int32s' conversions, or one and an integer constant of the range -- compares
int32s (`OpCmpI32`), and one of two uint32s' conversions, or of one and a
constant of their range, compares them unsigned. An element's key that is an
int32's conversion is the int32 -- for a read or a write of numbers, a read
of any value as a reference, a store of any value and a BigInt typed array's
read or write: the access reads it sign-extended, an index where it is not
negative, and a call of Go its double.

An index that stays a double can still be integral throughout a
loop. Where a numeric Array read in the peeled turn checked the
incoming index in its defining block, and the loop steps that index
by an integer constant, mir's `indexStep` marks both the phi and
its step. For a post-increment the peeled read checked the operand
of the step reaching the phi. That step too must be by an integer
constant. Both backends convert each to a 64-bit index without
converting back to check it. The unsigned comparison with the
array's length still rejects a negative or oversized result.

A loop's phi of doubles that only ever merges int32s -- their conversions,
integer constants of the range, other such phis, numbers an entry
unboxed, which a guard there checks are int32s and not -0 (`OpCheckI32`),
the entry's state speculating nothing there once one fails, and steps --
is an int32 phi where that pays (`intPhis`). A step is a loop's counter's:
the sum or the difference of one of those, or of a number a guard
unboxed, or of up to three other steps before it -- the counter of
`for (i = n - 1; ...; i--)` comes to its loop as `(n - 1) - 1` where the
loop's first turn is peeled -- and an int32 constant, at a site whose
operands met int32s alone
-- its lattice's byte, or, for a step made with the loop's test in one
register instruction, its partner's -- which the builder marks
(`specInt32`, no state of its own: one for every such sum had lived
through every round, a tenth of an optimization's time) and the phi's
making makes an int32 operation that exits where it overflows
(`OpAddI32Ov`, `OpSubI32Ov`: `jo` on amd64, `adds` or `subs` and `b.vs`
on arm64) to its operand's unboxing's state, a guard of the step's own
instruction (`stepState`), as V8's Maglev makes a site of SignedSmall
feedback an Int32AddWithOverflow and its phi representation selector
untags the loop's phi; the overflow fails the site, whose code compiled
again adds doubles there (`Generic`), and a step nothing took has its mark
dropped (`dropSpecInt32`). A step by a constant that its loop's
conditions keep within the int32s exits nowhere (`inductionSteps`, after
the facts' walk), an int32 sum or difference as any other: the step's
operand bounded by a comparison on an edge that dominates the step -- a
loop tested at its header, `i < n` before `i++` -- or a header phi's
every value bounded, by a constant or by the comparison on the edge it
comes in on -- a loop tested at its end, `i + 1 < n` on its back edge and
`i0 < n` on its way in -- so that the step stays in range: a strict bound
by any int32 leaves room for a step of one, a constant's for a step it
leaves room for. A comparison of doubles of the counter's number counts
as one of the int32, which is no NaN where it is (`edgeBound`). TurboFan
types such a phi from its loop's bounds
(`Typer::TypeInductionVariablePhi`); this asks the bounds at the step.
A counter that code for on-stack replacement takes in from the
interpreter is bounded by nothing, and its step keeps the check. A step's operand that is a box's unbox is the
box's value (`unboxedBox`): a phi of doubles' step is no int32's. A step
reads the loop's slot as its box's unbox, which the phi's making checks an
int32; once simplify folds the unbox to the phi's conversion, the check of
an int32's conversion is the int32 itself (`simplify`'s `OpCheckI32`), so
that the loop's chain is the phi and its step alone. A comparison whose
site met int32s alone (`specInt32Bound`'s mark), of such a phi's
conversion and a slot's number an entry unboxed -- the loop's bound, a
parameter n -- compares that number checked an int32 once, right after its
unboxing (`int32Bounds`), as Maglev untags a Smi bound: truncInts then
compares two int32s, where the counter had been converted to a double at
every turn for its test. It is an int32 phi
where an int32's conversion or a step reaches it, its uses want an int32
-- a ToInt32, a comparison, an element's key (`intKeyed`'s accesses),
truncated arithmetic, its own step -- and none in its loop wants a
double (`intPhiUses`). Its box that a call takes as an argument is neither:
the call takes the value boxed whatever the phi's type, as V8 tags a Word32
at a call. Its
loop's budget of seven general registers must also hold it, a phi read after its loop
counting two, its interval having no holes (`intPhiBudgets`): amd64's code
can hold seven values through a loop and lend two further registers to
short arithmetic temporaries. It has thirteen SSE registers for values. A phi of
no loop's header whose arguments are all int32s -- conversions, constants,
others of its group, no entry's number -- is one whatever its uses: as an
int32 it is converted once after the merge, not in each predecessor --
register code's loop's test, which a loop's int32 read after it reaches the
exit from, at every turn. A box of
an int32's conversion, which a loop header's state names before the
conversion is made, is made of the int32: an exit reads the int32 and makes
its number (`abi.ExitI32Reg`, `ExitI32Spill`), and liveness keeps the int32
live wherever such a box is used (mir's `i32Boxed`). A conversion only such
boxes use is made by none, and one in a loop's block that only uses after
the loop read is made after it, as a phi's box is, and so is the box of one
a value after the loop takes -- a sum stored or returned (`sinkLoopBoxes`).
That block is the header, or one past it: a phi where a turn's ways meet,
or the last block, where code entered at the header for on-stack
replacement leaves the loop from it alone; a try in a loop makes its test's
block meet the handler's entry. Such a block's loop is the innermost the
builder marked (`markedLoops`, by Block's LoopHeader and Backedge): a loop
entered at a handler is none of the dominator tree's.

**Loop peeling.** The builder builds each leaf loop it peels twice, the
first time as the loop's first turn; the file is ssa's `peel.go`. Its
planning copies the loop's blocks over the same instructions (the
builder's `roleCopy`): every edge into the loop from outside it goes to
the copy, the copy's edges within the loop to its own blocks, its edges
out of it where the loop's go, and its back edges to the loop's header
through a block of their own that polls at the header's state
(`rolePoll`), as the interpreter's first back edge spends its budget.
Those edges are no back edges: the header's back edges are its loop's
own, and the peeled iteration is straight-line code before it. Braun's
construction makes the phis where the two meet, and each exit is built at
its own instruction, so an exit of the peeled iteration resumes the
interpreter at its PC with that turn's values; an entry at the header --
code for that loop's -- goes to the copy. Since the peel is planned on
the blocks before any value is built, every way out of the loop, a throw
and an exit included, is an edge Braun's construction makes the phis of,
and no exit needs a mark for the peeling to find what leaves the loop. A
callee inlined in the loop, which has no loop, is planned again for the
copy (`cloneFrame`, the frame's `copyInlined`), the copy asking the
feedback of its property sites through the frame it copies
(`answerOwner`): the same sites of the same code, whose answers either
turn's build asks first; at a call of several
functions inlined at once, every one of them, the copy's checks of the
call's function leading to its own copies, and the call made natively
past them the copy's, its keep cell its own (`keepsApart`, which reads
each block's frame and role before the blocks are numbered in their
order). What planning asks of a property answer it reads where the
answer is kept (`propertyAt`); translation takes a copy of it
(`property`), whose shape it may change. Optimize's rounds then
replace each guard of one operand in the loop -- `indexedof`, `arrayof`,
`objectof`, an unboxing -- with the copy's, which dominates it
(`repeated`): NavierStokes' `lin_solve` makes no guard of its arrays or
its factor at an inner turn, Crypto's `am3` none of its arrays. Which
loops are planned peeled: TurboFan's (`PeelInnerLoops`, loop-peeling.cc 218-236), a leaf
loop of the function with its callees inlined -- no loop inside it of
its frame's own code, of a callee inlined in it or that callee's
callees, each of the functions a call of several inlines at once among
them, nor a forEach the root makes a loop of -- not resumable, not of
its back edge alone, entered from outside at its header alone, and of
fewer than 900 bytes, its callees counted in (`peelSize`). The bytes
are V8's bytecode's, estimated from register instructions (ir.Program's
`Bytes`, the compile package's `RegBytes`, by its `InlineSize`'s
operations): the loop's own and the whole of each callee inlined in it,
every function of a call of several, each a branch of its code.
TurboFan's bound, `kMaxPeeledNodes`, is 1,000 nodes after inlining and
typed lowering (loop-peeling.h 54). In this unit, of three loop bodies
measured on Node 26's graphs, the densest in nodes, keyed reads and
integer arithmetic, reaches 1,000 nodes at 3,016 bytes, property reads at
3,770 and arithmetic at 5,630. The bound here is tighter than that on
each of them. At 3,000 bytes, the loops of 900 to 3,000 bytes it peeled
made nothing faster on the V8 suite or Octane, and Gameboy's 42 of them
made its code 69% larger, its compiles 45% longer (`-jitcompile`), its
first run 274 ms to 327 and its steady state 4.7% slower. So a loop
TurboFan would refuse is refused here, and so are some it would peel.
No loop inside a copy is peeled, and none is peeled both in a copy and
in the loop: each leaf loop is built at most twice whatever the depth of
the inlined frames around it, and no total for the compile bounds the
copies. A loop the lowering left entered at
its test is not peeled, as its copy would be the test alone. A loop not
peeled is built as before, and peeling refuses nothing (`Func`'s `Peel`
counts both by reason).

Which loops planned peeled are built peeled is decided once the loop's
own blocks are built (`decidePeel`), not as the blocks are planned, when
nothing is known of what a value is before the loop. translate meets a
peeled loop's copy before the loop and fills the loop's own blocks first
-- its header and those that reach a back edge without passing it, the
callees inlined in it among them -- its header unsealed while the copy's
back edges into it are not filled. It then looks in the blocks every
turn runs, those dominating each of the loop's back edges, for a guard
of one operand that reads no memory, whose operand is invariant: defined
outside the loop, a phi of the header's whose slot every back edge
leaves as it found it (`peekVar`, readVar's walk without making a phi),
a hoistable value of such operands, a guard of one operand of such (an
`objectof`, which takes no depth: an object's property is two values
on), or a load of a cell of such operands that the loop kills nothing of
(`loadsAgain`) -- a method a loop's `this.at(i)` reads from `this`'s
prototype, the global binding `Math` and its `min`. Not a loop's step's
check of its cursor (`cursorof`), for which no copy is made: only the
loop's start writes the cursor's register, and a cursor's class never
changes, so Optimize moves the guard onto every edge into the loop's
header from outside it (`entryGuards`) -- the block before the loop, an
entry block of code compiled for the loop -- each exiting at the step
with the slots that edge brings, and the turns step the cursor with no
check of it (mir's `iterStep`), from the address of its state, which the
edge finds after the guard (`cursorcell`'s `CursorState`) and the step
takes as its second operand: from the cursor's value it is a reference to
decode and two loads; a loop with an entry inside it -- a
generator resumed in the loop -- keeps the guard in its header, which
checks it every turn, as the step had. Or a property's
cell (`OpPropCell`), a guard that reads memory, of such an object, whose
shapes and cell the loop kills nothing of (`shapeGuard`): in the copy
the walk finds the object of its shape and the cell, which the loop's
then is. Or a `new Array(...)` escape analysis may leave unmade, of an
invariant constructor (`takeChecked`): left unmade, the take becomes a
check of its constructor (an `objectof` and its identity, escaper's
`take`), guards that read no memory, which the copy's take out, as the
global `Array` escape_array_new's `new Array(4)` reads at every turn. Not
a construction's receiver, whose take checks its constructor's prototype
too, a guard that reads memory, which stays in the loop peeled or not. What the loop kills is load elimination's own account
(facts.go's `cellKills`, which the walk's `kills` calls, and
`cellReads`, the classes a cell's facts are held by): a store to an
object's property of one shape kills that shape's cell, not a method's
on a prototype; a call that may run code, everything. Not a constant,
which Optimize folds; not a value a guard of the same op checks in a
block every way to the loop comes through (`guardedBefore`): the
lowering's copy of the loop's test, or any above it past the joins
between (`dominatorOf`), since a guard reads no memory and nothing on the
way takes it back; nor a load such a guard checks, or a shape so checked,
with nothing on any way between that kills it (`loadGuardedBefore`,
`shapeCheckedBefore`, `eachBefore`; a constructor's adding write counts
as a check of the shape it adds to). A header's phi is compared by its
value before the loop. These take the loop's guard out peeled or not.
Each look ends at a loop before this one, so that of loops one after
another each looks at the code since the last: looking back to the
function's start, a compile's time would grow with their square. And not
the guard that an object escape analysis takes up
(`madeBefore`, its own test: `poolTake`, `objectCandidate`) is an
object, nor of its shape and prototype's cells, which its allocation
answers either way. What is loaded of such an object is judged as any
load: its allocation says nothing of what its properties hold, and a
loop that calls a literal's own method loads the function and checks it
at every turn unless it is peeled. But for
a load of a prototype's cell of an object left unmade (`holderStays`:
nothing in the blocks before the loop or in it needs the object made):
escape analysis makes it a holder's cell, which load elimination gives
no place, so that the load and its checks are in the loop peeled or not:
method_call_leaf's loop, which calls `o.same` of its prototype, stays
unpeeled. All of this is of code compiled from a function's start. Code
entered at a loop for on-stack replacement loads the object from its
slot, which was not made before in the code's own blocks, and each guard
of it is a guard like any other. A value an outer
loop's header carries is a phi that header made while it waited for its
back edges, which the inner loop is built before: where no instruction
of the outer loop's register code may write its slot (`unwrittenIn`:
each instruction's results, a call's destination, window and receiver,
a handler's register; not a captured binding, assigned in its cell, nor
a loop entered past its header), the phi is the slot's value on the
one way into the outer loop, and a phi of one value but itself is that
value (`beforeLoops`), as Optimize finds them once the headers are
sealed: a constant there, an object made before, or a phi of numbers
whose unboxing `unboxPhis` folds (`numberPhi`), is no guard to peel
for, and a guard of that value before the outer loop, or of the outer
loop's phi in its body, repeats the inner loop's (`guardedBefore`, past
the headers). A loop
entered past its header -- by a call's resume entry, a handler's -- is
not peeled, as the copy dominates none of its blocks (a call of Go that
left only for a compile due learns no resume entry in a peeled loop:
"States and entries"); but for the resume
entry after a take escape analysis may leave unmade (`resumeOfTake`),
which it drops with the object (escaper's `syncEntries`): a construction
had kept the loops that construct, escape_array_new's, from the peel its
constructor's check needs. Where the object escapes after all, the entry
stays and the copy takes nothing out. With one,
the copy is built after the loop, and the copy's guard takes the loop's
out (`repeated`). With none, the copy is dropped before any of it is
filled (`unpeel`): the edges from outside go to the header again, and the
blocks only the copy reached are dropped with the callees planned again
for it (`cloneFrame`, the frame's `copyInlined`), so the loop is built
as a build that planned no copy builds it, LICM hoisting its arithmetic of
invariants as there (`Peel`'s `Unguarded` counts these). A copy with no
guard to take out had bought nothing and cost a second build of the
loop's body, its values and its exits: more than half of the loops planned
peeled in the micro-benchmarks and Octane, two in five of Web Tooling's.
This is
V8-like, not V8's rule: TurboFan's `LoopPeeler` peels every innermost
loop of up to `kMaxPeeledNodes` nodes, whatever it holds, and its later
passes fold what the copy did not need; ours peels the loops whose copy
has a guard to take out, and LICM hoists the rest. The builder decides on
what it knows as it builds, which is not all Optimize learns after.
`TestJITPeelsWhereAGuardLeaves` holds the choice to the truth -- each
function a corpus compiled built with every loop peeled and with none,
optimized, and the guards of invariants one has that the other does not
-- with a list of the loops that differ (internal/vm's
`testdata/jit_peel_residue.txt`), which only shrinks, each by its cause
as the builder's verdict has it (`PeelVerdict`); the test finds the cause of
each itself, and fails on one listed under another. Peeled for nothing: for
a guard one repeats that is made before, past where the builder looks;
for a kind a guard of another op proves; for a guard of an object made
before the loop; for an unboxing of a phi of numbers, which only Optimize
sees once the loops around are built. Missed: a guard that reads memory
(a length, an element, a property's cell of a site of many shapes); a
property's cell whose object's shape is known at the loop either way,
where the finding of the cell leaves and no check; a guard in a callee
inlined of a value passed to it; a guard behind a branch whose way the
first turn alone knows, by what the loop is entered with (a counter at 0),
which the test finds by a build whose copy asks that branch (Workspace's
`AskFirst`) and so keeps the guard on each of its ways; a comparison of two
invariants; and a guard the builder takes to go without a copy that stays,
of a constant or of an object kept made. The last three are open
(docs/jit-design.md). Every
run judges the same functions: the test's runtime asks for a function by
its own count alone and refuses each compile once noted (`noteOnly`), its
scripts read a clock that steps at each look, and it collects between
scripts and never in one.
DeltaBlue's Plan.execute and addConstraintsConsumingTo had been missed,
listed as a callee's argument: their loops store an element's
value, which a write counted as killing every cell had made their
methods' loads variant, and each turn loaded and checked them, DeltaBlue
6.8% slower.
The test names the loops its builds do not come to, which it cannot
judge. Nine loops that call a literal's method or index its arrays, left
unpeeled because the object was made before them, had gone unseen so:
a sweep of the shape tree in the test's run left the literals of the
functions compiled after it unplanned, and a build ends there.
Deciding on Optimize's own facts, as a pass over the built SSA, is open
(docs/jit-design.md).

A loop the builder makes of a built-in's call --
forEach, some, every, find, findIndex, map, filter, reduce -- its callback
inlined (`inlineCallback`), is peeled as it is made (`peelForEach`), by the
same rule: its first turn, at the index it starts from where that is below
the length, is filled before the loop, the callback's frame planned again
for it (`cloneFrame`), and goes on at the loop's header, whose phis meet
it; an empty loop goes past it. The blocks made so, while the code's others
are filled, the checks of a call of several functions in the callback among
them (`planInlined`), take their numbers past every table the builder keeps
by them (`blockAfter`; `checkNumbers`, in tests and the verifier's build,
holds them apart). The turn is the loop's own, its exits
writing the loop's slots at its index for Go to go on from, so what the
built-in does -- its length read once, an index past a length the callback
shrank or a hole it made skipped, an element it appended not visited, its
throw ending the loop -- the peeled turn does as every turn does. A
callback with a loop in it is not peeled, nor one of 900 bytes or more with
its callees. Unpeeled, an inlined callback's check of a binding its maker
captured, read once at the loop's entry, was made at every element: a
typed array's some of x === len - 1 unboxed len and subtracted at each,
five of its 44 instructions a turn. Code for a loop (on-stack
replacement) leaves at the header of a loop around it, so its own loop is
its outermost; it peels its leaf loops by the same rule, none before its
header. Since a peeled loop's instructions are built twice, what a pass
keys by an instruction's PC has one of each copy: the closures only
called are checked at each call's own state (`calledClosures`), and
Object.create's pool gives up by its own count (its `Retargets`),
whichever of the site's calls fills it.

What the loops cost to compile: rotated loops, the peeling decision and
the boxes sunk past a loop's header made Mandreel's compiles' optimization
9.4 to 11% longer and their build 8%, for 4.8% more values Optimize
leaves and 6.0% more blocks. Most is that code: counted in instructions a
value built, the optimization is within 5% of what it was before them. What
a pass asks of the loops it asks when a candidate needs the answer
(`unboxPhis`), not at every round (docs/jit-design.md, "The loop passes'
cost per value").

**Loop-invariant code motion.** Once Optimize's rounds, escape analysis
and the facts' walk are done, before the boxes are sunk, a loop's pure
values -- arithmetic, conversions and comparisons of doubles, int32s,
booleans and int64 words, which cannot exit (ssa's `licm.go`,
`hoistable`) -- whose operands are defined outside it, or are a number's
constant, which the value is given one of its own, are computed in the
header's immediate dominator, inner loops first, so that a value moved
out of an inner loop may go on out of the loop around it, in the
WebAssembly optimizer's order (its `licm`). After the facts' walk, a
value whose operand was a load the walk found again before the loop is
invariant too. As TurboFan's scheduler hoists (`GetHoistBlock`,
scheduler.cc 1700-1717), a value moves only from a block that dominates
every block of the loop that leaves it, tested against their nearest
common dominator, so that no path out of the loop computes what it would
not have; and a loop that calls keeps its values, which would live
across each call. An innermost loop can also keep up to two nonzero double
constants from those blocks in registers when its floating-point header
phis leave room, enough for the step and bound
of a counted loop. Zero takes no load on amd64. A branch's condition
stays with its branch. The
backend makes a branch on a comparison one comparison of the branch's
own operands and a jump (mir's compare-and-branch fusion), and the
operands of an invariant comparison are live across the loop anyway;
moved out, the loop tests a boolean it keeps live instead, no less work
a turn and a register more. Without the rule, `TestJITCompileWork`'s
blocks shape kept 400 such booleans live across its loop, its liveness
steps 1.6 times and bytes 1.9 times the record. Maglev's branches are the
same: a branch on an int32's or a double's comparison is built as a
node of the comparison's operands (`BranchIfInt32Compare`,
`BranchIfFloat64Compare`, maglev-graph-builder.cc 15910-15920), whose
code compares and jumps (maglev-ir.cc 7957-7988), wherever the
comparison's own node goes. TurboFan has no such rule: its scheduler
hoists a comparison like any pure node (scheduler.cc 1562-1577), and its
instruction selector covers a comparison with its branch only in the
branch's block (`CanCover`, instruction-selector.cc 361-365), so that a
comparison hoisted is computed to a boolean before the loop. The loops
are the facts' walk's (`loopForest`, ssa's `loops.go`), by dominance; a
loop whose header does not dominate all of it, an entry inside it, keeps
its values, and so does each loop around it. Guards, reads, boxes and
cells stay: what of them is invariant leaves the loop by its peeled
iteration. But the cells of captured bindings that an innermost loop uses at
every turn are found before it, two at most (`hoistCells`), where nothing in
it calls, which alone moves a cell or closes it: each is three loads, one of
what the other read, which stood before the store of every turn of a loop
that sums into a captured variable. Func's `Hoisted` counts the values moved.

**Compiler panics are refusals.** The lowering, the build and the backend
recover a panic into a refusal, and the function runs in the interpreter.

## What the builder makes

What follows is what the builder and the backends make of the IR, given the
feedback. Each is made for register code where its feedback answers (see
[Feedback](#feedback)'s tables); what it does not answer yet is built
generically or left to Go.

### Properties

**Map checks.** A property read or write is compiled for the shapes its
site's inline cache has met -- the one it holds and those it held before, up
to four (`jitPropertyCases`). A receiver of any other shape, and any
receiver at a site whose cache knows none, deoptimizes (`ir.GuardExit`), as
V8's map checks do and its code does for insufficient feedback: the
interpreter makes the operation, the site's cache learning the shape -- the
deoptimization fills it where the interpreter's read of a small table would
not -- and the code is compiled again for it. A read whose cache is empty,
though the interpreter, which fills none there, may have run it, searches
its receiver's own small table, and deoptimizes only where that has not the
property (`PropertySite.Scan`). What a cache cannot hold -- a primitive
receiver, an object with no shape, an object's own accessor, more shapes
than the cases hold -- makes the site megamorphic, once. Inside an inlined
callee, whose exits all leave their operation to Go, such an exit has the
code that inlined it compiled again so, and is not counted as the callee's
leaving.

**Shapes known across the graph.** A map check another made checks
nothing (`ssa.Value`'s `Known`): `knownFacts` (`ssa/facts.go`) walks
the dominator tree once, forward, an undo log putting back what a block
learned as the walk leaves it, and knows at each block that an object is
of a shape a dominating operation checked, nothing on any path between
them killing it. What kills a shape is by class, each with a version a
kill makes new: a transition kills the objects of the shape it adds from
alone, its own object then of the shape it adds to; a megamorphic write,
whose cache's entry may add a property to an object of any shape, kills
every shape; a call kills everything but a call of Go that runs nothing
(`shapeSafeGo`, by what `goCalls` says of each operation of Go); a scope's
end (`ssa.GoClose`), which a loop whose turns each make a closure of its
variable has at every turn, kills the captured bindings and nothing of an
object; mir's poll at a back edge runs no script. `in` and a read by any key may give an object
a layout of its own, of the same keys at the same places: what was checked
still holds, and an addition, which names the layout to come, always
compares the object's. A merge knows
what its dominator knew and no path to it killed, and what each of its
predecessors established and ends with, met by intersection: exactly for
an arm whose dominator is the merge's, by its own block's facts for a
deeper one. A tagged phi of two arms, one null or undefined, can
take its shape from the end of the other arm alone. The object guard
still has to pass. Only then is the shape known, and no slot or value
comes with it. A loop's header knows what the loop is entered with less what
its body may kill, the loop's effects summary (`ssa/loops.go`: the loops
nested by one walk back from each header's back edges -- edges from a
block the header dominates, whatever the builder marked by PC --
innermost first, each loop's kill classes its blocks' and its inner
loops'), so an object the loop does not touch is checked once before it;
a cycle no back edge closes kills everything where the walk meets it. Each merge walks its predecessors'
dominator chains up to its own dominator once, so the walk is linear in
the function but for the merges around a block, as many as nest.

**Values inside the object.** An object is made with room for some of its
properties' values in its own allocation, and is given a table of its own
where it outgrows it. A layout every object of which has its values in the
object is one whose check says where a value is, at a constant distance
from the object, as an in-object property's is by its map in V8: the case
of the code for it loads no pointer to the values (`ssa.Func`'s `Inside`,
mir's `insideDep`), nor does a property added in such an object's room
(`PropertyAdd.Inside`). V8 splits each map's properties for good, the first
in the object and the later ones in a store of their own; ours are all in
one place or all in the other, so that the fact may stop holding, and the
code depends on it instead (Dependencies, in
[Exits and deoptimization](#exits-and-deoptimization)). What gives a layout
its first object with a table apart marks it (internal/vm's shapeapart.go:
an object outgrown, one given a table for the many it is to have, one made
with a table, one that comes to the layout otherwise than along a
transition), and with it every layout grown from it, since native code
takes a transition for an object without asking where its values are. The
mark breaks the code listed on the layout and on those grown from it
(`insideOf`, `insideBroken`); a layout marked is never relied on again, so
that code is compiled again once for each at most. A call of Go without a
frame, which may not break its caller's code, asks first and is refused
(`jitApartBreaks`, `jitAddApart`, `jitGrowBreaks`). A worker reads no
layout's mark: the snapshot takes them (`gatherInside`), and the install
finds a layout marked since broken. `checkApart` holds the marks at each
change of an object's layout in builds with `quickjs_verify`, and
`-jitreport` counts the layouts marked, relied on and broken, and the cases
compiled each way.

**Room for an addition.** A write that adds its property along its
transition (`PropertyAdd`) checks the object's shape, that it may be
extended, its prototypes and the room in its table. Where all but the room
hold, the code calls Go (`ssa.GoAddProp`, mir's `addRoom`), which gives the
object room and adds the property along the transition the code names, as a
cached write of the interpreter's does (the VM's `jitGoAddProp`,
`appendTransition`): its values out of the room its allocation carries into
a table of their own, or its table grown, the layout's root noting the room
its objects came to need (`outgrowProps`); and the code goes on past the
write. Go does not look for the key again, on the object or up its chain:
the object's shape and its prototypes', or the chain's cell, are what the
code compared just before, as for an addition with room, and nothing has run
since (builds with `quickjs_verify` look, `verifyStoreCache`). Nor does it
fill the megamorphic cache, whose entry an object without room could not
use. The call moves the object's values, which a reference read from there before
is none the worse for: the code holds the value itself. Only the check of a
deep call's path looks at the cell again (`OpJoinCheck`), so that in code that
has one a write makes the call only where no reference live after it may have
been read from a property table's cell (`ssa.Value`'s `RoomCall`, storeChecks'
`roomChecks` and `mayTable`), and leaves at the write elsewhere. It leaves
too, nothing changed, where Go refuses -- an object that is no ordinary one or may not be
extended, a transition by the key to another shape than the code's, a change
to an object code depends on (`jitBreaksCode`), or an addition that would
take an object's values out of it at a layout code relies on
(`jitApartBreaks`) -- the interpreter then adding the property once. The
call's description says where Go reads its operands, the key in its
operation, so that each write's call is the routine's jump and little more.
Go stores with the engine heap's barrier. A megamorphic write's misses, which Go makes on a branch of
their own, and a literal's field (`Define`) are made as before. A full table
had missed as a wrong shape does: the code left, was compiled again, left
again and took the site for a megamorphic one.

When consecutive writes each make a single transition on the same
receiver, the first establishes the starting layout of the second.
The first also checked extensibility and logged the receiver for
the collector, even if Go had to make room. Both backends omit
those checks and the receiver's layout barrier on the second write.
It still checks the prototype chain and available room and runs
the barrier for a separate property store. Even a poll or a lookup
between the writes rules this out. It may give a prototype a
layout of its own, preserving the existing slots but requiring the
next addition to invalidate the prototype chain.

An inlined construction checks the whole tagged function word in one
comparison. The prototype guard leaves the pool address for the take.
A successful take always gives the constructor an object, so extracting
its reference from the saved receiver needs no tag check.

An object just taken from a pool is already logged. The backends
can carry that fact into an inlined constructor across a plain
fallthrough to a block with no other entry. They forget it at a
join, a loop header or any operation that can start a collection.
They carry at most one object across an edge, so the list searched
at a store cannot grow with the number of blocks.

Where a site has a single addition and no way to write an existing
property, both backends branch directly to the miss on a failed
check. Success falls through. There is no slot to look for after
the transition fails, so no second store or barrier to emit.

How many layouts qualify is a matter of the room objects are made with
(`shape.roomFor`), up to 78 values in one allocation with the object
(`newWideLiteral`) and only past that a table apart. A constructor's is
settled by a tracking like V8's slack tracking, over its first seven
objects. Those get what its body and the bodies of the classes it extends
name, and eight more (`spareRoom`), and once they are built the room is
settled at the most they came to (`noteBuilt`), counting the layouts the
constructor's own objects took alone (`deepest`): not those of an object
another function constructs with the same prototype, as TypeScript's
`__extends` makes a class's prototype, methods and all, from its parent's.
Two things differ from V8's. An object already made keeps its allocation,
where V8 takes the unused room of the first ones back. And V8's room never
grows once settled, where ours grows by at most eight past what the first
objects used (`growRoom`): objects given a few properties later, by other
code than built them, had each outgrown their room and allocated their
values a second time, 0.8% more instructions in Web Tooling's buble and 0.9%
in its typescript; and without the bound one object of many properties had
every later one made with room for as many, 60 MB of Octane's Typescript
never filled.

**Loads found again.** The same walk knows, of each place -- an object's
property cell, by the object and the cell's class (a shape and an
index); an array's element, by the array and the index; a length, by its
operand -- the cell found there and the value there: a read of a place
whose object's shape is known, nothing since that may write it, is the
value read before, or the one a store stored (`OpPropRead`, `OpLoadCell`
of an `OpPropCell` or an `OpElemCell`, `OpElemRead`, `OpLength`), and a
cell found again is the one found before. A tagged load where a number
is known is the box of that number, with no cell to keep across stores.
Where a prior guard checked the shape, a property's unused cell and the
frame state of its guard die with the load.
An unbox takes the number itself, as does a comparison with another
number (`numberEqualities`). A store kills its cell's class,
the cells of its shape at its index on every object, two names of one
object having one shape; a store by a key (megamorphic, scanning) or to a
global binding kills every property's cell and every length. An element
store kills the elements of the arrays that may be its own, as
load-elimination.cc's MayAlias (41-66) tells them apart: an array an
allocation made -- a literal, `new Array()`, a construction's receiver,
the array a map or a filter fills -- is no other allocation's, no
constant and none of the values the function was entered with (the
start's loaded slots; an OSR entry's and a resume's are any value), which
may each be the other; any other value may be any array, an allocation
that escaped among them. A store at a constant index into an Array kills
no element at another constant index, as AbstractElements::Kill (170-191)
keeps an element whose index cannot be the store's: an Array's elements
are its own, where two typed arrays may view one buffer, so a typed
array's store kills every index of the arrays that may share it. Lengths
are killed apart: V8's element stores (ReduceStoreElement, 1186-1201)
leave an array's length, a field, alone, and a store that grows the array
is a MaybeGrowFastElements, which kills its elements' backing store
(846-871; 1394-1400 in a loop's effects), and a store of the length
field. So here a store that may grow an Array -- an Array's, or one into
what may be one, never a typed array's -- kills the lengths of the
arrays that may be its own and the cells of their elements, which
growing moves; a write by a key, which may be a length's, and a call
kill every length; a string's length nothing kills. The classes are
interned, an element's by its group and index, and each fact holds while
no class of its place has a version later than the one it was found at,
a store bumping at most four. Calls kill everything, as for shapes, but
an allocation, which kills nothing; a sort's call of Go that writes
its sorted copy back to the array, which changes no shape, every
element; and an inlined `push` or `pop` (`pushOrPop`), which writes its
receiver's elements and length alone: the elements and lengths of the
arrays that may be its receiver, no shape and no property. Its receiver
is an Array after it, as the guards of its fast path checked, so a later
one's guards check neither its object nor its class (`Known`). A write
that adds a property along one transition (`PropertyAdd`, its `Slot`
the property's place in the shape it adds to) knows its object of that
shape after it, as before, and the values of its other properties it
knew of the shape it adds from, which the addition leaves where they
were, and the value it stored at the new place (`propWriteAdded`): a
constructor's `this.a = a; this.b = this.a + 1` reads nothing back. A
tagged load of a place whose number the walk knows becomes the box of
that number. Unboxing it gives the original number directly.
A megamorphic or scanning read with no branch for Go (`readsMega`, not
`Try`) is, where one of the same object and key dominates it and no write
of a property, no change of a shape and no call is between, the value
read before (`anyPropWriteClass`, which every property's write kills):
it exits where the cache has no entry, so neither runs a getter. An
Array's element store is forwarded as stored, a typed array's not, which
converts it. The walk runs once the rounds and escape analysis are done
and before the keeps: a value found again is used further on, and kept
across the stores that may write its cell (`keep.go`) as any is; a
frame state that held the value read holds the one found, the same
value.

**Prototypes' reads known.** A read a prototype answered -- a method,
most often -- checks its object's shape and each holder's, the prototypes
from the object's own up to the one that has the property, each at its
address (`readsHolders`): a holder's shape says the next's prototype and,
the last's, where the property is. The walk knows each holder's shape by
its address as it knows an object's by its value, and its cell, a place
of the holder's address and the cell's class: a read whose object and
holders are all known checks nothing (`Known`, the last holder's table
read at its index), or is the cell found before, and its value the one
read there before. With the receiver shape alone known, a read can
still omit the check where it takes a dependency on the chain and
uses the protected table. This gives no earlier value to reuse.
A holder's shape is killed as any shape is -- a
transition from it, a megamorphic write, a call -- and its cell's value
by a write of the cell's class: a write to the prototype's property,
through any value of the prototype's shape, the shape being the
prototype's own (a prototype's shape is unique, replaced when a cache
remembered it and its layout changes). So a prototype changed after the
code was compiled is found by the read's checks, which the first read in
each activation makes, and one changed during the activation only by what
the walk kills on. Where the code depends on the chain's validity cell
([Dependencies](#exits-and-deoptimization)) it compares no holder at all,
the change invalidating the code; the receiver's shape it checks still.

**Global bindings found again.** A global object's binding read at its
position (`OpGlobalCell` with an `Epoch`) is a property of the global
object, whose shape is its own: its cell is a place of the binding's
index and the cell's class of the global object's shape when the code
was compiled (`GlobalSite`'s `ScopeShape`, which the cell's `Holders`
carry), so a write through a value of that shape -- the global object
read as an object, `this.x = v` at the top -- kills it as it kills any
object's cell of the shape, a binding's write (`OpPropWrite`'s
`Global`) or a write by a key kills every property's, and a call
everything. A script-level lexical binding's cell (`OpLexCell`) is no
object's: only a binding's write, a write by a key and a call kill it.
The cell found again is the one found before -- the global object's
table moves only in Go -- and its load the value read there before. A
constant binding has no such cell: its load is of the VM's (`OpConstCell`),
which nothing kills ([Constant globals](#properties)).

**Reads of several shapes.** A read that met objects of several shapes
(its `Cases`, up to four, each with its index and holders) leaves its
object known to be of one of them: a fact of the list of cases, as V8's
load elimination keeps a set of maps for an object. A read of several
cases whose object's one shape the walk knows is the read of that case
alone (`casesRead`): an own read or a holders' read, which checks no
shape and finds its place as any read of one shape does. A read of the
same cases, in the same order, of an object known to be of one of them
finds the cell found before, since each shape's case names one, and its
load the value read there. Each list of cases has two classes of its own -- its objects', its
cells' -- which the kills of its shapes' and its holders' classes kill,
and of its cells' classes (`cellClass` of each case's last holder's
shape, or its own, at its index), interned before the walk with the
blocks' own kills so that a loop's effects have them.

**Identities known.** Which object a value is no store or call changes:
a guard that it is the function an inlined call was compiled for
(`OpSameObject`) makes it known of the value, as a kind is, and a later
guard of the same value and object, dominated by it, goes. The rounds'
`repeated` finds those of one pointer; the walk finds those of one value
through any of its guards' pointers, and those load elimination made one
value: a method read again through its prototype is the method read
before, and the call's identity check before its inlined body is the
first's. So is a guard that a value is a symbol (`OpSameSymbol`): the key
of a private member, a binding of the class's scope, read where an object
is made and again where the member is read.

**Values numbered.** An operation whose value, and whether it exits, its
operands and its own constants decide alone -- the arithmetic,
conversions and comparisons of numbers, int32s, booleans and words,
and an equality of two values (`OpEqTagged`), which exits where
one of the same operands before it would have -- is, where one of the
same operation and operands dominates it, that one (`ssa/gvn.go`): the
walk holds the values its block's dominators made, by a hash of what
each computes, the undo log taking each out as the walk leaves its
block, as Maglev's builder keeps its available expressions
(`maglev-known-node-aspects.h` 498-551, `maglev-reducer-inl.h` 196-251),
which a merge meets by intersection, the same node on every path
(`maglev-known-node-aspects.cc` 158-169), and a loop's header keeps for
the pure ones (384-391). Operands that commute are taken in either
order, as Maglev swaps them (`IsCommutativeNode`, `maglev-ir.h`
598-617). The walk numbers a value once its operands are what replaced
them, so that an operation of two loads found again is found too --
DeltaBlue's EqualityConstraint compares `this.direction` with
`Direction.FORWARD` twice, once for its input and once for its output
-- and before the reads after it, so that an element read again at an
index computed again, `a[i - 1]` twice, is found again too.
Reads are left to load elimination, as Maglev leaves its map checks to
its known node aspects (`maglev-ir.h` 2510-2516); constants are not
numbered, each use having its own, but are one operand where their bits
are; and a comparison its block's branch tests is left to the branch,
which jumps on its own compare's flags (mir's fused tests), as Maglev's
branch on an int32 or a float64 comparison compares the comparison's
operands itself (`maglev-graph-builder.cc` 15911-15920). A branch
testing `(x & mask) == 0` or its negation, with a constant mask and
no other use of the bits, reads x itself at the branch (`TEST` on
amd64, `TST` on arm64). A frame state that needs the result keeps the
AND, even if it names the result only through a box.

**Kinds known.** The walk also knows of each value the kinds it may
still be -- a number, a string, a boolean, undefined, null, a symbol, a
BigInt, the uninitialized binding, an Array, a typed array, an unmapped
arguments object, a function, another object, another word -- a set no
store or call changes, as Maglev's node types are: a guard narrows it to
what it takes (`OpObjectOf` the objects, `OpArrayOf` Arrays, `OpIndexedOf`
Arrays and typed arrays, `OpUnboxF64` numbers, `OpCheckInit` all but the
uninitialized), and a branch on `typeof` (`OpTypeIs`) to the type's kinds
on one edge and to all but those surely of it on the other -- an object
with [[IsHTMLDDA]] answering undefined, a proxy left to Go. The
implications are the kinds' sets': an Array is an object and an Array or
a typed array, as Maglev's `NodeType` lattice has `JSArray` within
`JSReceiver` (maglev-node-type.h 51 and 86-87). A guard all of whose
operand's kinds it takes checks nothing: an unboxing uses the double
a dominating guard of the same value extracted or reads the number's
word (`OpNumberF64`) if no such guard dominates it. An initialization
check goes, and a guard of a pointer is
the pointer a dominating guard of the same value found -- of any of the
three, all finding the one object -- or, where none dominates it, finds
the pointer alone (`Known`: no word compared, no class); an element's read
or write of a value known to be an Array tells it from no typed array. A
merge knows a
value that dominates it of every kind one of its forward predecessors
leaves it, met by union (Maglev's `NodeInfo::MergeWith`,
maglev-known-node-aspects.h 160-163, inside the intersection of the
values known, maglev-known-node-aspects.cc 147-153), a predecessor
counted by what its own block found or, for any other value, by what the
merge's dominator knew; a loop's header keeps every kind. An object's
shape and places are the facts of the value a guard found it in, not of
the guard's pointer, so that two guards of one value -- two arms', or two
that a load found again made of one value -- share them.

**Pointer guards across a loop's header.** A guard of a pointer that a
guard of the same value before a loop's header dominates -- one before
the loop, or a peeled first iteration's -- is replaced by that guard's
pointer, by Optimize's `repeated` and by the walk's kinds alike, and the
pointer is live across the loop beside the tagged value the loop's
frame states hold: TurboFan's redundancy elimination replaces a check
with the dominating check (`redundancy-elimination.cc` 368-377) and
takes a loop's checks from its entry edge (384-391). A check's value
there is its input's word, a tagged pointer, and the check is replaced
by its input when lowered (`simplified-lowering.cc` 3968-3978), so one
value stays live; here the pointer is a value of its own, and the
states usually keep the tagged one. A spilled guard of a stable entry
slot can read its pointer from the slot. For a kept value, a cell load
or a phi, an innermost loop can instead name the checked pointer in one
header slot. The guard must dominate the header from outside, its pointer
must be used in the body, and the tagged word must have had its last
ordinary use before the header. Each matching state in the loop names
the pointer and its original reference source. The exit reads the pointer
from its register or spill and supplies the object tag. A keep remains a
collector-visible root until the pointer's last use. An entry past the
guard keeps its original state.

**Primitive cases.** A method read whose receivers have been strings, BigInts,
numbers or booleans reads the method off the prototype the realm fixed for
the kind, where that has it as its own data (`OpStringProp`,
`ssa.PropertySite`'s `Primitive`; the VM's `jitPrimitiveSeen` learns a kind
at the exit or the deoptimization that met it), as V8 reads a number's off
the HeapNumber map's prototype -- or off a prototype of that one's, a
number's `hasOwnProperty` off `Object.prototype`, the site's holders the
prototypes from the kind's on (the VM's `jitPrimitiveChain`), each checked
by its shape as a read's holders are, as V8 checks the HeapNumber map's
prototype chain. Where the chain has a validity cell the code depends on it
and compares no holder: it asks the receiver's kind, and the load takes the
method from its place on the prototype ([Dependencies](#exits-and-deoptimization)).
Such a method had made the site megamorphic at its first
deoptimization, and every receiver of the kind left native code there, the
exit teaching nothing. Each kind is one more case of the site, as a
V8 IC keeps the HeapNumber or the String map among an object's maps: a site
that has met several kinds, or objects too -- a shape its cache holds, the
cases, deep reads or a megamorphic cache the code met at its exits -- tells
them apart by the receiver's word (`OpTypeIs`, which exits for none of
these kinds), each kind's read on a branch of its own
(`PropertySite.PrimitiveCases`), the objects' on the last, all going on
where they meet. An object met at a read compiled for primitives alone is learned so too,
its cache filled, the code compiled again with the objects' case. Each
receiver of a case the code had no read for had left native code at every
read, the exit teaching nothing once the site had met objects: a number's
`x.toString()` at a site of a dozen object shapes, 128 exits in every other
call of 5,000.

**Megamorphic reads.** Only at a site whose cache is megamorphic -- it gave
up (`maxCacheFills`), its cases are full, or it met what no case holds --
does a receiver of another shape have its own table searched and look in the
runtime's megamorphic cache (`abi.MegaCache`) before it leaves for Go, as
V8's megamorphic loads probe its stub cache: an entry, by the receiver's
shape and the key, names the receiver's own data property, or a prototype's,
or that none of the prototypes has it, the read's value undefined
(`abi.MegaAbsent`). It names shapes by the numbers that objects' headers
hold, so that a probe compares one word, the shape's number above the key,
and reads nothing of a shape. The numbers keep nothing alive: a major
collection empties the entries that name a shape that died
(`megaEntryDead`), and a cache that a turn let go of altogether.
A property of the receiver's first prototype is named with that object and
its shape (`abi.MegaNear`), which the receiver's shape settles; a receiver
that keeps its prototype in its first slot has the general form, a chain the
code checks shape by shape (`abi.MegaChain`, up to `abi.MegaDepth` of them).
There each link loads the next prototype from the object
itself, including from its first slot when it keeps the prototype there.
Only the shapes are cached. Different objects with the same layouts
can share the entry: a shape is of one class, which settles the keys its
objects answer themselves, and the read takes its value from the live
holder. Absences and additions also check that the chain ends there. A
prototype in a slot still needs a cacheable shape. The other links take
`ensureProtoShape` as usual.
Past `abi.MegaDepth` prototypes, an entry (`abi.MegaCell` in its `Index`) names
the validity cell of the receiver's chain (`protoCell`) in its `Chain` and
the holder in its `Next`, nil where none has the property: one load of
the cell's byte checks every prototype, as a prototype's change of layout
or of prototype invalidates it, and the value is read from the holder's
table. A string, a number or a boolean at a site that met one
(`ssa.PropertySite`'s `Primitives`) is probed for by the realm's prototype
for it (`abi.Encoding`'s `RealmProtoStr`, `RealmProtoNum`,
`RealmProtoBool`), out of line where its object is none (`OpObjectOf`'s
`ObjectOfTry`): an entry by the prototype's layout names the prototype's
own data property, or, past it, its holder by its chain's cell (the VM's
`jitMegaFillPrim`). A string's length and its indexes are its own, and
are not probed for. Go fills an entry at a read's exit. When a miss
finds a prototype's data property, the same walk supplies its slot for
that read alone (`jitMegaFillRead`). An absent property gives undefined.
Later reads check the chain as usual. A replacement reuses the displaced
entry's short chain, which no other entry shares. Go empties the cache
once a collection has ended (`flush`, at the next back-edge check), as V8
clears its stub caches after every full collection: an entry holds its
shape, and the shape its prototype, whose methods hold all they capture.
As a turn ends with no frame running, the runtime lets go of the cache with
the realms' (docs/register-interpreter.md, "Inline caches and feedback"),
but for a weak pointer: every context's `Mega` is then an empty cache
nothing is written to (`megaNone`; `megaShare` writes every context's, one
of which may be a copy of a run's, `jitContextCopy`). A turn takes the cache
back as it starts, while turns ask for it, or as Go fills it for a probe that
missed (`megaBack`), and a new one where a collection has ended since. An
idle runtime so holds no program's prototypes through it.
A read whose receiver's prototypes are no longer its case's -- a method
added to one -- looks there too. So does a megamorphic site's write of a
property the receiver has not: an entry may name an addition, as V8's stub
cache holds a store's transition -- none of the receiver's prototypes has
the key,
the chain checked as an absent read's is, and the receiver extensible with
room in its table takes the property at its table's end and the entry's
next shape (`abi.MegaEntry`'s `Next`), as the VM's appendTransition adds it
(mir's `megaAdd`), the value with the heap's barrier. Go fills such an entry
when it makes an addition along a
shared transition for native code (the VM's `jitMegaFillAdd`): a loop
adding `o.y` to objects `Object.create` makes of a prototype each call of
its function makes anew, which had had Go make every addition. A write
whose site has met only objects without the property looks there before it
searches the receiver's keys, where the receiver has fewer properties than
any of them had once given it (`addsUnder`): a constructor's additions had
each searched the keys added before it. A megamorphic site's write that
neither the receiver's own table nor the
megamorphic cache has -- an addition it has no entry for, a shape it never
met -- is a call of Go (`ssa.GoCall`) on a branch the builder makes
within the instruction (`splitOn`), the write true where it stored nothing,
native code going on where the two ways meet, as V8's megamorphic stores
call the runtime on a miss; the analyses see the call on its branch alone. A
read of an object there is so too, its two ways each making a value
(`split`): its cell none where it finds no property (`OpCellNone`), the
value loaded from the cell on one branch and Go's on the other, which a phi
takes, the call filling the megamorphic cache as an exit would. A write's
call fills it too, also where the site's own cache still answers Go (the
VM's `jitPlainWrite`, `jitStoreProp`): a collection empties the megamorphic
cache and leaves the site's, and a write that filled nothing then was Go's for
as long as the site's cache held its shape. Not an addition to an object with
no room for it, Go's whatever the cache holds. A receiver
that is no object -- a string, a number, a boolean, a BigInt, which the site
met (`ssa.PropertySite`'s `Primitives`) -- is read so too, not left for: its
object is none (`OpObjectOf`'s `ObjectOfTry`), and, where the cache has no
entry for its prototype (above), Go reads the property of the primitive on
the call's branch, a getter called with it as this; a read of undefined or
null, which throws, still leaves. In an inlined callee,
whose frame Go cannot make, Go reads a miss only where that needs no frame
(`abi.GoCallState`'s `Inline`, the VM's `jitPlainRead`): a data property
an ordinary object or its prototypes have, or none; a getter, and a
receiver that is no object, leave there, and a callee whose megamorphic
read has met a getter is not inlined (see [Inlining](#inlining)). Each
such miss had left native code. A megamorphic site's write of
such a receiver is a miss so too: the write's object none, Go writes the
property of the primitive on the call's branch -- a setter on its
prototypes called with it as this, nothing in sloppy code otherwise, a
TypeError in strict code, which leaves at the call -- and native code goes
on after it. A write learns that it met a primitive where the interpreter
makes it, at a deoptimization or at a host exit, and the code is compiled
again for it (the VM's `jitPolySite`'s prim): before, each such write left
native code with no entry after it, and the interpreter ran the rest of the
invocation.

**A function's own name and length.** A site the interpreter has marked as
having read a name functions answer themselves (`ssa.PropertySite`'s
`OwnNames`; docs/register-interpreter.md, "Inline caches and feedback") looks
for it before the receiver's table is searched (mir's `ownName`): the receiver
a function, its properties not made, the name's string value made, and the cell
is the name's own words in the function. Such a site is megamorphic from the
start, since no layout says what it reads; its cases are the layouts that have
the key. The mark is the site's and no kind of its cache entries, because an
entry's getter flag has readers in every tier, each of which would have had to
tell the new kind from a getter's: what reads `getter` needs to know nothing of
the mark. A name not made yet is the read's miss, a call of Go that makes it,
once a template. A `get_length` whose guard a function failed is compiled again
for functions (`ssa.LengthOfFunction`, mir's `functionLength`): the length
word, or the first property of a function whose properties are made; a function
that inherits its length is Go's to read, on the whole instruction's call.
Native code only loads here; the one store is Go's.

**What the caches hash.** The caches that set apart their entries by a shape --
the realm's shared cache of property sites (`sharedProp`), the deep reads'
(`deepSetOf`), the copy of a slot (`jitCopySlot`), a forwarder's table of its
method's reads (`fwdSite`) -- hash the shape's number (`shape.num`, from its
tree's count `nextNum`), not its address, which Go's allocator need not give
alike from run to run. Hashed by address, which entries met in a set and
displaced one another followed where the allocator put the shapes, and so did
the misses that went to Go and which code a compile made of what it had
learned: two runs of one script with one seed differed. Native code loads the
number, a 32-bit load where it had taken the address: a step more on the
probe's path, the shape loaded first. The megamorphic cache and the copies'
take the numbers' low bits as they are, without the multiply an address needed,
as shapes made one after another have numbers one apart, and a multiply's
latency would follow the numbers' loads on the probe's path (the copies' probe,
which loads two, folds the target's number in shifted by 4 and scales the entry
by a shift). Where the shape may be nil, a probe tests it first, as a nil shape
has no number to load (Go takes it as 0). The keys beside the shapes are atoms,
numbers a runtime gives names in the order it meets them. The in operator's
cache (`hasSetOf`) is keyed by a string, which has no number to take -- a hash
of its characters would put a loop in the probe -- and hashes the string's
address and, as nothing would be gained by its number, the shape's address too,
saving the number's load. That cache and `keyAtoms`, the key strings' atoms,
whose sets strings' addresses pick too, still leave runs apart: the in
operator's misses that go to Go differ by a few from run to run (Web Tooling's
babel fills its cache 245 to 251 times), and with them a function's entries and
the levels Go takes over. `jitPlainSet` also hashes references, the leaves' and
Math's functions', a filter whose false positives `jitGoCallPlain` refuses,
which changes nothing a run computes. `TestCachesHashShapesByNumber` holds the places of the entries in
each cache that hashes numbers equal across processes whose heaps differ. The
megamorphic cache (`abi.MegaSet`) hashes the number a shape has in the heap's
table of shapes, which the probe has from the receiver's header: a shape's
number is taken again after it dies, but in the same order each time the
program runs.

**Accessors.** A plain or a method read whose site found a getter on the
receiver itself or on its receivers' prototypes, or a write a setter -- a
class's accessor, one `Object.defineProperty` put on a prototype, or one it
put on the object itself, as a CommonJS module's exports or an ES module's
namespace object has -- is a call of it, as V8's code calls an accessor its
feedback knows (`ssa.AccessorSite`): the receiver is checked as a read found
on a prototype is, or by its shape alone for its own accessor, the accessor
in the holder's cell, or the receiver's own, checked to be the function
compiled for (`ssa.OpAccessorIs`, since a redefinition changes the pair in
place, and two objects of one shape may hold two pairs of their own), and
the accessor inlined (see [Inlining](#inlining)), or, where it is not, Go
makes the read or the write from native code (`abi.GoCallGet`,
`GoCallSet`), through the site's cache as the interpreter does, native code
going on after it. A site learns a receiver's own accessor where Go first
reads or writes it from native code, or the code leaves there
(`jitRegReadSeen`, `jitRegGoCallMade`, `jitPolySeenOp`,
`jitDeoptSeenOp`); and a read's own getter where the interpreter's cache
remembers it, whose entry names no object to read the getter from: the
site notes the getter by the receiver's shape (`jitNoteOwnAccessor`,
`propSeen`'s `accessors`), and a compile takes it from there
(`jitCacheAccessor`) as it takes a prototype's getter from the entry. One
that meets more shapes than its cases hold is megamorphic
(`jitAddAccessorCase`), read and written by Go from native code from then on
rather than compiled again for each. A site that meets a second function --
two classes' getters of one name, or one of an object literal, of which each
object has a closure of its own -- calls its accessor as a call's site calls
its callee (`AccessorSite`'s `Calls`, `jitAccessorFns`): the function is read
from the pair the check found (`ssa.OpAccessorFn`), and the call checks it to
be one of those met, by its object, or by its code where the site has met two
closures of one, whose captured bindings it reads from the closure called;
past `jitCallTargets` of them it calls any function through its link. The
site names an accessor's function weakly and holds its code by a template
(`jitAccessorFn`'s `tmpl`), as a call's learning does: once the function has
died the site calls it by its code, so that one whose objects a collection
takes with their getters is not learned anew, and compiled again, by the
next object's. An accessor called by its code is called, not inlined. An
inlined callee's read whose getter its caller could not inline leaves native
code there by design, and does not count as a shape the callee's site missed
(`jitRegShapeMiss`). The receiver is the
getter's this; a setter's result is dropped. An arrow that reads no this
-- an export's getter, `() => (name)`, as bundlers define them -- is an
accessor as any function is, the receiver in its register 1 unread; one
that reads its this, a super or a direct eval, in itself or an arrow in it
(the compiler's `usesThis`), is called by Go, its this the one it captured
(`accessorOf`). Frames Go makes for such a call show the accessor as the
interpreter's do, an arrow's with the this it captured
(`jitRegPushLevel`). A register read or write calls an accessor it does
not inline -- one past inlining's bounds, a getter's
loop -- natively through its function's link (`AccessorSite`'s `Call`,
`jitRegFeedback`'s `accessorCall`), as any register call is made: the
read or write has no window of its own registers, so the call makes its
callee's past the VM's stack's top, as every register call's window is
made there -- the function in its register 0 where the callee reads it,
the receiver in 1, a setter's value in 2 (`mir`'s `windowAccessor`), the
rest as a method call's (`windowSetup`, `windowArgs`) -- on both backends.
Go finds a level's function, one that reads none, in the call's state
(`windowCallees`), and finishes the read or the write with the callee's
answer where the callee leaves (`regFinishCall`). While the accessor's
link has no code, the call is Go's from native code, which asks for code
native callers may call (`jitRegAccessorSeen`, `jitRegKnownCallee`), as a
call of Go asks for its callee's. One that is not register code of the
realm -- a built-in's, a bound function's -- is a call of Go on the
register frame (`jitRegGoCallOn`, `jitRegPropertyMade`). A read at a megamorphic site
whose misses Go reads from native code (see Megamorphic reads above) is no
accessor's (`ssa`'s `megamorphicByGo`): Go calls the getter at the miss,
as V8's megamorphic loads call the runtime for an accessor they meet.
Compiled for the one getter, the read had checked every receiver against
the shapes the getter was found for, and the rest -- most, at such a site
-- had left native code there.
**Private members.** A private member is a property under a key each
evaluation of its class mints, a symbol, which a binding the class's methods
capture holds. A read or a write of one is a property's (an
`ir.PropertyRead` or `PropertyWrite` marked `Private`), native in objects of
the shapes its site met, as V8's inline caches learn a private name's maps.
Two evaluations of a class share their methods' code, so the code checks
that the binding holds the key it was compiled for (`ssa.OpSameSymbol`).

A private accessor's read is a call of its getter and its write one of its
setter, as an ordinary accessor's of the receiver's own is (Accessors,
above): inlined where that would be, or called natively through the
function's link, behind the check of the key. The interpreter's run of the
operation leaves in the site's cache the shape and the slot, and the
function beside it (`notePrivateAccessor`, `propSeen`'s `accessors`), so that
the first compile has them (`jitPrivateAccessorCases`,
`privateAccessorAt`). A shape the site had not met leaves for Go once and
has the code compiled again with it; a shape past those a site holds, an
object whose shape a cache cannot remember, or another evaluation's key
makes the site Go's (`Generic`, `jitRegPrivateSeen`), which is a call of Go
native code goes on after.

`#x in o` (`private_in`, an `ir.HasProperty` marked `Private`) has a cache
site of its own, which remembers the shapes of the objects found to have the
member, of any kind: a field, a method or an accessor (`privateMet`). For
those the answer is true natively, with nothing read of the member
(`ssa`'s `privateIn`). An object of any other shape, one without the member
among them, is a call of Go that makes no frame and runs nothing (`ssa.GoHas`
with `HasPrivate`, the VM's `jitPrivateIn`), native code going on after it;
where Go finds the member, the site learns the shape and the code is
compiled again with it (`jitPrivateInSeen`), until the site gives up. The
key is checked where the shape is one of the site's: an object with one
evaluation's member asked for another's leaves for Go, and the code compiled
again calls Go for each (`Generic`, `jitRegPrivateSeen`). What is no object
leaves for Go too, which throws.

Go makes the rest: a private method's or accessor's installation
(`install_private_methods`, without the frame: `jitInstallPrivate`), a key in
a local, and a class's or an object literal's other members.

**Class fields.** A field's definition, `define_field` with a cache site and
`define_private`, is a `PropertyWrite` marked `Define`: the additions its
site met, along their transitions, each asking nothing of the prototypes, as
a literal's field does, and calling no setter (`jitDefineAdds`). It never
goes to the megamorphic cache, which says what a store does. What a private
field's layouts, or a megamorphic site's, do not answer Go defines, on a
branch of its own (`defineByGo`), and native code goes on: without the
frame where the object is an ordinary one that takes the property and has
none (`jitPlainDefine`), else as the interpreter does (`siteDefine`),
compiled again where the site learned a layout. The instance initializer
that holds the fields is a function the constructor calls by a site of its
own (docs/register-interpreter.md, "Class fields"), inlined as any other.

**Keyed stores.** `o[k] = v` (`ir.ArrayWrite`) and a computed key's define
-- `{ [k]: v }`, a class's field, register code's `define_index`, a whole
host of three operands -- are compiled from their site's keyed store cache
(the VM's reg_table_keyed.go, `ssa.KeyedStoreSite`), which remembers for
each pair of a shape and a key it met the slot written or the transition
taken, as V8's keyed store inline caches remember names and maps. The
builder makes a branch for each key (`keyedStores`, `split`): whether the
key is a string the VM's table of key strings names that key's atom by
(`ssa.OpKeyIs`, looked for as `keyedRead` looks, never exiting), and on its
true edge the key's write, an `OpPropWrite` of the key's own slots and
additions exactly as a named write's site makes it, its map checks, its
transitions along the chain the cache found (none for a define, its
additions marked `Define`), its barrier and its room. A receiver none of the
key's shapes deoptimizes, and so does a string the table names an atom by
that none of the keys is (`OpKeyIs`'s `KeyIsAny`), the interpreter's store
teaching the cache the new pair. Once the site has deoptimized (`Generic`)
nothing it meets leaves native code or has the function compiled again
(`keyedStoreGo`): a key's write is a megamorphic named write's, which
searches the receiver's own table and looks in the megamorphic cache, and
what it does not find Go stores on a branch of its own
(`ssa.GoKeyedWrite` with the key's atom in the call's word, which fills that
cache), or, for a define, Go runs the instruction whole; and such a key goes
the way any other key goes -- a string naming no atom, or no string: Go's
keyed write, or the define's call of Go. The table's entries a string's address slots, so the
first of a site's tests (`KeyIsFill`) has Go look a string it has no entry
for, or one of none, up and fill the entry (`ssa.GoKeyFill`, out of line),
and answer: what the store does is what the key names, whatever the table
held, and an entry another string evicted is filled and gone on from --
no exit, no deoptimization, nothing learned. A key that is a string
constant one of the site's keys is, is that key's store with no test. A
site whose cache gave up (`maxCacheFills`) is compiled as before. Go's
keyed write may write any property or element: the analyses take it for a
store of any key, as a deletion (`ssa`'s allocOnly), and what was read from
one and is used after it is kept (`keepAcrossStores`).

**Keyed reads of one key's getter.** `o[k]` read as it is (`ir.ArrayRead`,
`Reference`) whose site met one key string and a getter by its atom -- the
receiver's own or a prototype's, as a bundle's re-export of a re-export
reads the inner exports by the closure's key -- learns the atom with the
getter's case where Go's read leaves (`jitKeyedAccessorSeen`,
`jitPolySite`'s `key`; a stub, `jitGoIndex`, runs no getter); a second key,
or what `jitAddAccessorCase` makes megamorphic, leaves the site as it was.
`Accessor` answers for it as for a named read of the atom
(`keyedAccessorAt`), and the builder, in the root frame where the VM's
table of key strings is the code's to read (as for keyed stores), splits
the block on `OpKeyIs` (`keyedAccessor`, `keyedAccessorOp`), its test
filling the table where it has no entry (`KeyIsFill`): on the true edge the
read is the accessor site's (`accessorOp`), its receiver and function
checked and the getter called natively, or by Go (`GoCallGet` at
`get_index`, `jitRegGoCallMadeOf`), which asks for the getter's code for
native callers as a named read's does (`jitRegKnownAccessor`); on the false
edge the read is made as before. The getter is called, not inlined.

**The in operator.** `k in o` (`ir.HasProperty`) is a call of Go from native
code (`ssa.GoHas`), as V8's code calls its HasProperty builtin: Go searches
the object and its chain as the interpreter does, where that runs nothing
and throws nothing. A proxy on the chain, whose has trap would run, a module
namespace, a key that is an object, whose conversion calls its `toString` or
`Symbol.toPrimitive`, and a right operand that is no object, which throws,
Go refuses: the code leaves for Go to make it there, and goes on after it.
Before it calls Go for a key string, native code (mir's `keyedHas`), like
the interpreter's handler, looks in the realm's cache of the operator's
answers (the VM's hasCache, `abi.HasCacheWays`), which Go fills. It reads
where the cache is from the realm at each look (`ssa.Func`'s `HasCache` is
the address of the realm's pointer): the realm lets go of it as a turn ends,
its pointer then an empty cache's. The cache is slotted by the string's and
the layout's addresses, as V8's stub caches are slotted by maps and names,
four entries to a set, the newest first: up to four keys of one layout never
displace each other, wherever their addresses fall, and a fifth takes the
place of the oldest.

**The delete operator.** `delete o[k]` and `delete o.k`
(`ir.DeleteProperty`) are a call of Go from native code (`ssa.GoDelete`,
`GoDeleteStrict` in strict code), as V8's code calls its DeleteProperty
builtin: Go deletes the object's own property as the interpreter does, where
that runs nothing and throws nothing -- an ordinary object's, its shape
changed as the interpreter's deletion changes it, an array's element, which
becomes a hole, a property absent. A proxy, whose deleteProperty trap would
run, a module namespace, a typed array, a string wrapper, a mapped arguments
object, a key that is an object, a base that is no object, and in strict
code a property that cannot be deleted, which throws, Go refuses, having
changed nothing: the code leaves for Go to make it there, and goes on after
it. The call clears the deleted property's cell, and moves the others where it
makes the object's table anew without the deleted ones (the VM's objCompact),
so the analyses take it for a store of any key (`ssa`'s goCalls): a value read
from a property and used after it is kept where it is read
(`keepAcrossStores`), as across a call of a function; and every property
operation after it checks the object's shape again, which is another one
wherever a property has moved.

**Globals and bindings.** A script's globals and its top-level lexical
bindings are read and assigned where they are (`ssa.OpGlobalCell`,
`OpLexCell`). A global's read finds its binding at the position in the
global object's table it was compiled for while the runtime's count of
changes to that table other than appends -- a binding deleted, its
attributes changed -- and of script-level lexical bindings declared of a
name the global object has, which shadow its binding, is what it was then
(`abi.Context`'s `GlobalEpoch`, the VM's `objGlobalBindings`): a
comparison of the whole count, whose low half comes round again, and of the
object, where it had checked that no lexical binding shadowed the name, that
the key at the position was the name's and that its binding was plain data,
at every read. A lexical binding of a name the global object has none of
changes none of its bindings, and moves nothing. Past 64 such changes a
read is compiled to check them again, so that a program that keeps
deleting globals does not leave its code at each. Where its check fails,
a read deoptimizes: the code is compiled again from the interpreter's
caches, which then have the binding where it is -- the lexical binding
that shadows it among them -- and the read, generic, checks its own
binding rather than the count from then on, Go reading it where that
fails. A global that is an accessor is Go's to read from the first
compile. A module's bindings are fixed once it is linked, so its code reads
each one in the object that has it, at that object's address
(`ssa.OpBindingCell`), as V8 reads a module's variables in its context and
an import in its exporter's cell. An imported `const` is a constant.

**Constant globals.** A global binding -- a property of a realm's global
object, or a script-level `let`, `const` or `class` -- is constant from its
first value on until another is assigned, by whatever path, or it is
defined again, deleted or shadowed; it then varies for good. `undefined` is
no value here: a `var` has it until its initializer runs. Code that reads a
constant binding checks nothing and depends on the binding's cell
([Dependencies](#exits-and-deoptimization)), as V8's code depends on a
constant property cell (docs/jit-design.md, stage 7, compares the two): the
site (`GlobalSite`'s `Valid`) answers a number as a constant and anything
else as an address in the cell (`OpConstCell` with the cache's `Global`),
which is never written, so that the load is found again across every call
and write (`constantLoad`), and an object's or a function's guard of it
folds (`constantObject`), and arithmetic a constant leaves as it was, a sum
with a global that is 0, is its other operand (`leavesOperand`). The value
is loaded, not in the code, since the
collector does not see code's pointers; the code keeps the cell.

The cells are on the side of the global object's layout and of the lexical
bindings' (`shapeSide.globals`; internal/vm's jit_globalcells.go), one made
as the first code that reads or writes the binding is compiled. For another
value to end the constancy Go must write it, so nothing else ever stores to
a binding with a cell while it is constant: no site's cache
(`regNoteGlobal`, `fillStoreCache`), no entry of the megamorphic cache that
may be written through (`megaFill`), no compiled code, and no site that has
given up, whose store the handlers and baseline code make in the object's
own table: the flags they read there say of such a binding that it is Go's
to write (`propTaken`, set as the cell is made and gone once the binding
varies). One with no cell they may change; it is constant from the value it
has when its cell is made. An assignment of the value the binding has stores nothing
and leaves it constant however often it is made. Compiled code compares the
two words (`OpSameBits`), and leaves for Go where they differ; it depends on
the binding, so that it is compiled again with the store its own. The
interpreter's handlers compare them so at a site whose epoch
`regNoteGlobal` negated. What compiled code compares with is a copy of the
value's word that the collector does not trace (`globalCell`'s same), so that
a loop that sets a global to undefined lets go of what it held. V8's code compares the value with the cell's
constant too, two numbers of its heap by their address: the same number
computed again ends the constancy there, not here. The second value goes to
Go, which marks the binding (`(*Object).written`, `redefined`); those after
go the short way. A name whose end broke code is kept as
one that varies whatever is deleted and added again (`brokenCell`), so that
a program breaks its code once for a name at most. A parked entry's cells let
go of their values (`globalsLetGo`). A build with the verifier's tag
compares each cell with its binding wherever it checks the global object's
layout (`checkGlobalCells`).

### Built-ins and leaves

**Built-ins.** As V8 reduces calls of built-ins it knows, some are made by
the code itself, each call checking it calls the realm's function: `Math`'s
functions of numbers and `Math.random` (`ssa.Intrinsic`; not where the host
gave a random source of its own, `SetRandomSource`, whose Go must not run
script but is not trusted to keep to it:
the code that draws from the runtime's cache depends on the cache's cell,
`Intrinsic.Valid`, which a host's source invalidates), called as methods
or kept in a global's or a closure's binding and called plainly (`P =
Math.clz32; P(x)`), a string's `charCodeAt`, `String.fromCharCode`, a
one-character `substring`, `slice`, `substr` or `charAt` (any other cut
`RoutineSubstring`'s, [Calls of Go](#calls-of-go)), `parseInt` of a
number, an array's `push` of any number of values, none included, and its
`pop` on their fast paths -- an array with no room for the values, one or
several, grown by `push`'s leaf (below), native code going on after it;
an empty array's `pop` undefined, its writable length's 0 written as it
was (`popEmpty`), an array whose length may not be written left to Go,
which throws; either made at the deepest frame as anywhere, for it takes none,
and any other function there leaving the code before it is called;
a receiver known to be an Array (`Known`) not checked again, a value known
to be no reference stored with no barrier, and a result nothing reads not
made --
and `new Array()` or `new Array(n)` from a pool. Strings' and arrays' `indexOf`, `lastIndexOf`
and `includes` are a call of Go of their own (`ssa.GoIndexOf`), which
answers where the built-in runs nothing. Anything else such a call meets is
Go's. `parseInt`'s argument is told by its word and the number's tests, not
guarded: a string, or a number whose string has an exponent, is the site's
call of Go on a branch of its own, native code going on after it, as V8's
code calls its ParseInt builtin for an argument not known to be a safe
integer (`JSGenericLowering::LowerJSParseInt`). A guard there had left
native code at every call of a scanner's `parseInt` of its digits'
substring until the code was compiled again for it, a budget later:
Octane's Typescript's two scanners, 211 exits a run.

**A string's code unit.** `charCodeAt`, `s[i]` and the one-character
`substring`, `slice`, `substr` and `charAt` read the unit at an index below
the string's length wherever the string is (mir's `stringUnit`): a byte of
a flat ASCII string's text, or one of the UTF-16 units a flat string keeps
once something has made them. A flat string with three bytes per UTF-16
unit also admits a direct read. Three is the maximum, so every unit has
that width and none belongs to a pair, which also gives `codePointAt` its
answer with no need to read a second unit. Out of line, native code
reads the other forms of a string whose text lies in one place too: a rope
made flat is the string it leads to -- the parsers' sources are such -- and a
string that Go holds and a slice have their unit from one routine that the
code's sites share (`stringFormUnit`). A rope or an uncached variable-width
string goes to Go out of line (`ssa.GoCharCode`), which flattens the string or
makes its units, as the interpreter's `charCodeAt` does, and gives the unit
back: no exit, nothing learned, nothing counted, so the reads after it are
native code's own. The first two reads within eight units of either end of a
string make no units: Go finds the character from that end (`nearPoint`), since
a program that asks a long text's first or last character would pay two bytes a
unit for one answer. A third such read, or one farther in, makes them. V8's
optimized code likewise reads a sequential string's unit inline and calls its
runtime's `StringCharCodeAt`, which can neither throw nor deoptimize, for any
other representation. How a string is held is no reason to leave native code:
it varies with what made the string, and with memos of joins that hand back a
string another read gave its units or a new one.

**Roundings.** `Math.floor`, `Math.ceil`, `Math.trunc` and `Math.round`
are instructions of their own (`ssa.OpFloorF64` ...) on every CPU: arm64's
FRINT, amd64's SSE4.1 ROUNDSD where the CPU has it (`abi.Encoding`'s
`Round`), and otherwise SSE2's instructions alone (mir's `roundSD`), as
V8's portable code and Go's `math.Trunc` round: a magnitude past 2^52 --
an integer already -- NaN and the infinities as they are; anything else
truncated to an int64 and converted back, which is exact, given the sign
of the operand, so that -0.5 truncates to -0, then a floor one less where
that is above the operand and a ceiling one more where it is below.
`Math.round` is its ceiling, less one where the ceiling less a half is
above the operand. `TestJITRoundings` pins all four against Go's math over
their edges with the instruction and without it.

**Leaves.** A built-in that runs no script where its check passes -- a leaf:
String's methods, Number's, a Map's or a Set's operations, `Date.now` (but
with a clock of the host's, `SetClock`, which must not run script but is not
trusted to keep to it: its leaf
refuses, a refusal the exit learns, and the call is Go's from then on),
`Object.prototype.hasOwnProperty` and `Array.isArray` of what is neither a
proxy nor a module namespace (`hasOwnProperty` of a primitive too, but
undefined or null, which throws), `Object.create` of a prototype alone, an
array's `push` off its fast path, `RegExp.prototype.exec` and `test`,
String.prototype's `match`, `split`, `search`, `replace` and `replaceAll` of
a RegExp, `Array.prototype.join` -- that a call has been seen to call is a
call of Go of its own (`ssa.GoLeaf`), checked to call that function, as V8's
code calls a fast API function: native code jumps to the VM's routine for
leaves (`abi.Encoding`'s `LeafFast`), the call's description naming the leaf
(`abi.GoCallState`'s `Leaf`) and the receiver's and the arguments' words
written past it, and the routine applies the leaf as the form it made of the
call at its first says (the VM's `jitLeafForm`) -- no expansion of the call,
no dispatch of calls of Go -- and comes straight back, the result's number
word in a register. Some leaves native code makes itself, as V8's call
reducer reduces the builtins it knows (`ssa.LeafKind`): `codePointAt` and
`at` of a flat string's code units (`ssa.OpStringCodePointOr`,
`OpStringAtOr`), the leaf's call made on a branch of its own where native
code says nothing, and Number's `isNaN`, `isFinite`, `isInteger` and
`isSafeInteger` with no call at all (`OpNumberIs`). RegExp's built-ins'
calls jump to routines of their own rather than to `LeafFast`, which make
them natively ([Regular expressions](#regular-expressions)), and join's to
the string routines' (`RoutineArrayJoin`). `Object.create` of one argument
native code makes of a pool the call's site has (`ssa.CreatePoolFeedback`,
mir's `createMake`), as V8's code allocates the object
`CreateObjectWithoutProperties` would: of an object that is the pool's
prototype, the pool's next object, taken as a construction's receiver is
(`poolTake`), the leaf's call
made for any other -- which fills the pool, of another prototype the pool
that prototype's and empty, of the pool's, run out, filled with objects made
as the leaf makes them, but for the first such call, whose object teaches
the prototype's objects their room (the VM's `jitCreateFill`); a site given
other prototypes `maxCacheFills` times in a row, none of them filled for,
gives its pool up and calls the leaf alone (`jitCreateForm`). A method call
of the realm's `Function.prototype.call` of a leaf, `G.call(recv, ...args)`,
is G's call of recv, as V8 reduces `Function.prototype.call`:
`hasOwnProperty.call(o, k)` is the leaf's.

**Calls of Go through the routine.** Every other call of Go whose site saves
its live registers goes through the VM's routine for calls of Go
(`abi.Encoding`'s `GoFast`), which calls the VM's dispatch of them directly,
Math's functions Go computes (`ssa.OpMathCall`) among them, saving what
lives across them rather than every register. What only a call's refusal
reads after it, its state's, is restored on the refusal's way alone (mir's
cold saves).

**Calls of Go that run script.** A call of Go that may run script reloads
what script may change, whatever made it a call: the captured bindings, the
locals a closure assigns and the typed heaps the code reads
(`reloadAfterCall`), on the path that goes on after it -- a call of a
function, an accessor's, and as much a call the builder makes of what has
no native form: `parseInt` of what is no number, whose conversion runs a
`toString` or a `valueOf` (`parseIntCall`), a loose equality Go compares
whole, whose `ToPrimitive` runs `valueOf`, `toString` or
`Symbol.toPrimitive` (`wholeEqual`). A routine that runs no script reloads
nothing: Math's, and the read of a code unit native code does not read
in place (`ssa.GoCharCode`), which flattens a rope or makes a string's
units and calls nothing of the program's.

### BigInts

As V8's code makes its BigInt64 values, an operator of BigInts the
interpreter saw held in their values (`abi.Encoding`'s `ShortBigTag`) -- or
one with an operand native code has unboxed already, a BigInt typed array's
element, whatever the site met -- is made on them unboxed (`ssa/bigint.go`),
in the root or in a callee inlined, whose own feedback the builder asks: as
Int64s, or, where the site met BigInts past the int64 range from 0 to 2^64-1
-- a 64-bit hash's or generator's -- as Uint64s. The arithmetic exits where
a result leaves its type's range, for a division by zero and for the most
negative int64 over -1; the bitwise operators exit nowhere; a shift is by a
constant. A step, `x++` or `o.k--`, is the operator with `1n`, and a
postfix's old value the BigInt itself (`bigStep`, `bigUnary`). `BigInt(x)`
of a number is made natively, and `BigInt.asUintN(n, e)` and `asIntN`'s, of
a width the call passes as a constant up to 64, check the function they call
and cut `e`'s low bits; where `e` is an operator that only such operators
and the call take, it is made on its operands' low 64 bits alone, as V8
truncates them to machine words, its guards and the call's exiting to the
state before the first of them, which nothing since has changed. Register
code's operator writes a register no closure captures, which what takes it
reads last (the program's `Live`); its call's width is the constant the
window's register is given on the way to it. A loop's BigInts stay in
unboxed phis, and a box only frame states name is made nowhere but at an
exit, which makes the value of the unboxed BigInt (`abi.ExitLoc`'s `IsBig`),
as V8's deoptimizer materializes one.

The rest -- BigInts on the heap -- Go makes from native code
(`ssa.GoArith`), in the root or in a callee inlined -- a pure body's
operator of an operand native code unboxed among them, once its speculation
has failed -- giving back what the interpreter would of the root's operands'
blocks (`ssa.CallSite`'s `Release`). A step's site asks what its operand is
(`bigElse`): of a BigInt the step is Go's too, as `x + 1n` (`bigStepGo`),
and of anything else a number's, as at any generic site. A sum, a
difference, a product, a quotient or a remainder is made first by the VM's
leaf (`abi.Encoding`'s `BigFast`, `jitBigLeaf`), in fewer steps than Go's
call: native code reaches it as it reaches `callGo`, through a routine the
Go runtime sees as `callGo`, a function its caller called; it decodes the
call itself, makes the result in a block given back, the value before's, or
a new one -- as V8's code allocates a BigInt inline -- gives back as the
call would, and leaves what would throw to the call. Operands of a word or
two each it adds, subtracts and multiplies in registers, their result a
value's or a new block of just its words (`jitLeafPair`): such are the sums
of a loop whose operands are values and whose sum has left the int64 range,
where unboxed code has exited for good. Every such operator is the leaf's to
try, whether the code gives blocks back or not, until a site of it gives up
(`BigOff`).

Register code's operator writes its register itself, so a result stored
over a value the register holds alone gives that value's block back
(`ReleaseOld`, `bigOwner`), and an operand is fresh where an operator wrote
it earlier in the block, nothing read it since and nothing reads it after
but the operator itself, whose result replaces it (`regBigFresh`, the
program's `Live`) -- not a register of those that hold their values alone,
whose old values only their own stores give back. Those that do
(`BigIntSole`, `regSoleRegisters`) are the bindings -- the registers past
the parameters and before the temporaries (`RegCode`'s `Inits`) -- that no
closure captures, read only as operators' operands, appends, tests and
branches: a move, a call's window, a return, a global's store, a property's
read or a postfix update of one has it hold its value no more, and an
instruction the analysis does not know has the function none. The
temporaries are fresh: `t = t * x` of a temporary gives the old one's block
back as the product is made.

The interpreter reads the register's old value there too, so a frame Go goes
on with in the interpreter must not show it one the register does not hold.
Where such a register is dead no frame state names it, and its slot holds
whatever the stack held: Go writes undefined to it, in the frame of the
code's own level (`jitRegOwnedDead`) and in each inlined callee's frame it
makes (`jitRegInlineOwnedDead`, which asks the callee's lowering what is live
once a register holds a BigInt's tag).

### Short decimal operands

When arithmetic converts a tagged operand to a number, both backends read
flat ASCII strings of up to fifteen bytes directly. The string may contain
an initial plus or minus sign and one decimal point followed by digits.
A minus sign also negates a zero result. Its integer significand and its
power-of-ten divisor are exactly representable as doubles, so one division
gives the rounded result. Exponents and longer strings use the
general conversion.

### Typed arrays and elements

An element read or write of a number whose site has met typed arrays of one
element type is compiled for that type, as V8's keyed loads and stores follow
their feedback's elements kind: the receiver's class checked to be a typed
array's, the key below its view's length, the type's byte compared with the one
expected, and the element loaded or stored at its width -- inline, an Array's
element out of line (`ssa.TypedKindOf`). As V8's JSTypedArray holds its data
pointer and its length, a typed array holds, behind its header, where its first
element is and how many it has (`heap.View`, `abi.Encoding`'s `TypedElems` and
`TypedLength`), a copy of its buffer's that holds while its epoch is the
runtime's (`abi.Context`'s `TypedEpoch`): a detach, a resize, a growth --
whatever moves a buffer's bytes or changes their length -- advances that, and
code that finds a view's copy of an epoch before has Go make it anew
(`ssa.GoTypedView`), then reads it again. A view detached, or out of its
buffer, has none, so that every key fails the bounds check and Go decides. The
byte after the type's is set for an immutable buffer's view, which native code
reads with it for a store, so that no type matches; the one after that where
the copy's length is no length to give -- a view detached or out of its buffer,
whose methods throw, tracking a growable shared buffer's length, which another
agent may grow under it, or whose `length` is not read by a realm's own getter
of `%TypedArray%.prototype` (`plainLength`) -- which native code then leaves to
Go. That getter's place on the chain is kept with the chain's validity cell,
whose end advances the epoch too. The epoch, the length, the first element's
address: three loads from the object, none of which waits for another.

A double is stored as its register holds it, as V8 stores it, so that a
NaN's bytes in the buffer may not be the interpreter's: KI-102 in
docs/known-issues.md.

A site that has met Arrays alone -- the element lattice's word for a read, a
write whose byte has no typed array's type once its function has run to its
end, and nothing learned since (`ElementFeedback`, `KeyedWriteFeedback`) --
is guarded as an Array's (`OpArrayOf`, the builder's `elementsOf`), as V8's
map check is of the one map. That guard is found again by the accesses after
it and before a loop by the loop's, and an element's read or write whose
receiver the facts know to be an Array tests no class (`Value`'s `Known`,
`arrayKnown`), where each had told an Array from a typed array again. A
typed array met there deoptimizes a read once, the site read as either from
then on, its element type learned with it (`jitRegTypedReadSeen`); a write
leaves to Go once, which learns the type (`TestJITArrayElements`).

A site that has met two to four types native code makes has a case for each of
those, out of line (`ssa.TypedKindsOf`); past them, and at a site that has met
none or more, or one compiled for a single type that meets another, the
element is read or written by one of two routines of the process
(`abi.Encoding`'s `TypedRead` and `TypedWrite`), which have a case for each of
the nine types. They are linked in the binary, the last of the baseline tier's
routines (baseline's `layElemRoutines`): a site lays the jump there and the
look at what came of it, seven or eight instructions, where it had laid the
nine cases itself. A routine takes the index, the typed array's address and
the double in fixed scratch registers, writes no other register, and goes back
by the context's `GoSite`, which holds since it calls nothing, jumps nowhere
else and stores no reference (`TestElemRoutinesKeepTheirWayBack` reads that
from the binary's code, both architectures'). What it does not make -- a
Float16Array's element or a BigInt, a view that may not be written, a number
CVTTSD2SI does not truncate -- it leaves to Go (`ssa.GoTypedRead`,
`GoElemWrite`, `GoElemStore`). A site that has met Float16Arrays asks for
theirs before it goes to the routine (`ssa.TypedHalf`). Where a read takes an
Array's element inline, its typed array's cases out of line, and Go's read
after them, each leave the double in the read's own register and jump to where
the inline read goes on, with no block of their own between (a spilled read's
is stored from the scratch register first). The interpreter keeps nothing of a
site's types, so native code learns them, as V8's baseline code fills a
feedback vector: each site has a cell, its function's lowering's (the VM's
`typedCells`), with a bit for each type it met. A routine entered by the first
of its two entries looks there, and leaves to Go an element of a type that has
no bit; Go makes the element, sets the bit (the VM's `jitTypedLearn`) and
marks the code to be compiled again, as for what an exit taught it. A site
that has met more types than it would have cases of enters by the second,
which looks at none, a further type changing nothing of its code
(`ssa.TypedMany`). `TestJITTypedRoutines`. A site that has learned nothing, of
what a global read found holding a typed array (`ssa.GlobalSite`'s
`TypedKind`), or the read of a captured binding holding one as the code is
compiled (`ssa.UpvalueTypedFeedback`), is compiled for that array's type from
the first -- Emscripten's heaps, globals or an asm.js module's bindings its
functions capture, read at every branch, would otherwise teach a compile each.
A store of any value native code does not make Go makes from native code where
it runs nothing (`ssa.GoElemStore`), a BigInt's low 64 bits in a
BigInt64Array's or a BigUint64Array's element among them (the VM's
`jitStoreBigElem`). That call is handed the site's cell too, and sets the bit
of the BigInt type it stored in (the VM's `jitBigStoreSeen`), marking the code
to be compiled again: a site that has met BigInt64Arrays alone, or
BigUint64Arrays alone, stores a BigInt's low 64 bits natively, as V8's keyed
store stores a machine word (`ssa.OpBigElemWrite` of `OpBigLow`, which a
BigInt the code made unboxed folds to its word); any other array or value
leaves for Go, whose exit sets the other type's bit in the cell
(`jitTypedWriteSeen`) for the code compiled again to tell them apart.

A write's cell also says whether a number the site stored has gone over an
element that was none -- an object, a string, a boolean, undefined
(`abi.TypedCellOver`). A number's store (`ssa.OpElemWrite`) writes over a
number alone, and leaves such an element to Go
(`ssa.GoElemWrite`), which sets the bit as it stores (the VM's
`jitOverSeen`) and marks the code to be compiled again: the site's numbers
are then stored as any value is (`ssa.StoreOver`), over any element. The bit
is set once and never taken
back, so a site that meets both stays with the store that serves both.
`TestJITNumberOverOtherElementNatively`.

For a numeric store back into the slot just read, both backends
use the read's index, length and number checks. The array and key
must be the same SSA values at both accesses. `readBeforeWrite`
looks back at most 32 values in the block, through arithmetic,
conversions and their guards alone. Even then the write reloads
the backing store and checks for shared elements.

### Array loops

A call of `Array.prototype`'s `forEach`, `reduce`, `map`, `filter`, `some`,
`every`, `find` or `findIndex`, or a typed array's method of those names, is
made a loop of the code's own, as V8's JSCallReducer reduces it
(`ssa.ForEachSite`): the array checked and its length read once, then each
element given to the callback, called natively. `map`'s and `filter`'s
arrays Go makes (`ssa.GoNewArray`, where the array's species is `Array`),
and the code appends to them. A numeric store keeps the append
(`ssa.StoreFresh`) when unboxed: the loop defines the element regardless of
a setter on the prototype, where an ordinary numeric store would have to
leave the loop. A typed array's `map`'s is a typed array of
its type and length, where its species is its type's own constructor, which
the code stores each result in as a number, and its `filter`'s an `Array`
the code appends the elements it keeps to, of which Go makes the typed array
after the loop, as the method makes it then. A BigInt64Array's or a
BigUint64Array's element is its type's word (`ssa.OpBigElemRead`), boxed
where a use needs a value, and its `map`'s result's low 64 bits are stored
as one (`ssa.OpBigElemWrite`); its `sort` is Go's. A hole, or anything the
loop's checks find, leaves, and Go goes on with the loop from that index
(`abi.Context`'s `Loop`), then native code after the call.

The callback is inlined in the loop where any callee may be, under the
inliner's rules and bounds (`ssa.ForEachSite`'s `Inline`), as V8 inlines it:
the one closure the loop has been given, which the loop checks it is given,
or a closure the caller makes just before the call (`ssa.MadeCallback`),
which, given to nothing else, the code never makes, as V8's escape analysis
removes it: what it captures the inlined code reads and assigns as the
caller's own slots, in place, and a frame state names its template where the
closure would be, which Go makes the closure from at an exit, as V8's
deoptimizer materializes an object -- register code's, `closure_w` writing
the call's first argument just before it (`jitRegFeedback`'s
`madeCallback`). A callback whose code reads its own function object -- a
named function expression's name, its `arguments`' callee
(`MadeCallback`'s `Seen`, which is the bytecode's `FrameCallee`) -- is
inlined as well, and made where the code makes it, once a call of the
method: its name, its frames and an exit all have that one object. The
template is no value of the program's, so nothing but a frame state may read
it: a build whose SSA has any other use of one (`callbackSeen`) is thrown
away and the function built again with every loop's callback made, as every
compile of it after is told to (`Func`'s `CallbackSeen`). An exit
inside the callback has Go make
its frame past the loop's, finish it and go on with the loop after its
index; one that leaves too often has the callback called natively again.
Where every closure the code makes is such a callback, a native call's frame
gives its cells back to their pool as it returns (`ssa.Func`'s `CellsBack`),
and a scope's end gives it none fresh: nothing else can hold them, as V8's
escape analysis leaves a context only such closures read unmade. Code that
makes other closures gives them back too where the invocation made none of
them (`ssa.Func`'s `CellsKept`), decided as it returns by its context's
`CellsKept`: cleared where native code takes the cells from their pool
(mir's `cellsTake`), set by a closure native code makes of them
(`closureTake`) and by every path of Go's that has them (`jitCellsHeld`) --
the cells Go made, a closure or a scope's end Go makes on the frame, any
operation on the frame, the frame made of the code's level with its cells
opened on its window. Code that suspends, a generator's or an async
function's, gives none back; a function with a direct eval is no native
callee. EarleyBoyer's `deriv_trees` takes ten cells at every entry and
makes its closure on one path: the JIT had allocated a quarter more objects
than the interpreter on Earley, 2% more since.

Register code's loop is a `call_method_w` its code's calls of Go have made
of such a built-in on an array of the realm's (`jitRegForEachSeen`), the
code compiled again for it (`jitRegFeedback`'s `ForEach`): its operands
the call's window's registers (`callSlots`), its result the call's
register, its slots past the window and the scratch slots, where the
frame's homes and loops' slots are. Its callback is called natively
through its link, its window made from the loop's operands
(`ssa.CallSite`'s `Window`), or, the one closure the loop has been given,
inlined in the loop, its frame its window (`callbackInline`) -- one that
reads its arguments by index and counts them alone, no object made
(`jitRegReadsArguments`), reads the loop's call's operands (`ssa.InlineSite`'s
`ReadsArguments`), and the frame Go makes of it at an exit inside it is
given them where its description says (`abi.ExitInline`'s `Args`,
`jitInlineArgsAt`): turned
away, a map's callback reading `arguments[1]` was a native call at every
element, its frame's entry ten times its body; one made
anew at each call is called by its code. A loop that leaves -- a check of
its own, its poll, a callback with no code to call or that left native
code -- Go goes on with on the register frame from its index
(`jitRegLoopLeft`, `jitLoopFinishAt`), the callback's answer first where
its call was made, and native code after the call.

A `sort` of a typed array of a number type, or of an `Array` of numbers,
by a comparator native code may call again at will -- one whose code reads
only its parameters and constants that are numbers, computes, compares,
branches forward and returns (`jitRegSortComparator`) -- is a merge sort
of the code's own, the comparator inlined, over a copy Go makes and writes
back after the last comparison (`ssa`'s `sortCall`). Any exit inside it has
Go sort the array again from the first, which nothing the comparator did
can show; a comparator that cannot be inlined leaves the call to Go.

### Allocation and escape analysis

**Allocation.** Object, array and regular expression literals, closures and
their captured cells (see Closures), and the receivers of constructions, are
taken from pools of objects the VM makes ahead (`abi.ObjectPool`), as V8's
code allocates inline; Go refills a pool that runs out. `new Array(n)`'s
pools hold arrays by size class (`abi.ObjectPool`'s `Room`, the VM's
`jitArrayRoom`): up to `abi.PoolSmallRoom` (16) elements, the sizes an
array's own allocation has room for, its array taken for any n up to the
room; past it a power of two, the elements a slice of their own, its array
taken for an n of more than half the room. An n the pool's room does not
fit -- longer, or at most half a room past 16 -- has Go fill the pool again
with arrays of n's class (`Want`, 1 plus n), and the construction is made
again: a pool's arrays have at most twice the room their lengths need. A
filling past 16 makes as many arrays as 64 KiB of elements holds, at least
one, and a pool whose class changes is filled with one array, more as it
runs out, so that a site whose lengths change class at every call is given
an array a call, not a filling. Up to `abi.PoolRoomLimit` (65,536)
elements, the longest the Array constructor makes with its holes in dense
storage, every `new Array(n)` is taken from a pool; a longer n, whose array
is its length alone, is Go's construction, called from native code.

**Escape analysis.** As V8's TurboFan does, an object a pool would give the
code -- an object literal's, the receiver of a construction the code inlines
-- that nothing but the code sees is not made (`ssa/escape.go`), where the
feedback says how Go makes it at an exit (`ssa.VirtualFeedback`): its
properties are the values stored to them, held in SSA values, registers and
spill slots, and a read of one is that value, unboxed where a number is
read. What it does not make keeps the checks its making and its operations
made of the heap: the constructor's prototype (`ssa.OpProtoIs`, which
deoptimizes once it is replaced; that the function's table has its
`prototype` where it had it is told by the number of its layout,
`CallSite.ProtoShape`, and by the key in that slot where the layout is
another), an addition's prototypes intercepting
nothing (`OpChainCheck`), a method's holders on the object's prototypes
(`OpHolderCell`). An object escapes, and is made, where anything else may
see it and the code cannot make it there: a phi merging it with anything but
objects not made, and any operation whose shape escape analysis cannot
follow -- its stores change its shape along the transitions its sites'
caches know, the same on every path to a merge, where phis merge its
properties.

An array of a length the compile knows is a candidate too, as TurboFan's
escape analysis takes one: a literal (`[]`, `[a, b]`, a shared constant
one, `RNewArrayK`, whose elements the build records on the function,
`SharedElems`), `new Array()`, `new Array(n)` for a constant n up to
`maxVirtualArrayLen` (16) -- an integer from 0, its elements holes --
and `new Array(a, b, ...)` of up to 16 elements. Its elements are values
the code holds, as an object's properties are: a read or a store at a
constant index within its length is that value, its length a constant;
a read at any index of an array of one or two elements compares the
index with each (`splitDynElem`), and exits where it is neither. A
hole read is undefined, and a store over a hole is a store, only where
the realm's no-elements protector holds when compiling, which the code
then depends on (`Func.NoElements`): no prototype of the array has an
element to find in its place. Anything else escapes the array: a read
past its length or at an index not known, a store past its length, its
length written, a property added, a call it is passed to, a `push` or a
`pop` (as DeltaBlue's `elms`, made, as in V8). At an exit, Go makes it
an Array of the realm's prototype with its elements, holes and the
objects not made among them included (`abi.VirtualArrayWord`).

Beyond TurboFan's, as Graal's partial escape analysis has it, a phi merging
objects not made of one shape at the merge, none of them used past it, is an
object not made of its own, at a loop's header too, its properties phis: an
accumulator a loop replaces each turn (`sum = sum.add(v)`) is its properties
alone. Another phi's use of one is at the end of the predecessor it comes
from (`liveAt`): a register loop's end, which the copy of its test before
the loop reaches too, merges the object the loop began with from that way
alone, which no turn of the loop is on. A register loop's header is its
body's first block, where an object the turn makes is taken anew past the
header's phis: one taken in the merge's own block is used past it only by
another phi there (`liveAt`), every other path making it again first. And a
construction's receiver register, `new_w`'s R[A+1], is the construction's
to write, read by nothing, as a plain call's is (`RegAccess`, `liveRegs`):
were it live, it had carried the last turn's object round the loop to the
function's entry, which loads it, and no such object could be left unmade.
A use that needs an object made -- a call's operand, a store into an
object that is made, a return -- has the code make it there, from its pool,
its properties defined along the additions that made its state, and it is
that object past there. An object made on every path anyway is made where it
is taken: left unmade it would save nothing, and its compile pays for each.
It is decided before the walk of the function (`pruneMade`), so that such an
object costs what one that escapes does. A phi merging it with the slot an
entry loads, at an entry there only for Go to go on at after an instruction
it ran (`ssa.Entry`'s `Resume`), is the object: the entry is dropped
(`syncEntries` keeps it dropped only for an object left unmade in the end).
The code for on-stack replacement keeps its entry at the loop's header and
makes the objects it would have been dropped for (`ssa.Func`'s
`FrameAt`).

Where the code exits, as V8's deoptimization data names a materialized
object, the frame state names it by a word no value has (`abi.VirtualBase`),
with the first slot of its home past the frame's slots, where the state
holds its shape and its properties' values (`ssa.FrameState`'s `Virtual`):
Go makes the object of them, one for each home, which every slot naming it
is given, the words of others among its properties made too, as V8's
deoptimizer materializes them (on a register frame, `jitRegMaterialize`).
The frame takes the homes, which lie past its inlined callees' frames, as
it takes its loops' slots (`ssa.Func`'s `HomesEnd`), the windows of the
functions it calls starting past them, and the VM keeps the
room for them wherever the code is entered (the VM's `regRoom`), so that
the code checks none where it does not make the object. The homes fit the
slots an exit's records name (`abi.MaxRecords`) or some objects escape:
those of the most properties, the first of equals first, as many as the
rest need, all in one round (`homes`), where one a round had a function of
276 arrays alive at once walked some 260 times, 19 s of one compile.

**Closures the code only calls.** A closure the code makes that nothing uses
but the code's own calls of it -- `const sq = (x) => x * x + n` called in a
loop, a function expression made and called in a loop's turn -- is a call
whose target the code knows, as V8's graph knows it once the closure is a
constant of it: the function is built twice (`ssa/called.go`), the first
build's SSA saying which closures they are -- its values used only as a
call's callee, the call's check of it, a frame state and phis merging it
with itself or with the slot an entry loads of the local it is kept in, out
of every loop, and no scope's end closing what it captured before a call --
and the second inlining their calls with no check of the callee and leaving
the closures unmade, as a callback the caller makes is (`MadeCallback`):
what they capture is read and assigned as the caller's slots, a frame state
names the template, Go makes the closure at an exit, and an exit inside the
inlined call has Go make its frame calling that closure. A closure that
script may find in the frame of a function it is given to is made, though the
frame's code only calls it: while a call made from an inlined frame runs, Go
has the frames of the call's state (`jitRegCallFrames`), the receiver of each
a call site's `getThis` and, under `WithNodeQuirks`, a sloppy function's
parameters its `arguments` (`InlineState`'s `Shown`), and could make there
only another closure than the one the code goes on with (`shownValues`), as
an object escape analysis would leave unmade is made for such a call
(`inlineCallState`). Both ask it of the calls `FrameDescribed` names; a
`quickjs_verify` build panics where another's state describes inlined
frames. The entry after the
closure, there for Go to go on after making it, is dropped. Where it makes
no other closure, its cells go back to their pool too (`CellsBack`).

Register code's are answered by `closure_w`'s register pc
(`jitRegFeedback`'s `CalledClosure`): the template of the maker's constant
the instruction names, what it captures by the register code's `Caps` -- a
register of the maker's, or one of its own captured bindings -- and its
function lowered for an inlined frame (`madeInline`), called plainly, its
window the call's. A closure whose call is refused there -- one that calls
a function from its frame, which a frame of a closure not made may not
(the builder's `noCalls`), a comparison of objects its routine makes among
them -- is made, and its call inlined by what the call's feedback says of
it, as any other's. One that keeps its arguments only to read them by index
and count them (`jitRegReadsArguments`) reads the call's (`InlineSite`'s
`ReadsArguments`), as an inlined call's callee does; any other that keeps
them is made and called. An exit inside the inlined closure that teaches
nothing counts against inlining it at its call, as at an inlined call's
(`jitInlineLeft`): past `jitInlineExits` the call's shape is no longer given
(`CallShape`'s `notInline`), and the closure is made and called natively --
one whose reads past the call's count are Go's had left native code at every
call. An arrow that reads its this reads the maker's register 1, as
`closure_w` gives it the frame's (`InlineSite`'s `LexThis`), but in a
derived constructor, whose this may not be bound yet. A scope's end that
closes a register it captures (`close_regs`, lowered to `ir.CloseUpvalues`
of its registers) has the build inline no call of the closure past it. A
call is found to call the closure by its window's register 0 in the call's
state (`calledClosures`). That register is a copy of the closure's (`move
r5, r4; call_w r5 = r5(1)`), which an entry after an operation Go ran before
the call -- a call before it whose inlined callee left to Go -- loads: such
a load is the closure too where every state of that operation names one of
its values in the register, which the operation does not write, Go having
made the frame of one of them, the closure of its template (`resumeCopies`),
as an entry's load of the closure's own register is. One of a callee given
it by its window's function, copied just before from a parameter's register
(`givenCall`), so that a register callee calling what it is given is
inlined with the closure in it (`InlineCallsGiven`). At an exit, Go makes
each unmade closure on the maker's frame as `closure_w` would, its captured
registers' cells open on the frame by then, and gives it to every register
and inlined window naming its template (`jitRegMadeIn`); an inlined level
named by a template is the closure its caller's call's window holds -- or
the loop's callback slot, for a callback inlined in a loop (`jitRegInlined`).
The level's frame has its function object from there too (`jitInlineCallee`),
not from its own window's register 0, which the code writes only where the
callee reads it; where no function of the level's closure is found, the frame
has none.

A closure not made still makes its call in tail position natively deep in
the stack, with its frame left out (`leftOutAlone`): the state of a call
describes for Go the frames the call is made under, and that frame is then
none of them. A call made deep from a function inlined in the closure is
not, the closure's own frame staying: once a run has made it there
(`InlineSite`'s `TailDeep`), the closure is made.

### Closures and cells

A closure holds its function, captured bindings, shared template
(`closureCode`) and realm. The template owns the module environment,
its maker's, bound as the template is made; every closure made from
it uses that same environment. A template has its names, constants and
caches only once its function has run in the runtime (`regExtend`), as it
has its register code: a function another makes and no call has run, which
a compile may inline (`madeInline`), has none. Native calls and generator entries read
the environment through the template and the realm from the closure
when checking their target.

A loop whose entry and back edge test the same own property for
null or undefined can carry the tested word in a tagged phi. The
first read in the header must name the same receiver, shape and
slot that each edge just read or wrote. The poll on a continuing
back edge runs no script. The phi takes its shadow and any keeps
from the ordinary passes (`carryLoopValues`). Where the test itself
reads the slot at a join and both incoming blocks end by writing
that slot on the same receiver and shape, a second phi supplies the
test directly from the two stored words. Both stores remain.

A loose null test of a load or phi that continues a loop on the
non-null arm checks the object tag first. Objects still test the
`[[IsHTMLDDA]]` flag. The comparisons with null and undefined
are on the primitive path, out of line on both architectures.
When both the entry and the back edge make that test of the
word they give a phi, and the loop first guards that word as
an object, the tests do the guard's work. A primitive other
than null or undefined leaves at its test's frame state, before
the edge moves. A keep can change the word's source without
changing which word the guard sees.

A loop can carry a captured number in a double phi. Its first numeric
read must be on the straight-line path from its header, and both
incoming edges must have stored a boxed double into the same binding.
The proof stops at calls, writes to other bindings that could alias it,
and paths with another entry. The stores still update the cell at their
original instructions, including before a poll or guard can exit.

Code whose locals an inner closure captures keeps them in cells of its own
(`ir.Program`'s `Cells`), as V8 allocates a function's context: the
context's `Cells`, each an upvalue holding its value, which native code
reads and assigns through it, and frame states leave out. On a register
frame the k-th captured register's cell is the k-th cell: on the run's own
frame the cells are open on the window's registers, the upvalues its
closures share, which the frame closes as it ends; a native callee's are
closed cells holding the registers' values, which Go opens on its window
where it makes the callee's frame (`jitRegReopenCells`). A native callee's
entry takes its cells natively, a block from the function's pool
(`CellsPool`, mir's `cellsTake`): the block's pointers and its cells in one
allocation (`jitNewCells`), of up to sixteen cells (`jitCellsMax`) --
EarleyBoyer's `deriv_trees` captures ten, which had been Go's at every
entry, 12% of Earley's calls of Go on a native frame; a function capturing
more has Go make them on the frame. A closure is made
of them as the interpreter's `regClosure` makes one, and a scope's end
(`close_regs`, `ir.CloseUpvalues` with `Key` its first register and
`Extra` their count) gives its registers fresh cells holding what the old
ones held (`ssa.GoClose`, its `CallSite`'s `Closes` the count): natively
from the function's pool of cells (mir's `cellsClose`), the old cells
closed, on the run's own frame and a
native callee's alike. A pool of closures or of cells that has run out,
at a closure, an entry or a scope's end, is filled again by a call of Go
that finds no frame (`ssa.GoRefill`, mir's `poolRefill`), as V8's code
calls its runtime when its space runs out, and the take is made again
from its start, every check again;
each refill had been an operation on the frame that made the object too,
finding the native callee's level -- 58,000 in three runs of AWFY. Only
where Go cannot fill it, and for what native code does not make, does Go
make them on the frame (`jitRegCellsClosure`), which closes a scope's
registers alone.

An arrow made from its pool takes its maker's register 1 as its this
(`LexThisReg`), an arrow's maker too. A maker that shares a derived
constructor's this binding (`funcExtra`'s `lexThisRef`) runs natively only
once the binding is bound (`jitRegThisBound`), its register 1 made the
value bound: bound, the binding is fixed -- a second `super()` throws --
so capturing its value is exact. Such an arrow's own `this_bound` and
`check_this_init` read its register 1, checked bound, Go throwing the
`ReferenceError` where it is not: wherever its code runs, register 1 is
the value bound -- Go enters it so, and a native call of it, which no
site's cache holds and the call learns from the function it called
(`jitRegSharedArrow`), gives it the value once the binding is bound
(`mir`'s `arrowBound`) -- as V8's code checks the hole of the this its
context holds.

A call of a closure that captures bindings checks the register code the
callee's template holds, its environment and its realm, not the object
(`ssa.CallSite`'s `ByCode`), and gives the callee the closure it finds, as V8
checks a call's code: a callback made anew at each call of its maker is a new
object, the same function. A function has one register code for the process,
from its first call on (`jitCodeWord`); a template holds it once a closure of
its own has been called in the runtime, or its code asked for, none before
(`closureCode`'s `reg`). So the one compare says both that the callee runs
the function and that native code may enter it: a closure of another run of
the same program, which has a template of its own, no function of which has
been called, is not taken. That call is Go's, once a template, and says
nothing of the caller's code (`jitCodeWanting`): an exit there is a pause, as
a poll's is (`jitState`'s `codePaused`) -- no stretch it is judged by, no
exit counted against inlining the callee, no deoptimization -- and a call of
Go there is not counted against the code; Go makes the call, which gives the
template its code, and the frame goes on natively. Such code may have been
built with no entry past the call, one of functions it knows alone: it is
compiled again with one, once (`jitRegResumeSeen`). Of an arrow that reads its maker's new.target the check is of
what it captured too (`MakersNewTarget`): native code gives one made in a call
undefined, and one made in a construction, the same function, is Go's to call.
Of a call of several functions the closure is loaded once: each function
checked so after the first is a compare of the template's register code with
its own, not the object's class, data and closure read again (`mir`'s `byCode`).
A call is learned by its function's object until it meets a
second closure of the function, of the same template's environment and
realm (`jitRegSameTemplate`): a callback made anew at each call of its maker,
a function its caller makes at each of its runs, a kept program's functions
made again at each run. From then on it is
learned and checked by its code, as V8's call feedback goes from the
closure to its feedback cell, and so is every other call of the caller
that meets the function; or from the first closure, where the caller makes
it itself and more than one of it has been made (`jitMadeAnew`: a template
counts its closures up to two, `closureMade`, as V8's feedback cell says
whether its function has one closure or many). It is one rule, whoever
makes the closure and wherever it is met (`jitLearnsByCode`): in the interpreter, whose handlers'
misses the call's feedback notes, at a call of Go, at an exit or a
deoptimization at the call. (A closure the code itself makes and only calls
needs no check at all: "Closures the code only calls", above.) The
environment is the template's, which holds no captured binding: two
closures over different scopes are one function here, each call reading the
bindings of the one it calls. The interpreter's call handler hits by the
code too and notes nothing of a second closure it calls so: a first compile
may know a function made elsewhere by one closure, leaves native code there
once and learns it for all the caller's calls together. Learned by
its object at each closure met, a function a caller makes at each run had
been a target more a run until the call held its four, all dead: a function
of 40 such calls was compiled 7 to 12 times.

A construction goes the same way, where V8's own construction feedback has no
feedback cell to go to and turns megamorphic at a site's second constructor:
ours holds up to `jitCallTargets` constructors of different codes, each by its
object, whose objects are from a pool of the constructor's own; from the second
constructor of one code on -- a class or a function made anew -- it knows that
code's by the code ("A construction by code" below), whether the interpreter
meets it, which notes it on the site's feedback for the next compile
(`regNewMet`, `jitFeedNewMet`, `jitRegNewsMet`), or native code does
(`jitRegNewOfCode`). A second class of one code with no constructor of its own,
whose parent is another at each, makes the site Go's (`jitRegGenericNew`). A
function of 40 sites that each derive a class and construct with it had learned
one constructor a site, dead by the next run, and was compiled 49 times.

Code checked by its callee's code keeps nothing of the closure
it was learned from but its function, whose register code it compares callees'
with ("What code holds") -- neither the object nor the closure is read, and the keep
holds neither -- so that code compiled in one run of a kept program does
not keep that run's state, which its functions' captured bindings hold, for
as long as the code lives; the learning holds its targets weakly
(`jitInline`, `jitTarget`), as V8's feedback does, and lets go of one that
died -- but for what the JIT learns must not depend on when the collector
runs: a call keeps, for each function it met, a closure of the template
that captures nothing (`jitInline`'s `tmpl`), which a call learned by its
code is compiled from whichever closure of it is alive, and a target of a
call its code can name that died stays learned by its code (`retirable`):
to a compile that finds it dead before a prune does, too. Every question
reads an entry once, through `jitInline`'s `target`, whose answer is either
the closure and its object or the code, never a part of each.
Let go, the closure a call met next was learned by its object wherever the
collector had run in between, and AWFY's DeltaBlue ran twice as slow in a
third of its runs. What died, and a call's learning by its object that one
by its code has taken the place of, is let go of where the learning is
read for a compile or added to (`jitEntry`'s `pruneTargets`), once the
collector has run or a list has changed since the last look
(`jitPruneMark`) -- a cycle at a time, as V8's collector clears the weak
feedback it finds dead; ours is a function's lists, each of a site's up to
`jitCallTargets` an entry, which nothing walks but a prune, where V8's
slots are the sites'. A prune walks each list once (a map of the first
learning by its code of each site and code); asked at each call of a
loop's built-in that stays Go's, it had walked the list from each entry, at
the 539 learned sites of Web Tooling's prettier's printer a third of its
steady runs. `RegNativeStats`' `LearnedPrunes`, and `-jitreport`'s
"prunes of learned calls", count the prunes and their entries. A closure is inlined where its call checks its object, which fixes
its closure and so the cells of its captured bindings: an inlined frame
reads and assigns them there (`ssa.InlineSite`'s `Upvalues`), as V8's
inlined code reads a context it knows, and an assignment has the caller read
its own captured bindings again, which may be the same cells. A callee
learned by its code is inlined behind a check of its code
(`ssa.OpSameCode`, `mir`'s `byCode` check as a guard; among a call's several, `ssa.OpCodeIs`),
where its body reads nothing of its closure but its captured bindings
(`jitByCodeInlinable`): the inlined frame reads and assigns them in the
cells of the function the call calls, its frame's register 0, found again
at each read (`ssa.OpUpvalueCell`'s Aux 3: three loads more than from the
known cells), as V8's TurboFan inlines a target its feedback cell names,
taking the context from the call's target. The frame's states hold its
register 0 whether its code reads it or not, and the exits and the calls
of Go it makes name the level by a closure of the template that captures
nothing (`jitTemplateClosure`): Go makes the level's frame of the function
its caller's call called, at an exit the one in the call's window
(`jitRegInlined`), during a call the one in its register 0
(`jitRegCallFrames`).

### Control flow

**Exceptions.** The compiler emits structured code, so the handlers in force
at each instruction are known when lowering (`ir.Program`'s `Handlers`), and
native code registers none: wherever Go takes the frame at an exit it gives
it those handlers. A throw from what Go does there -- a call, an operation,
a throw statement -- is unwound to its handler as the interpreter unwinds it
(on a register frame, `regCatch`), and native code goes on at the handler,
an entry of its own, as V8's code goes on at a handler. A throw from a call
of Go the code's own frame makes -- a call Go makes, a super() that finds
this bound, a property read or write, an instruction run whole, the frame's
or a native callee's -- never leaves native code where the handler in force
at the call takes it: the call's description has the offset of its
continuation there
(`abi.GoCallState`'s `Catch`, mir's `catchStub`), Go puts what was thrown
in the call's keep cell and reports that it did not make the call, with
`GoStatus` `abi.GoCaught` (`jitRegCaughtValue`) -- the status is asked only
of a call Go did not make, so that the calls it makes pay nothing for the
continuation -- and the call goes on at the continuation, which
writes the frame as an exit at the call's state would (`exitThen`, its
records applied natively; with none to apply, it writes nothing of an
exit's for Go -- no exit record, no frame registers, no inlined frames'
word -- which nothing reads there, as a yield to a native caller writes
none), gives the handler's register what was thrown, and
jumps to the handler's entry, which reads the frame's registers -- on both
backends, as V8's optimized code goes on at the handler its handler table
names for a call that throws. A throw lent the runtime's `Thrown`
(calls.md, "Throws") is given back there, once the keep cell holds its
value. Code that leaves an object or a closure unmade (escape analysis,
`calledClosures`), code whose captured registers
are in cells of their own (`ir.Program`'s `Cells`), typed code, and a call
inside an inlined callee have no continuation, and leave at the call as before; so
does a call Go would otherwise leave at -- the runtime stopped, the code
invalid, a compile due, a debugger. Such a call, its cost the throw's,
which the interpreter pays alike, counts in no judgment of the code's
profit (`jitSSAStats`' `caught`, `jitRegRunGoProfit`'s calls): counted, a
loop whose every turn's read threw was judged slow and left to the
interpreter. A read of undefined or null where a handler is in force is
Go's from native code, as a primitive's is (`jitPropOp`'s `caught`), its
TypeError caught so. A finally clause's
normal completion goes on natively, and so does a return, where no other
finally clause is in force around it and no loop's cursor is beneath the
completion record (`ir`'s `Rethrow`, `When`); any other (a throw)
deoptimizes, the interpreter reproducing it. A native callee may have
handlers: the frame Go makes where it leaves has those in force there, which
the interpreter's unwinding of a throw finds; an inlined callee may not
(`ssa.InlineCalls`). A using declaration's scope is such a try statement,
its resources added and disposed of by Go.

**Iteration.** A for...of or for...in loop's cursor, and `yield*`'s
delegate, are Go's. Native code steps an array's for...of in place, a Map's
or a Set's entries (mir's `mapStep`), and a for...in over the keys of its
object's layout or over an array's indices -- each the VM's string of its
index, which an element read by it finds again (mir's `forInIndex`,
`keyedRead`) -- and over an ordinary object's record's indices and then
its names, keys Go made for the loop (the VM's `recordForIn`), an index
handed out while the record has it among its dense values -- of a record
of one word, while the record, which one the object has replaced does not,
has the indices the keys were made of (`abi.Encoding`'s
`ForInRecRef`, `ForInRecWord`); a loop over keys of which none is a
record's index walks them all before `ForInLayoutEnd`, asking only its shape,
and a record's are told apart past it, out of line --
as V8's `ForInNext` asks `ForInFilter` of an object with elements, but in
place;
any other step is a call of Go, which answers the next value
or, done, the uninitialized value native code branches on. A step's iterator
is closed however the loop is left, as the interpreter closes it. The cursor
of an array, and of a Map, a Set or an iterator of theirs, Go makes with no
frame, as it ends their loops (the VM's `jitForOfPlain`, `jitStepPlain`),
while the methods the loop would look up and call are the realm's own: an
array's by their slots, a Map's or a Set's by the prototype's slot and by the
iterators' prototype's validity cell (`mapCursorOf`), which make the iterator
without the call. A cursor whose loop has found its end the next such loop
takes again.

**A for...in's start** over an ordinary object whose keys are its layout's
is native code's too (mir's `forInStart`), as V8's `ForInPrepare` takes the
receiver's map's enum cache: the object of class Object with no elements,
its prototype its layout's, its layout shared and its keys made already --
kept on the layout's side by the first loop that walked an object of it
(the VM's `shapeKeys`, `abi.Encoding`'s `SideForIn`) -- and its prototypes
none, or a chain the realm found no enumerable key on, its validity cell
valid (the realm's `forInChains`), each prototype with no elements, which
the cell does not see. The chain's entry names the prototype above its first
where the chain ends there, so that a chain of one or two is looked at
without its objects' layouts, each found by its number in the table of
layouts at the end of three loads that wait for one another; a longer one is
walked by its layouts. The cursor is the runtime's last (`forInLast`), done,
or, where the last's loop is under way, as the loop around this one is, its
spare (`forInObject.spare`), out of line (mir's `forInSpare`), taken again as
the VM's `newForInObject` takes it: not done, at its first
key, walking the object's keys, its object and its layout, written to the
call's keep cell. Keys that are the cursor's already, by their address, are
not written again, nor what goes with them. A cursor's state is Go's memory, whose slices and layout are
Go pointers: they go through Go's write barrier while Go's collector marks.
So is a start over an ordinary object with a record of
its index keys of one word, of a shared layout, whose keys the runtime
kept from the last such loop (the VM's `dictKeys`, `abi.Encoding`'s
`HostDictKeys`) for that layout and the word its record still is, at the
place in its table the cache names (mir's `forInStartRecord`): the cursor
walks the record's indices, then the layout's names, the record's place
and word for each step to ask, as the VM's `startForIn` has it walk them.
A step of a cursor a start in the same code made, and the end of its loop
(`ssa.OpForInDone`), find its state as the start did, at the runtime's last
cursor where that is still the loop's (mir's `forInState`), not through the
cursor's object, its record outside the heap and that one's payload; where
a loop inside has taken the last cursor's place, or a collection has let it
go, they go that way, out of line.
Anything else -- another object, both cursors still in use, a layout no loop
has walked, a record kept for another layout or word, an ordElems record,
a loose layout -- is the call of Go it had been
(`jitForInPlain`), which makes the keys a layout keeps. The start had been
that call at every loop, a native call's round trip of Go: for_in_break
took 18 ns a loop with the JIT, 15.5 without, 4.6 with it now.

**Iterators written in script.** Register code's step whose cursor has met
an iterator whose `next` is written in script calls that `next` natively
(ssa's `userStep`), as any native call of a function is made: the step's
feedback is the native call sites of the `next`s it has met, learned at the
call of Go that stepped it (the VM's `jitRegStepNextSeen`, `regStepSites`)
as any call learns its callees (`jitRegCallSeen`), and each `next` is
compiled for native callers then: the function by its object, or by its code
once the step has met two closures of one function -- the iterators a
function makes each have a `next` of their own, and read what it captured
from the closure called -- and, past the number of callees a call checks,
any function through its link. The step checks its cursor
(`ssa.OpCursorCell`: not done, no array's, no for...in's, its `next` the
one function learned by its object, or any that runs a closure's code), and
on a branch of its own, where it is not, Go steps it as
above (`split`); where it is, the call is made of the cursor's iterator,
its receiver, and its `next`, its window no register's (`InlineCache`'s
`Consumed` none), and its result is answered by a call of Go of the
iterator protocol (`ssa.CallSite`'s `StepResult`, `abi.GoCallStepResult`),
which native code makes itself of a result of a layout the step learned, of
four at most, whose `done` is false or true (mir's `stepResult`): its
`value`, or, done, the uninitialized value and the cursor's state marked
done. A layout may have a `done` and no `value`, as the result that only
ends an iterator does. A getter, a
`done` no boolean, a result no object are Go's, which throws as the
interpreter does. A result of a layout of its own that changes in place (a
loose one) is given one that does not as the step learns it, once
(`keptShape`), so that `done` and `value` are where it says. Where the `next` leaves native code, Go finishes it and
the step from what it returned (`jitGoPending`'s `step`,
`jitRegStepCalled`), never calling it again: native code where the code
the call returns to is valid, Go's protocol on the result otherwise; a
`next` that throws marks the cursor done, so that the loop's handler does
not close it.

The rest of the protocol calls its methods so too, each site learning them
as the step does (the VM's `protocolSites`): the start (`for_of_start`) the
iterable's `Symbol.iterator`, a pattern's step (`iter_step`) its iterator's
`next`, and a close (`iter_close`) the iterator's `return`. The start and the
close are a lookup, the call and what makes the instruction's answer of its
result (ssa's `iterStart`, `iterClose`), the lookup and the answer parts Go
makes (`abi.GoCallIter`: `IterMethod` and `IterOpen`, `IterReturn` and
`IterReturned`). They run no script where plain objects' data properties
answer them (`jitIterPlain`, `jitPlainProp`), and Go then makes them on no
frame; the lookup answers the uninitialized value where it finds a getter, a
proxy, a built-in method or none, and the instruction is Go's whole. A
pattern's step answers undefined for an iterator that is done
(`stepResult`'s `Fill`). Where the method leaves native code, or throws, Go
finishes the instruction from what it returned, by the instruction's kind
(`jitRegStepCalled`).

**Generators' steps.** A for...of's or a destructuring's step over a
generator (`ssa.CallSite`'s `Gens`) resumes it by a native call, as V8's
code calls a generator's resumption: the step checks the cursor's generator
-- of a function it has met, suspended, not in a `yield*`, stepped by the
realm's `next` -- and jumps to the generator code's generator entry (mir's
`genEntry`), which makes the frame from the generator and goes on at the
entry for its place (`ssa.Func`'s `GenResumes`). A yield there writes the
frame, saves the generator's place and returns the value to the step
(`ssa.Block`'s `Yield`); a return finishes it and returns the step's done.
Anything else leaves as a native callee does, and Go finishes the
resumption from the generator. Only a synchronous generator without `yield*`
whose locals no closure captures is resumed so: one whose suspension left
captures of its registers (the VM's `genSaved`, `abi.Encoding`'s
`GenSaved`) is Go's.

A generator a loop's step may resume natively keeps its whole register file
in its values, the callee's and this's registers included (`regGenNative`,
the VM's `regCode.genFrom` 0; an async function's and a generator's Go
alone resumes keep them from register 2), and its native code runs on them
as its registers: its code's generator entry points the context's `Locals`
at the generator's values, copying none, makes room past the VM's stack's
top for what the code keeps past its registers -- its scratch slots and its
calls' windows, past them -- as a call entry makes a native callee's, and
writes the value sent in to the yield's register (`ssa.GenResume`'s
`Sent`) -- where the generator's place (its register pc, `Place`) has an
entry, the
resumption by `next` going on at the jump's target after the yield, the
first past `end_params`. A yield (`ssa.Block`'s `YieldSlot`, its value's
register) writes the frame as an exit does, into the generator's values,
and saves its place, suspended and begun, as `regGenRun` does; the handlers
are the code's, by register pc, so nothing of them is saved. The room past
the VM's stack's top has a window of the registers' size at its base
(`abi.Context`'s `Base`): where the code leaves native code, Go copies the
values to it the first time it finds the level (`jitRegGenLevel`), points
the context's `Locals` there, and moves an exit's description there
(`SSACode.RebaseExitLocals`), so that Go reads and writes the frame where it
does any level's, and native code going on runs on the window; a yield then
copies the window back to the values (mir's `copyValues`), where `Locals` is
not the values. A generator resumed so is one
whose locals no closure captures and that keeps no arguments
(`jitRegGenCallable`): nothing is open on its registers. The step learns its
generators at the calls of Go that step them (`jitRegGenSeen`, from the
step's `iter_next` and a `call_method_w` of the realm's `next`). Its loop's
cursor, `for_of_start` Go runs whole, is taken natively from a generator's
room (`ssa.CallSite`'s `GenIter` on the whole call's site, mir's
`genForOf`); Go makes any other. A level of such a resumption that leaves
native code Go makes the frames of as `regGenRun` does -- next's below the
generator's, its this, function and handlers the generator's
(`jitRegPushLevel`) -- and finishes as `regGenRun` finishes a resumption
(`jitRegGenDone`): suspended, the window written back and the place saved,
the step's result the value or, for a call of `next`, its result object;
ended, the generator done and the step's cursor too, the step going on at
its loop's end (`regFinishCall`).

**Destructuring.** Destructuring from an iterator takes a cursor, as a
for...of does: Go makes it, called from native code (`abi.GoCallForOf`), or
from the iterator a method written in script returned (above). Each element
is a step that goes on with undefined once the iterator is done
(`ir.IterStep`'s `When`, `abi.GoCallFill`), native over an array walked in
place, a native resumption of a generator the step has met (learned at the
step Go made, as a loop's step is, `jitRegGenStepSeen`), a native call of a
`next` written in script, and Go's otherwise. Its end closes the iterator
natively where there is nothing to close -- the cursor done, or an array's --
and calls a return method written in script as above; by a call of Go native
code goes on after (`ssa.GoIterClose`, through `goLive`) where the close
runs no script -- an iterator without a return method, or a generator the
destructuring left suspended at a yield whose return path is a return alone,
its return method the realm's -- and after an exit otherwise, which runs its
finally clause, or the loop it is in. A for...of's break closes it so too. What is left, for a rest element, is
Go's. A for...in loop left early -- a break, a continue of an outer loop, a
return -- marks its cursor done natively (`ir.IterClose`'s `When`,
`ssa.OpForInDone`), as the interpreter's `iter_close` does, so that the
runtime's next loop takes that cursor rather than making one (the VM's
`newForInObject`).

## The backend

At a two-way merge whose only work is testing its tagged phi, an
incoming edge with known truth goes straight to the selected successor.
A plain predecessor bringing a boxed boolean can test its unboxed
operand there. The other incoming edge retains its own test and guard.
The branch can also be in the merge's sole successor, as when an
inlined callee returns a boolean its caller tests. The merge stays
where a later use or exit needs its definition.

A truth test of a boxed double uses the unboxed operand. Its comparison
with zero is false for both signs of zero and for NaN. A branch that
alone uses the result emits the comparison itself. Equality of boxed
numbers compares their integer operands when both fit the same signed
or unsigned int32 range, including an immediate integer constant.
On amd64 with AVX, an arithmetic result in a different register from
its first operand uses a three-operand scalar instruction. The SSE2
path copies the first operand where needed. On arm64 either source can
give its register to the result at its last use. A temporary holding a
constant can thus give a predecessor the register its phi expects.
When another register is free, a chain of arithmetic on a local
temporary can use a fresh destination at the next operation. A
loop-carried phi can still supply its register to the result.
Strict equality of a tagged value with a number, boolean, null or
undefined compares its word with the constant. It has no exit state,
and a branch can use its flags. Either zero compares equal to zero and
NaN compares unequal to everything.

`mir` selects instructions, allocates registers by linear scan and encodes
amd64 or arm64 machine code (`CompileWith`, the target's; `CompileAMD64` and
`CompileARM64` make either on any machine). The two backends share one core
(`core.go`) and move together: a change to how the JIT compiles lands in
amd64's and arm64's in the same commit.

**The host's CPU.** What a compile may use of the processor it runs on is
the encoding's `abi.CPU` (`abi.Encoding`'s `CPU`), which the VM takes from
`abi.HostCPU`, detected once a process, in one place: `Round`, a double
rounded to an integer in one instruction (SSE4.1's ROUNDSD on amd64,
always on arm64); `AVX`, three-operand scalar arithmetic on amd64
(golang.org/x/sys/cpu's, which checks that the OS saves the registers);
`JSCVT`, arm64's FJCVTZS for ToInt32 (sysctl on darwin, the HWCAP on
linux); and `PadJCC`, below. A test makes a runtime whose compiles have
`Round` and `PadJCC` either way and `AVX` off, whatever the host
(`jitTestConfig`'s `round`, `padJCC`, `avx`); `TestJITCPUVariants` runs the
micro suite so, on any amd64 host, against the interpreter's answers.

**Jumps off 32-byte boundaries.** On Intel's Skylake-derived cores --
Skylake, Cascade Lake, Kaby, Coffee, Whiskey, Amber and Comet Lake, family
6 of the models `detectJCCErratum` lists -- the microcode that mends the
Jump Conditional Code erratum keeps a jump, or a compare fused with its
jump, that crosses or ends on a 32-byte boundary out of the decoded
instructions' cache, and a loop holding one runs from the legacy
decoders. `PadJCC` is set on those alone: the vendor must be GenuineIntel,
so no AMD processor, nor any other, sets it. With it, `amd64.Asm.Finish`
lays each hot jump -- those made before `MarkPadJCCEnd`, the function's
blocks, not its cold paths and routines -- off those boundaries, NOPs
before it or before the compare or ALU instruction it fuses with, which
stay fused (`finishPadJCC`). It does so only in code with a loop, or of
at most 16 hot jumps: a long run of straight-line code runs each jump
once, and padding it had nearly tripled Octane Typescript's encoding. A hot jump is
shortened only with 16 bytes to spare of a byte's reach, and every short
jump, hot or cold, is checked again once the padding is laid and made
long where the padding took its label out of reach, until none is (a
cold backward jump pushed past -128 so had crashed Web Tooling's
uglify-js); where a hot jump to a cold label is made long, the code is
laid again with every jump padded. `TestFinishPadJCC`,
`TestFinishPadJCCColdShortBackJump` and `TestFinishPadJCCRandom` check
each jump's target and boundary, and `TestJITCPUVariants` runs the code
so padded on any host, as `QJS_JIT_PADJCC=1` has a whole process's
compiles (the vm tests, test262, v8bench's `-jitpadjcc`). On a Core
i9-9900K (06_9EH stepping C, which detection counts with stepping D),
two placements of the same build with `QJS_JIT_PADJCC=1` against
`QJS_JIT_PADJCC=0` had the micro-benchmarks' geometric mean 0.6% lower:
the loops whose jumps had come onto the boundaries 5 to 19% faster
(`string_charcode_override`, `string_at_negative`, `try_finally`,
`global_write_strict`, `array_forEach_user`), a few others up to 6.5%
slower (`forward_array`, `regexp_match_g`); the V8 suite, Octane and Are
We Fast Yet were level with the padding off (+0.2, +0.8 and +0.1%).

A write to one known shape uses the slot's displacement for the store
and its index for the engine heap's barrier (`fixedPropertyWrite`).
Extra operands keep cells live across the write. They do not change the
slot. A keep cell among them participates in assigning the frame's
keep slots, but the store never reads its address. Unless another use
needs the address, the keep writes the word without forming a pointer.

Where only the very next read of an own property needs an object's
address, its tag guard leaves the address in the shape guard's scratch
register. On arm64 the addition to the cage base takes the low 32 bits
of the tagged word itself. On amd64 the address needs no move from an
allocated register. Neither guard loses its exit.

For a read of a receiver's own property at a monomorphic site, the shape
guard leaves a base register and a displacement for the load that follows
(`pairedCell`). Where the receiver is already an address, an own slot in the
object uses its register, for a write and its barrier too. A property table needs
a scratch register. At a polymorphic site each case leaves the address
of its own slot in that scratch register for the same load, with no
common displacement. Where every case has a protected prototype table,
each selects the slot's Ref instead. The load indexes the cage by that
Ref on both architectures, leaving no table address in the code.
An array's element is read by the check that it is
no hole, which leaves its word to the load (`elemWord`); a primitive's
method, found on a prototype, as a property is. No such cell's
address is made: the value is its word once read, and nothing goes back to
the cell for it. For polymorphic inlining the object guard checks the tag once.
The branches on each callee (`OpObjectIs`) can then compare the low
32 bits of the same word, without making an address on amd64 or
masking the tag off on arm64.
Which object a value is, a callee's check most often, is one
comparison of its word with the object's (`knownObject`): the tag is not
looked at, nor an address made, where nothing else reads that. The shape check and the check of the word keep their
respective exits. A return of such a property loads the word into the
value's register directly. The initialization check on the return still
exits at its original PC, with the uninitialized sentinel in every state
slot that held the checked value. A monomorphic write stores the word at
its displacement, and then makes the engine heap's barrier on the owner
where the value may be a reference.

Spill slots of the same register class can share a frame slot
(`colorSpills`). After the scan, its spill lists supply the definitions
by register class. Each slot has a row of 128 buckets of positions, in
two words, each bucket a power of two positions, rounded outwards, which
can only keep two slots apart. With dense block liveness, the row marks
local ranges, blocks entered up to their last use and blocks crossed
from entry to exit. The last use includes exit states and phi edges.
The blocks crossed are found in one walk of the layout between the first
start and the last end of the spilled values' intervals, and a value's
run of them, one block after another, is marked at once as the run ends,
from its first block's start to its last's end: the buckets its blocks'
own would set.
For a large function with persistent live sets, the row holds each
member's whole scan interval, leaving the holes between members. A
slot takes the first of the last 24 colours of its class whose row it
does not meet, else a colour of its own. Call-save slots follow the
packed slots.

**Register allocation.** `mir`'s scan (`allocate`) gives each value an
interval from its definition to its last use, stretched over every block it
is live in or out of. Which blocks those are is a backward dataflow over the
blocks of the values used in another block than their own (`blockLiveness`),
64 cross-block values per word. Dense rows are bounded by the size of
the use tables and by two MiB for the four matrices. Larger sparse
functions use the persistent sets of `ir.LiveBuilder`. Both forms find
an interval's ends along the layout and answer the spill classes' and
loop polls' liveness queries. A walk of each value's blocks back from its uses had taken as
many steps as values are live in each block, summed over the blocks -- n
values live across a loop of 2n blocks 2n² steps, 40 s of a compile of
16,000. A frame state's slot is a use, which keeps the value
live for the exits that read it, but not a read the code makes: a value's
cost in a spill slot counts only its definition and the uses that read it --
an operand, a branch's control, a phi's argument at its edge, whose move
reads the argument and writes the phi, where a phi that is its own argument
moves nothing -- each weighed by how often it runs, 16 to the power of the
loops holding it (at most three). A phi and its arguments are hinted to one
register, and joined into a group where their intervals do not meet, so that
a value carried round a loop keeps one. They may also meet at a single
position: where one ends at the other's definition, and that definition is
an operation whose result may take the dying operand's register
(`reusableOperands`, freed at the result's start). V8 bundles an input used
at start the same way. Where no register is free, the scan
spills the interval whose cost in a slot is least for what spilling it frees
-- the rest of it, from the new interval's start, each position weighed as
its block -- as LLVM's linear scan weighed intervals by their uses'
frequency over their length; of those alike, one it splits (below), which
loads nothing back, and then the one that ends last. Where one is free,
an interval still goes to its slot whole if the calls it lives across
would save and restore the register more often than its uses and its
definition read and write the slot: each such call a store and a load,
weighed as the call's block, or a load alone where a native call reads
back what the frame holds (`callSaves`, `frameSaves`) -- a call only where
its block runs on every turn of the innermost loop holding it, dominating
that loop's latches (`everyTurn`): one some turns make and others not,
a cache's miss that Go reads on a branch of its own, runs how often is
not known, and counted at the loop's weight four of them had sent
`mega_late`'s values, read every turn, to their slots. A loop's latches
are the sources of its back edges where its header dominates its
blocks; where it does not, they are the predecessors in the loop of its
entry, the block of it first in the dominator tree's walk. The builder
marks headers by the register code's PCs, the first block of a body,
which a loop entered elsewhere does not dominate: one entered at a test
laid after its body -- a condition the step-and-branch does not take, a
body past its reach, which jumps back through a jump of its own -- and
one of a compile entered in its middle as well as at its start (an
on-stack entry at an inner loop, a generator's resumption). Weighed by
the marked header, every call of such a loop had counted for nothing: a
loop of 24,000 calls a turn kept its phis in registers, each saved and
restored at every call, where at 3,000 calls, its loop rotated, it kept
them in their slots, as V8's allocator does with any value live across
a call (a call clobbers every register, so a range crossing one is
split and spilled, the spill hoisted to the loop's header). A phi or a
phi's argument that the calls would send to its slot is charged too,
beyond its cost, the jump of each stub its edges to a partner already
in a register would take: an edge in a loop from a block of two
successors makes its moves in a stub of its own, which the branch jumps
to and which jumps on (`edgeStubs`). A loop's phi in its slot and its
partner around the back edge in a register, which a margin of one in
the weighing had chosen, sent the back edge through a stub at every
turn (`for_in_break`, its outer loop entered at two blocks). A value read
before a loop and after it, held in a free register through the loop's
calls, had been stored and loaded back at each turn's call, as
`int_to_string_uncached`'s parameter, which in its slot is read from the
parameter's own (below). A
budget loop's register is weighed against the values its loop does not
make: in memory its counter costs each turn a load, a store and the
store's forward to the next turn's load, on the turn's chain (three of the
back edge's accesses), so that a value made before the loop that costs
less in a slot -- its bound, read once a turn, a load off the chain --
goes there instead; given up first, as it had been, `loop_int32`'s budget
had gone to memory beside its bound in a register. A value the loop makes,
a header's phi or a turn's value, keeps its register before the budget
does: spilled, it is stored and loaded back in the turn, on the chain as
the counter would be, and loaded after the loop too, where the budget's
register costs nothing; weighed against the budget by cost alone, Octane
zlib's asm.js loops had given the budget such values' registers, its
code longer and 5.8% slower on Zen 2. Where the budget is the one to give up, a value live across the
loop that none of its code reads, its exits' states alone, goes to its
slot instead (`idleAcross`, what each loop reads found once, `loopReads`):
its slot costs the loop's turns nothing. A loop whose counter is an int32
had lost the budget's register so, for two values it never touched. A
phi's
edge move to a slot its phi or argument already holds, and may share, costs
nothing, and so is taken off the cost of that value in a slot (`inSlot`):
spilled together, the two share the slot and the edge moves nothing.
A loop entered at two blocks -- an await's or a yield's resumption in its
body, an on-stack entry -- carries what its frame holds unchanged in webs
of its phis: each entry loads the slot again, and the loop's phis join
the loads. Such a web -- two or more phis of the same loops, joined as
each other's arguments, whose other arguments are made outside the loop
and come in along its entries' edges, and which no operation, branch or
other phi of the loop reads, the frame states of its exits and calls
alone -- is weighed by what its slot costs the loop, nothing: each member
goes to its slot as it begins (`carriedWebs`), as a heap's base does
(`memOperand`), the members share their spill class's slot, no edge of
the loop moves the web, and only the entries' edges store into it. A web
whose members' intervals meet, which no class joins, is none. Weighed as
other phis are, each member's cost in a slot had counted the moves round
the loop between it and the others, which in the shared slot are none:
a web's 49 kept its registers over the 48 of the next value of a turn's
counter. Microbench's `async_busy`, its loop entered at its await's
resumption, stored that value and loaded it back every turn, and the
webs' members in the loop's other block, sent to their slots there, were
stored and loaded at its edges: 9 accesses of slots in a turn of 27
instructions, where the loop now makes none in 21: a run of the
benchmark some 229 million instructions before and 180 million now.
The scan records which intervals spilled. Once the registers are
settled, a second pass gives physical slots to just those intervals.
A phi and an input which both spilled can share a class even when their
linear intervals overlap, provided their live ranges are disjoint. A
class gets one slot. The other intervals are met in order of start,
including an interval evicted after it began. A heap for each register
class gives the next interval the slot whose occupant ended earliest
if it has expired. Slot colouring can subsequently pack holes in those
slots. An eviction in the register scan needs only to mark the value
as spilled and record it.

Spilled, an interval is in its slot whole:
stored where it is made, loaded at each use. But for an entry's load of a
parameter, in code whose parameters' slots hold their values for its
whole run -- none assigned, no sloppy arguments object aliasing them, no
closure capturing one, no generator's or async function's frame restored
over them (`ir.Program`'s `ParamsHome`) -- which no frame state names at
another slot and no phi takes: spilled, it is read from the parameter's
own slot where it is used, as an entry's load the frame states alone name
is (`homeSpills`, `materialize`), and stored nowhere, as V8's allocator
spills a parameter to its incoming stack slot. Octane's compiles had
stored 1,634 parameters at their entries so. A constant cell can keep a
register across repeated reads. If spilled whole, its uses take its
address from the code and an exit takes it from the description's
constants. A string constant whose text the feedback knows needs no cell in
the code: `embedStrings`, once the passes that look for its load are done,
makes the load a constant, the string's word, made where it is used like a
number's. The heap moves no object, and the cell, which lives as long as the
code, keeps the string; it stays the constant's shadow, so that a store of it
runs the write barrier as a store of any reference does. `x === "abc"`
compares with the text as immediates and asks for the word for a rope alone. A
captured local's cell is always at a fixed displacement
from the window. Its word loads address the window directly. An object,
array or indexed-object guard of an unchanged tagged entry slot still
checks its operand at the guard. If its pointer spills for its whole
interval, later uses load the slot's reference word directly. A guard
that can return a null pointer on failure needs its own result.

A spilled int32 conversion can use the original double when it stays
in one floating-point register past all uses of the integer. The
allocator checks that every use reads it as the first operand of a
bitwise operation, sum or difference, where both backends have their
conversion scratch registers free. Those uses run the full conversion,
including its out-of-range path. A double at the end of its interval
may be restored only on a call's refusal and cannot supply a later use.

A slot asks less of its values than a register does: only that no two
are live at once, where an interval spans every position from a value's
first to its last. Spilled phis and their spilled inputs are joined into
classes (`spillClasses`) of every pair whose values are never live at once,
their intervals meeting or not, as V8's allocator merges the spill ranges
of a phi and its inputs where their use intervals, holes and all, do not
meet. Repeated inputs of one phi contribute every edge's use and cost,
but only their first coalescing pair: a successful pair is already joined,
and an interfering pair cannot become disjoint as its classes grow. The
member's pool offset holds the last phi paired with it until the groups
are filled, so recognizing repeats needs no additional table.
A value of a class of more than one is spilled to the class's own
slot before the remaining intervals are assigned. For up to 64
spilled pairs a bounded walk checks the members of two classes
directly. In distinct blocks a value live where the other is defined
must enter its block. In one block the definitions' order decides
which live range to test. Larger sets of pairs, or a walk that runs
out of probes, use the dominator order. Two values of strict SSA are live at once only if one's
definition dominates the other's and it is live there (Budimlić et al.):
two classes are joined where, their values merged in the order of the
dominator tree's walk (`ssa.Func`'s `DomOrder`) and walked with a stack of
the values that dominate the one met, no value is live at the definition
of the nearest of the other class's above it (Boissinot et al.'s check) --
one further up would be live at that one's too, which its own class
proved not. A value is live at a position of block b where it is live
into b (the block liveness's sets) or made in b before it, and live out of
b or used in b after it (`xuse`'s last position in b); a phi's position
is its block's start, where the other phis of the block are taken as live.
A large function's values of one variable meet in their intervals -- one
live on a loop's exit, another on the path past it -- where they are never
live at once: Octane zlib's largest function, 47 loops entered by on-stack
replacement and some 240 values live through each, had its phis each in a
slot of its own though the groups shared what they could, and its edges
copied them slot to slot, 70% of its 1.8 MB of code; with the classes, its
code is 440 KB. Nothing of the classes is made until the scan first
spills a value of a pair. Then the pairs' components -- the values one
value's pairs reach -- are found by union-find, and one walk of all their
values in the dominator tree's order, bucketed by block with no sort,
checks every component at once, each against the top of its own stack:
most components (nine in ten, in Octane) have no two values live at once,
and such a component is one class, which every merge would have made. Only
a component with two values live at once has its pairs merged in their
order, as above, so its classes are the ones all the pairs make. Made
for every pair up front, the classes had made the allocator's hints four
to six times as long in Octane's Mandreel and zlib; made so, hints and the
scan take 10 to 23% longer than with no classes, the price of zlib's
code, which runs in 38% less time with them.

**Live-range holes.** A value used across blocks is live in the blocks
its block liveness names and not in the others between them along the
layout: its interval, from its first position to its last, has holes.
Where dense block liveness finds any (`holeMask`: a value live into a
block laid out after one it is neither live into nor made in, itself
after one it is live into or made in) and its rows are small (words times
blocks at most 4,096), `buildLiveRanges` gives each such value its live
ranges, at most eight, the last taking in the rest; every other value is
its interval, one range. A value's ranges are its runs of blocks along
the layout, each run's last block taken to its end: a range ends with a
run and the next begins at the first block after the run's gap that the
value is live into. A run its definition begins, after a gap -- a block
laid out before the definition's that the value is live into, round a
loop -- joins the range before it, the gap included; the first range
begins at the interval's start and the last ends at its end. So the walk
reads each block's live-in and made rows alone and looks at a value only
where a run ends or a range begins. The scan then
treats an interval in a hole as inactive, as linear scan with lifetime
holes does (Wimmer and Mössenböck): its register is free to another
interval whose ranges do not meet it (`intervalsOverlap`), and a phi
group whose members have holes joins only members whose ranges are
disjoint. A call that saves the registers saves no value in a hole at
the call (`inHoleAt`). Whatever reads a value at a position its ranges leave
out reads it nowhere else: so the lazy ToInt32 below is lazy only where
its double's ranges hold each of its own. `checkAllocation` checks
registers that values with holes share against the liveness it computes
anew, value by value, rather than against their intervals, and checks
each lazy ToInt32 against the calls and the values in its double's
register (`checkLazyInt32`).

**Coalescing.** The hints join a phi and its arguments in one group where
their ranges are disjoint, the deepest loops' edges first (by loop depth,
a counting sort), so that a back edge's phi takes its group before an
entry's. After the scan, three passes take moves off the phi edges.
`coalesceRegs` (`exchangeRegisterPairs`) exchanges two registers of a
class wherever the edges' moves between them, weighed by their blocks,
cost more than the exchange saves elsewhere: every interval in either
register that meets another in the pair -- a component -- exchanges, or
none does, so no two values live at once share a register; it runs
where an edge in a loop, or two elsewhere, moves a value between
registers. The components are found from the register the scan gave each
interval, by its place in the scan's order (`scanState`'s `gave`), each
interval in a chosen register still looked at, the others passed over;
the passes over the phis and their edges walk the blocks that begin with
phis (`phiBlocks`), not every block. `coalesceLocalPhis` gives a predecessor's last computation, or
a local phi that feeds its successor's phi, the register that phi
expects, where the register is free for the rest of the block (no value
in it, live in or made there, and no call that saves the registers).
And an interval whose real uses all lie in its block before the first
call that saves the registers, which the scan would send to its slot
whole for the calls it lives across, is split there instead: a free
register to its last real use, its slot written once for the frame
states, rather than a store and a load straight after it.

On amd64, short runs of integer arithmetic whose operands are in
registers may borrow R11 and DX, which the code otherwise keeps for
scratch and the stack's address, for their own values: the run keeps the
stack's address in SI and the locals' in X15 for its length
(`amd64_arithmetic.go`'s stack runs, `lendStack`); the operations a run
may hold never touch those registers, take no exit and add no cold path.

**Spill slots.** The number of spilled intervals bounds the slot heap.
The code records the number of physical slots it uses (`Code`'s
`Spills`). They are the frame's: slot n is
the VM stack's slot `spillBase()+n` past the frame's
operands' first, past its values and its registers' homes (`spillDisp`,
`Code.SpillBase`), a displacement from the operands' register, as V8's
frame keeps its spill slots in the frame itself. They lie past the values
and the homes, not among them, because what Go makes of the frame ends
there: an exit and a call's state write the values and the homes, and Go
makes the interpreter's frame of the registers, scratch slots and values
alone, so the slots of the values keep the indexes the register code and
the exits' descriptions give them, whatever a compile spills, and a spill
slot is never a slot Go writes a value to while the code runs. The frame's
room grows with them (`pastValues`, `Code.FramePast`), a native callee's
window past them, so a level takes the slots its code needs and no more,
and the depth a recursion reaches where slots bind is its frames' sizes,
spill slots included (`TestJITSlotBoundRecursionDepth`).

A spill slot holds one word: a value, a reference's among them, a number
native code holds unboxed, or a guarded object without its tag. Which it is
the code knows, not the slot. At each call a collection may run in, the
call's safepoint map (`abi.SafepointMap`) names the spill slots that hold a
live value or a live untagged object, and the collector visits those alone:
any other that reads as a reference is a dead value's, and a collection
makes it `undefined` (`traceActiveStack`). So the code clears no spill slot
at its entry. No call, a poll among them, is laid without a map: the compile
is refused (`finishCalls`), as where one is laid past the blocks at no place
of the function's: a cold path has one, its own (`runCold`, `addColdFunc`).
The calls that fill a pool, or make the object of an iterator's result, have
none (`callGo`, `checkUnmapped`): nothing collects in them, as an allocation
does not. The maps are made together once the code is laid and
the places of its calls are known (`makeMaps`), each of the one before by what
begins or ends to live between the two; a value that lives over no call is left
out at once. A look at every live value at each call had made n calls with n
values alive n² steps; the tests' builds compare each map with one made so
(`checkMap`). In the tests' builds the code writes a word that
is no reference to its spill slots at each way in (`PoisonSpills`), on which
a map that names a slot not written yet fails; and each compile checks its code
for such a map, or a load of such a slot, following the jumps and the stores
that it emitted from every way in (`checkWays`). What a native call saves its
registers to counts as not stored to from where the call begins
(`spendSaves`), so that no way to a call may leave it an earlier call's word:
neither the native one nor the call of Go in its stead, which names the slots
too where the call is made from an inlined frame (`frameCallOut`); the code
writes such a word there again, and Go panics that is to make a frame of it
(`jitCheckRecorded`). The two paths read the same slice of records
in `callScratch.out`, kept until the last fallback has been emitted.
Rewinding the workspace drops the references to those frames.
A raw integer of 64 bits, whose word could read as a
reference, is spilled as two halves in two slots
(`exitFrame.spill64`); a number's word reads as a number
(`TestJITRawWordsReadAsValues`, `TestJITRecordSlotsReadAsValues`). A slot
not written yet holds what an earlier frame left there, which the code
never reads. Go reads and writes the slots where an exit, a call's state
or a poll's rehome names one, which names only what the path stored
(`abi.ExitFrame`'s `SpillBase`, jit's `exitFrame.spill`), and a call of
Go's operand in one by its offset past the operands' first
(`abi.FrameOffset`, `Context.Word`), from the operands' first the code ran
with: a frame a native call entered with its parameters alone is read so
before Go moves its operands' first past every register for the interpreter
(`jitRegExpanded`; `TestJITFrameSpillsReadByGo`,
`TestJITLazyExitReadsTheCallsSpills`).

**Keep cells.** A value a call of Go answers, a reference the code keeps
past a store or a call that may write the cell it was read from, an object
a loop's step or a pool gives -- what must have a place of its own while
native code holds it in no slot of the state -- is in a keep cell
(`colorKeeps`), of which a function's code has as many as are live at once:
the frame's slots past its spill slots, `keepBase()+k` past the operands'
first (`keepDisp`, `Code.KeepBase`, `abi.ExitFrame`'s `KeepBase`), each a
value the code writes with one plain store: the stack is a root of the
engine's heap, whose stores need no barrier, and a collection visits every
keep cell of a level that runs. A call of Go names its cell by
that slot (`abi.GoCallState`'s `Keep`, the context's `GoKeep`, `abi.NoKeep`
for none), and Go, the native handlers' bridge and comparison and the
string and RegExp routines write the answer there, from the context's
`Stack` (`Context.KeepAt`), before Go readies a frame a native call
entered with its parameters alone for the interpreter. Where Go makes a view
of the calling level meanwhile, which has the context name the run's own
level's operands, the slot is counted from those (vm's `jitOperandsTo`), so
that it names the same cell. A level's cells
are slots of its frame below the stack's top while it runs, which the
memory meter walks with the stack; once it returns they are stale slots
past the top, which the stack's sweeps clear as any frame's are, rather
than words of a context Go cleared at each run's end.

**The level's header and the frame's layout.** A level's header words
(`abi.LevelWord`) are its frame's too, past the keep cells and the native
calls' records (`layHeader`):
the words only code that knows its level reads, each where the code uses
it, at the code's constants (`abi.ExitFrame`'s `Header`, through which Go
reads and writes them: `Context.HeaderAt`) -- `Open` and `Upvalues`;
`CellsKept` and `Cells`, for code whose captured locals are in cells;
`CallTarget`, for code whose call of a function of script may have one of
several callees -- a site of more than one, a generic call's, a table's --
which Go reads to tell which (`jit.CalledFunctionOf`'s `Which`), and
`CallCallee`, for such code and for code whose call checks or takes its
callee itself -- by its code, an arrow's this, a forwarding call, a call
through `Function.prototype.call`, a call of itself in tail position
(`noteHeaderOp`); `AwaitJob`, for an async function's code; `ThisNum`,
`InstanceNum`, `NewTarget` and `Function`, for a derived constructor's, and
`NewTarget` alone for other code that reads it; `TailFrame` and
`FrameThis`, for code with calls of itself in tail position; `Argc`, for
code whose frame keeps its arguments; `Loop`, for code that makes loops of
built-ins' calls; `GenObject` and `GenCursor`, for a generator's -- a slot
each, and last its core, `Depth` and `Closure`, the two slots below the
frame's last four, which its native calls' frame records take: six slots
below the frame's end in every code (`abi.CoreDisp`), where the handlers
find them without the level's code (`abi.CoreAt`). The frame's end is the
stack's top while the
level runs on top, its native callee's window while one runs: a call
entry, a tail entry and a generator's resumption put the stack's top
there, a return puts it back at the callee's window, and Go, wherever it
has the code go on -- its entry, a resumption after a callee Go finished,
the return of a call of Go -- puts it at the frame's end
(`jitLevelTop`: the operands' first, the context's `Stack`, and the
code's `FramePast`), whatever its own work moved it to:
a frame Go enters lays its operands past every register, one a native
call entered past its parameters alone, so the end is the code's frame's,
not the registers' of Go's frame of it. From the operands' register, in
slots:

```
window -> registers | scratch | operands, loops' slots and inlined frames, homes (valuesEnd)
       -> registers' homes | spill slots (spillBase) | keep cells (keepBase)
       -> native calls' records (recordsBase)
       -> header: [Open] [Upvalues] [CellsKept] [Cells] [CallTarget] [CallCallee] [AwaitJob] ...  (as the code uses them)
       -> core [Depth] [Closure] | frame record [continuation] [caller's closure] [call] [caller's window]
       -> end: the stack's top, or the native callee's window
          (during a call of Go through savingCall:)
       -> snapshot: the code's used registers, a slot each | link [the frame's end]
       -> the stack's top: where Go, and a callee JITIn runs, place what they run
```

Where only inlined frames use the slots up to `valuesEnd`
(`ExitFrame.InlineOnly`), a native call made outside any of them
(`CallState.InlineN` zero) has no values there. The stack walk skips
these slots and clears stale references on collection. A call inside
an inlined frame leaves them unwritten too: Go writes them from the
call's state as it makes the frames, for a read of one. The walk keeps
them from before the first is written (`jitState.showing`) until the
frames are gone (`jitMadeWindows`), and has them hold nothing before and
after. Calls of Go and code with operands, built-in loop slots or object
homes keep the whole range.

**The register snapshot.** A call of Go from inside an operation's code --
a slow path's, a poll's, a native call's way to Go -- goes through the
code's shared routine (mir's `savingCall`), which saves the code's
allocatable registers on the VM's stack past the frame's end, a slot each,
the register's word as it is. A register may hold a reference across the
call: the call's safepoint map says which saved registers hold a live value
(`RegMask`) and which of those an object without its tag (`RawRefMask`),
and a collection reads those and no other (`traceJITContext`). Past them a
link word names the frame's end, and the stack's top is
raised past it while Go runs, as Maglev's code pushes a register snapshot
around a runtime call from deferred code; the routine lowers the top to the
link, restores the registers after and clears the words they were saved in.
Nothing is kept for it in the
context or in the frame: its room (`Code.Snapshot`) is kept below every
context's `StackEnd`, as a frame's is. Go reads and writes the saved
registers through one accessor from the frame's end (`abi.SnapshotWord`,
the exit frame's `SnapAt` and `Snapshot`): a poll's `Rehome`, a call's
operands (`goArgOf`'s register kinds). A window Go reads at the top -- a
call's operands for Go (`goCallWindow`) -- is written past the snapshot,
where the top is while Go runs. The handlers' `jitIn`, the one reader that
can meet a snapshot under a callee's window, is told of it by its entry
(the level's `InSnap`) and finds the level's frame end, its core and record
below it, by the link word, as V8's frames chain by their saved frame
pointers. A power's and a remainder's call of Go (`GoPow`, `GoMod`,
below), whose routine reads its operands in registers, neither calls
script nor refuses, and touches neither the VM's stack nor the context's
`GoArgs`, and a `charCodeAt`'s that flattens a rope (`GoStubCharCode`),
whose string and index are in the last word of `GoArgs`, save the
registers in the rest of `GoArgs` instead, through a routine of their
own (`stubSaving`), where they fit, with no room kept for a snapshot
(`Code.Snapshot`) and the stack's top left as it is; past them it takes
the snapshot. Where per-site liveness of these calls ever matters, the
root form is V8's: slow paths as deferred blocks in the IR the allocator sees,
their calls of Go ordinary call sites.

Each entry writes the core's two words and `Upvalues` and `Open`, and
clears the words a collection or Go reads of those the code has: `Cells`,
`Loop`, `CallCallee`, `NewTarget`, `Function`, `GenObject` and `GenCursor`
(`headerAt`). `Closure` and `Cells` are pointers into Go's memory on a stack
Go's collector does not scan: a closure is its function object's Go side,
which a collection of the engine's heap visits, as it does the cells
(`traceJITActiveLevels`), and the runtime keeps the blocks of cells
(`jitPinCellsSlab`). `Cells` is written with
`CellsKept`, the slot before it, in every code, the code that never reads
`CellsKept` too. A call in tail position leaves the closure in the context's
`CallClosure` and its callee's tail entry makes its own header. The record
never lies over the frame's values: every frame keeps its four slots
(`abi.RecordRoom`).

**What a collection needs of a slot.** A value is one word, so a slot is
always one value or another, never half of two. A collection visits the
slots of a native caller's frame that its description says are live and sets
those that are not, and the stack past its top, to `undefined` where they
name an object: after it no slot of the stack names one it has freed. What
native code leaves in a slot unwritten is therefore a value of a dead call's
at worst, whose object lives one collection more, and never a freed one's
address. `checkRecordSlots` says it of the calls' records.

**How code knows an object.** The engine heap names an object by its Ref, 32
bits counting units of 8 bytes from the heap's base (`Context.CageBase`), and
a Value's word has the Ref below its tag. A guarded object (`ObjectOf`,
`ArrayOf`, `IndexedOf`, and a phi of them) has no tag. On amd64 a register
and a spill slot hold it as its address (`heapObject`, `addr`), made once at
the guard: every read, write and guard of a shape through it is then one
instruction with a displacement, and an object the compile knows is an
address in the code (`objectConst`), since the heap neither moves an object
nor its base (`Encoding.CageBase`). On arm64 they usually hold its Ref. The base has a
register of its own there (`a64Cage`), and an address is one `ADD` with the
Ref extended and shifted. Where an `ObjectOf` has several uses, all
fixed property accesses, the guard makes that address once. A search,
a transition (even as an alternative to a fixed store) or a phi needs
the Ref, so the guard keeps it instead. What leaves the code -- a call's
arguments, a stored Value -- is made from the address again (`ptrToRef`),
but for the
object of an element's or a property's operation that Go makes and is done
with before anything collects: it goes as the code holds it
(`storeGoArgAddr`), and Go reads either form (`jitGoHeldObj`). The maps of the
safepoints mark such a register or slot untagged (`RawRefMask`,
`RawSpillMask`), and they and an exit read either form (`abi.UntagRef`).

`refToPtr` makes the address of a Ref alone in its register, its upper half
zero; `valueToPtr` that of a Value's word, whose tag it drops. The one given
the other's word reads outside the heap, so that code compiled for a heap
that checks itself (`Encoding.CheckRefs`: `QJS_HEAP_VERIFY`,
`QJS_HEAP_POISON`) tests every word `refToPtr` is given and traps on a tag.

An object's Go payload -- a Map's table, a typed array's buffer, a RegExp's
program -- lies behind the address of its slot in the header (`heapExternOf`):
one load, a test for none, and the payload's type word compared, as a Go type
assertion does. The field is a payload's only in an exotic object and in a
function; in a plain object with internal slots only where its flag says so,
the same bytes being a property's in any other. A guard of the kind, the class
or the flag comes first.

An interval whose uses but frame states' are all behind the new interval's
start, each in its own block, none past a call that saves the registers nor
by a call that reads its operands again after Go had the registers
(`callsAgain`), is split instead when that costs less: it keeps its register
from its definition to its last such use, and the code stores it to its slot
as it is made; its register is the new interval's from there. Its cost is
that store, its uses reading the register. Every frame state reads a split
value from its slot, wherever it is -- an exit's description and its code, a
native call's state and records, the arguments a call copies from its state
-- as the backend reads locations there through the slot (`core`'s
`exitView`); the rest of the code reads the register, which its uses all
come before. So a value read once by the next instruction and then only by
the frame states up to a call -- a global's cell and the function read from
it, whose method the call is -- costs a store, not a store and a load
straight after it.

An entry block loads each slot the code reads (`OpLoadSlot`) and unboxes the
numbers among them, each unboxing a guard. A load whose only use but frame
states' -- which leave its slot as it is -- is an unboxing in its own block,
or in its entry's chain, is made by none (`findLazy`): the unboxing reads
the slot, which nothing has written since the entry. The chain is the
blocks the entry block alone leads to, each of one predecessor and no
loop's header, up to the first value that may write the frame
(`frameKept`): what they hold -- loads, constants, numbers' boxes,
unboxings and arithmetic, the start's poll -- writes no frame register.
Native code writes the frame only at its exits, which leave it, at a catch
continuation, which goes on at a handler's entry, past the chain, and where
a back edge's poll has Go write the header's state (`findRehomes`), which no
block of the chain is; a resumption's entry, a generator's, is an entry
block of its own, with a chain of its own. So an entry at a loop's header,
which loads every live register, holds no general register for the loads
across its guards -- the code for a loop, compiled apart, unboxes them in
its peeled turn after the header's entry -- and a function's start holds
none through its loop for a parameter only the loop's test unboxes, first
in the block after the entry's, where the test is copied before the loop.

An int32 operation's result takes the register of an operand whose interval
ends at it (`reusableOperands`): each backend reads the operands before it
writes the result. A double's sum, difference, product or quotient can
take its first operand's register at its last use. On amd64 the SSE
instruction then writes its result there without a copy.

After the scan, a phi and its input in different registers may still be
coalesced. For the two registers, overlapping intervals form components.
Exchanging their names throughout one component preserves its allocation,
including any two-address operation and every live register at a call.
On arm64 a double used by a bitwise operation converts straight into
the chosen integer register. FEAT_JSCVT gives FJCVTZS for JavaScript's
truncation modulo 2³², including infinities and NaN. In a loop header,
an arithmetic result of magnitude at least 2⁸⁴ can supply zero without
waiting for the conversion. At that exponent even adjacent doubles
are 2³² apart. The exponent check also takes infinities and NaNs.
Other arm64
machines and cross-compilers target the ordinary FCVTZS conversion
and its saturation checks. The host feature belongs to the arm64
emitter. Calls and exits use the same frame layouts on either path.

The allocator selects up to six disjoint register pairs per class,
starting with the largest weight moved inside a loop. One walk over
the intervals in scan order finds the components of all selected pairs.
It exchanges a component only if its edges to
other components cost less, accounting for each exchange before choosing
the next (`coalesceRegs`).

A general-register phi whose input is computed in its predecessor can
also receive that input directly in its register, even where a value on
another path has an interval spanning the predecessor. Block liveness
and the last use of each register must leave it free from the input's
definition to the edge. The definition must follow the last call and
all phis taking the input must agree on its register. A loop budget's
register is reserved. The allocation checker independently checks real
liveness at the definitions that share these intervals.

What lives across a native call in a register is saved to a slot of its own
and restored after (a split value is never live there in its register). A
call that takes an object from a pool is made again from its start once Go
has filled the pool (`ssa.GoRefill`), so its operands -- a register code
literal's elements, in scratch slots no frame state names -- live across
it too (`ssa.RefillsPools`); tests make every call of Go fill the registers
with junk first (`jit.CallGoClobber`).
`CheckAllocations` has every compile check its allocation against liveness
computed again by block sets and its uses listed: no two intervals meeting
in a register or a slot, a split value's register only to its last use but a
frame state's.

**Registers.**

| | amd64 | arm64 |
|---|---|---|
| Never written | SP, BP, R14 (g) | SP, R18 (platform), R28 (g), R29 (FP), R30 (LR) |
| Fixed | DI the context, SI the frame's first slot (`Locals`), DX its first operand (`Stack`) | R0 the context, R1 `Locals`, R2 `Stack` |
| Scratch | AX, CX (shift counts), R11; X0, X1, X15 | R15, R16, R17, R26; F0 to F2; R27 the encoder's |
| Clobbered | the rest, X15 included | the rest, R19 to R25 included |

At full pressure the amd64 scan also lends R11 to a block-local value
whose uses and the instructions between them leave R11 available. It
checks up to 24 instructions. The register is free again before any
edge, exit or call. An operand that may run a conversion's slow path
ends the stretch. The scan can lend DX to another such value. After
allocation, a stretch of integer arithmetic uses CX instead if it takes
only immediate shifts and its binary operations can read the second
operand without a scratch register. Across consecutive loans of DX
with only eligible arithmetic between them the code holds the operand base in SI, saving the locals base in X15. Spills use
SI directly. Both frame bases are restored before an instruction that
can read a frame home, a call or the end of the block.

ABI0 callers expect clobbering: on amd64, Go restores X15 and R14 after any
ABI0 call. A native call passes where it returns to, the callee's closure
and its link in fixed registers (amd64's `callRet`, `callClosure` and
`callLink`, arm64's `a64CallRet`, `a64CallClosure` and `a64CallLink`), and
the callee's return hands the result back in a
register. `verify` checks these rules for every function its corpora
compile.

**Branch reach.** A function's code may be of any length, and every branch
in it reaches its target. amd64's jumps take a rel32, which reaches 2 GB
either way: the assembler shortens those that fit a byte, and refuses code
past 2 GB, which no budget holds. arm64's reach less: a B 128 MB, a B.cond,
CBZ or CBNZ 1 MB, an ADR 1 MB. Its assembler keeps them in reach as V8's
does, by veneer pools (`internal/jit/asm/arm64`'s `pool`). A branch back to
a bound label past its reach is made of ones that reach: a conditional
branch is its opposite over a B, a B past 128 MB a jump through X27, the
target's address made by an ADR and subtractions. A branch forward to a
label not yet bound joins a queue, its kind's; once the oldest has come
half its reach, a pool follows the next instruction: a B over it, then a
veneer -- a B to the label -- for every branch of the queue that has come a
quarter of its reach, which the branch is pointed at instead, one veneer for
all of the pool's branches to a label. A veneer is a B in the queue of Bs,
taken by a later pool once it has come 32 MB. A pool between two of the
backend's instructions is a jump over it, which changes no register or
flag; it never comes within a run that must stay together: data, the
assembler's own sequences, and what is found by its distance from a label
with the label itself -- a call's marker, a linked one's description and
the continuation or lazy prefix they are read from, a continuation's second
address (`Fixed`, which binds the label within the run). The backend never
jumps by a count of instructions nor keeps a value in X27 at a branch's
target. A test has pools in code of any length by narrowing the reaches
(mir's `NarrowPools`, `QJS_JIT_STRESS`'s `pools=N`). A branch whose
label is bound before a pool takes it stays as it is: code under 256 KB has
no pool, and is the same as without them. An ADR back past its reach is
an ADR and subtractions, as the far jump's address is. Forward, an `Adr`'s
address is its result, which a veneer cannot stand for: the backend's are
of return points a few instructions on, which no pool takes, and one past
its reach is an error of `Finish`. Two kinds of ADR the regular
expressions' code generator makes are kept in reach all the same: an
`AdrJump`, the address of a resume point, which the code only jumps to, is
pointed at a veneer as a branch is; and an `Adr` of a `Table` -- data the
assembler places itself, a character class's bitmap -- has the table placed
in the pool that would have taken it, as V8's constant pools are, or after
the code (`Tables`) where no pool came first. So a pattern's code of any
length assembles too.

**Workspaces.** Compiles reuse their workspace's analysis tables and
assembler storage (`jit.Workspace`, the SSA's and `mir`'s). SSA's prototype
holder chains, inlined frame states and accessor sites are copied directly
into their arenas. Their helpers allocate separate storage only for builds
without a workspace; returning the address of an input parameter would
make Go allocate that input even on the arena path. `TestWorkspaceMetadata`
checks that repeated requests allocate no heap objects after warm-up.
The register feedback's inlining cache likewise allocates an `InlineSite`
only for a successful answer; a rejected inline keeps just its asked bit.
`TestJITRejectedInlineAllocations` checks that rejected probes allocate no
site once the answer table has room. What else a compile keeps in its
workspace, and what it copies out: [What a compile
allocates](#what-a-compile-allocates).

A workspace keeps what its last two compiles needed: each compile that
ends in it is a cycle of its arenas (`jit.Workspace`'s `compiles`), and
each arena keeps chunks for the most the compile that ended and the one
before it reached (`arena.RewindAt`); `mir`'s scratch tables -- the
assemblers', the move schedule's, the exits' -- go once they hold more
than twice the most either used. So a compile repeated serves itself
from the tables the last made, and a big compile's chunks go at the end
of the next compile that needs less. Counted by the pool's cycles (the
collector's cycles and the flushes' looks), a compile far bigger than the
rest kept its chunks through every compile of the cycle after it: zlib's
in Octane, 55 to 62 MB, were kept through Typescript's run and to the
suite's end. `jit.PutWorkspace` and `jit.ReturnWorkspace` count the
compile as a workspace is given back, and its rewind -- there, or on the
worker that takes one given back unrewound -- passes that count. The pool
ages whole workspaces by its own cycle (`workClock`), which advances at
each of the collector's cycles and at each look of a runtime's flush
(`DropIdleWorkspaces`, once a second of a program's running), whichever
comes first: a pooled workspace goes after two of the pool's cycles idle,
or once a runtime's flush has looked twice with no compile giving it back
between, a flush age of the program's running idle: not at each return
to the host, of which a turn has many -- reading a result's string is one
-- and where each of Octane's benchmarks, run once, made its workspace
anew. The
builder makes an instruction's guards with a method of a value on the
stack (`ssa`'s `guarder`), not a closure it gives its helpers: a variadic
call through a func value puts its arguments on the heap. A compile's
lists are the workspace's too: the exits' descriptions, which its code
keeps, are copied out at their length, and the calls of Go whose refusals
branch to a label are scratch on amd64, as on arm64.

On arm64, the workspace also keeps the byte buffer the assembler's
instruction words are encoded into (`FinishInto`). A workspace compile's
bytes hold until its next compile;
placing the code copies them into the executable arena before the workspace
is returned. The buffer counts toward the workspace's memory and is trimmed
with its other scratch storage when recent compiles need less. Compiling
without a workspace returns independent bytes.
The arm64 table used to patch Go calls' failure branches is scratch too;
it drops its pointers to the calls' descriptions when the compile ends.

A compile in the background takes its workspace on its worker, where it
is built (or on the runtime's goroutine, where the compile is taken back),
and gives it back once nothing built in it is used: after its install has
placed the code and made its entry of it, or thrown the compile away. The
install gives it back unrewound (`jit.ReturnWorkspace`), and the worker
that takes it for its next compile rewinds it (`GetWorkspaceOnWorker`,
which takes such a workspace first; `GetWorkspace`, a compile on the spot's,
takes one rewound first): the rewind had been more than half of an
install's time on the runtime's goroutine, and handing it to a worker as a
task of its own -- the queue's lock, often a worker started -- a quarter of
what was left. A workspace given back unrewound is kept, aged and let go of
as one rewound is (the pool's last two cycles, a runtime's flush).
`TestJITRegWorkspaceBackAfterPlace` holds the order, with the code placed by
the worker and by the install from the backend's bytes, arm64's buffer.

## Native code on the register frame

**The frame.** The backend sees the register frame as its locals:
`FrameLocals` is `Regs`, so that a register is a word of the window, which
the context's `Locals` addresses in place -- the VM's stack never moves, so
native code reads and writes the frame's registers where the interpreter
does. The captured bindings' slots past them are read through their cells
(`Context.Upvalues`). The scratch slots past those live inside one register
instruction. Where one is in memory -- a run of operands an operation reads,
`new_array`'s elements, `concat`'s parts -- it is past the window: the
context's `Stack` is past the scratch slots (`ssa.Func`'s `Scratch`), and
what escape analysis leaves unmade has its homes past them, then its loops'
slots (`HomesEnd`, `LoopsEnd`). The VM's stack's top covers them while the
code runs.

**A frame a native call enters.** Register code's frame differs by who
enters it. Go's entry -- a host's call, on-stack replacement, a resumption
-- finds the interpreter's frame whole and lays the operands past every
register and the scratch slots, as above. A native call's (`callEntry`,
`tailEntry`) reserves the window's parameters alone (`ssa.Func`'s
`ParamsOnly`): the operands start past the parameters and the scratch
slots, and the registers past the parameters have no slot. The same code
runs on both: the start reads a register past the parameters as the
constant undefined, which every call makes it (ssa's `entryLoad`), not
from the frame, so that only an entry at another place -- Go's alone --
loads one. A register the code still reads or writes in memory -- loaded at
such an entry, a loop's header Go enters or a handler's a call of Go's throw
goes on at natively (`catchStub`), or a slot's address taken as a value's
source -- has a home of its own past the frame's values (`layRegHomes`); one
none of those reads has no slot at all, and a continuation that goes on
natively writes it nowhere (`noSlot`). Every access of a home's register
is its home's (`slotAddr`); Go, before it enters at a pc
other than the start, copies from the window the homes that entry's
loads read and those any place may (`mir.Code`'s `EntryHomes`, jit's
`CopyHomes`), so that the code holds no copy of its own; a native catch's
continuation writes those its handler's entry reads; and an exit
reads it there and writes it to the window (`abi.ExitFrame`'s `RegHomes`),
a home's own load always written (`ownSlot`), from the home, where it is
left lazy as a slot's own load is (an exit's `ExitSlotWord`, or a record of
the exit's code that copies the home's reference). An exit
writes the operands where the interpreter's frame has them, past every
register (`jit.ApplyExit`'s `dstStack`), as does an exit whose code writes
the frame itself, with no description for Go, its operands and its inlined
calls' frames (`recordsToGo`), and Go then makes the frame one with every
register (the VM's `jitRegExpanded`), the stack's top past them all. A
frame of code that keeps its arguments, entered natively, has its argument
area between its registers and its operands, as many slots as the call
gave arguments (mir's `argsEntry`), so its operands are found anywhere
from no slot to `abi.MaxGoArgs` slots past them; such an exit, and one
from frames inlined in it, writes them past every register too -- not
the inlined frames' windows over the caller's live registers
(`dstStack`, `recordsToGo` and its inlined first frame on both
architectures). A generator's frame is
never compact. Go's
resumption of such a
level mid-call keeps its layout (`jitRegContextFor`). A call of Go that
runs a register instruction whole on the frame runs it on a scratch window
past the stack's top (`jitRegWhole`): what it reads, writes or clears is a
register of that window, never of the frame, whose slots past the parameters
are spills and frame records (`checkCompactSlots` holds that in the
`quickjs_verify` build). The native call's frame record lies
past the frame's values and its homes (`recordBase`), as does a frame's
whose code makes no native call: the stack's top is the frame's end, and a
call Go makes from it writes its callee's record in the two slots below
the top, which would otherwise be two of its own, live. A native callee's
window starts past the record. Where a recursion is bound by the stack's
slots rather than the frame count, the depth its RangeError comes at is
what the native frames' own size gives (`TestJITSlotBoundRecursionDepth`):
each tier's frames are their own size, the interpreter's every register,
optimized code's what it keeps. V8-like: V8's
optimized frame keeps what its code reads of a value in spill slots of its
own, not in the interpreter's registers; ours keeps a home at the
register's place in the frame state, so that one code serves both entries.

**What the frame holds of the level.** The level's words move from its
context into its frame as the contexts go: its spill slots are the
frame's already (see Spill slots), each level's what its code takes. The
words a caller writes into its callee's context before the call (`This`,
`Instance`, `Function`, `NewTarget`, `TailFrame`, `FrameThis`, `Argc` and
`Args`, `GenObject` and `GenCursor`), an exit's own records and the
registers an exit leaves stay context words until the contexts go: a
caller does not know its callee's frame, whose code may change under the
call.

**Dead registers.** Native code loads the registers live at its entry and
writes the frame again only at its exits, whose records write the
registers live there; the collector scans the VM's stack whole, so what
the interpreter left in a register dead at the entry -- a call's window, a
temporary -- stayed reachable for as long as native code ran: a loop
entered at its header kept the array a method call before it had in its
window, 16 MB, past every growth of the next. Go writes undefined to the
registers dead at the entry's instruction before it enters a loop or goes
on after an exit (the VM's `jitRegClearDead`), as V8's stack slots dead at
a safepoint are no roots: not the function's or the receiver's register,
nor a parameter, which an arguments object may alias and legacy
reflection reads, nor a register a closure captures, nor any of a
suspending function's, whose generator keeps the frame. Native code never
reads such a register -- it loads none it was not entered with -- and the
interpreter writes one before it reads it, as liveness says. A live
register a loop reassigns, whose slot holds its entry value, is not dead
there; the loop's polls reach it (below).

At an exit the state names the registers live at the first of the
instructions made from the exit's register instruction, which the
interpreter runs again from its start; the dead ones hold whatever was
there. That the interpreter reads none of them is checked in three ways, by
what `bytecode.RegCode.Regs` says each instruction reads, a handler's own
reads among them (the native handlers of `inc` and `dec` step the register
they write). Every program the VM's tests lower has those registers live at
each instruction made from it (`checkReadsLive`). The tests' runtimes, and
every runtime of a `quickjs_verify` build, write a poison to the dead
registers of each frame that native code leaves, a number and an object at
reference 0 in turn (`jitPoisonDead`), and Go's handlers panic at an operand
that holds one (`checkDeadRead`). And `TestHandlersWriteOverAnything` puts a
value in each register just before the instruction that writes it, which no
answer of the native handlers, the Go table or the baseline tier's code may
tell: a handler that reads more than `Regs` lists fails there.

**Registers brought up to date at polls.** A live register a loop
reassigns keeps, in its slot, the reference it held when native code was
entered, which nothing the loop reads reaches once the register holds
another: array_push_1m's `a = []` kept the last turn's array there until
the loop ended. At a poll of a loop's back edge that Go answers with a new
budget and native code goes on after (`ssa.GoPoll`), Go writes the
header's state into the frame's registers where nothing native code still
reads is overwritten (`jit.Rehome`, the VM's `jitRegRehome`), as an exit to
the header would, and native code goes on with no exit. It does so at one
such poll in sixteen of the runtime's (`jitRehomeEvery`), so a stale
reference lasts at most sixteen budgets' run, some sixteen thousand back
edges -- tens of microseconds in a tight loop, far short of a collector's
cycle, which allocation paces. At every poll, some 150 ns each, it had
cost forEach's callback loop, a few nanoseconds a turn, 7%. The poll's call of
Go carries the header state's exit description (`abi.GoCallState`'s
`Rehome`) -- of its slots, those whose values may be references or take
one's place, a loop's counters left out, each marked as the compile
found it (mir's `findRehomes`) -- and the registers the call's routine
saved. A value is a word of its own, in a saved register, a spill slot, a
keep cell or a constant, so Go writes each frame register the word of its
value, unless that is what the slot holds or the compile pinned it, and no
order of the writes matters. A parameter the code writes to its slot where
it assigns it (`WithNodeQuirks`; `HomeParams`) is pinned: its register has
the header's value already. A `quickjs_verify`
build marks the registers the code's own stores write, and Go panics
where a poll would write one. A captured local is in no plan:
the slots an exit writes leave it out, its value being in a cell of its
own. What the header's state does not name but is live at the
poll -- a value made before the loop, held in a register of the
allocation, an object's address or a cell read from it -- the compile
follows back to what holds its objects: a frame register it is read
from is pinned, never written; a value of the state, a keep cell, a
global's, a closure's or the runtime's cell ends the way; and a phi the
state does not name, any turn's value at run time, leaves the header's
polls with nothing to write. A register whose value from entry the
state names in another register -- `const a = p` before a loop that
reassigns `p` -- is pinned too, a number as well as a reference: a later
state that names that value in its own register again (`p = a`) takes
the slot for unchanged and writes nothing there, as an exit does for a
slot's own value. The polls write no keep cell: the maps say which hold a
live value's word, and a collection empties the others ("Values and the
collector", below). Not inlined callees' frames, typed code, a generator's
code, nor a native callee's frame. Go's writes are plain, to the value stack, and native code goes on
with the words it had.

**The context block** (`abi.Context`) is what native code reaches through
its context register. Go sets the frame's addresses before every entry;
native code writes the exit record and spills, and, for a native call, the
callee's context, the next. The fields most code reads or writes -- the
frame's, how an exit left, a return's and a native call's, and the constants
-- come first, within a byte's displacement of the start; `mir` reads every
field at its offset (`abi.Off*`), never by the VM's types.

| Fields | What |
|---|---|
| `Locals`, `Stack`, `Upvalues`, `This`, `Consts` | The frame: its first slot, its first operand past the window, its captured bindings' cells, its receiver, and constants native code compares and loads. |
| `ExitKind`, `ExitPC`, `ExitDepth`, `ExitSite`, `ExitDesc`, `Ret`, `RetValue` | How the code left: the exit's kind and state, or a return's result. |
| `Records`, `Record`, `LongRecords` | An exit's records, or a native call's expanded, room for `abi.MaxRecords` (384); a call's past them in memory of their own (`LongRecords`). |
| `SpillTemp`, `Regs`, `XRegs` | A word amd64's code keeps a scratch register in, and the registers an exit's stub and the barriers' slow paths (`refStoringCall`, `elemBarrierRoutine`) save. A call of Go's routine saves them on the stack (see The register snapshot); spill slots and keep cells are the frame's (see Spill slots). |
| `BackEdges` | The interpreter's back-edge counter, which every back edge decrements and, with the runtime's credit, is the clock work is counted by. |
| `GoOp`, `GoArgs` and the call's words | A call of Go: the operation, its arguments' count and kind (see [Calls of Go](#calls-of-go)). |
| `Next`, `Prev`, `Live`, `Level`, `Base`, `Code`, `Function`, `NewTarget`, `ReturnTo`, `Args` | Native calls' levels: the contexts' chain, which Go keeps and native code never reads (`Next`, `Prev`); a level the handlers' bridge entered, or a view Go made of one (`LiveCall`); its window, the code it runs and its function object; where its caller goes on after a call Go makes (`ReturnTo`); the arguments its frame keeps. A native call takes no context of its own: its callee runs in its caller's, its own words in its frame and its record. |
| `StackBase`, `StackEnd`, `StackTop`, `StackHigh`, `HighSeen` | The VM's stack, for the room a callee's frame needs. |
| `Global`, `GlobalLex`, `LexNames`, `GlobalEpoch` | A script's global and lexical bindings, and the count of changes to the global object's table. |
| `AwaitJob`, `JobHead`, `JobCount` | Whether an async function's frame is one its await's job resumed, and the VM's job queue's next index and length, which an await that goes on in place reads (`ssa.OpAwaitReady`). |
| `TypedEpoch`, `Mega`, `Hints`, `Loop`, `Bounds`, `TailFrame` | The typed arrays' epoch, the megamorphic cache, the hint table, an array loop's index, the levels' limits (`abi.Bounds`' `LevelLimit`, `TailLevel`), and a frame a tail call gives up. |
| `CageBase`, `AllocCursor`, `AllocLimit`, `RememberObj`, `ElemBarrier`, `AllocSlow`, `ShapeTable` | The engine heap: the address its Refs count from, the bump cursor and its limit, the routines of its barriers and of an allocation past the limit, and the runtime's table of shapes. |
| `GoState`, `FrameMap` | The description of the call of Go under way, whose safepoint map a collection reads. The routine the call goes through sets `FrameMap` and clears it; a site does so itself only where the handlers may make the call and come back to it (`goLiveFlags`). |
| `LevelCellsKeep` | The block of cells the entry of a level took last, for Go's collector, which does not scan the stack the level's header is on. |

The contexts are the runtime's, one for each run of native code Go or the
handlers' bridge begins, and those past a run's Go makes its views of the run's
levels in (`jitLevelViews`), a level's as far past the run's as the level is
deep in it: 4 at first, and a chunk of as many more as there are each time one
past the last is needed, some 22 KB a context. A native call takes none. A
chunk is allocated apart and linked to the last (`Next`, `Prev`), and no
context ever moves: native code, its callers' `Prev`, and the levels Go pins
and puts off hold their addresses. How deep native calls go the VM's frames
alone limit (`Config.MaxCallDepth`, N here; `Bounds`' `DepthLimit`): a call
past it is a call of Go, which throws the interpreter's RangeError at the
interpreter's depth. A run begins in a context up to N (`jitContextsMost`), and
past that the interpreter runs the frame: Go's entries and the bridge's check
ask one number, `runCtxs`. A run d frames deep begins in a context below d, and
its levels are at most N-d past it, so views need no context past those
(`jitContextsFor`). A level Go can make no view of is then one its records name
wrongly, and the host's call ends with `ErrInternal` (`jitViewsFailed`): no
level is there to go on from or to throw at. The first chunk counts against the
JIT's budget; the rest are the native levels' stack, which the depth limit
bounds, as V8's stack is not of its code space. A runtime's first compile asks
for the first chunk's room beside its code's (`jitRegRoomAhead`): code that the
budget leaves no contexts for never runs, and a compile refused room is
deferred until the cache lets code go, where compiled code had asked for the
contexts in vain at every call and loop's check. They are given back as Go
shrinks a goroutine's stack: at each of the cache's flush ticks
(`jitShrinkContexts`), the chunks past every context in use -- below the VM's
`ctxTop`, which every run and call of Go moves past the levels it is under, or
`Live` -- and past every one native code has entered since the last tick, which
a frame's `Locals` set at its entry marks and the tick clears, are dropped,
each whole. An unwinding gives back the contexts of its levels as they end
(`jitUnwindContexts`): what Go runs to finish a level runs in the contexts past
that level's own, and what goes on in the level's own frame -- its code, stretch
after stretch, or a loop's the interpreter enters there -- in its own
(`jitLevelOut`). So a frame holds one at most, and a run at frame d begins in a
context below d. The contexts are Go's
memory. A collection of the engine's heap visits the values in those in use --
the receiver, the arguments, the result, the operands of the call of Go under
way and the registers and slots that call's safepoint map names
(`traceJITContext`) -- and no other word of them.

**The value encoding** (`abi.Encoding`) is given to the backend as data, so
that `mir` never imports the VM. A VM value is one word of `ValueSize` (8)
bytes: a float64 below `abi.NumberLimit`, and at or above it a tag --
undefined, null, booleans, the uninitialized value, a BigInt held in the
value (`ShortBigTag`) -- or a reference: a tag in the high 32 bits that says
what it names (`TagObject`, `TagString`, `TagSymbol`, `TagHeapBigInt`, ...)
over the Ref of the object. A word no value has, `abi.VirtualBase` with a home and
a count in its low bits, names an object escape analysis left unmade. The
encoding also gives the offsets of what native code reads of the heap -- an
array's class, flags, length and elements, a property table by its shape, a
typed array's view (`TypedElems`, `TypedLength`), a cell's value
(`CellValue`) -- and the addresses of the routines native code jumps to
(`CallGo`, `StoreRef`, `LeafFast`, `GoFast`, `BigFast`).

**Reading the heap in place.** Native code reads the VM's objects where they
are, through the offsets `abi.Encoding` gives, rather than through copies:
an array's elements, a property table, a binding's cell. They are in the
engine's heap, a region outside Go's, whose objects never move and which
collects nothing while native code runs: only a call of Go may collect, at
its safepoint. Nothing else changes the object graph meanwhile, which a
`Runtime` (not safe for concurrent use) guarantees. What native code reads
of Go's memory -- closures, contexts, pools, shapes, a generator -- it reads
by address too, which is outside what `unsafe.Pointer`'s rules promise; it
is sound while Go's heap does not move and something Go sees holds each. It
is checked with each new Go: `TestJITObjectLayout` pins the fields native
code reads, and the JIT's tests run under `-d=checkptr=2`.

**Values and the collector.**

- Native code holds a value whole, its word, in a register, a spill slot or
  a keep cell. The code's safepoint maps say, for each call at which a
  collection may run, which registers and spill slots hold live values, and
  a collection visits those (above, "Spill slots" and "The register
  snapshot"); and which keep cells hold a word something after the call
  reads. The collection writes undefined to every other spill slot and keep
  cell of the frame: a call's result made before a loop and dropped -- `a = f()`,
  then `a = null` -- keeps nothing alive for as long as the loop runs
  natively.
- An exit writes each slot the word of its value. The compile also follows
  where a reference was read from -- a slot, or an object's cell -- through a
  merge by a phi of its own, a shadow (ssa's `origin.go`): it tells a slot's
  own value, unchanged, from one to write. A shadow is what the compiler
  knows of a value, not a use of the place: it takes no register, and a phi
  of places that nothing else reads is not made (mir's `deadSources`). Only
  the check of a deep call's path looks at the place again (`OpJoinCheck`).
- A store of a value into an object tells the engine's heap where it may
  make an old object name a young one, and a store of a pointer of Go's into
  Go's memory tests Go's write-barrier flag first, as compiled Go does (see
  [The write barrier and the marking
  rule](#the-write-barrier-and-the-marking-rule)).
- The words it gives a call of Go in `GoArgs` a collection visits only of a
  call or an instruction Go makes whole (`ssa.GoCall`; `jitGoArgsHeld`):
  every other call of Go has made values of its operands, or is done with
  them, before anything collects. Each call says until when it
  reads its operands (ssa's `operandUse`). Go makes values of them before it
  runs any script, and a native callee has them in its frame; the operators'
  and comparisons' routine (`jitCompare`) reads the second operand after the
  first one's `valueOf`, which may have dropped the property, the element or
  the binding it came from. Such a call's operands are live across it
  (`ReadsAfterScript`), so that they are kept in keep cells where script may
  write their cells; so are those of a kind of call nothing is said of. The
  build tagged `quickjs_verify` fails a compile where one is not
  (`checkOperands`), one whose optimized code reads the template of a
  closure it does not make (`checkUnmade`), and `TestJITCallsKeepOperands` and
  `TestJITCompareKeepsOperands` ask the objects themselves.
  A call that is over leaves its operands where they are: each collection
  clears those it does not visit before it frees anything
  (`scrubJITContext`). In a checked heap such a call has words written there
  that a collection panics at (`jitClearGoArgs`).
- An address inside an object, a cell's or a property table's, is no
  reference a collection can visit, so the object must stay reachable while
  the address is used: it is the
  cell's holder (`ssa.Value.Holder`), and so on up to a frame's slot,
  while nothing is written over it. So is the function a call called of the
  cells of its captured bindings, where the call is inlined by the callee's
  code: `x = o.f(); o.f = null` may leave nothing else that holds the cell
  `x` was read from. A native call's frame record lies in the frame's last
  four slots, past every value's (mir's `recordBase`). A keep
  cell that holds a holder is live while what was read from it is (mir's
  `colorKeeps`): an exec's
  array read for its `[0]` keeps its cell past the calls after it, which
  had taken the cell for their results. A store or a call that may write
  a holder's cell keeps the reference too, as one that may write the
  reference's own does (`keepAcrossStores`): `x = o.p[0]; o.p =
  null` keeps `x`, whose cell would name another value, or be freed
  memory, for what still reads it there. Which references are
  used after each store or call is a set each (ssa's `liveStores`): a list
  where the lists are short for the function's values, else the persistent
  sets the registers' liveness is made of, which share what one store and
  the next have in common, and of which a store asks only the references
  whose cells its kind may write (`storeFilter`). A push is such a call
  for every element's cell, as a pop is (ssa's `movesElements`): with no
  room it moves the array's elements to new memory, and the array holds
  the old one no longer, so `t = a[i]; b.push(u)` keeps `t` if it is used
  after, `b` being perhaps `a`. So are the calls of Go of a sort native code
  makes (`ssa.GoNewArray`'s `NewArraySort`), which write an array's elements
  back in place. A scope's end (`ssa.GoClose`) is such a call for the cells
  of the captured locals it closes, and for no other (`closesCells`): each
  takes a fresh cell holding the same value, and the old one is the
  collector's where no closure that captured it is left, so a value read
  from the local and used past the scope is kept. Of each operation of Go
  `ssa`'s `goCalls` says what it writes (`ssa.Writes`) and whether it
  changes an object's layout, and one nothing is said of counts as writing
  and changing anything. A leaf's writes (`ssa.GoLeaf`) the VM says, by the
  leaf (`jitLeafWrites`): nothing; an array's elements, a push native code
  does not make itself; or anything, as `WeakMap.prototype.set`, whose key
  gets a property of its own, and a leaf nothing is said of. An exec that makes its
  last array again is a store of anything too. A RegExp's `lastIndex` a leaf
  writes only where a number is there already, which has no pointer to lose,
  its check refusing any other. The holders are
  found once for a compile's pass, not for each value at each store:
  mir gathers the cells a keep cell may hold as it finds the uses
  (`heldCells`) and colors from them, and the SSA's passes find the
  holder sets of the values live across stores that may be held
  (ssa's `newHolderSets`). A walk for each value at each store had made
  zlib's compiles half again as long.
- What a call's own state names is used after the call, not only at it,
  where the code may leave there once the callee has run (ssa's
  `exitsAfter`): Go makes the call, or may make it in a native call's place
  -- past the deepest context, of a function with no code -- and the code
  leaves with its answer where it threw, broke what the code depends on, or
  has the code due to be compiled again or judged slow. The exit then reads
  the state's references from where the call left them, a cell the callee
  may have written among them: the frame would have what it wrote. So a
  value whose last use the
  build folded away, `typeof y` past a guard of `y`'s type, is kept across
  the call for that exit alone. A slot of the call's window the call consumes
  nothing reads past it. Every other
  exit leaves before anything is written: a guard's, a store's, a pool's
  object's, that of a call of Go that runs no script, which Go refuses with
  nothing done, and that of a call with its frame left out, which Go never
  makes in its place. A native callee that leaves its own code has the
  caller's words found by what the call recorded before it ran. A build with
  `quickjs_verify` checks both the liveness, against a reference that decides
  each of Go's operations by name (`exitReadsRef`), and that no such state is
  left reading a cell the call may write, or one of an object only such a cell
  holds (`checkCallStates`).
- It keeps no address between entries.

## Calls of Go

What needs no frame -- an addition, a concat, a leaf, a comparison, a poll
-- Go makes from the words the code passes (`jitRegFeedback`'s `GoCalls`),
and native code goes on after it, without leaving: native code jumps to
`callGo` with the operation in `Context.GoOp`, and Go answers in the
context. As V8's deoptimization data describes a call's frame, a call of
Go's operands are a static description (`abi.GoCallState`) of where the code
keeps each value -- a register its shared routine saved, a spill slot, a
constant, the frame -- which Go reads only when it needs them
(`jit.ExpandGoCall`): a site writes little more than the description's
address.

A description says too which instruction makes the call, `PC` and `InlinePC`,
also of a call that Go makes without asking (`SetsPC` false). They cost no code
and nobody reads them but a sampled runtime's profile, which names the function
that allocates by them (docs/engine-heap-design.md, "Profiles").

**Routines of their own.** A call of Go that has a routine of its own
(`abi.Encoding`'s `GoStubs`, `abi.GoStub`) is made as V8's code calls a
builtin at its own entry with its descriptor's registers, rather than through
one entry that decodes the call: native code jumps to the operation's
routine (the VM's `jit_leaffast_*.s`) with what the call passes in that
operation's registers, and the routine calls the operation's own Go
(`jit_gostub.go`) and jumps straight back -- no description read, no
dispatch of every kind of call of Go (`jitGoDirect`, `jitHostCall`), and
none of `jitHostCall`'s frame, made for every case's locals at every call,
which had been the largest part of a small call's way to Go. Each routine
is, as `callGo` is, a function the Go function that entered the code
called: native code moves no SP and makes no call instruction, and what the
routine calls is ordinary Go. It does what `jitHostCall` does before any
operation (`jitStubEnter`): a runtime made `WithGCYield` waits while the
collector marks, a test's work at each call of Go is done. The site saves
what lives across it, as a leaf's does, and stores a loop's budget its
register counts back around it. The Math functions Go computes -- pow and
a remainder of numbers where native code's exact paths do not answer
(`power`, `remainder`), and `ssa.OpMathCall`'s functions -- take their
operands in amd64's X0 and X1 or arm64's F0 and F1, which of `unaryMath`'s
functions in RCX or R17, and give their result in X0 or F0, as V8's code
calls its ieee754 functions: Go refuses none, so the call has no
description and no refusal. A power or a remainder is no call to the
allocation, which keeps what lives across it in registers, so its call --
out of line, where its exact paths fail -- has every allocatable register
saved around the routine (`stubSaving`), in the context's `GoArgs` (above,
"The register snapshot"), and goes no other way; a Math function's call (`OpMathCall`) saves only what lives
across it. The other routines take what `GoFast` takes -- the call's
description, which describes no operand, and where it goes on -- and their
operands in the context's `GoArgs`, where the call's code writes them, so
that a site differs from `GoFast`'s only in where it jumps (`goStub`): a
string's `+` Go makes (`GoAppend`, `GoAdd`, `GoConcat`), a branch's
comparison Go makes whole (`GoCallCompare`), and the keyed
operations native code leaves to Go -- a property's delete, a string's or
an array's search, a read and a write by a key, the in operator
(`GoDelete`, `GoDeleteStrict`, `GoIndexOf`, `GoIndex`, `GoKeyedWrite`,
`GoHas`) -- and the calls Go makes without a frame where it can, a routine
for each kind the code knows (`GoCall`'s `GoCallSet`, `GoCallForOf`,
`GoCallRest`, `GoCallStep`, `GoCallForIn`), which makes with the frame
what it cannot without (`jitGoCall`), as `jitGoDirect` does. Go gives the
context what `ExpandGoCall` gives it but the operands (`jitStubCall`) and
makes the operation with the function `jitHostCall`'s case calls; what that
refuses goes on `Fail` bytes past, to the call's exit, as from `GoFast`.
A call of a function, a plain one's or a method's, of operands the
context holds, has a routine of its own too (`GoStubCall`, the VM's
`jitCallGo`; `JITInFast`'s way on where the handlers do not make the
call): a built-in of the realm with a native body, called at the run's
own level from a site whose learning is done, Go calls directly
(`jitCallBuiltin`), asked only what the run's judgment and the call's
end ask, as V8's code calls a builtin at its own entry; any other call --
a leaf's, a script function's, one where the runtime has the bridge's
levels to take, views standing, a wait while the collector marks or a
test's work -- goes on to `jitGoDirect`, as through `GoFast`. A
loop's call of String.prototype.slice had cost native code 52 to 57 ns
through `GoFast`; through its routine, 46 (the interpreter's, 29; a
Threadripper PRO 9985WX).

A site that learned a built-in it calls directly (`ssa.CallSite`'s
`GoWindow`, set by the VM where the site's cache holds a built-in,
`regCallNative`) hands it its operands as V8's code hands a C++ builtin
its arguments, on the stack (`ArgvMode::kStack`), not through the
context: the code writes them to the callee's window past the VM's
stack's top -- the function in its register 0, a method call's receiver
in 1, the arguments from 2, at any count -- the room checked before any
store, the call leaving without it, and the stack's high water raised
past them (`mir`'s `goWindowSite`, `goCallWindow`), and the call's word
says so (`abi.GoOpWindow`), not its count; its routine is `GoStubCall`
at every count, never `JITInFast`. Go calls the built-in on the window in
place (`jitRegBuiltinMade`), the stack's top past the window while it
runs, so that what it calls back into script lies above its operands: no
copy from `GoArgs`, and no clear after, the turn's end clearing the window
up to the high water as it clears a native callee's. The operands are
stored plainly, as everything on the value stack. Any other way
Go makes the call -- the function not the built-in, a frame inlined, the
bridge's levels, views, a wait while the collector marks -- reads the
operands back to `GoArgs` first and clears the word's bit
(`jitGoWindowArgs`, from `jitGoDirect` and `jitHostCall`), so that every
other path reads them where it always has.

What such a call's site and its built-in fix is decided when the code is
compiled, as V8's code calls a C++ builtin its feedback settled on
through its entry fixed at compile time, its target guarded first
(js-typed-lowering.cc's ReduceBuiltin; js-call-reducer.cc's CheckIf
`kWrongCallTarget`). The VM gives the site the built-in it learned
(`ssa.CallSite`'s `Builtin`, the code holding it) where the call may be
made of it without a question of the site -- a register call of no
marks, a built-in of the code's realm with a native body, none of
Math's, not bound, nor `Function.prototype.call`, nor a leaf `jitGoDirect`
makes without a frame -- and the code, a call from its own level, not an
inlined callee's, compares the window's function with it (one compare of
its word): the same, it goes to a routine of its own
(`GoStubBuiltin`, the VM's `jitCallBuiltinGo`), the built-in in the
call's description (`GoCallState`'s `Leaf`), which asks only what each
call's state says -- the runtime's bridge, views, a wait while the
collector marks, the level and its run (`jitCallLevel`), the realm, a
call in tail position's depth -- the site's learning, its tail position
and the interpreter's cache asked at its first calls and kept in the
description (`GoCallState`'s `Fixed`), which no call of the built-in
changes; the runtime's report and the compile due asked first inline
(`jitRegCompileDueMaybe`). The built-in's frame is put off
(`jitLazyNative`), its depth's room taken and the call's window named,
and made, as `nativeFrame` makes it, only where a frame at or below it is
read -- a stack trace, a callback's, a function's caller -- as V8's code
calls a builtin past an exit frame a stack walk finds. A read above every
native level's frame put off makes the built-ins' frames alone, not the
levels' below; the built-in's question of its own `new.target`
(`Constructing`) is answered by the record without a frame
(`jitTopPutOff`). Made there with its callers' levels, a call of `Object`
from native code cost Web Tooling's lebab 9 to 17% more instructions. It is V8-like, not V8's: V8's exit frame holds
the caller's pc and frame pointer alone, and a walk finds the rest from
them; here no frame pointer leads to the call's depth and window, so the
call records them (`jitLazyNative`: 68 instructions, where making the
frame had cost 96), and the record is what a walk reads. Native code does
not write the pc and the stack top itself: the routine has both at its
entry, and the record's other fields are what cost. A call of
`copyWithin` from native code went
from 1,419 instructions to about 1,300 so, of which the built-in's work
and the run's judgment of its calls of Go (kept: a loop whose calls of
Go cost more than the interpreter's leaves for it) are most. Not what
`jitCallQuick`, `jitCallOwn` and `jitRegBuiltin` asked of the site and
the built-in at every call: the call's kind and count, its marks, its
instruction decoded and switched on, the built-in's kind. A call from a
native callee's level, whose window is not the run's, the routine makes
from the run's context with the level's frame put off
(`jitCallBuiltinCallee`, `jitRegBuiltinFromRun`), not through
`jitCallGo` and `jitGoDirect`, whose questions it has answered, nor
through `jitRegGoCallFromRun`'s questions of every kind of call: the
built-in is the routine's, the call's kind, count and marks the code's,
and the built-in is called on the operands where native code wrote them,
in the callee's window in place where the word says (`GoOpWindow`), not
read back to the context first. It asks what each call's state says: the
level (`jitRegRunTopAt`), the site's learning, a call in tail position's
depth. Such a call of `Object.keys`, `String.prototype.big` or a push
and a shift four native levels down costs 230 to 280 instructions less
than through `jitRegGoCallFromRun`. Any other
function goes to `GoStubCall` and the way it went before; a site whose
learning is not settled, or whose call is deep in tail position, goes on
there from the routine too.
**The string routines.** On amd64 and arm64 the routines of a string's
`+`, of Array.prototype.join, of a string's search and of its cuts are
machine code of their own, laid from
package vm's layout by `internal/vm/internal/stringgen` and linked into
the binary (`internal/vm/stringroutines`), as the RegExp routines are
([Regular expressions](#regular-expressions)); each goes on to Go's
routine, the call as it found it, for what it does not make: for every
call where the runtime has a memory meter or a test's hooks, and for a
runtime that waits while the collector marks, while it marks. The strings
are the engine heap's: what the routines store needs no barrier of Go's, and
a string taken from a pool that a collection has made old is remembered
before a young one is stored into it (`emitAcquirePoolRef`). `RoutineConcat`
(`GoStubConcat`) joins 2 to 16 parts -- flat strings, ASCII or UTF-16,
and int32s, whose digits it writes itself -- recording the unpaired
surrogate halves at the join's ends, answers a join from the runtime's
memo of joins as Go does (`concatMemo`'s recent join and its slots), and
makes the string in the runtime's pools of strings of 16, 32, 48, 64, 80
and 128 bytes of room (`jitStringScratch`), which Go refills
(`jitStrRefillStub`); a rope, a part of `longJoinPart` bytes or more, a
number that is no int32, a join past 128 bytes and a high surrogate's
half meeting a low one's are Go's. The recent join checks each part's
bytes even when its reference matches, as the reference may have been
reused. For eight bytes or more the last comparison covers the last word,
overlapping the preceding one where necessary. `RoutineAdd` (`GoStubAdd`) makes a
`+` of two: a new string of a
string and a string or an int32, from the memo of pairs (`pairMemo`) or
made in the pools: flat where it is short, a rope of the two, from a
pool of ropes, where it is not; the prefix and the append of a site that
owns its string (`GoOpPrefix`, `GoOpOwned`) it makes the same way.
`RoutineAppend` (`GoStubAppend`) is a
loop's builder's `s += x` (`GoAppend`): every builder native code's
loops make is a string over a buffer of Go's with room to grow, or a rope
whose right part is one, marked so in its header
(`heap.StrFlagBuilding` and `StrFlagTailed`; `internal/vm/jit_builder.go`),
so that the
routine knows it at once whichever of a loop's builders it is, and the
routine copies a string's bytes or an int32's digits onto the
buffer, ASCII or not, where it has
room, with no allocation and no barrier; Go grows the buffer and starts a
builder (`jitAppend`). Where the loop's code is done with a builder, it is
frozen: a string like any other (`jitFreezeBuilders`).
`RoutineArrayJoin` is Array.prototype.join's call, a leaf
(`ssa.LeafArrayJoin`, `GoStubArrayJoin`), of any arguments, of which it
reads the first: an Array's dense elements -- flat strings, int32s, null
and undefined -- joined by "," or a flat string, made in the pools up to
128 bytes and in one allocation Go makes up to 16,384
(`jitStrRefillJoinAlloc`); a hole, an object, another number, an array
being joined (`joining`) and anything longer are the leaf's in Go
(`jitArrayJoinLeafForm`). `RoutineIndexOf` (`GoStubIndexOf`) is
String.prototype's indexOf and includes of one argument: an ASCII
string searched for in an ASCII string of up to 128 bytes
(`jitIndexOfMaxSubject`), of any form but a rope not yet made flat, as the
interpreter's native handlers search it in line, its number or boolean written
to the call's keep cell; a position, lastIndexOf, an array's search, a rope, a
string of UTF-16 and a longer subject, whose search Go's scans faster, are Go's
(`jitIndexOfStub`). Through Go, `string_indexOf` had taken 27.5 ns a search
with the JIT where the interpreter took 24; the routine takes 14.8 (a
Threadripper PRO 9985WX).
`RoutineSubstring` (`GoStubSubstring`) is String.prototype's slice,
substring and substr, leaves (`ssa.LeafSlice`, `LeafSubstring`,
`LeafSubstr`, the method in the call's op's high half): of any count of
arguments, each an integer's number or undefined, on an ASCII string that
is flat, one that Go holds, a slice of either, or a rope made flat to one,
it makes the string the built-in makes, so that what a cut is -- and what
it keeps alive -- does not depend on the tier: the empty string, the
runtime's string of one character (`Context.CharStrings`), the string
itself where the cut is all of it, and otherwise what the heap makes of a
cut (`AllocSliceString`): of 64 bytes or more and a quarter of the string
it is cut from or more, a view of the string's bytes, a 32-byte string of
its own pool (`slicePool`), and else a copy, from the flat strings' pools.
Native code allocates nothing itself: an empty pool is filled by Go
(`jitStrRefillSlice`), as for a rope, and where Go fills none the call is
the leaf's in Go. A copy of more than 128 bytes, a string not ASCII or that a
loop still builds, a rope not yet flat, which Go flattens in place, any other
argument -- a fraction, NaN, an infinity, -0, anything not a number -- and a
runtime with a meter are the leaf's in Go (`jitLeafFast`). A call of one
argument, or of an end that is undefined, is the routine's call alone; one of
two tries the one-character string first (`ssa.OpSubstringChar`). Counted in
instructions a call on a Threadripper PRO 9985WX, the routine took `slice(-1)`
from 674 to 171 and a view (`slice(3)`, `slice(0, -1)`, `substring(0, 20)`,
`substr(2, 10)`) from 950 to 1,100 to 680 to 720, of which the view's
allocation, the pool's refill and the collector's share of them are most; Web
Tooling's chai ran 26% fewer instructions an iteration and jshint 7.8%. Calls
in an inlined function's code are not the routine's (the builder makes
`OpSubstringChar` and the routine's call at the compile's root alone).

A convention of registers for the operands, as V8's descriptors have them,
would change the sites and the routines' first instructions alone.

**A leaf through call.** A method call of a leaf through the realm's
`Function.prototype.call`, `G.call(x, ...)` -- `hasOwnProperty.call(o, k)`
-- is a leaf's call of G, as V8's call reducer reduces a call of `call`
whose target it knows: the code checks the method is `call` and its
receiver G -- either not, a host exit -- and calls G with x for its
receiver and the rest for its arguments through `LeafFast`, or makes G
itself where native code makes the leaf (ssa's `windowViaLeaf`,
`ViaLeafFeedback`). The call learns G at its plain call of Go, which
applies G without a frame (the VM's `jitPlainCall`, `jitViaLeafSeen`,
`jitLearned`'s `viaLeaves`), at the code's own level, its first G only;
one that also called a function of the script's natively -- through
`call` too, learned at its exits -- stays the general way.

**Math's functions, called by Go.** A call the code does not make itself --
its site learned another function, as one of `(k or Math.max)(a, b, c)`
does -- of one of the realm's Math functions, told by the function called
whatever its name, Go makes without a frame where every argument is a
number (`jitPlainMath`, `mathOfNumbers`): a conversion could run code, and
goes the way with a frame. The first at each call of the code's goes that
way too, which fills the site's cache, from which the code compiled again
learns the function. A spread call of one, `Math.max(...a)`, Go makes so
where a's elements are numbers and iterating it runs nothing
(`jitSpreadMath`).

**On the register frame.** A call Go makes for native code -- a call's site
that has no native target, a construction, a getter or setter not inlined --
Go makes on the run's register frame (`jitState`'s `regRuns`,
`jitRegGoCall`, `jitRegGoCallOn`), as the interpreter's slow path does
(`regCallSlow`, `regConstruct`): the function, the receiver and the
arguments put in a window of their own past the VM's stack's top -- never in
the frame's, whose registers the code may still hold values in as it found
them -- and the frame's pc past the call meanwhile. A built-in of the realm
with a native body -- not bound, not `Function.prototype.call`, not one of
Math's, not one the call's marks send to `regMarkedCall` -- is called
directly in a frame of its own (`jitRegBuiltin`, `jitRegNativeMade`):
`regCallSlow`'s search of the site's
cache and the generic call would be most of what a call of `JSON.parse` or
`Object.create` costs. A call that threw, that
the runtime stopped in, or after which the code was found invalid, its exit
finishes (`regPending`, `regFinishCall`): the answer to the call's register,
or the exception to the frame's handlers, never the call made again.

**What native code makes first.** Of an instruction run whole, native code
makes what its site's feedback has it make itself
(`jitRegFeedback`'s `NativeCalls` for a whole Host, `regWholeSite`): an
object's spread by the layouts Go has copied (`ssa.CallSite`'s `Copies`;
below, "A spread's copy"), of a source with a record of its index keys of
one word too, its names
by the layouts and a copy of its record: the word, and its values, in a
record taken from the entry's pool, which Go fills
(mir's `copyProps`, the VM's `jitFillRecords`), as V8's CloneObjectIC
copies the elements' backing store -- an object pattern's rest by its
source's layout (`ObjectRest`; below, "A rest's copy"), an array's spread by a dense array's elements (`ArrayIter`), an element
appended (`Append`), a literal's field along its shape's transition
(`DefineNext`), a computed key that is a string its own (`StringSelf`,
the builder's `wholeStringSelf`), a for...of's cursor from a generator's
room (`ForOf`); what it does not make, Go makes without the frame where
that runs nothing, ahead of a run's judgment of its calls of Go and with
no level's frame made for a native callee's (`jitRegPlainWhole`): the
operations `jitRegFrameless` makes as `jitOpFrameless` makes their stack
instructions, learning the layouts' copies -- an object pattern's rest,
filling the pool of its layout's (`jitRestPooled`), a
computed key converted or defined, a literal's `__proto__`; a method's home
object set, a method defined, a literal's or a class's getter or setter
defined, private methods installed and a function named after its
key, of the closure's names -- and a for...in's cursor, a for...of's cursor
of an array -- the interpreter's last, where its loop or pattern closed it
(`arrCursor`), which native code's close gives back as `iter_close` does
(`mir`'s `iterRelease`) and the loop's last step, Go's, as `iter_next` does
(`jitStepPlain`) -- a loop's step over an array where it reads its
dense storage or is done, and a destructuring's rest of an array all in its
dense storage (`ssa.CallSite`'s `ForIn`, `ForOf`, `Step`, `abi.GoCallRest`:
`jitGoCallPlain`'s `jitForInPlain`, `jitForOfPlain`, `jitStepPlain`,
`jitRestPlain`); and on the frame otherwise. A class linked to its parent (`new_class`) and an object spread
that runs a getter Go makes on the operands with the frame (`jitRegOpMade`),
not run whole: neither writes a register, so nothing is saved and put back;
a throw goes to the frame's handlers as a call's does (`regFinishCall`). So
is an addition that is none of the marked kinds -- no append, no BigInt
reuse -- in code that is not typed, with no cells of its own open and no
handler at the instruction: Go adds the two operands passed by the
interpreter's addition with its feedback (`addMark`), a conversion's
`valueOf` or `toString` running with the frame, and gives the sum to the
call's keep cell, or, where native code cannot go on, to the
instruction's register at the exit, the conversion not run again.

**A spread's copy.** The layouts say which of the source's slots hold the
values to copy (mir's `copyProps`). Each is read from its position and
appended to the target's table, with the engine heap's barrier on the
target; the target's length and its new layout are written last.
`TestJITSpreadConsecutiveSlots`.

**A rest's copy.** What the rest of an object pattern, `{a, ...r} = o`,
holds is fixed by `o`'s layout and the keys left out, so the VM keeps, on
the side of the source's layout, up to four such rests
(`restLayout`, `shapeSide.rest`): the strings of the keys, the layout
the rest reached, which slots it copied, and a pool of objects of that
layout. Native code (mir's `restMake`) finds the one of the operands'
strings, by address, and of the realm's Object.prototype, takes the pool's
next object and copies the values to it: the source's first slots in
succession where the entry says it is those (`abi.RestBlock`), or each from
its position; an object a collection made old while it was in the pool is
then remembered once for them all. It leaves a source with side fields, a layout with no
such rest, more than `abi.RestMaxKeys` keys and an empty pool to Go, which
makes the rest and fills the pool, so that one call of Go serves up to
`abi.PoolCapacity` rests. V8-like: V8 keeps a spread by its source's map so
(CloneObjectIC), and makes a rest in a builtin that copies key by key.
`TestJITRestByLayout`.

A call whose arguments are an array's elements, `f(...a)` (`call_spread`,
`ssa.CallSite`'s `Spread`), is a forwarding call (`Forward`) of the
functions its code learned: `mir`'s `spreadArgs` checks, before the call
writes anything, that a is an array of at most `abi.MaxGoArgs` elements
that iterates as the intrinsics do (`iteratesPlainly`) -- not asked of an
array the register code made for the call -- and leaves the elements'
address and count in the context, from which the callee's parameters and
kept arguments are written (`givenArgs`) as a forwarding call's are from
the frame's. An array with holes has its elements copied to the context
first, undefined for each hole (`spreadHoles`, out of line), the code
depending on the realm's no-elements protector. With `WithNodeQuirks` a
sloppy function that has an `f.arguments` stays Go's to call (`callSite`):
Go keeps the arguments, which the instruction does not say, and the array
may be written before they are asked for.
Any other array or iterable, and a function native code does not call, is
Go's from native code, never an exit: `jitRegSpreadCall` iterates and calls
of the operands the code passed, as the interpreter does of the registers',
and learns the function where native code could have handed on the array
(`jitRegForwardSeen`). A call that has once met anything else -- a Set, a
string, a generator, an array whose iterator was replaced -- is Go's for
good (`jitRegSpreadIterated`), before it was native or after, when the code
is compiled again for it, once: a call that meets both would keep its loop
compiled for the half that is native while the other half pays a call of Go
on top of the iteration, more than the interpreter takes. What is let go of
counts as learned (`jitLearned`'s `letGo`), so that the function's code for
its loops, which learned less, goes with the code it was compiled beside.
Nothing else is counted: an array native code hands on never comes to Go. A
call that throws or invalidates the caller is finished at the exit with its
saved result or exception, so the callee runs once.
`TestJITSpreadCallNative`, `TestJITSpreadCallWaysOut`,
`TestJITSpreadCallIterated`, `TestJITSpreadCallIteratedInLoop`,
`TestJITSpreadCallOtherRealm`, `TestJITSpreadCallRandom`.

**Loops' steps.** A for...of's or a for...in's step (`iter_next`, an
`ir.IterStep` native code does not make itself) is a call of Go of the
step (`ssa.CallSite`'s `Step`). Of a cursor over an iterator whose `next`
is no generator's -- the script's, a Map's or a Set's -- Go makes the step
itself: the `next` called as register code calls it, its result's `done` and
`value` read (`regStepNext`), by `jitRegStepMade`. Any other it runs as
the register instruction on the frame, as an instruction run whole is
(below, `jitRegWhole`): the cursor's register given the code's value. The
value it steps to is the call's result, or the uninitialized value where
the loop is done; what throws, or the runtime stopped, the exit at the
call finishes (`regPending`, `regFinishCall`).

**Instructions run whole.** A whole Host (`ir.Instruction`'s `Whole`) is
a call of Go (`ssa.CallSite`'s `Whole`, `abi.GoCallWhole`) that runs the
register instruction at its PC on the register frame, by the interpreter's
own handlers (`regWhole`), as V8's code calls a runtime function for what
it has no code of (`jitRegWhole`): the registers it reads are given the
values the code passed, its result, the register it writes, goes to the
call's keep cell, and what it wrote in the frame is put back -- the code
keeps values in the frame's registers as it found them -- but a captured
register of the run's own frame, where its cell holds it. It is put back
before anything decides whether the code goes on, goes to the handler of
what the instruction threw, or leaves: an exit's records, too, read a
value in the register the code was entered with it in, for
a copy in another register, and the register given the exception is put
back with the rest (`checkWholeSlots` compares every register of the
frame in the `quickjs_verify` build). In code whose
captured registers are in cells of their own, those cells are opened on
the window's registers first, each holding what it holds
(`jitRegReopenCells`), as Go has them before it runs the frame at an
exit: a cell native code gave a register at a scope's end (`cellsClose`)
is open on no register, which still holds what it held when native code
entered -- read there, every later turn's let of a loop was the turn's
the code entered at. On a native callee's frame its level's frames are
made first, as for any call of Go that runs script
(`jitRegGoCallNested`). What does not go on at the next instruction -- a
throw, a handler of the frame's that took one, the runtime stopped, the
code found invalid -- the exit at the call finishes
(`regPending`, `regFinishWhole`): the register the instruction wrote, or
the handler's, written over the exit's records, the instruction never run
again. Which instructions are whole Hosts the registers each reads and
writes say (compile's `RegAccess`): a using declaration's
`new_dispose_capability`, `add_disposable` and `dispose` among them,
whose disposal may run script, which would otherwise be host exits at every
turn of a loop with a using declaration.

**Operators that met an object.** An arithmetic, bitwise or shift operator
that met an object at an exit or a deoptimization, or by the lattice (the
VM's `jitRegObjectArithSeen`, `jitLatticeHints`; compile's `Hints`'
`WholeOps`), converts it by script (ToPrimitive, a `valueOf`), so from then
on it is a call of the comparison's routine (ir's `Operate`,
`ssa.CallSite`'s `Operate`, `abi.GoCallOperate`), which converts and
computes natively and which native code goes on after, as V8's code calls
its Add, Subtract or Multiply builtin for feedback any. V8-like: V8 has a
builtin for each operator, and ours is one routine that branches on it.
Before it is learned, each such operator leaves native code at every turn.
The call passes the operands' values, an immediate among them, and its
answer comes back in its keep cell, so it is made in an inlined frame too.
The operators with one operand, and those register code folds with another,
are a *form* of an operator of two (ir's `Form`): `++x`, `--x`, `-x`, `+x`
and `~x` convert as the left operand of `x - -1`, `x - 1`, `x * -1`,
`x * 1` and `x ^ -1` does, and of a number answer what it answers; `x++`
and `x--` are the old value by the routine, to a scratch slot, and a step
native code makes after it without a check; `(a + b) | 0` truncates the
answer; and a local's `s += x` and `s = 'p' + s` leave a string to Go, which
grows it in place. What does not take the route: an operator whose result
the same register instruction stores to a property or an element
(`add_prop`, `add_index`), whose expansion reads before the operator and
writes after it; typed code's, which meets no object; and
template literals and the `default` hint's Date, whose conversion Go makes.

**Numbers at an operator's site.** An operator whose routine a site calls
since it met an object makes two numbers itself before that call, by the test
a comparison's site has (ssa's `operateNumbers`, over `numbersFirst`; "Two
numbers first", below), and so does a branch on a loose equality before its
routine's (`compared`). One object at a site so leaves the numbers after it
native. The routine is given no two numbers of a site's own: those it
compares or operates on are what it converted, a NaN's integer, 0, among them
(nativegen's `cmpNumbers`). A remainder or a power that is not exact leaves
as an ordinary site's does. Not covered are a BigInt's operators (`GoArith`).

A site that also met strings converts them itself, where its other operand is
an immediate and it is no addition, remainder or power: a string is told by
its tag, and its digits read natively (`OpOddballF64`), beside the call
(ssa's `operateStrings`). `+s` over strings is ordinary code, and one object
among them would otherwise send each string to Go. Where the runtime runs no
feedback dispatcher, the site is taken to have met strings.

What the routine leaves, Go finishes on the values passed, from where the
routine stood (`jitOperate`): without a frame, of numbers and other
primitives (`jitGoOperatePlain`), and with the code's frame otherwise
(`jitRegOperatorMade`), where it learns what the routine needs
(`jitCmpLearn`). It marks the site by the operands as they came to it
(`jitOperateSite`), not by the string or BigInt a conversion gave: such a mark
would have Go make the numbers the site meets after it. A postfix step's BigInt is stepped in Go too
(`jitOperatorPending`), both registers written at the exit.

A loose equality's branch, `==` or `!=` (`jeq`,
`jne` and their immediates), that compared an object with a primitive
neither null nor undefined, and a relational comparison's branch -- `jlt`,
`jnge` and the rest, their immediates' and `jlt_upval`'s kind, which compare
a register with a captured binding -- one of whose operands was an object
(the right one read as baseline code's comparison reads it,
`regCompareRight`), at a host exit or a deoptimization (`jitRegCompareSeen`,
in the function's own frame or an inlined one) join `WholeOps` too, where
native code's comparison (`ssa.GoEqual`, `GoCompare`) refuses them: the
conversion may run script. The lowering keeps the branch (`boolBranch` does
not fold it into a value) and marks it whole (ir's `Whole` on a `Branch`),
and the builder makes its condition a call of Go of the comparison of its
two operands, as values (`wholeEqual`, `ssa.CallSite`'s `Compare` and
`Operator`, `abi.GoCallCompare`), which native code makes through the
comparison's own routine (`abi.GoStubCompare`), and branches on its
boolean, as V8's code calls its Equal or LessThan builtin. Where the
level has a native context (`abi.Context`'s `Region`), the routine sends the
comparison to the feedback block's builtin (the VM's `jitCompare`,
docs/calls.md, "The native Call"), which converts an object operand by the
method objects of its shape convert by -- `valueOf`, `Symbol.toPrimitive`
or `toString`, found by the comparison's caches, called by the native Call,
a frame of the handlers' pushed past the level's, or answered from its code
where it is a leaf -- and compares two numbers itself, as V8's `LessThan`
builtin's `ToPrimitive` calls `valueOf` through its `Call` builtin; what it
does not make it leaves to Go with what it did, never calling a method
twice. Go compares two
primitives, and objects that convert by `Object.prototype`'s own methods
(`jitConvertsPlain`), without a frame (`jitGoComparePlain`), and anything else
with the code's frame (`jitRegCompareMade`): the frame's pc at the branch, the
comparison made as the interpreter's slow function makes it (`regCompare`),
its registers neither read nor written nor its cells opened, a throw sent to
the frame's handler as `regCatch` sends it; there it learns what the
builtin needs -- the caches, and the level's native context
(`jitCmpLearn`). `jlt_upval`'s bound, which the lowering reads from its cell into a scratch slot before the branch, is the call's
right operand. Octane's Box2D's pair search's callback, comparing its
tree's nodes so, had left native code at each of its runs. What the
builtin leaves of such a comparison's cost against V8's -- the call, not
inlined -- docs/jit-design.md's stage 6 says. A branch Go makes whole
at an exit -- a loose equality before it is learned, or a relational one whose operands met
nothing when the code was compiled -- goes on at its target or after it,
where code has an entry only once Go has gone on there (`ssa.Func`'s
`Unresumed`, which the builder's `goMakes` decides for every branch), as
after anything else Go makes whole; a relational one that meets an object
fails its first code's guard instead. What throws or does not go on there
leaves at the call, as for any whole Host. An
inlined callee has no frame to run it on, so a callee with one lists it
among the operations it leaves to Go (`InlineCalls`) and is called rather
than inlined: PdfJS's `isEOF(v)`, `v == EOF` of a token and a sentinel
object, had left native code at each of its 300 calls in a run.

**On the frame's own state.** What reads only its operands and the frame --
an async function's `new.target`, a rest parameter's array and an unmapped arguments object of
the arguments the frame kept, `arguments[k]` and `arguments.length` of them,
the cells of code whose captured registers are in cells, a closure, a
scope's end -- Go makes from native code on the register frame
(`ssa.GoHost`, `GoArgument`, `GoCells`, `GoClosure`, `GoClose`;
`jit_frame.go`, `jitRegFrameOp`): the run's own frame, or a native
callee's, which has none of the VM's -- a stand-in of its closure, function
object and receiver, its window at its context's `Base`, cleared only of
what an earlier use left in it (`standIn`). Left to an exit: a
mapped arguments object, which aliases the registers; a native callee's rest
parameters and arguments, which its calls keep none of. A frame whose mapped
object has been given away -- a forwarder's, `f.apply(x, arguments)`, to an
apply that is not the built-in, or a reader's, `arguments[k]`, to a getter on
`Object.prototype`, either of which may keep it -- is the interpreter's from
there on: a write through the object is to a parameter, which native code
holds as a value, so no way from Go into the code takes such a frame
(`jitArgumentsAliased`, asked by `jitDriveStepBegin` and `jitRegLoop`). The
frame is marked where the object is made (`letArgumentsOut`, by
`newArgumentsObject`). One made for the frame's own reads of `arguments[k]`
alone (`newPrivateArguments`) keeps no frame from its code: the frame is
marked before the first of them that is answered by more than the object's
own plain element or nothing at all, up a chain of ordinary objects
(`readArguments`), and before an apply is given it (`regApplyArgs`). Only an
instruction of the frame itself makes the object or gives it away, and the
code has left for the interpreter before it runs, so none of the frame's code
is further up; the baseline tier's reads the frame again after each such
instruction, which its handler runs. An object that aliases nothing may have
been changed all the same, and the code hands on the arguments as they were
passed: a frame that has one is the interpreter's for as long as it may hand
them on again (`jitArgumentsMade`). A closure a
native callee makes that captures by value shares the callee's closed cells
of its registers in place of copies of them: what it takes by value is
never assigned once it is made. Where the code's captured registers are the frame's own slots,
not in cells of their own, a closure and a scope's end on the run's own
frame are the interpreter's handler's (`jitRegFrameWhole`): the closure
captures the upvalues open on the slots, the scope's end closes them.

## Native calls

A call native code has seen call a function with native code is made
natively, as V8's code calls another function's: the callee's frame is made
in the VM's stack, its context is the next one, and its code is entered
through a link (`jitLink`) that holds the function's current code, so
callers keep working when the callee is compiled again or its code is
dropped.

**The call.** As V8's callee builds its own frame, the callee's code makes
its frame and context at its call entry (`mir`'s `Code.CallEntry`), once for
all its callers -- the VM stack's high water raised past the frame only
where the context last found it lower (`abi.Context`'s `HighSeen`, which Go
zeroes wherever it lowers the high water): a call writes only what it knows
-- the function, the receiver, the arguments -- and jumps there with where
it returns to, the callee's closure and its link in registers, and the
callee's return hands the result back in registers, to where the call's
frame record says ("The frame record"). A call that gives more arguments
than its callee's parameters, or than the argument area of a callee that
keeps them holds (`abi.MaxGoArgs`), writes a window that may reach past
that frame, and raises the high water past it itself (`windowHighWater`),
as one whose callee turns out to have no call entry does on its way out
(`windowLeft`).
The call's state is a static description (`abi.CallState`),
every register the window does not hold as it is, which Go expands only
where it needs the caller's frame (`jit.ExpandCall`). Its
description names where each value's words are after the call, as V8's
deoptimization data names a frame's slots by where the code keeps them: a
spill slot or a save, a constant, the slot of the frame a value was
loaded from at entry where no instruction writes it (`ExitSlotWord`), and
a keep cell of the frame other than the call's own (`ExitKeepWord`). Of a
BigInt kept unboxed the description names the spill or save slots of its
64 bits (`ExitI64Spill`, `ExitU64Spill`), and Go makes the value. Of a state of more than `abi.MaxRecords` slots
the calls share the records of values every call finds in the same place,
by the nodes of the states' slots, as the exits' descriptions share theirs
(`ExitFrame`'s `CallTree`, mir's `callShare`): what the descriptions take
grows with the values and the calls, not with one times the other. The call
stores a record of its own only of
what is nowhere else, in a slot of its frame (`CallRecord`'s `At`,
`abi.CallRecordWordAt`). The records are decided once, after the saves and
the keep cells (mir's `decideRecords`, by `stateRecords`, the function
the call's description is made by), and the emission takes them as
decided. The words a call writes itself are in slots of the records'
own, past the keep cells and before the header: those that may be
references first, as many as any call writes, then the numbers', so that a
collection visits the first alone (the allocation's check,
`checkRecordSlots`). A record's slot is its call's alone while the call
runs, and each call's records begin again at the first. Sized inside the
saves' loop and taking their free
slots, the records had been decided twice, once for their slots and once
for the description, two walks of every call's state. A collection makes a
reference in a slot the call under way does not use `undefined`. Records are
rare: a value a call's state needs is live across it, so saved, or found
where the code keeps it; a call writes one where the state needs a word
no register keeps past it, as a super() call's. A keep
cell's address is no value of a register where no phi merges it: code
reads the cell at its offset from the context (mir's `keepCellIndex`, a
call's cell made lazy), and the allocation gives it no register. A
description that names a cell keeps it from another use while Go may read
it: the value it holds is live at the call, and past a call a join check
follows, to the check, where the check's exit expands the call's state
(`abi.ExitJoinLeft`; `colorKeeps`).

**Register functions' calls** (`jit_call.go`). A register function's
link (the runtime's `regLinks`) holds its code's call entry while it has
code native callers may call -- set as the code is compiled, cleared as it
is invalidated or dropped -- and, where it holds none, Go makes
the call from native code (`jitRegGoCall`), as a call of Go. The callee's
window is made at the VM's stack's top, past the caller's window, scratch
slots and frame (`ssa.CallSite`'s `Window`): the call writes a method call's
receiver to its register 1 -- or a plain call's undefined or global object,
an arrow's captured this, for a callee that reads it -- and the arguments
from 2, undefined in its parameters past them; the function to its register
0 only where a callee reads it (`ReadsFunction`, the front end's
`FrameCallee`: its code reads it, its home object or names it), or the call is
generic, through Function.prototype.call or apply, or a super(). A call that
leaves it out describes, in its state, the function object each of its
checks finds (`abi.CallState`'s `Callees`, 0 for a closure checked by its
code, whose object the checks keep in the context's `CallCallee`), and Go
gives a frame it makes of the callee's level that one, written to the
register too (`jitRegLevelCallee`, `jit.CalledFunction`), where its closure
is the level's -- past a call in tail position that gave the frame to
another, whose call wrote it, the register's. In a function that does not
read it the register is live nowhere, or its code would keep the word the
window had there and its exits write it over the one Go gave the frame: the
VM's tests check it of every program they lower (`compile.LiveCheck`). The
word for a closure checked
by its code is the object's Ref, no value: past such a call nothing need keep
the object, so it is compared with the address of the object the level's
closure was allocated with before anything is read through it
(`jitCalledObject`). The call checks
the room for the callee's window, or for its arguments where they are more
than its registers (`CallSite`'s `LocalCount`): one check of a constant,
the VM's stack's top it leaves kept for the window's address where the call
has one function. What the callee's code takes past its window -- its
scratch slots, its loops' slots, its objects' homes -- is its compile's,
no constant of its function, so the
contexts' `StackEnd` is the VM's stack's length, as far as it is committed
(docs/calls.md, "The stack's room"), less the most any register
code compiled takes past its window (the VM's `regRoom`,
`jitStackRoom`), written in every context before a code that takes more is
callable: its frame fits past any window the check found room for. A call
that finds none has Go commit more of the stack and is made again (`mir`'s
`noRoom`). The room past a code's window counts the room its exits write its inlined callees' frames and its
loops' slots to (`ssa.Func`'s `FrameRoom`), so that no inlined call checks
the stack (see [Inlining](#inlining), "The frame's room"). The
link's room (`LinkFrame`) is what Go's entries make. The call's state leaves out the window's
registers the call consumes (`ssa.Value`'s `Consumes`): those the
interpreter's frame does not read past the call, normally or at a handler
(`ir.Program`'s `LiveAt`), and the result's -- a callee that leaves native
code is finished from its own frame and the caller goes on past the call, so
no frame Go makes of the caller reads them, and the call stores no record of
them. The callee's code makes its frame at its call entry: its context the
caller's next, its bindings past the parameters undefined (`Func`'s
`InitEnd`, the register code's `Inits`, as the interpreter's call makes
them) -- not its temporaries, which it writes before it reads them -- its
stack's top past its window, scratch slots and frame (`Func`'s `Scratch`).
The result comes back in registers to the call's keep cell and register.

**Which calls.** The feedback says which functions a call makes natively
(`jitRegFeedback`'s `NativeCalls`, `regCallSites`): the one its site's cache
holds (`regCalls`); for a method call, the methods its `get_method_w` read's
cache saw for the other shapes it met (`jitRegSeenCallees`), learned from
the first compile; and those the code learned it calls at its calls of Go
and at its exits (`jitRegCallSeen`), up to `jitCallTargets` (4) -- a call
that knows none of its functions, not a construction, settled: those met in
its first `jitCallsToInline` calls of Go decided together, the code compiled
again once for them (`jitRegCallSettling`), and a call that leaves at a host
exit for a function an earlier exit there taught the code, which it was not
compiled for (its entry's `targets`), invalidating the code, the interpreter
running the function until it is compiled again with it
(`jitRegCallRepeats`): left valid, it left at each such call until its loop
was judged slow for it -- each checked by its object, or, a closure its
maker makes anew -- another object of a function the call has called -- by
its code (`ssa.CallSite`'s `ByCode`), where the function runs register code
of the form's own layout of the runtime's realm, and its frame is one the
call path makes as a call's (not a class's constructor, nor one that shares
a derived constructor's this). A call no run has made -- its site's
cache empty, its shared feedback none, nothing learned of it at an exit or
a call of Go (`jitCallCtx`'s `unfed`) -- is compiled, in the function's
own frame, as a deoptimization (`ssa.CallSite`'s `Unfed`, a `GuardExit`
block among `ssa.Func`'s `UnfedGuards`), V8's soft deoptimization at a
call of insufficient feedback: the interpreter makes the call, its cache
learning the target, and the function is compiled again on its own budget
(`jitRegUnfedSeen`), rather than Go making the call from native code to
learn the target and compiling the code again for it. The call is noted
(`jitLearned`'s `unfedCalls`), so that one the interpreter learns nothing
of either -- of what is no function, or of a bound function on the Go
table, whose misses note nothing -- is a call of Go at the next compile,
not a deoptimization at each. A site whose function a turn's end kept
weakly and the collector took since ran all the same (`jitFeedRan`, from
the site's tag `regSeenDied`), and so did one whose cache a collection of the
engine's heap emptied, its function dead (`regCallDied`): what the code is
compiled with does not depend on when either collector ran. An inlined callee's copy of such a call
makes the call of Go still. A construction is such a call too: the
interpreter fills `new_w`'s cache only for a base constructor of its own
register code and a derived one, and notes any other construction it
makes -- a built-in's, a class's with fields -- on the site's shared
feedback (`regNewRan`, `jitFeedNew`), so that one that ran is fed and only
one no run has made deoptimizes; without the note, every first compile of
code that constructs a `Map` or an `Array` had deoptimized at it. A callee that keeps its arguments -- reads
`arguments`, has a rest parameter -- is given them and their count in its
context (`ssa.CallSite`'s `FrameArgs`, `mir`'s `windowArgs`), which its
entry copies to its frame's argument area past its registers (`argsEntry`,
the count to its header's `abi.LevelArgc`), where its reads of them are
answered from. A callee of no parameters, whose registers are its
function's and its this alone (`callRegs` 2), has its area where its
caller's window has the arguments already: its caller writes no copy to
the context and gives the count with `abi.ArgcInPlace` set, which its
entry takes off for the header and which tells it to copy nothing. The
caller asks the callee's `Params` (the site's, or its link's `LinkParams`
for a generic call), the callee its `callRegs`: the same count, as a
register code's frame a native call enters reserves its parameters alone
(`ssa.Func`'s `ParamsOnly`, which only a program built by hand, with no
registers, lacks). Go, which never reads
such a count's arguments from the context's `Args`, finds the count
past them there and reads the area instead (`jitArgArea`). The reads are
answered by native code itself, `arguments[k]` of
an index below their count and `arguments.length` while the object is not
made, as V8's code reads an arguments object it never made from its frame
(`mir`'s `argRead`, the value to the read's keep cell); by Go otherwise (`GoArgument`: a key that is no
index of them, the object made -- an unmapped one's dense element and its
own data length Go reads, as the interpreter's read would with nothing run
(`jitArgumentMade`), anything else leaving -- the frame Go entered the
code with, whose context holds no call's arguments, and a sloppy function's parameter
its object would alias read as the code has it, `ArgumentParams`, which
`jitArgument` reads: the registers from `ParamBase`, 2, past the function's
and its this, live at each read of the arguments, for the object the
interpreter makes at an exit reads them). EarleyBoyer's `sc_list` and
`sc_append`, native callees that read their arguments in a loop, had called
Go at each read, 86% of Earley's calls of Go on a native frame, each finding
the callee's level. Its rest parameter's array and an unmapped arguments
object are made from them by native code itself, as V8's code allocates
them inline from its frame (`ssa.CallSite`'s `Made`, `mir`'s `frameMade`):
the next of a pool of the site's (`jitRegFeedback`'s `FrameMade`) --
`new Array(n)`'s arrays of its room, or arguments objects of their
allocation's room for 2, 4 or 7 elements, each with the realm's unmapped
arguments objects' properties -- the arguments written into it and their
count its length. The pool starts with the smallest room of its kind,
four for arrays and two for arguments objects. When a call needs more
room, Go refills the pool with larger objects and native code retries
the take, as for `new Array(n)`. The elements are stored plainly, and the
heap's barrier made once for them all (mir's `heapElemRangeBarrier`).
An arguments object read as a value -- a callee's returned, one kept in
a local -- has its reads learned as V8's keyed loads and loads of length
learn their receivers (`jitArgsRead`, `ssa.ArgumentsFeedback`): an element
read that met an unmapped one reads it by its cell, as an Array's
(`ssa.ArrayOfArguments`), and a `get_length` that met one of the shapes
the realm's arguments objects have reads its own length from its table
there, a number (`mir`'s `argumentsLength`). A `get_length` learns each kind
of receiver by itself (`jitRegLengthSeen`): an arguments object as a mark
(`jitArgsRead`), a function as another (`jitFuncLength`), up to four plain
objects' shapes as the site's cases, which no mark speaks for, so that a
site is read natively for all it met and one that lost its cases, let go of
with its function's code, learns them again. A mapped object's element,
which is its function's parameter, Go reads from native code, by the
parameter's cell (`jitKeyedRead`), at a site learned as one of any
receiver's (`keyedReads`), where an unmapped one's are Go's too; an index
the object has no plain element at -- a hole, one past them, one given
attributes, which is in its property table -- leaves native code, and so
does what the shapes do not describe, a length deleted or made an
accessor. A write to a mapped object's element, which assigns the parameter,
leaves too: `GoKeyedWrite` writes no captured variable, and code goes on
after it with the variables it has read (`reloadAfterCall` is a call's
alone). An element write that met
an unmapped one, at an index it had an element at, is learned the same
way and stores over such an element in place, as an Array's (`mir`'s
`elemStore`, `argumentsOf`), as V8's keyed store handles an arguments
object's elements in bounds alone (`src/ic/ic.cc` 2591-2596): an object
frozen, sealed or given attributes for its elements has them in its
table, none dense, and a hole or an index past them leaves, Go storing
it. Each had left native code.
A mapped arguments object, whose callee native code does not have, more
arguments than an arguments object's allocation holds, and the frame Go
entered the code with have Go make them from the arguments
(`jitRegFrameArgs`); and the frame Go makes of its level is given them
(`jitRegPushLevel`). Or the callee is inlined (see
[Inlining](#inlining)). A forwarding call, `f.apply(x, arguments)` of the
realm's `apply` (`apply_args`, `ssa.CallSite`'s `Forward`), is made so too,
of the functions the code learned it forwards to at its calls of Go, settled
as a call's functions are: those met in its first `jitCallsToInline` calls
decided together, up to `jitCallTargets` (`jitRegForwardSeen`,
`jitLearned`'s `callSites` and `settling`), the window's receiver its own,
its function f only where a callee reads it, as a plain call's
(`windowCallees`), its parameters the frame's arguments from its context
(`mir`'s `windowForward`), which a function that forwards has there -- given
at its entry from Go, or by its native caller -- so that prototype.js's
`Class.create` constructors, as Octane's RayTrace makes every object, are
constructed natively, their forwarding call native too. The interpreter's
`apply_args` feeds the settling as well (`jitRegApplyMet`), so that a
forwarder's forward is settled before its first compile, and a caller may
inline it with its one function; such a forwarder, called by a register
frame whose function warms toward a compile of its own, is not compiled
on its own budget (`jitRegForwardWaits`): its budget is counted again for
the caller's compile, which takes it as its callee, until the caller's
warm-up is over -- code of its own, a refusal, a compile queued in the
background, one put off for want of room, a deoptimization since the wait
began -- after which it is compiled on its budget as any function. Past as many
functions as it calls natively, register code's forwarding call calls any
other function through its link, as a generic call does (`genericCheck`):
its parameters, as many as its link says, the frame's arguments
(`mir`'s `genWindowForward`), as V8's `CallForwardVarargs` of a target
its feedback has not seen goes through the generic `Call` builtin -- each
initialize past its four had been Go's, Class.create's forwarder in
RayTrace calling Go some 100 times a run; and a function that keeps its
arguments (its link's `abi.LinkArgs`) all of them and their count in its
context, copied from the forwarding frame's (`mir`'s `frameArgsCopy`), as
a call compiled for it is given them (`FrameArgs`), so that its reads of
them are answered as at any native call -- as V8's `Call` makes any
function, whose code builds its arguments object or rest parameter from
the arguments its caller pushed and their count
(`EmitFastNewSloppyArguments` and its kin, through
`GetFrameWithArgumentsInfo`). Such a function, met before it had code,
was past the targets the forward had settled on for good: Go's at every
call, whichever order a program met its functions in. Any other f -- a
function a generic call does not make, one with no code yet, more
arguments than the context holds -- is Go's
from native code (`jitRegForwardMade`), from the arguments in the context:
`Array.apply(null, arguments)` without a frame or view (`jitForwardPlain`,
reading a native callee's arguments directly from its frame's argument area). A method
call of the realm's `Function.prototype.call`, `G.call(x, ...)` --
TypeScript's `_super.call(this, ...)` -- calls G natively: learned at its
calls of Go (`jitRegViaSeen`), the call checks the method is `call` and its
receiver G (`ssa.CallSite`'s `Via`) and writes G's window from G, x and the
rest, a G that keeps its arguments given them past x in its context
(`FrameArgs`, `windowArgs`); never inlined. An arrow G that reads no this
is called so too, x in its register 1, which none of its code reads; the
frame Go makes of its level has the this the arrow captured, as the
interpreter's call gives it, which a stack trace's `getThis` shows
(`jitRegPushLevel`). Such a site that has met more
than one function, or one native callers never call, is made by Go from
native code (the VM's `nativeCalls`), as a call it learned nothing of is:
native code calls it of its one function alone, and had left native code
at every call of another. A receiver to coerce at a
register call -- a sloppy G given null -- has Go make the call from native
code rather than leave. A call that meets any other function leaves native
code for Go, which learns there what to call next -- a call in tail position
too, which Go makes at the exit as the interpreter's `tail_call` does
(`regWholeTail`): the ordinary call while the stack is shallow, the frame
given to the callee or given up deeper. A call that has met `jitCallTargets`
functions calls any other through its link, as V8 makes a megamorphic call
through the code the function points to (`ssa.CallSite`'s `Generic`, `mir`'s
`genericCheck` and `genWindowSetup`): a closure of the caller's environment
and realm whose template's hint names its function's register link
(`regHint`, `abi.HintTable`), whose link's flags let a generic call make it
(`jitRegLinkFlags`, `mir`'s `genericMask`); the window's parameters past
the arguments, the link's `LinkParams` says how many, made undefined, a
plain call's receiver undefined, an arrow's its captured this; and, for a
function that keeps its arguments (`abi.LinkArgs`), the call's arguments,
read back from the window, and their count written to its context, as a
call compiled for it writes them (`windowArgsTo`) -- unless they are more
than the context holds, where the call leaves it to Go. Whether to is the
link's flag, one byte, which amd64's code tests where it is: a function
that keeps none pays that test and its branch. Such a callee is
given a link and compiled for native callers at the first call Go makes of
it past the call's targets; one with no code is Go's call. A call that met,
at an exit, a function native callers never call -- a built-in, a bound
function -- past the functions it calls natively is generic so too
(`jitRegGenericSeen`, the VM's `jitLearned`'s `genericCalls`), and is
inlined no more: Go calls such a function from native code, as V8's code
makes a call whose feedback met a built-in through its generic Call
builtin. Learned at no exit, `x.toString()` of objects and numbers left at
every number's call. A call through Function.prototype.call,
`G.call(x, ...)`, that has met more than one `G`, or a function native
callers never call, is generic so too (`mir`'s `genericVia`): its callee
checked to be the realm's `call`, `G` its receiver found through its link
by the generic check (`genericViaCallee`, `genericCheck`), its window
written as a call of one `G` writes it -- `G`, `x` its receiver, the rest
its arguments -- and a `G` that coerces its receiver given an object
alone, Go making the call of a primitive, undefined or null, which it
coerces as Function.prototype.call does. Such a site had been a call of
Go at every call: Web Tooling's acorn made 155,000 a run, lebab 229,000.
For an ordinary method call the property read may already have
checked the same receiver was an object (`methodReceiver`). Such a
receiver needs no check for coercion. A call comparing the whole
tagged word to one target can also omit that comparison if the
protected property gave it exactly that method (`methodIs`).
A construction (`new_w`) of a base constructor -- a plain
function, or a class's constructor with no field to initialize -- is made so
too, with the constructions its code learned: its receiver taken from a pool
of objects made as `regConstruct` makes one (`jitNewPool`, `ssa.CallSite`'s
`Pool`), in the callee's register 1 and its context's `This`, which the
result is where the callee returns no object. A call of a synchronous
generator function of register code whose window binds its parameters with
nothing run (end_params right after gen_entry), learned at the call Go made
of it (`jitRegGenMakeSeen`), takes its generator from a pool
(`ssa.CallSite`'s `GenMake`): the arguments written to the generator's
registers from its window's register 2 (`GenArgAt`), a method's receiver to
its register 1 too (`GenThisAt`). A construction with the realm's Array,
`new Array()` or `new Array(n)` of a length up to `abi.PoolRoomLimit`,
learned at the call Go made of it (`jitRegAllocSeen`), takes its array from
a pool (`ssa.CallSite`'s `Alloc`). A callee native callers call that has no
code is compiled at their first call of it through Go
(`jitRegNativeCallee`): a function of host operations alone is lowered
for them (`LowerRegInline`).

**A construction by code.** A construction that knows its function by the
function's code is one target however many closures of the code there are. Its
objects are from the runtime's pools of blank objects (`jitRoomPools`), one pool
for each room objects have, whichever constructions take from it: a blank object
has no layout and no properties, and native code writes on it the layout the
function the check found starts its objects from (`mir`'s `constructRoot`,
`Encoding`'s `FuncCtorRoot`), where that is of the prototype the function has
now. The layout says the pool (`shape`'s `poolRoom`, `ssa.CallSite`'s `Rooms`),
so that code compiled while the function's objects had another room takes them
from the pool of the room they have now, and each function's have the room it
needs, whatever the others of its code or its site do. A function that has no
such layout yet, or whose layout names no pool, has its next object made by Go,
which makes both (`jitCodeRoom`), so the first object of each closure is Go's;
so is every one of a room past `maxBlockRoom`.

Go learns a function's room as a pool is filled again (`jitBlankLearn`): the
filling counts as one of its first objects does, and until its own have settled
its room, those of its code's other closures say how much past the properties
its body names it is given (`closureCode`'s `ctorSpare`). A collection empties
the pools, as every pool of objects, and one that had no filling since the last
goes with a flush age (`roomPoolsIdle`).

A code whose closures construct one object each -- a class a function makes,
constructs with once and drops -- is not known so (`closureCode`'s
`freshProtos`): each object would be such a first one. The construction is Go's
then, and is learned again, once, where a closure of the code constructs a
second object (`jitCodeKept`), as a dozen classes of one code used in turn do
only after each its first.

**Derived constructions.** A derived class's own constructor is
constructed natively too, its instance from the class's pool, in the
callee's register 1 as the interpreter has it, and in its context's
`Instance`, its `This` the uninitialized value, its `Function` the class
(`ssa.CallSite`'s `Derived`); a class without a constructor of its own --
`constructor(...args) { super(...args) }`, register code that starts with
`super_forward` (`jitRegForwardsSuper`) -- with the code of the class it
extends, its prototype checked to be still that class (`Parent`), as V8
skips a default derived constructor; the callee's register 0 is then the
class extended, as its `Function` is. A frame Go makes of such a level has
the class extended as its function and the class constructed as its
`new.target`: the call's description names both (`abi.CallState`'s
`Callees`, `CalleePair`), and a stack trace puts back the frame of the
constructor that did not run (`skippedConstructor`). A constructor of any kind that reads
`new.target` is constructed so as well (see new.target below). A base
constructor's result, where it is no object, is its receiver, which the
caller reads from the ended window's register 1; a derived one's is its own.
A site that has met both kinds constructs with either, so the caller tests
the result unless every one of its functions is derived (`mir`'s
`givesReceiver`), and the `quickjs_verify` build traps where a construction
or a super() then gives no object. A derived
constructor's register code has a this slot past its captured bindings
(`ir.Program`'s `This`, the context's `This`), the binding: `this_bound`,
`check_this_init` and a `derived_ret` of `undefined` -- what `ret_undef`
makes it, `load_undef` moved to its register, which the lowering finds
(`undefinedAt`) -- read it checked, and leave to Go, which throws the
`ReferenceError`, where it is unbound; `derived_ret` of anything else is
Go's. Its `super_call` (`ssa.CallSite`'s `Super`, the builder's
`superCall`) is a window call of a parent the code learned it constructs
with at its calls of Go and its exits (`jitRegSuperSeen`), up to
`jitCallTargets` of them: the running function's prototype (`mir`'s
`superParent`, of the context's `Function`), read at every super(), is
compared with each in turn, by its object, or, for a parent of which the
super() has met a second closure of one code -- a mixin's class, made anew at
each call -- by its code (`ssa.CallSite`'s `ByCode`), the function called then
the one the check found (`superFunction`). A super() of any other parent is a
call of Go on the frame, as one of a this already bound is, whose parent
makes an object of its own before it throws; past `jitCallTargets` parents the
super() learns no more. The parent's window is made with the function
whose code runs in register 0 and the instance in 1, its context given the
instance -- a derived parent's to bind, its this unbound -- new.target and
that function (`mir`'s `windowSuper`), on both backends. The this it binds
-- the result, or the instance where the parent returns no object -- is
`super_call`'s register's, register 1's and the this slot's, stored in the
level's header. Any other
super() is a call of Go on the frame (`jitRegSuperMade`), which binds the
frame's this and the context's: one of a class that may make an arrow before
a super() (`jitRegArrowBeforeSuper`), whose binding the arrow shares, one of
a parent of fields or that reads nothing native callers construct. Go gives
a derived frame it enters the code with that context at each entry
(`jitRegDerivedContext`), and binds the frame's this from it after
(`jitBindThis`). A frame may have no instance to give: its `super()` is to
make the object (`constructUnmade`, or after a `super()` that threw:
docs/calls.md). Its `Instance` is undefined then, which a `super()` hands
to a derived parent as it is; where one of the parents it may call is a
base constructor, which would be given it for its receiver, `superParent`
checks that it is an object, and Go makes the `super()` otherwise.

A construction whose class ended in a built-in when the site learned it
(`extendsNative`) makes no object (`ssa.CallSite`'s `Unmade`): the built-in
makes its own, and one from the class's pool had been let go of. Its
instance is undefined, it takes nothing from its pool, which only marks the
site a construction (`jitPoolSource`'s `unmade`), and does not check the
class's prototype property, which the built-in's construction reads. Code
compiled so stays right for a class given another parent, whose object Go's
`super()` then makes, as does code compiled before for one with an instance.
A construction known by its function's code (`ByCode`) still takes an object.

**new.target.** Code that reads `new.target`, or makes an arrow that does,
keeps the function its construction gave it in its level's header, 0 for none
(`abi.LevelNewTarget`), and reads it there as a value (`ir.NewTarget`,
`ssa.OpNewTarget`: an object or undefined, in a keep cell of its own); the
frames Go makes of the level read the same word. A
construction and a `super()` of such a callee (`ssa.CallSite`'s `NewTarget`)
write it to the context (`abi.Context`'s `NewTarget`), and the callee's entry
takes it from there and leaves none (`derivedEntry`): the context's word is 0
at every other time, so that a call, of whatever kind of site, writes nothing and its callee finds
undefined. The `quickjs_verify` build traps at a call or a call in tail
position that finds another (`verifyNoNewTarget`). Go fills the header of
code it enters from its frame (`jitRegHeaderFor`). Inlined, a callee's is what
its call makes it: undefined, or, constructed, the function in its window's
register 0. An arrow's is its maker's, which its closure captured: native code
calls one that captured undefined alone (`MakersNewTarget`). A generator's
and an async function's `new_target` is Go's, from the frame (`ssa.GoHost`).

**Polls.** A native call is no interpreter's, which spends the interrupt
budget: the callee's code spends the back-edge budget at its start
instead (`ssa.OpPoll`), and calls Go when it runs
out, so that a native recursion meets the deadline and the memory limit.

**Levels.** No frame of the VM's is made for a native call. Where Go runs
while native callees are under way, it makes each level's frame as
`regEnterW` would -- its function, its window, past the call it makes --
from the context (`Closure`, `Base`) and the level's code, which the
context names (`Code`, `jitRegLevelAt`), as V8's frame says what runs in
it: every entry of a function's code that makes a native call's frame --
its call entry, its tail entry, where a call in tail position gives the
frame to it, and a generator's resumption -- stores the word its compile
was given for it (`ssa.Func`'s `Self`), so that Go reads a level's code in
one load, the code the level runs whatever its function's code is now. The
word is the VM's id of the code (`jitRegSelf`), an index into the JIT's
table of the entries that have code or are compiled (`regSelves`): an
immediate one store holds on amd64, where an entry's address had been a
load from the code's constants and a store at every call. An id is taken
for a compile and given back once the code is closed (`regClose`) or the
compile made none, and taken again first, so that the table is as long as
the most entries that had code at once. The cache holds the entry, and
once it lets it go, the retired code does (`regRetired`) while any native
call of its function is under way (`regInUse`, `regCalled`); Go reads the
id only while the context's call is (`LiveCall`), and checks that it names
an entry of the context's function (`jitRegCodeNamed`, a panic in the
package's tests). `TestJITLevelCodeLetGo` lets the code go under its
levels with the collector at work, and `TestJITSelfIdsGivenBack` holds the
table to the entries with code. A native call's context that names no
code of its -- Code 0, an id given back, another function's -- is a breach
of that rule, which Go answers with care: it counts each read
(`regUnnamed`, which `-jitreport` prints and `jitdiff` fails on) and
panics in the package's tests (`selfStrict`); the walk visits the level as
one it does not know, every function called while it stands, so that
nothing is closed or let go of (`regCalled`, `regCalledFns`' `all`); an
install waits (`regUnnamedLevel`); and a walk that gives frames
(`jitRegChain`, `jitRegLevelAt`) ends there, making no frame of a guessed
code. `TestJITUnnamedLevelHoldsEveryFunction` builds the breach by hand.
What Go does at a native callee's level:

- a call of Go a native callee makes (`jitRegGoCallNested`) is made on its
  level's frame, the one level Go finds the code of for the call, whatever
  the depth: the run it
  is of is the one whose native code runs now (`regRunAt`, set around
  `SSACode.Run` and `Resume`), not found by a walk down the contexts; the
  levels between the run's and the calling one have no frames until one
  of them is read (`jitLazyLevels`) -- a stack trace, a function's caller,
  through `frameAt` -- room left for them below the calling level's frame,
  so that the depth of calls is what it would be, and are then made in
  their run's realm (`jitLazyRealm`; the record holds no pointer, written
  in place, `jitPushLazy`), as below, and pinned as the call returns; a
  built-in's call none of whose levels was made, nor any other call's
  under way, drops its record and puts back the depth below which Go
  makes frames as it found it, with no walk of the levels made
  (`jitRegBuiltinPutOff`), and the code's hold ends in line where the run
  pinned the code already and its entry was not dropped
  (`jitRegLevelKept`, else `jitRegLevelRelease`)
  (`jitRegMakeLazy`, `jitRegLazyDone`, on the state's `regLazyLevels`) --
  not where Go makes a `jitIn` call's frames to read them
  (`jitInMakeFrames`), whose levels its own end pins. A call of a built-in
  of the realm with a native body at a site that learns nothing more, in
  tail position too where the stack is shallow (`jitRegBuiltinPutOff`),
  finds no level at all, as V8's code calls a
  builtin with no frame of its caller's made: the calling level's frame is
  put off with the others (`jitLazyLevels`' `top`), the built-in's frame
  pushed past their room at the depth the level's depth word names, and
  the level's caller's call -- the function it found, a construction's
  receiver, a built-in loop's frame below a callback's -- read from its
  frame record only where a frame is read (`jitRegMakeTop`); the call made
  without the questions of every other kind of call (`jitRegBuiltinMade`,
  which the run's own level's built-in calls take too). Web Tooling's
  esprima makes 158,000 calls of `Array.prototype.shift` a run, nearly
  all from native callees, each of which had found its caller's call and
  made the level's frame (levels found 350,000 a run, now 175,000); a loop
  whose native callee calls `String.prototype.slice` went from 108-133 ns
  a turn to 78-82 (a Threadripper PRO 9985WX), the interpreter's 72.
  Deeper in the stack, where the interpreter gives a frame up at a call
  in tail position (`regTail`), such a call of a native callee's level is
  made with the level's frame given up too (`jitRegGivesUp`: a call's
  frame, not a construction's, a derived constructor's or an arrow's
  sharing its this, nor a built-in loop's callback's): the levels below
  put off without it (`top` clear), the built-in's frame at the depth the
  level's had, as the interpreter's `tail_call` makes its callee's, the
  level in no frame Go makes, the result returned from the level natively;
  any other deep call in tail position it refuses at once, the call
  leaving. Native code makes that call of Go where its call in tail
  position, deep in a native callee's frame, finds no code to jump to
  and is Go's where the stack is shallow (`ssa.TailGo`, `mir`'s
  `tailDeep` and `OpTailRoom`): the prelude's `Container` index,
  `this.nodes.indexOf(child)`, had left native code 10,400 times in every
  Web Tooling tool's process, Babel's `newFn`'s `fn.apply(this,
  arguments)` 24,700 times a run (`JITTailGiven`, `-jitreport`).
  Levels among which a generator's resumption is, with its next's frame
  below its own, are all given frames for the call (`jitRegGensIn`, by the
  calling level's depth word, `abi.DepthGens`): the
  levels and frames on stacks of the state's (`regNestLevels`), allocated
  by none. A derived construction's level, and a super()'s parent's, as
  `runFD` makes a construction's: its new.target, and for a derived
  constructor its function, instance and this binding from its context
  (`jitDerivedFrame`); a write a call of Go makes with no frame
  (`jitGoCallPlain`) by the register instruction at the register pc
  (`jitRegPlainSet`);
- a callee that leaves native code -- an exit, a call of Go that threw or
  found its code invalid -- deoptimizes its own frame, and its native
  caller goes on natively (`jitRegTopExit`): Go makes the frame of the
  level that left alone, the levels below it put off as for a call of Go
  from it (`jitRegNestedBegin`, made only where a stack trace reads them),
  and finishes it from where it left, as a run of a frame's code goes on
  from an exit (`jitRegLeft`) -- a stretch of its code running in its own
  context, the view Go read it from (`jitRegTopFree`); then its caller's
  code goes on in the run's context where the call returns to
  (`SSACode.Resume`, the answer in the level's context's `RetValue`; the
  call's lazy prefix where the caller's code
  was let go meanwhile), and the levels below the caller never left native
  code: an exit's work is its own level's whatever the depth. Where the
  level may not be finished alone -- a generator's resumption among the
  levels, a callee the handlers ran
  (`ExitNative`) -- and where its caller may not go on natively after it
  -- it threw, an interrupt stops the run -- Go finishes every native level
  below (`jitRegUnwind`, `jitRegUnwindFrom` below a level it finished): each
  from its call, with what its callee answered: on in its native code where
  the call returns to, if its code is still valid, or, its call's state
  written to its window (`jit.ExpandCall`), by Go, the answer to the call's
  register or the exception to the level's handlers (`regPending`), on from
  there; and the run's own code goes on after the call the same way
  (`jitRegStretch`). Go's views of the levels at an exit are the top's
  and its caller's alone, found by the top's index in its run, which its
  depth word holds (`abi.LevelDepth`; docs/calls.md, "An optimized level's
  frame"), the levels below viewed only where Go reads them
  (`jitLevelViewsWhole`); a view Go cannot make is a panic in the
  package's tests and counted in production (`jitViewsFailed`). At a call
  of Go the run's context holds the words of the level that made it, and
  Go reads that level from its window, its header and its frame record,
  with no view: every kind of call of Go made on the level (vm's
  `jitRegGoCallFromRun`) -- a call of a function or a method, a
  construction or a super(), a property's read or write through its
  site's cache, an instanceof or a typeof, an iteration's start, step or
  result, a for-in's, a rest's, a fill's, a comparison or an operation of
  the interpreter's on the frame -- but a forwarding call's, which reads
  the level's arguments and is made first, from its frame's argument area
  (`jitForwardPlain`), an operation on its frame (`jitRegFrameCallee`,
  its arguments from its frame's argument area, not the context's `Args`,
  which hold those of whatever call wrote them last), a take of the levels
  the bridge entered (`jitBridgeOwn`), taken first, from their records,
  before any view a call makes (a take notes each level's own words,
  `jitBridgeTake`); a poll or a call in tail position
  asks only whether it is the run's own (`jitRegRunCallee`), and every
  other operation reads its operands alone. Views are made where the
  records do not reach the level -- a generator's resumption, whose record
  lies elsewhere, a call made from an inlined frame, a run the handlers'
  bridge entered -- and by a forwarding call that is not
  `Array.apply(null, arguments)`, where Go makes their frames
  (`jitGoCall`).
  `TestJITExitWorkConstantInDepth` holds an exit to one frame made, and
  four views at most, whatever the depth.
  Where a native loop runs the run's stretch, the levels are frames of
  that loop instead, finished and resumed as its frames end (vm's
  `jitUnwindBegin`; [Native code in the VM's
  loop](#native-code-in-the-vms-loop), "Unwound levels"). A view names
  its run (`abi.Context`'s `ViewOf`) as long as its level is Go's to
  finish: it is cleared where the level goes on natively in its own
  context (`jitResumeIn`, `jitRegTopFree`), where it ends
  (`jitViewEnded`), and with the run's other views where native code
  goes on or the run ends (`jitViewsGone`). Neither a context native
  code runs in nor the next free one names any: Go gives the words of a
  call of Go made in a view to the run it names. The package's tests
  check it wherever Go reads the levels, as Go begins a run and as it
  takes a level the bridge entered (`jitRunsNotViews`, `jitNextNoView`).
  A
  frame given to a callee by a call in tail position (`errRegRestart`,
  `errTailCall`) is finished as `regEnterW` finishes one, in the callee's
  native code where it has some (`regRestartRun`). A derived
  construction's result is an object, or what it throws (`jitDerivedResult`);
  a super() whose parent Go finished binds the frame's this to it, or to the
  instance (`jitSuperBound`);
- a closure a native callee makes is made on a stand-in of its level --
  closure, function object, its receiver, or, in a derived constructor, the
  binding its context holds, an arrow made before it is bound left to the
  exit -- its captures by value given the level's cells, which hold the
  values, never assigned once captured, as a copy would; one that reads
  what its maker's frame has of its
  own, new.target or the arguments (`ReadsMaker`), is left to the exit.

A call of Go from the last context, and an unwinding from it, add contexts
(`jitGrowContexts`): a recursion of native calls is
native past the contexts the runtime started with. So does an exit inside
inlined frames whose innermost state is in the last context
(`jitRegInlined`), where an inlined frame's check of the contexts past it
(`ssa.OpFrameRoom`) found too few: left there at every call, it had had
the call no longer inlined, and the closures given to the callee made;
and Go entering code whose start checks the contexts its inlined frames
take (`ssa.Func`'s `FrameLevels`) past the last (`jitRegStretch`).

While Go runs beside them, every level's code is held: the cache does not
drop it until the level is done. A level Go found the code of pins it
(`jitRegEntry`'s `levels`); one a call of Go put off holds it by its
context, which names it (`Code`), which the cache counts only when it asks
-- before it lets the code go (`regLevelsOf`) -- so that a call of Go pins
nothing for the levels below it. The function is not compiled again while a
native call of it has not returned -- a level of a native call that runs
it, as the walk of the levels finds them by their frame records
(`regCalled`, `jitScanLevels`). A level Go unwinds is no such call: its context is cleared
as Go takes it (`jitRegUnwind`), and it goes on in the code it holds,
natively where its call returns to, kept until it is done. So a recursion's
function is compiled again while Go finishes its levels, as V8 installs new
code while older frames run the old: the new code's calls through the link
enter it, and the levels finish in the old. Counted as levels instead, a
recursion's outer levels would keep it from being compiled again for what
it learned for good. The code stays the level's after the call of Go too,
the level going on in it natively or unwound by Go at its exit: the call
pins it to the run below (`jitRegPinLevel`, `goPinned`) until the run's
native code leaves. While any run's native code runs (`ctxTop`), code
native callers may call (its link) is in use (`regInUse`), the native calls
of it Go knows nothing of until they leave: the cache's flush lets it be.
Code let go of while in use -- for room, compiled again once invalid -- is
kept, not closed (`regRetired`), where a level running it still finds it,
and closed once nothing uses it (`jitRegCloseRetired`). The end of a run
that pinned code, or of a call of Go that put levels off, looks only at the
retired code that may have come free (`regDue`), so that a loop which goes on
in native code while the functions it calls are compiled again pays for each
once and not at every call: code a run has pinned is looked at once the run
unpins it (the entry counts its `pins`), and code a walk found a native call
using once fewer runs are under way than at that walk (`usedAtTop`,
`regUsed`). A run that does not leave would hold its pins for good, a level
that went on natively returning without telling Go: where the cache looks,
makes room or flushes, one walk of the levels answers for all the retired
code, and what no level runs loses its pins and is closed (`regUnpinLeft`,
whose comment lists what may still go into code and where each is seen). What
the retired code holds counts against the budget (`held`), and `-jitreport`
gives it and the most it was. The pins nest as the runs do, each run's
from its mark (`pinnedAt`) on, which the package's tests check at every
pin and unpin (`pinsCheck`). A frame Go makes
of an inlined callee a plain call called is given the receiver the
interpreter's call gives it
(`jitRegPlainReceiver`), which the inlined frame holds only for a callee that
reads it and a stack trace reads. A frame Go makes of a native level keeps
the receiver in its window's register 1 (`jitRegConstructs`): the plain
call's, which the call writes for every callee (`windowSetup`), or the one a
call in tail position gave the frame since, deep in the stack -- a method's,
which the plain call's written over it had lost. The levels and frames of a
call of Go are on stacks of the JIT's state (`regNestLevels`,
`regLazyLevels`), each call's past those of the calls under way below it.
Both backends make such a call natively, the same way (`mir`'s `call`,
`windowSetup`). At a native call the stack top is the end of the
running frame. For a plain call to one target that writes the
function itself, both backends store the function and arguments at
fixed offsets from the caller's operand register (`snapshotDisp`).
This holds even when the caller kept only its parameters or copied
its arguments before that register. Other calls keep the window
address for setup or recovery. The room check still uses the VM's
stack limit.
A method whose operands fill the window needs no window address
for setup (`windowReady`). On arm64 adjacent saves
of general registers in reach of STP and LDP share an instruction, each
slot still described separately at the safepoint.

A callee that leaves native code on more than one in `jitUnwindShare` of
its native callers' calls is compiled again while it learns, up to
`jitUnwindReopts` times, then no longer called natively (`notNative`, its
link cleared) until Go has made `jitNativeRetry` calls of it, doubled each
time (`jitRegUnwound`, `jitRegRetryNative`): its native callers make a call
of Go there rather than have Go finish their levels at each call. A poll
that unwinds the call is not the callee leaving: Go
goes on with the callee in its code as the call it was, and counts it as
leaving at the first exit after the poll that is no poll nor its return
(`jitState`'s `regPaused`); so too after an exit at a call of a function
whose template had no register code yet (`jitPauseLevel`). An exit
inside an inlined callee at a property's read or write whose site is not
megamorphic is a map check's failure (`jitRegShapeMiss`): the site learns
the shape as at a guard of the callee's own (`jitRegDeoptSeen`) and the code
that inlined it is invalidated, compiled again with the site's cases, rather
than leave there at every call. A function a call learned by its code
(`ssa.CallSite`'s `ByCode`) is given its link there, as one learned by its
object is: past the functions the call makes natively, a generic call finds
it by its hint (`regHint`).

## Inlining

**What is offered.** A plain call, a method's or a construction of a base
constructor (`call_w`, `call_method_w`, `new_w`), or a call in tail position
(`tail_call_w`, `tail_call_method_w`), offered as the ordinary call
(`jitRegCallOp`), of one function -- the one
its site's cache holds and its code learned it calls, no other, or, checked
by its code, any closure of one function whose body reads nothing of its
closure but its captured bindings (see [Closures and cells](#closures-and-cells)); of several, see
below -- that runs register code native callers may call, not the
calling frame's own function, nor an arrow, is offered with its register code lowered for
an inlined frame (`LowerRegInline`, `jitRegFeedback`'s `Inline`,
`ssa.InlineSite`'s `Window`), asked by its own register feedback, what its
sites' caches have seen added first (`jitRegSeenFeedback`), the root's keep
holding what its sites name. A getter or setter a register read or write
calls (`jitRegFeedback`'s `Accessor`, `accessorOf`) is offered the same way,
an arrow that reads no this among them, whose register 1 the receiver
fills unread (`AccessorSite`'s `Inline`), once the receiver and the
accessor are checked (`accessorOp`). A callee whose read at a megamorphic site has met a
getter on its receivers' prototypes, and receivers of more than one
shape, is not offered (`jitMegaGetter`): inlined, the read has no frame
for Go to call the getter on, and native code leaves there, the
interpreter finishing the caller's invocation, at every receiver of the
getter; called natively, its own code makes the read on its frame. A
site of one receiver shape whose cache gave up on a getter it cannot
hold -- a function's legacy arguments -- is compiled for the getter,
which checks that shape, and its callee inlined. A compile asks each call once: the builder asks the root's
calls in each of its builds, and a callee's at each call of it it plans,
and `Inline`'s and `NativeCalls`' answers are kept by the program's
instruction for the rest (`jitRegFeedback`'s `askedOf`); and every call of
one callee a compile asks of has one feedback (`jitRegCalleeOf`), but a
forwarding callee's, whose frame is its call's: its answers are its code's
and its caches', the same at each. So is a closure the function makes and only calls, or only
gives to a callee that calls it, unchecked and never made, an arrow reading
its this among them, its this the maker's (see [Closures the code only
calls](#allocation-and-escape-analysis)). A typed callee, a function of an
asm.js module, is offered so too, and taken into typed code only (see
[Typed code](#typed-code)).

**Calls of several functions.** A plain call or a method's whose code
learned it calls from two to four functions (`jitCallTargets`, V8's
`kMaxCallPolymorphism`), each checked by its object or by its code, is offered each that
would be offered were it the call's only one, and a site of no program
for each other (`jitRegFeedback`'s `InlineTargets`,
`ssa.PolyInlineFeedback`), in the order of the call's targets, each judged
alone as V8 judges each function of a call (`can_inline_function`); a
construction, a call through `Function.prototype.call`, and a call none of
whose callees may be inlined are not, and are called natively as before.
The builder inlines each it takes behind a check of the call's function
against it (`inlinePoly`): the function's object is read once
(`OpObjectOf`), the call's block branches on whether it is the first's
(`OpObjectIs`; a closure of its function, `OpCodeIs`, for one checked by
its code) to that callee's frame, else to a block of the caller's at
the call's PC that checks the second's, and so on (`planInlined`,
`fillDispatch`, blocks no loop's back edges reach), and their results meet
in a phi at the continuation. The call is judged as a whole first
(`polyFits`): small where each of its callees is, or else inlined only
where the budget holds all those its register code does not refuse
together, each priced by its size and its code's inlined bytes, with a
fifth to spare -- as V8's Finalize turns a polymorphic candidate away on
its `total_size` before it inlines any of its functions -- and turned
away whole otherwise, the call made natively as where nothing is inlined. Then each callee is a
frame of its own, judged in the call's order, sized and counted against
the budget after those before it, as V8's `InlineCandidate` inlines each
it may while the budget lasts.
One not taken -- too large for what is left, of no program, refused for a
call it cannot make -- the call makes natively past the checks of those
taken, as V8 leaves it a call in its branch: a block of the caller's at
the call's PC past the last check (`frame`'s `through`, the builder's
`through` blocks), which makes the call -- the root's native call, an
inlined callee's call from its frame -- of the functions not taken, any
other through the link (`Generic`) where the call can make it so
(`polyThrough`, its keep cell taken as the inlining is decided), and goes
on to the continuation. Those taken are not among its functions, the
checks before having sent each to its frame; what the call's first
function carried of the generic case -- `Generic`, its environment and
realm, typed code's function table -- stays with the first not taken.
Where that call cannot be made natively -- a loop's callback's frame, a
frame that makes no calls -- all are taken or none is. Where every one is
taken, the last is checked as a single callee's is (`OpSameObject`), and
a function none of them is deoptimizes the code at the root (a guard's
exit), no call in the loop it is in; but where the call's feedback has
met a function native callers never call, or more than the call holds
(its first site's `GenericMet`), the miss is a call made natively of any
function through its link (`polyThrough`'s generic call alone, its block
`Deferred`), V8-like: TurboFan's polymorphic inlining leaves the
functions it did not inline to a call with no known target in its last
branch. Where that call cannot be planned, the guard's exit stays. At the
guard's exit Go learns the function as the call's target where the call
knows fewer than four, the code compiled again inlining it with the
others; past four, or at a function it learned that the code still did
not inline, the call is made natively from then on (`notInline`), its
targets checked and any other called through its link, as a call whose
feedback met too many functions is; a function native callers never call
marks the call generic (`genericCalls`), the next compile inlining its
functions with the generic miss, and the call is `notInline` at such a
miss after (`jitRegPolyMissed`). Learned as any other guard's failure,
the call had been built generic, Go making it at every turn. In an
inlined callee, whose guards Go finishes the frames of, a call whose
functions are all taken and whose miss is no call has its last check a
host exit at the call, Go making it; one that met a function none of
those the callee's code learned for the call is (`jitRegInlineLeft`'s
`callMiss`) is a check's failure, the owner's code invalid as at a guard
of its own, the callee's own code learning the function as a target
while it knows fewer than four (`jitRegInlinePolyMissed`) -- but one of
the functions the checks take is another guard's failure there, and one
past four or one native callers never call the copy's own, learned as
such (`jitRegDeoptSeen`): marked on the callee's own call, `notInline`
or generic would be so in every caller that inlines it, those where it
meets one function too. Counted against inlining the
callee instead, a recursion's levels whose code inlined it had left at
each call of it until the last returned. A call in tail position deep in
the stack jumps to any of the call's functions' code
(`OpTailSelf`), those inlined above it too: its functions are the call's
(`nativeCalls`), not those of the call past the checks.

**Call feedback.** What a call site's handlers meet is kept for the
compiles on the site's template (`closureCode`'s `jitCallFB`,
`jit_callfeed.go`), V8-like: V8's feedback vector keeps a call's slot
through every compile and every inlined copy of its function. The
template's slots, one for each of its register code's call sites, are
made the first time one of the sites meets a second function, or a
built-in or other function native callers never call where the site's
cache held another, or a compile's call state is wired to one (below):
a site that only ever calls one function, which its cache (`regCalls`)
holds, makes none. A slot's targets are the script functions the
native call handlers' misses met there (`nativeCallMiss`'s
`jitNoteCallKind`), the cache's function before the miss among them
(`jitNoteCallFeed`) -- noted as the miss meets them, what Go's call path
then makes too (`jitNoteCallMet`), and a call through
`Function.prototype.call` from what its cache took (`jitNoteCallThrough`),
so that `regCallSlow` and `regCallThrough`, which the JIT built in
leaves as they are without it, carry no note; the Go table's misses
note none, and Go's calls from native code learn their targets as
before (`jitRegCallSeen`): up to four
(`jitCallTargets`), each held weakly, by its object and its closure; a
second closure of one function's code turns the first's target into the
function's by its code (`byCode`, with its template), as V8's slot goes
from the closure to its feedback cell, one the caller makes anew at each
run as any other; and a
call through `Function.prototype.call` keeps its functions apart (`via`).
A fifth function, the dead ones dropped first, marks the site
megamorphic (`jitFeedMega`); a built-in, a bound function or another
native callers never call marks it generic (`jitFeedGeneric`). Neither
mark is taken back, as V8's megamorphic state is not. Where V8's call
feedback holds one function or one feedback cell, and is megamorphic at
the next, a slot holds four, which a call's checks and its inlining use
as they use what Go learned. A compile reads a slot beside the site's
cache and what Go learned of the call (`callTargets`): each target is
one the call may check, call natively and inline; a megamorphic site's
call is made natively of any other function through its link
(`Generic`), and where the functions the compile knows of it are
inlined, its miss is that call (above) -- still inlined, since the
template's site is every closure's and every inlined copy's, each of
which may call one function of its own (a method that each closure made
in a loop calls on what it captured, which Babel's path checks are), as
TurboFan inlines a call whose target it knows whatever the site's
feedback says; a generic site's call of several is inlined with its
generic miss, its call of one is not inlined; and a built-in in the
site's cache is not the call's one callee (`methodCall`) where the slot
has met a script function there. A compile in the background reads the
slots as the runtime's goroutine resolved them when its snapshot was made
(`jitClosureCopy`'s `callFB`, values), never the table the runtime goes
on writing.

A slot also holds the functions Go has made the site's calls of for
`jitIn` (`seen`, `abi.JITInSeen`): the call state of each copy of the
site that a compile makes -- the root's, a loop's peeled copy, a callee's
inlined in any caller, an on-stack replacement's, the compiles after --
points to it (`abi.GoCallState`'s `JITInSeen`, set as the code is placed,
`jitWireInSeen`), so that Go learns a site's function once, not once for
each copy and each compile. A call state no site is found for gets a
table of its own. The table is Go's memory, which the call states that
point to it keep -- mir's call states are a Go slice their code holds,
which the collector scans -- and a template's slots are never replaced
while code points into them; native code reads it and never writes it.

**Calls from inlined frames.** A callee's every call is inlined in it,
made natively by an instruction of its own, or left to an exit seldom
taken; a built-in native code makes with no frame of the callee's -- a
push, a pop, a construction from a pool (`ssa.CallSite`'s `Push`, `Pop`,
`Alloc`) -- is also made from the inlined frame (`frameCall`, the frame's
`calls`), its result kept in a keep cell taken as the inlining is decided,
as a root's call's is: its checks, failing, leave the inlined level as any
of its exits does, Go finishing its frame (`InlineState`). Such a callee
had not been inlined at all -- DeltaBlue's `OrderedCollection` methods,
each a push, a pop or a `new Array` -- and its caller called it natively.
So is a call of a function that runs register code native callers call
(`frameCallable`): a plain call, a method's, a construction of a base
constructor, as V8's inlined frame calls another function. Its callee's
window is past the inlined frames' slots, which the frame takes for them
(`ssa.Func`'s `InlineCallsEnd`), and it runs in the next context, its
depth (`abi.LevelDepth`) as many frames past the next as the frame it is
made from is inlined deep (`mir`'s `callSkip`), as the interpreter's callee
would run that many frames deeper, so that the frame limit, which the
call checks against the depth (`abi.Bounds`' `DepthLimit`) -- or the
code's start for it, "The frame's room" -- is met at the interpreter's
depth. Its state describes the inlined frames it
is made from (`abi.CallState`'s `Inlines`, the innermost's kind
`abi.ExitCalled`), and an object their slots name is made (escape.go's
`inlineCallState`): Go makes their frames of it while the callee is under
way, written from the state without expanding it (`jit.CallSlots`,
`jitRegCallFrames`) -- below a native callee's level it finishes, below
the calling level of a call of Go put off (`jitRegMakeLazy`) -- frames that
only show the levels to a stack trace and count toward the depth; and,
where it finishes the caller from the call (its code invalid, or the callee
threw), the expanded state describes them in those contexts as an exit's
would (`jit.ExpandCall`), and Go finishes them as an exit's
(`jitRegInlined`), the innermost with the callee's answer, the caller's call
with the outermost's. Go finds a level's callee and caller past the marks
(`calleeCtxOf`, `callerCtxOf`). A callee with no code native callers call
Go calls from native code, as from the root's frame, on the frames it makes
of the call's state (`jitRegGoCallInlined`), the innermost's register code
and caches the call's: its answer goes to the call's keep cell, or, where it
threw or left the code invalid, to the exit native code then takes, whose
innermost frame goes on with it rather than make the call again
(`jitGoPending`'s `inline`). A function none of the call's sites is it
calls through its link once the site has learned as many as a call calls
natively (`Generic`), as a call of the root's does (`mir`'s
`genericCheck`, `genWindowSetup`), its frame made as its link says, in the
context the skips give it; one a generic call does not take -- with no
link yet, of another environment, one it does not make -- Go calls from
native code, as above, once the call has written its state, which Go
makes the inlined frames of: the check's miss goes on past the call's
checks, marked Go's (`abi.Context`'s `CallTarget`), and the generic
case's dispatch sends it there. V8's inlined callee calls such
a target through the generic `Call` and does not deoptimize: a call that
left the inlined frame at each function past its sites, and invalidated
its owner, had compiled Octane's Typescript a hundred times more, at the
megamorphic calls of its tree walkers' helpers (`this.pre(...)`,
`ast.typeCheck(this)`). Before the site has learned so many, a function
none of its sites is leaves the inlined frame and invalidates the owner
(`jitRegInlineLeft`'s `callMiss`), the target learned, as a root's call's
miss teaches its site; so does a context past the deepest. A frame Go
could not make so is no frame such a call is made
from (the builder's `noCalls`): a getter's or a setter's, a loop's
callback's, a closure the root gives, a callee that keeps its arguments or
reads its maker's this, typed code's, and any frame inlined in one.

Native call descriptions are read-only, shared by repeated asks and builds,
including from a background snapshot. The builder copies a description
only where it omits an unneeded receiver coercion.

**What the builder takes.** What a function inlines is bounded by size
alone, as V8's JSInliningHeuristic bounds it, never by a count of calls,
and in its unit, bytes of V8's bytecode, at Turbofan's bounds: a callee
of at most 460 (`ssa`'s `maxInline`, V8's `max_inlined_bytecode_size`);
a budget of 920 for all a function inlines (`maxInlineTotal`,
`max_inlined_bytecode_size_cumulative`), which a callee is taken into
only where it holds its size with a fifth to spare (`inlineReserve`,
`reserve_inline_budget_scale_factor`, the priced size rounded down as V8
casts it to an int), so that the small callees it exposes are inlined
too, and none past 4,600 (`maxInlineAbsolute`,
`max_inlined_bytecode_size_absolute`), which the reserve keeps the budget
from reaching; and past it small callees, of 30 bytes or less
with the callees inlined in them (`maxInlineSmall`,
`max_inlined_bytecode_size_small`), counted apart, up to 30,000 of them
(`maxInlineSmallTotal`, `max_inlined_bytecode_size_small_total`), as
deep as `maxInlineDepth` (`ssa`'s `inlineBudget`): a callee is inlined in
a frame inlined fewer than 50 deep, V8's `kMaxDepthForInlining`, the bound
on its nesting that keeps inlining finite -- a tool may lower it for a
measure (`ssa.InlineDepthLimit`, v8bench's `V8BENCH_JITDEPTH`). A recursion
is refused only where it is direct, a callee the function of the frame
calling it, as V8's JSInliningHeuristic refuses it: an indirect one,
f() -> g() -> f(), the compiled function among them, is inlined as deep as
the bounds allow, its calls past them made natively from the inlined
frames. At a call that is
given a number no small integer is, or gives its result to arithmetic, a
callee of 75 bytes or less by its own size is small too
(`maxInlineSmallNumbers`,
`max_inlined_bytecode_size_small_with_heapnum_in_out`;
`heapNumberCall`), as inlined the number need not be boxed. A callee is priced
by its own size and what its own code inlined when it was compiled
(`ssa.InlineSite`'s `Inlined`, `ssa.Func`'s `InlinedSize`), as V8 prices a
candidate with its optimized code's inlined bytecode, and charged its own
size alone (`inlineBudget`'s `fits`, `charge`); the calls in it are planned
once it is admitted, each against what the budget has left, a call that no
longer fits made natively from its frame. Where code for a loop alone
(`frameOnly`) gives way to the function's, a closure it inlined is priced
with at most the nested bytes it was priced with then (`FramePrices`).
Otherwise a callee compiled while the loop compiled in the background
could price itself out of the function. The snapshot takes this price
on the runtime's goroutine. The plan still checks each target and charges
each body anew. The plan takes the calls to
inline from one queue (`inlineQueue`), the root's and its callees' at every
depth, as V8's JSInliningHeuristic keeps one set of candidates: the root's
calls first; each callee inlined offers the calls in it (`planCall`), as
the calls of what V8 inlines become candidates beside the others. What
the feedback answers of a call is kept on its candidate (`inlineCandidate`'s
`k`), a root's as a callee's; the one table the plan keeps by PC is the
root's loop nesting (`inlineNesting`), which holds no pointer, so that an
instruction that is no call costs the plan 12 bytes, not an inline site's
record. A small
callee is inlined at once, as V8's is; a call that may be made natively
from its frame waits in the queue, made so until it is taken; a call that
may not -- a forward, a call of Go -- is inlined with its callee or the
callee is not. The queue gives the budget to the call that saves the most
for what it spends, wherever it is (`inlineCandidate`'s `before`). A callee's size is its register code's
estimate of its V8 bytecode's length, each operation the bytes V8's
interpreter emits for it on the average (`compile.InlineSize`,
`ir.Program`'s `Size`) -- an accumulator machine's Ldar and Star around
it, a constant folded into its user, a fused step and branch V8's step,
test and JumpLoop -- fitted to V8 14.6's lengths for the functions of Are
We Fast Yet, Octane and the micro-benchmarks, half of which it has
within 7%; a typed callee is measured by its function's ordinary code.
Each operation's estimate is read from a table by opcode, ordinary code's
and typed code's, made at the package's start from the rules
(`regByteSizes`), and a lowering takes the program's size from the sizes'
running sum it makes for peeling's bounds (`RegBytes`), whose last entry
it is.
The calls get the budget in the order of what they save for what they
spend, a call's frequency over its callee's size -- its own and its code's
inlined bytes, V8's `total_size` -- the largest first, as V8 orders its
candidates (`CandidateCompare`); a small one first; of those alike, the
call more loops hold, then a construction, then the first offered. How often
is V8's call frequency where the feedback knows it (`Frequency`), relative
to an invocation of the function compiled: a callee's call's frequency in
the callee times the callee's call's (`callFrequency`), as V8 scales an
inlinee's feedback by its call's frequency, a call counted never made
never made; a call
made less often than `ssa.MinInliningFrequency` (0.05, V8's
`min_inlining_frequency` as V8 runs: the flag's 0.15 is lowered to 0.05
wherever Maglev is on, as it is by default) for each invocation of the
function compiled is not inlined, whatever its callee's size, and is made
a native call -- by the builder (`inlineSiteAt`, `planCallback` for a
loop's callback, `planCall` for a callee's call, made natively from its
frame) and by the feedback before it offers the callee (`regCallCold`) --
as Turbofan's
JSInliningHeuristic asks the frequency before it forces a small function in,
Turbofan being the optimizing compiler Node runs (the exemption of a small
callee at a cold call is Turbolev's, which Node does not run); the
frequencies are known once the function has run 59 times
(`jitCountsEnough`); a call whose frequency is not known is taken as made
once outside the loops and more often inside one (`inlineAsked`'s `frequency`). Register code's
frequencies are what the feedback dispatcher counted (see
[Feedback](#feedback)). A callee's
throw, or a call its own code has never been seen to make, does not keep it
from being inlined: native code leaves the inlined frame there, as V8's code
deoptimizes at a call with no feedback. An inlined callee's object literal
is made as the root's: its pool (`literal`) and the definitions of its
fields (`define`) are its own feedback's, asked of its frame. Its
definitions asked of the root alone, a callee's literal inlined in a loop
had left native code at its first field at every call.

**Callees with loops.** A callee with a loop is inlined where it is small --
at most 62 bytes (`ssa`'s `maxInlineLoop`) -- and leaves nothing to
Go anywhere (`smallLoop`): a search of a short list, three property reads
and a compare a turn, a few turns a call, costs about what a native call's
sequence and entry do, and adds little code where it is inlined. That holds
for every frame an inlined callee may be -- a call, a getter or setter, a
construction, a closure the caller makes, a loop's callback -- and for the
build that inlines what callees are given (`ssa.InlineCalls`,
`InlineCallsGiven`). A larger loop, or one with a call, is inlined only
where the loop calls a closure its caller makes and gives it --
`forEach(fn)` given `(e) => e === obj` -- that closure inlined at the call
and not made (`ssa.InlineCallsGiven`). Such an arrow that reads `this` reads
its maker's receiver where it is inlined (`ssa.InlineSite`'s `LexThis`), as
V8's inlined arrow reads a context slot of its maker's; a built-in loop's
callback, which may come from any frame, and an arrow in a derived
constructor, whose this may not be bound yet, are not taken so. Elsewhere a
larger loop's call is made once for all its turns, so inlining it saves that
call spread over them, against the code it adds to its caller; what inlining
a loop can save at every turn is what the caller makes known to it, the call
of the closure it gives, and the closure, made at every call. The function
is built twice, as for a closure it only calls: a first build, where the
root makes a closure, inlines the callees that call what they are given,
leaving those calls to exits, whose states say which calls are of a closure
the root gave them, used by nothing else (`calledClosures`); a second
inlines the closure at those calls, by their paths through the frames, with
no check, and leaves it unmade -- and its own SSA checks what the first
could not see past its exits: that the closure is used by nothing but frame
states and that every such call calls it (`unmadeAlone`), the second build
refused otherwise -- but where a call made natively with its inlined frame
left out deep in the stack takes it (the frame's `tailDeep`, below): there
the closure is made first, natively from its pool or else the call leaves
at its state, never by Go's call, whose closure is made at the root's
instruction on the root's frame (`leftOutMakes`, `CallSite`'s `Deep`), and
the made closure takes the template's place in the call's operands, in
every slot of the call's state and in the slots past it, so that the
callee, an exit and the frames Go makes if the callee leaves native code
have the one object the interpreter has. Only the template its
instruction left is made so: one merged with a made one, which a second
such call or a loop's would meet, is seen, and the second build refused.
A first build does without three things its second could not keep: a path
left out, the root's own frame given up deep in the stack to a callee it
inlines, and a call of several functions inlined behind checks. It is the
code only where it found no closure to inline, left no call to an exit and
held none of the three back (the builder's `heldBack`); otherwise, with no
second build, the function is built once more as one that makes no closure
is. Where its plan already held a call of several functions back, no callee
it inlines calls what it is given and the root has no call that is no
method's -- the only calls of its own that can call a closure it makes -- it
can find nothing: it stops after its plan, and that build is made at once
(`errFindsNothing`). A loop in an inlined frame has its own header, whose state is the
frame's: its poll and its exits make the inlined frames.

**The inlined frame.** The callee's frame is its window, numbered in the
builder's slot space past every slot before it (`inlineWindowCall`) and laid
in the frame past the caller's ("Where its slots lie", below): the function,
checked to be the callee, in register 0, a method call's receiver -- an
object where the callee would coerce it -- or a plain call's undefined or
global object (`ThisCell`) in 1, the arguments from 2, undefined in the
rest; its captured bindings read in their cells (`Upvalues`); its result to
the call's register -- and, where that is a register a closure captures,
to its cell too, as a call's own result is stored (`storeCapturedAt`). A
call in tail position is inlined behind its depth check, the root's
`ssa.OpTailSelf` or, in an inlined frame, a branch on the same depth
(`ssa.OpTailShallow`, the frame's `tailDeep`): shallow in the stack the
callee runs inlined; deeper, where the interpreter gives the frame up to
the callee, the root's frame jumps to the callee's code where it has
some (its native call sites, which the call's plan does not take, being
inlined: `OpTailSelf`'s `Calls`), and an inlined frame of a call's, not
a construction's, inlined at a plain call or a method's -- whichever the
call in tail position is: the frame Go makes of the callee's level has
the function and the receiver the native call wrote to its window, and
asks of the frame's own call only whether it constructs -- makes the call
natively with itself left out (`frameCallTail`,
`InlineCache`'s `CallState`, `Value.LeftOut`) -- where a run has made
the call deep in the stack, as V8's code speculates on its feedback: the
call's site notes it when the interpreter gives the frame up there, in
every tier (`regTailRan` and the site's `jitFeedDeep`; the native
handlers' note on the site's call count, `jitCountDeep`; read as
`ssa.InlineSite`'s `TailDeep`).
A call no run has made deep has no path left out, its code nothing of the
join's below: deeper, the code deoptimizes in the frame's state at the
call (the frame's `tailUnmarked`, `OpTailRoom` with `ir.GuardExit` in an
inlined frame too), the interpreter giving the frame up, the site noted,
and the code compiled again plans the path. Code that never goes deep had paid
for the path at its joins: Octane's Gameboy, its opcode functions' calls
in tail position, 1.5%. A call of several
functions all inlined behind checks of the function (the builder's
`poly`) branches on the depth before the checks, the call made natively
with the frame left out past it (`planInlined`); one whose other
functions the call makes natively past the checks (its `through`) is not
left out, that call being the shallow path's -- but where that is the
generic call alone, of a call that inlines every function it knows, which
is planned apart from the deep path's (the frame's `missCalls`, a block of
its own, `isMiss`): made from the frame, which stays, as a call not in tail
position is, by Go too (`jitRegGoCallInlined`). Without it every function
past those inlined left native code, and after 16 the call was no longer
inlined. The call left out is described by
the state at the frame's own call -- its caller waiting for the frame's
answer, which is the callee's -- and its callee's level takes the
depth the frame's would have (`mir`'s `callSkip`), so that the frames
Go makes of it, at an exit, a call of Go or a stack trace, are the
interpreter's, the given frame not among them. A call that has met more
functions than it holds (`ssa.CallSite`'s `Generic`) calls one past them
through its link, as a generic call from the frame does (`mir`'s
`genericCheck`): left out, Prefixes' normalize, of autoprefixer's many
Declaration classes, had left at each function past those it held,
11,700 times a run over eight of Web Tooling's tools. Every way that
call is not made natively -- a callee without code native callers call,
a check that fails, a function the generic check does not take -- leaves
at the frame's own state at the call, where the interpreter gives the
frame up itself, never through a call of Go, which would make the frame,
nor through the handlers' `linkIn`, which no level left out reaches. The call made natively goes on at the join with the
frame's code where the stack is shallow -- unless a value escape analysis
keeps out of the heap meets it there: escape analysis drops that path as
it drops an entry's (its `deepJoin`, `syncEntries`), the call returning to
the code's lazy exit instead (`InlineCache`'s `LazyReturn`, `mir`'s
`tailReturn`), Go going on in the interpreter at the state it is
described by with the callee's answer (`abi.ExitLazy`). An object a
construction makes in the frame had met the call's result at the join's
phi and been made on every path. An object the frames
the call leaves in place name is made at the call, on its path alone
(escape analysis's `leftOutState`), and the path dropped too, for the
object made there would be made at the join, where the frame's code had
not made it. A value read from a cell that is live across the call,
which the call may write, is not kept where it is made for the call, as
for another store (`ssa`'s keep.go), which would keep it on every path,
the shallow ones too -- a red-black tree's lookup, its comparison's call
in tail position inlined, had kept six values each time round its loop:
the keep analysis copies such values on the call's path alone, into keep
cells of their own before the call, and checks them past it (`ssa.OpJoinCheck`,
`mir`'s `joinCheck`): where each value's origin still holds the
word copied, the path goes on at the join, the values read there as
anywhere; where the callee wrote one, the path leaves by the lazy exit's
routine with the callee's answer (`abi.ExitJoinLeft`, docs/calls.md's
"The lazy exit"). A path whose copies do not fit in the keep cells left
is cut, as escape analysis cuts one. The call's block is laid out after
the function's others (`ssa.Block`'s `Deferred`, `mir`'s `emitOrder`), as
V8 lays out its deferred code. The state it is described by is made of
its own `State` once the passes are done (`ssa.Func`'s `Finish`,
`callStates`), the build only marking the call (`InlineCache`'s
`LeavesFrame`): a state the build made had named values the passes
removed from the call's `State`, which the verifier now checks. A callee whose body is a call in tail position --
typescript's `inYieldContext() { return inContext(4096) }` -- is so inlined
with its call by its callers, and may never be compiled on its own: what
`jitdiff` reports of it as never compiled is that.
Deep calls in tail position in inlined frames had
left native code at every call, their callees then judged to leave too
often: in three runs of Web Tooling's tools, the exits at calls in tail
position went from 545,000 to 201,000 in acorn's and from 315,000 to
212,000 in typescript's. Asked to be of the call's own form and of one
function, they had still left native code 18,000 to 38,000 times a run of
each tool: autoprefixer's Prefixes normalize, a call of several classes'
normalize inlined in its checker, 13,800 times in every tool, and
typescript's isExpression and getNodePos, inlined at method calls and
calling functions plainly, 9,300. A push or a pop native code makes
itself (`ssa.CallSite`'s `Push`, `Pop`) in tail position is made as any
call at any depth, in any frame (the builder's `framelessTail`): it runs
no script and makes no frame, so the frame the interpreter gives up is
none Go reads, and a failed check leaves at the call. uglify-js's
`pop_node`, `this.stack.pop()` inlined, had left native code 18,000 times
a run. An inlined accessor's window is its function, from a
cell (`InlineSite`'s `FunctionCell`), the receiver and a setter's value, a
getter's result the read's register. A construction's receiver is taken from
the pool of the objects its code learned it makes, kept in a cell, in
register 1, which is the result unless the callee returns an object, a
function or a proxy: what each of its returns gives is asked as the code
runs, by its word alone and with no exit (`constructed`, `ir.TypeReceiver`),
as V8's inliner selects between the two (`JSInliner::ReduceJSCall`), and is
the receiver with nothing asked where the build knows it to be the
receiver, or undefined or another primitive. So a constructor compiled to a
function that ends `return _this`, or `return
_possibleConstructorReturn(this, ...)`, is inlined as any; an exit before
the choice leaves the return to Go, which makes it. A derived class's
constructor, whose receiver is its parent's to make, is never inlined.
Every state inside an inlined register callee
holds its register 1, live or not, which names the inlined frame's receiver
(`InlineState`'s `ThisSlot`): Go makes a construction's result of it where
it finishes the callee, and the frame it makes of the level has it as its
this, which a stack trace names the frame by -- the function the frame has
is the object the code inlined it for, from its description
(`abi.ExitInline`'s `Callee`). The atomicity rule holds in it as in the root: an exit
inside it runs its register instruction whole again (`atomicInstruction`,
each frame's `readCalls`). Its own calls are asked the same way, of its own
caches and what its code learned, and inlined in it in turn.

**Where its slots lie.** The build numbers the slots of every callee it
inlines, and of every loop it makes of a built-in's call, apart, so that a
slot's number names one variable throughout the function: the frame states
and the passes go by numbers. The frame needs no place for each. Of the
callees inlined at different calls of one frame one runs at a time, and a
frame state inside one names its slots and its callers' alone. So a callee's
slots lie right past its caller's -- a loop's callback's past the loop's --
where that caller's other callees have theirs too, and the homes of the
objects the code does not make past the deepest callee's (`PlaceSlots`,
`EndSlots`): a frame holds what its deepest chain of callees takes, not the
sum of them all, and a recursion takes the less of the VM's stack a level.
`ssa.Func`'s `SlotAt` is a number's place, and whatever the code writes in
the frame or tells Go of it is at places: an exit's records and
descriptions, a call state's records, the words that name homes, a level's
`Base` and the loop's mark in the level's header, and `HomesEnd`,
`LoopsEnd`, `InlineCallsEnd` and `FrameRoom`. Go counts from those and knows
of no numbers. A program with no register frame, whose slots have each their
kind throughout the code, keeps places and numbers the same. The verifier
holds every frame state to it after each pass (`checkPlaces`): no two of its
slots at one place, each inlined frame past its caller's. A place an inlined
frame's slot has may hold what another callee left there, so the code itself
reads none: every slot it loads, and every one a reference's origin names,
is one of the function's own, which holds what it did at the entry
(`checkReads`); an exit that goes on natively, a throw taken by the code's
handler or a generator's yield, is of the function's own frame, with no
object unmade.

**The frame's room.** An exit inside an inlined callee writes its frame
past the caller's slots, and Go makes it in a context past the caller's,
one a level; a loop's slots, a forEach's, are written there too. The code
checks the room for them once, where a call enters it, not at each inlined
call (`ssa`'s `roomAtStart`): the slots past the operands' first they take
(`ssa.Func`'s `FrameRoom`) are kept below the end of the stack every native
call checks its callee's window against (the VM's `regRoom`), and Go's
entries check them; the contexts past its own (`FrameLevels`) are one
check after register code's start's poll, `OpFrameRoom` of the contexts
alone, which leaves to Go there with nothing done, as the poll does --
past the deepest context, more are made (`jitRegStretch`), and past the
frames the VM allows, the interpreter runs the call, as it runs a deeper
one -- and Go checks them where it enters the code elsewhere, at a loop's
header or after an instruction it ran, going on in the interpreter where
they are past the VM's. The contexts past every one native code runs in
are kept that far when they are given back (`jitShrinkContexts`, the VM's
`regLevels`). Code whose start is a loop's header, which has no poll there,
checks them at the end of its start's entry, before the loop, where a call
enters it, and Go where it enters elsewhere, a loop's header by on-stack
replacement among them: left at each inlined call, the check had been made
at every turn of the loop. Code compiled for a frame at a loop's header
(`ssa.Func`'s `FrameAt`) has no start: Go makes its every entry, the
header's and a resume's, and checks both there, so the code checks
neither. Kept at each inlined call, the contexts' check had been made at
every turn there too, and with no `FrameLevels` Go had made no contexts at
the entry: the first turn to take the deepest inlined path left at its
check -- Octane's Richards' schedule, entered with four contexts, at its
fourth level -- and the function, called once, was compiled again for the
entry after the call it left at. Code that suspends, whose resumptions
native code enters past its start, checks them at each inlined call as
before. The start's check takes in, too, the contexts a native call
made in a loop takes, its inlined frames' among them (`roomAtStart`, the
loops' blocks found from their back edges): such a call, and any whose
depth past the level's is within `FrameLevels`, checks no depth of its
own (mir's `call`), the level's depth word fixed while its code runs; a
loop's calls had each checked it at every turn. Where the start finds
the contexts past the VM's frames, the interpreter runs the whole call,
not only the deep call Go had made before.

A callee that keeps its arguments is inlined too (`forwardInline`). One
that reads them by index
and counts them alone, no object made, no parameter aliased
(`jitRegReadsArguments`, `ssa.InlineSite`'s `ReadsArguments`), reads the
call's: `arguments[k]` of a constant k below their count is the call's
argument k, `arguments.length` their count, as V8 eliminates the arguments
object; a key no constant, of up to eight arguments, is checked to be an
integer below the count and picks its argument by compares of it with
each index (`argumentSelect`), as V8 reads the elements of an inlined
frame's arguments that escape analysis replaced by the call's values; any
other key leaves native code, Go's from the next compile on. One that
hands them on, `f.apply(x, arguments)` (`jitRegForwards`), lowered so that
its `apply_args` is the inliner's (`compile`'s `LowerRegForwardWith`, no
`Forwards`), is inlined with them (`Arguments`), each `apply_args` in it
the call of the function it hands them to, inlined with the same arguments
(`Forward`, `forwardInline`, `windowForwardCall`): for a construction of a
forwarding constructor, k of `this.k.apply(this, arguments)` found on its
prototype; else the one function its own code's forward settled on; else,
for a construction alone, the function the read of f finds now
(`jitRegForwardGuess`) -- a plain call is inlined for no guess: a
forwarder's closures may each hand their arguments
to a function of their own (`jitRegForwardTarget`) -- checked to be f,
apply checked to be the realm's, x the callee's receiver. A forward settled
on one function has the forwarder's native callers (`jitEntry`'s
`regCallers`, by key, joined as their code is cached: `regJoinCallers`)
compiled again to inline it (`jitRegCallersReopt`). No frame is made over
again: the frame Go makes of such a callee's level at an exit inside it is
given the arguments of its caller's call's window, or of the frame that
handed them on (`jitRegInlineArgs`). A callee that would leave native code
at a call it has never made -- one its own code leaves to Go and has not
been seen to make in runs enough to tell, or one whose result it throws --
is inlined all the same, the call an exit (`InlineExit`, of the calls Go
made for its code by register pc, `regCallsMade`). A call is made whichever
way Go makes it: at an exit of the callee's own code, by a call of Go, with
a frame or without one (`jitPlainMade`), and at the exit in the inlined
frame, so that the caller compiled again to go on after that exit calls the
callee natively, and is not compiled again at its next site of it. One whose
result is thrown stays an exit when an inlined callee makes it.

**Its exits.** An exit inside an inlined callee writes the caller's state at
the call -- a host exit there -- and the callee's window past the caller's
slots (`SlotAt`), and two words in its level's context say where: the run of the
levels' descriptions in its code's exit frame (`abi.ExitFrame`'s
`Inlines`, `abi.Context`'s `ExitInlines`), and the first of the level's
frame's slots in the VM's stack, which each level's `Base` counts from
(`ExitInlineFirst`). Every exit whose frames Go reads writes the run's
word, 0 where it is in no inlined frame: a native exit's record, Go's
table exit and a native call's expansion (`jit.ExpandCall`), for the
frames the call is made from; Go clears it as it reads it and where a run
begins and ends. Go finishes
them (`jitRegInlined`, from `jitRegStretch` for the run's own code and from
`jitRegUnwind` for a native callee's): each level's frame made as
`regEnterW` would at its window, the outermost first, a construction's with
its new.target, its result its receiver where the callee returns no object;
the innermost finished in the interpreter from its exit, learning there as a
frame's own exits do (`jitRegInlineLeft`); each other from its call with
what its callee answered (`regFinishCall`); and the caller's call given the
outermost's answer (`regPending`), as a native callee's. A guard's failure
there has the caller's code invalid, as one of its own does; an exit that
learned something else -- a site's case, a read's value not a number
(`jitNumberMissed`), which the code compiled again reads generic -- has it
compiled again for it (`jitRegReopt`); a change of the callee's caches
alone does not. One that learned nothing counts against inlining at the
call (`jitInlineLeft`, `jitInlineExits`, `notInline`): past it, the code
compiled next makes a native call there. None counts that left at a site
of the callee's -- a property's read or write whose site is not
megamorphic, a construction whose pool ran out (`jitRegLeftAtSite`) --
nor one of code to be compiled again, nor one whose operation threw, which the callee
called natively leaves native code for just the same. A call in tail
position that Go gave the frame to its callee for (`errRegRestart`), or
gave it up for (`errTailCall`), as it does deep in the stack, is no
throw: it counts where the function's own code, called natively, makes
the call (`jitRegTailTaken`). That code makes none where it does not give
up its own frame (`ir.Program`'s `GivesFrame`), as of a function that
reads `arguments`. Where it does, it jumps to each function it was
compiled to call, and to any other through its link, but for those whose
link forbids it (`abi.LinkNoTail`, which the emitters test and the VM
asks) -- an arrow, a function a generic call does not make -- and those
with no link, a built-in or a bound function.
An exit at a call of one of those counts nothing, nor one at a call of
more functions than the code knows (`jitCallTargets`) of which one known
is such. The code that inlines the function makes a generic call there,
the inlined frame left out, which calls an arrow too once it has code.
Nor does an exit count at a call of a function that has no code yet, is
not refused and will have code once it has run often enough
(`jitRegCodeToCome`): the generic call of the inlining code leaves only
until then; and code parked is put back by the exit's own call. The exit
is work done for want of the callee's code, and spends of the callee's
budget (`jitRegExitCredited`), so that a function that returns early, or
one called in turn with many, has its code after fewer of them. One the
JIT's memory has no room for, or whose template names code still that is
invalid, or parked or let go of and judged slow, is brought none by its
runs, and the exits at it count.
Past `jitInlineExits` such exits the compile again is due at once
(`jitRegInlineDue`, the entry's `reoptNow`), not after the learned
budget, since there is no feedback to settle: the code leaves native code
at every call of the callee meanwhile. Where that compile is refused --
a function of host operations alone, compiled for a call that was native
and no longer is -- the code is invalidated ("inlined-refused" in the
tier trace) and the function warms again on the first compile's path,
the call not inlined in the code compiled next (V8-like: V8 deoptimizes
at the first such exit; here the code is kept for `jitInlineExits` exits
and a refused compile).

An inlined typed callee's window has its raw slots: the function's slot
kinds (`ssa.Func`'s `Kinds`, the exits' `abi.ExitFrame` `Kinds`) are its
program's and, past them, each inlined typed callee's at its window
(`frameKinds`), so that an exit writes every level's raw slots raw, as the
root's (see [Typed code](#typed-code)). The level's frame is its twin's,
whose code is the typed code, and Go goes on with it by the typed table
(`runRegFor`, `regWholeTyped`), as with the root's.

**What is refused, reported.** Where the runtime reports
(`SetJITReport`, `v8bench -jitreport`), a build records each call it was
asked to inline and did not, once, with the last answer it gave there
(`ssa.Func`'s `InlineRefusals`, the workspace's `RecordRefusals`): why --
no callee learned, the size budget, too seldom, too deep, a generic site,
the callee's code (too large, handlers, a derived constructor, a loop too
large), its own calls not made, the frame's slots (with the callee's more
than `abi.MaxRecords`, 384, which every slot an exit's record names lies
below), the window's or the operands' form -- and the frame and instruction
it is made at. The VM
counts the code it places by why and by the function compiled
(`RegNativeStats`' `InlineRefused`, `InlineRefusedIn`), and `-jitreport`
prints both after each benchmark. A build that does not report records
nothing: a refusal then costs a string's store.

## Exits and deoptimization

**State maps.** Each reachable instruction has a state map: its register
pc. An exit names one, and its
records say what is written into the frame: the registers live at its
register pc.

**The level's header first.** Every exit to Go, and every expansion of a
level's frame by Go, reads the frame's header words before it writes the
interpreter's frame -- past every register where a native call entered
the frame with its parameters alone, and the inlined frames' windows past
its operands -- over the region past the values, as a deoptimizer reads
its input frame whole before it writes its output frames: an exit's code
goes through the code's one routine that keeps them (mir's `keepHeader`,
`keepRoutine`: back through the context's `ExitBack`), `jit.ApplyExit` and
`jit.ExpandCall` through Go's one copier (`jit.KeepHeader`), both at the
one layout `abi.KeptDisp` gives in the level's `InWords`
(`abi.HeaderKept`), those that are pointers into Go's memory with Go's
write barrier while Go's collector marks, the copy being Go's memory. The
copy names its level by its window and its code,
the code's id marked as kept (`abi.CodeKept`) in the copy and in the
context's `Code`, and Go reads the level's header there while the two
match (the VM's `jitExpanded`). Go has the level's code go on -- an entry,
where a native call returns to after Go finished its callee, where a
call of Go goes on -- with the copy written back into the frame and gone
(`jitHeaderBack`); or it ends the level -- finished, unwound and run to
its end, or its exit handled and the frame whole for the interpreter
(`jitRegLeft`) -- and the copy goes with it (`jitHeaderGone`): before Go
runs the exit's instruction, whose calls may run other code in the
context, and a collection there would read the copy's cells by that code's
number of them. The mark
is the second line: the next native entry in the context stores its
code's id unmarked, so that a copy that outlived its level would answer
for no level, not even for the next call made at the same window to code
of the same id.

**A compact frame's dead slots.** Where a native call entered the frame
with its parameters alone, its code keeps its operands, spills, keep cells,
header and records past those parameters, over slots that in Go's frame
are registers and operands. Before `jit.ApplyExit` or `jit.ExpandCall`
writes the interpreter's frame from it -- every value read first --
it clears the slots from past the parameters (past the stack, for a frame
of arguments laid by `argsEntry`, which it leaves as they are) up to the
expanded frame's operands or the snapshot, whichever is further
(`clearCompact`): each `undefined`,
then the live values written over them. A slot the description does not
name is dead: a captured register, which no description names, has its
cell closed while the frame is compact, and Go opens a cell on a register
only in a frame with every register (`jitRegReopenCells`,
`jitRegMakeCells`, `jitRegCellsClosure`). The `quickjs_verify` build panics
where a cell is open on a slot about to be cleared (`jit.CompactCheck`), and
where Go takes a frame the exit takes for compact (`jit.Compact`) for one
with every register (`jitLevelCompact`). Go's frame is a stack of values the
collector and the memory meter walk, though, and what the code left there --
a dead value, a header's or a record's word -- is none of them
(`TestCompactExitClearsDeadSlots`). Nothing goes on from what was
cleared: native code entered again reads the frame Go wrote.

**Exits** (`abi`'s exit kinds, in `Context.ExitKind`):

| Kind | What happened | What Go does on a register frame (`jitRegRun`) |
|---|---|---|
| `ExitDeopt` | A guard failed, before its instruction committed anything. | The interpreter runs the rest of the invocation from the exit's register pc; the failure is noted, the code invalidated, and the function compiled again once the interpreter has spent a fresh budget. |
| `ExitHost` | The instruction is Go's. | Go runs the whole register instruction at the exit's pc by the interpreter's own handlers (`regWhole`: its handler from `regTable`, its slow function from `regSlowTable`, as `runReg` and the native handlers' exit stub run them), an exception to the frame's handlers by `regCatch`; native code goes on at the entry of the register pc the instruction went on to, and where the code has none, the interpreter goes on to the frame's next back edge, where native code goes on (`jitRegLeaveTo`). |
| `ExitPoll` | `BackEdges` ran out at a loop's header. | The interpreter's back-edge check; the code compiled again if what it learned is due; native code goes on at the loop's header. |
| `ExitReturn` | The code returned. | `Ret` holds the result. |
| `ExitTable` | The exit left its frame to Go to write. | Go writes it from the exit's description (`abi.ExitDescriptor`, `jit.ApplyExit`) and the registers it saved, then reads the exit's own kind. |
| `ExitLazy` | A native callee returned into code invalidated while the call was under way (a dependency broke), or a deep call in tail position returned (`LazyReturn`), at the code's lazy exit. | Go finds the call's state by the address the return went to (`ExitSite`, `SSACode.CallAt`), writes the level's frame from it (`jit.ExpandCall`) and finishes the call in the interpreter with the callee's answer (`jitLazyLeft`). The run's context has the kind no longer than that: the levels below, which go on, call Go without writing one. |
| `ExitJoinLeft` | A deep call's path that joins the code found, past the call, a cell the callee wrote that a value the code holds was read from (`ssa.OpJoinCheck`), and left by the lazy exit's routine. | As at `ExitLazy`; the code stays valid. |

**Descriptions share their states' nodes.** An `ExitTable` exit's
description (`abi.ExitDescriptor`) is a node of its code's `ExitFrame.Tree`:
the nodes are those of the frame states' slots (`ssa.SlotNode`), each
described once (mir's `exitNode`) and shared by every description whose
state has it, as the states share it -- a leaf lists the entries of the
slots it writes, each entry, a slot and where its words are, kept once for
the code (`ExitFrame.Slots`), and an inner node its children. `ApplyExit`
walks the tree and translates before it writes, as V8's deoptimizer
translates a frame state into its output frames first: every slot's words
read into the runtime's buffer (`ExitScratch`), then written, so that no
value is read from a slot the exit has written already -- one slot may be
another's reference's source, and the frame written may lie over what the
code kept. A list of each
description's every slot would make a function of n values live at once and
an exit at each of its n instructions take n² entries, and give up a
description past 65,535 slots for code that writes the frame. A
description's inlined frames are a run of the frame's list, outermost
first, written from the end up the innermost's parents; a guard's
description takes again the run of the one before it where it is the
same, as the guards of an instruction and of a callee's stretch exit to
one state (`exitInlines`).

**Rebuilding the register frame.** An exit's records write the registers
live at its register pc, in the window, natively as the code leaves (or Go,
from its description, for an `ExitTable`). Every value is read before any
slot is written, as a description is (`ApplyExit`): every slot the exit
writes is a record, applied in two passes (`recordsTail`, Go's
`jitRegApplyRecords`) -- but, in an exit that goes on natively (a yield
a loop resumes, a catch continuation), a slot whose value is a primitive
that what says so and what makes its word read no slot the exit writes but
its own (`mir`'s `exitDeferred`): stored once the records are applied, one
word each (`exitScalars`). Four instructions a slot, where a record and its
passes took some thirty: a generator's loop had run 35% slower so. Then Go makes the objects escape
analysis left unmade into the registers that name them
(`jitRegMaterialize`) -- at every kind of exit, a loop's poll's included,
whose loop carrying them has no entry at its header to go on at -- and goes
on by the exit's kind. A frame native code
called natively that Go finishes, or one where Go goes on at a register pc
with no entry, runs in the interpreter to its next back edge, where native
code goes on at the loop's header (`jitRegLeaveTo`); a frame whose code was
invalidated, to the end of the invocation.

**Contracts.**

- A guard fails before its instruction commits anything, and an exit inside
  a register instruction's expansion leaves nothing of it committed (the
  atomicity rule), so the interpreter runs the instruction whole.
- Work already committed, earlier loop iterations included, is never
  replayed.
- Code is entered only at a function's start, at its loops' headers, and
  after what Go is sure to run, where Go has gone on there before.
- A native callee that cannot go on leaves its frame to Go, which finishes
  the call in the interpreter, and its caller's code goes on after the call.

**Learning at exits.** A property site's guard that fails -- a receiver of a
shape its cases do not have, a site that knew none -- has the site learn it
before the interpreter runs the instruction (`jitRegDeoptSeen`); an entry's
that fails notes the entry (`jitRegEntrySeen`); any other guard that fails
notes its register pc (`Generic`). A property read or write a host exit
leaves to Go is learned too (`jitRegHostSeen`, `jitRegWriteSeen`), and so
is a loop of a built-in's call -- its function, receiver and callback --
that left at its checks or inside it (`jitRegForEachSeen`); where that
teaches the code something it was not compiled for, it is to be compiled
again (`jitRegReopt`). See [Feedback](#feedback) and
[Tier-up](#tier-up-and-on-stack-replacement) for what follows.

**Deoptimizations end at their sites.** A deoptimization widens what it
failed on, as V8's feedback widens at its deoptimizations: a property
site's cases take the receiver's shape, up to one more than they hold
(`jitMissedShapes`), and the site is megamorphic past it or at a shape met
again after a compile; an operator's BigInts are made natively, then the
operator is generic; a call's targets join those it is compiled for, up
to `jitCallTargets`; an entry is entered generic, and any other guard's
instruction built generic (`Generic`), at the first failure. An
operator's operand lattice learns the kinds it met (`jitLatticeWiden`).
Each of those ladders ends, so a site deoptimizes a bounded number of
times; and lest one go on past its ladder -- what a site learned forgotten
as its code was let go of (`regForget`), say -- each site's
deoptimizations are counted by register pc, an entry's apart, in what its
function learned (`jitLearned`'s `siteDeopts`, `jitRegSiteDeopted`): one
that invalidates the code counts at the site of the function whose
instruction failed, an inlined callee's in the callee's, and at
`jitSiteDeopts` (8), past every ladder, the site is built at its top from
then on (`jitRegSiteTop`) -- an instruction generic and a property site
megamorphic too, a loop of a built-in's call Go's call, an entry generic,
and a call's targets met past those compiled for no longer invalidating
the code (`jitRegCallRepeats`), as V8's megamorphic calls go through its
generic Call builtin. A function's deoptimizations are so at most
`jitSiteDeopts` times its sites, its inlined callees' among them, which is
what ends a loop of deoptimizations: there is no limit on a function's
own, as V8 has none for JavaScript, and refusal is for bailouts alone --
a compiler's panic, `abi.MaxSlot`, the debugger. A site at its top stays
there once the function's code is let go of, for its age or for room, or
parked: the count and the site's mark are both kept (`regForgotten`). With
both let go of, each flush would allow the site its eight deoptimizations
again; kept, a site that has come to meet one shape alone reads it through
the megamorphic cache. A length's site has no such cache: its count below
the bound begins again as its cases go (`deoptsKept`), which it can only
learn by deoptimizing, so that the bound counts what fails while the cases
stand. A deoptimization at a site already at its top, of
code compiled since it got there, widens nothing and counts in `topDeopts`,
which `-jitreport` prints and jitdiff flags at the first; the tier trace
marks it (`JITTierEvent`'s `Top`). None should be: the package's tests'
runtimes panic at one (`jitTestConfig`'s `boundStrict`), and
`TestJITDeoptsBoundedBySites` and `TestJITSiteDeoptsForceTheTop` deoptimize
a function over and over. In the V8 suite, Octane, Are We Fast Yet and ssr,
no site reaches the bound: the most deoptimizations at one site are 3, of
one function 14 (Typescript's).

The bound holds only if the builder builds what a site learned. An
operation given a deoptimizing guard whatever `Generic` answers fails again
in every code made after it, each compiled for nothing: the key of
`x[i] += k * y[i]` was guarded as an Array's index, so that the loop over a
Float64Array deoptimized at every entry; a branch on a symbol
deoptimized at each, in Web Tooling's lebab and chai among them; and a
read of a captured binding never initialized at each error it threw. So
the build is held to it (ssa's `checkLearned`, learned.go), in the
package's tests' compiles (`Workspace`'s `CheckLearned`) and in every
compile of a `quickjs_verify` build: a value or a block that deoptimizes at
an instruction `Generic` answers for is a panic that names both. The guards
that may stay -- a property site's, whose ladder ends megamorphic, those of
a BigInt operator made on its low bits, a truth test's, which decides every
value a read lets through -- are listed in one place, each with what ends
its deoptimizations (`learnedExempt`).

**How many slots.** Nothing bounds a function's slots -- its registers, its
captured bindings and its scratch slots -- but what names a slot by its
number: an unmade object's home is 16 bits of a word (`abi.MaxSlot`,
65,536). The context has room for `abi.MaxRecords` records (384), which
every state of a function of up to that many slots fits: inlined callees'
frames, native loops' slots and the homes of objects escape analysis leaves
unmade all stay below it, each counted apart though they share places in the
frame. A function of more takes none of those. Its exits
are described (`abi.ExitDescriptor`), and Go writes the frame of the
description with no record; one with none -- a value is where a description
cannot say -- writes its records itself, and the code is refused if they are
more than there is room for (mir's `recordRoom`). A native call's records Go
makes of its description past the context's room in memory of their own
(`abi.LongRecords`). Its spill slots are as many as its allocation takes
(see Spill slots). Code of 300, 1,000 and 5,000 locals runs natively
(`TestJITManySlots`), as does register code of 1,000 and 5,000 values live
at once, in some 1,400 and 6,700 spill slots, and one of 10,000 compiles for
both backends (`TestJITSpillMore`, `TestJITSpillMoreCompiles`).

**Dependencies.** Code may leave a check out and depend on what the check
would find staying so, as V8's optimized code depends on stable maps and
protector cells (`CompilationDependencies`). A thing code may depend on is
a `jitDeps` (internal/vm's jit_deps.go): the code listed on it, weakly --
an entry and the template it was installed for, not the closure, which the
code outlives where one is made at each call (a callback) -- and whether it
has broken, which it then is for good. Every install commits the code's
dependencies (`jitDepsCommit`): the function's code's (`jitRegCached`) and
code for a loop's (`regKeepOSR`), on the goroutine and from the background
(`jitRegInstall`). Each must hold still, or the code is invalid at once, as
V8's `Commit` refuses code a dependency of which broke while it was
compiled: no template is given it (tier-up, a native callee's compile,
re-optimization), and code for a loop is kept invalid, which no frame
enters. Code parked while one broke is invalid, and is not unparked; the
handlers' bridge and every entry from Go enter no invalid code
(`TestJITInstallsCommitDependencies`). Breaking one (`jitDepsBreak`) invalidates
each code listed on it in two ways, as V8's `DeoptimizeMarkedCode` does:

- *Eagerly*, wherever the code is not running: `jitRegInvalidate`, so that
  its later calls go to the interpreter or to code compiled again.
- *Lazily*, for its activations under way. Every native level that is
  waiting for a native callee and whose return goes into the code (the
  continuation of its callee's frame record: the VM's jitCallBack) has
  that return pointed at the code's lazy
  exit instead (`jitLazyFrames`; mir's `Code.Lazy`, `SSACode.LazyExit`), as
  V8 replaces a marked activation's return pc with its lazy deoptimization
  exit. The routine, laid after the resume routine on each architecture,
  stores the callee's answer in the callee's context (`RetValue`) and
  exits with `ExitLazy`; Go writes the level's frame from the call's state
  and finishes the call in the interpreter with the answer. What the code
  past the call would have made of the callee's return Go makes
  (`jitPendingAnswer`): the result object of a generator's next resumed
  natively, none for a loop's step's, a construction's receiver where the
  constructor returned no object (the window that ended, which the routine
  leaves in `ResumeBase`). A native call of a function with no optimized
  code, whose frame the handlers run (`linkIn`), has its continuation in
  the level's In words (`InLinkRet`), sent to the lazy prefix alike. A call
  of Go whose callee the handlers run (`jitIn`; an operand's method that a
  comparison or an operator calls, `jitCompare`) comes back at `jitBack`, which answers
  the call in its keep cell and goes on where the In words say
  (`InLevel`'s `GoSite`): sent to the call's refusal (`jitInLeave`), whose
  exit finishes the call with that answer (`jitInAnswered`), the callee
  never called again; where Go ends the callee instead, it takes the
  sending back and asks the code itself (`jitInEnd`). Go making the rest of
  a comparison or an operator (`jitCompareRestGo`) asks the level's code once
  the answer is made, on whatever way, and sends a level of code no longer
  valid to that refusal, the answer in the keep cell; where it finds no frame
  of the level's to make the rest on, it makes nothing and sends the level to
  that refusal with the operands as converted, whose exit makes the rest
  (`jitCompareLeft`, `jitCompareRest`). A level waiting
  on a call of Go with a frame (`jitRegGoCall`) needs nothing: the call's
  return path finds its code invalid and leaves at the call, what the call
  answered given to the exit (`regPending`), as it does at a refused call.
  A call of Go without one (`jitGoCallPlain`, the leaves' calls) has no
  such path: native code goes on after it, in its code as it was. So a
  frameless call of Go must not invalidate its caller's code: what it
  makes that could break a dependency it refuses, and the operation is
  the framed call's: what would change the layout of a prototype whose
  chain's cell, or the cell of a chain through it, has code, or the
  elements, the length or the indexes of the protector's prototypes
  (`jitBreaksCode`, `chainHasCode`) -- `jitStoreProp`'s additions
  (`jitWriteBreaks`), a WeakMap's first entry of a key (which adds to its
  layout), a class's field defined on the object its base's constructor
  returned (`define_index`), a property such a prototype has deleted
  (`jitDeleteBreaks`; one it has not, or any of the protector's, breaks
  nothing), a watched prototype's longer length -- as
  `jitStoreElem` and its siblings refuse the protector's prototypes
  (below). The rest of the frameless calls change no such thing: they
  read, write what a layout has (a site's cache's entry, a plain data
  property), add along shared layouts' transitions, which no prototype
  code depends on has, or make and fill objects of their own (literals,
  spreads, rests, cursors), or the built-ins' own tables (`TestJITFramelessRefusals`). Made there, an
  inlined megamorphic write that gave a prototype a method let the code
  that made it go on past the write, the chain's old holder answering
  (`TestJITPlainWriteBreaksAsker`). A level running native code cannot be
  the one that broke it: the break is in Go, under a call. Nothing native
  tests anything, and no return pays for it: the continuation is read at
  every return already, and rewriting it, a code address on the value
  stack, needs no barrier. A test may have the code test: compiled with
  mir's `Options.CheckBroken` it asks, after each call it made, whether
  what it depends on has broken meanwhile, and counts it if so
  (`Code.Broken`), which it never may. `QJS_TEST_BROKENCHECKS=1` compiles
  the VM's tests' code so, as CI's run of them under stress does, each
  test failing where a code of its went on (`TestJITInLeavesBrokenCode`
  does always, over each way of calling and coming back).

*Stable prototype chains*, as V8's `DependOnStablePrototypeChains`: a
read's holders, an add's prototypes and the chain of a receiver the code
does not make were each compared with the layout the code was compiled
for, prototype by prototype. Where the compile's feedback has the
validity cell of the chain from its first holder up (`chainCell`, taken
on the goroutine, or by a snapshot's gather), every holder on it having
the layout the site is compiled for once it was taken, the first holder
carries it (`ssa.Holder`'s `Cell`, `jitChainCells`); mir compares none of
the chain's layouts (`chainDep`) and records the cell (`Code.Cells`), and
the install lists the code on it, or refuses it where it is invalid.
For a single case the load can take the slot displacement itself, as for
an own property. A cell used by the next load alone needs no register.
The same dependency lets a read take the last holder's property table
by its Ref, which the feedback or snapshot takes with the layout. The
holder keeps the table alive. On arm64 the code takes the slot by Ref,
on amd64 by displacement from the holder, keeping only the holder's
address in the code even if a move makes a pending compile stale. Where
the displacement does not fit, amd64 loads the table through the holder.
Where each of several shapes selects a protected table, the code
can instead choose a slot Ref and share one indexed load. On arm64
a case with a fixed shape ID puts the Ref in a register before
comparing the ID. A match branches to the load, a miss replaces
the Ref, and the final comparison guards the load. After a miss
the next case can reach a nearby slot by adding or subtracting
the distance in slots. On amd64 the shape check reads through
the receiver's register.

Growing the table for an addition breaks the cell with the change of
layout, as does compacting it. A reservation can move the table at the
same layout, so `reserveTable` breaks the cell itself. A write can still replace a method in
place. The code checks the target unless the chain also protects that
method. An ordinary prototype of functions gets this protection when a cache
first takes its unique layout (`armMethods`), with no cached writes to
it. A native write that scans a small table checks the layout's
`pristine` bit before using a slot. The first overwrite goes through
Go, as on RegExp.prototype. It breaks the
chains through that prototype before the store, and further writes need
no such notice. Some calls of Go run no script but can give an object
its own layout (`ssa.LayoutsOwn`). Native code goes by the layouts it
checked before one, and its next store compares nothing. Go protects
no methods in such a call (`layoutsHeld`), a poll's compile included.
A background snapshot copies the protected slots and keeps their
objects alive.

When a call inlines several methods, its dispatch can identify the
receiver's shape too. On the matching edge, `knownFacts` takes the
shape of the one case with that method, provided every case protects
its slot. A shared target tells it no shape. It checks the versions
of the lookup and the loaded word first, since evaluating arguments
can call out or change the receiver.

A single-case load with the expected object
needs no identity check (`methodIs`), but the call and its exits can
still use the word. For a paired load into a register the guard checks
the receiver as usual, then the load makes the protected method's tagged
word directly. It needs neither the prototype's table nor a load from
that table. With several cases all protecting methods, each arm
supplies its tagged word instead of a table slot. The common load
then takes the selected word, already known to be an object. Each
arm still records its own chain dependency.

Where escape analysis removes the receiver, the lookup starts
at its known prototype (`OpHolderCell`). If the code holds a copy
of the protected method and the adjacent load alone takes its
cell, the chain dependency suffices. Even a loop carrying a new
object on each turn needs no repeated lookup or identity check.

A single-case read can take as its source a copy in the
code's feedback (`MethodCell`). Like a constant's cell, the copy keeps
the method reachable even if a call changes the prototype and breaks
the chain. When the load's only use outside frame states is the
identity check that the chain protects, the states take the word as
a constant. The load then needs no register, and the guard of the
receiver still stands. A return can read that cell directly. The load then needs
no per-frame keep or receiver to hold its source. A method without
such a copy still takes a keep where a call could overwrite it.

The cell is invalidated before any object on its chain changes its layout or
its prototype (`protoChanged`: `shapeAdded`, `layoutChanged` -- a delete,
an attribute or an accessor defined, an insertion -- `objSetProto`,
polyproto's), which breaks its code (`cellBroken`): each object on a
chain with a cell is registered with the one above it (`protoInfo`'s
`up` and `users`), so that a change finds every chain through the
object. The invalidation ends the registrations it walked, and the next
cell asked for makes them again along the chain as it then is; a build
with the verifier checks them where a cell is taken and where a cache
hits by one (`verifyChain`). The receiver's own
layout is still compared: it says the first holder. A megamorphic site
compares its chains still, to search where they changed, and so does a
read past the two prototypes the interpreter's caches hold, which their
cells, not their holders, answer: its site is megamorphic
(`megamorphicOf`). A write's addition past two, as every subclass's
instance is given its properties, which a cache remembers by the chain's
cell too (`fillChainStore`), is compiled as one past fewer: for the layout
the site met, on the cell. The additions of a site that has met more are
tried in turn, the object's layout loaded once for all of them; two may be
of one layout, along the chain its prototype had and the one it has, and
the code goes on to the second where the first's is not the object's
(`additionAgain`). A chain whose first holder has no cell (a
prototype the runtime gives no layout of its own) is compared too. An
object is given a layout of its own as it becomes a prototype of a second
object, and so is each object on its chain (the VM's
`optimizeAsPrototype`): a shared layout copied, a prototype its table
kept (`objPolyProto`) moved into its layout. A prototype used once -- a
scope made on a fresh parent at each turn -- is given none, as the first
object made on a prototype keeps it in its table. So a compile that asks for a chain's cell finds every layout on it
of its own already and changes none (`jitStableCell`), where taking the
cell had given a prototype of a shared layout one of its own while the
compile's feedback was asked, past the layouts its other answers named. A
loose layout stays loose, and an object with no layout has none, until a
cell is first taken for its chain (`chainCell`). A receiver's stays loose
until a read of a key past the prototypes a cache holds, or off a typed
array, is learned for it (`jitChainLayout`): the code compares the layout
to say that the object has not the key itself, which one that changes in
place does not say, so the object is given one that does.

The second is the realm's *no-elements protector* (`elemsWatch`), V8's
`NoElementsProtector`: the realm's Array.prototype and Object.prototype
hold no element, no sparse elements and no index in their tables, and the
first's prototype is the second, whose is none. Every build arms it as a
realm is made (`armElemsWatch`): Go's own appends, pushes and stores into
holes ask the prototypes' mark in place of walking them (`chainWatched`,
`noInheritedIndices`). In native code, pushes, appends at an
array's length, stores into holes and the in operator's answer of an index
(mir's `noElementsDep`) take an array of the realm's prototype to have
nothing up its chain to ask -- the receiver's own checks stay: an Array,
extensible, its length writable, dense, its prototype the realm's -- and
the code depends on the protector (`Code.NoElements`) in place of checking
both prototypes' layouts and elements at each. The two prototypes are
marked while it holds (`objElemsWatched`), and the protector is on their
layouts' side, which goes with a layout's new identity. Whatever gives
either an element (`setElem`, the holes of `objSetArrayLen`), sparse
elements (`objMarkSparse`), an index in its table (`shapeAdded`) or a new
prototype (`objSetProto`) breaks it first; the paths that append without
asking (`appendElem`, `createIndexed`) refuse a marked object and leave the
store to `setElem`, and every other fast path that adds elements takes only
an array of the realm's prototype, which neither prototype is, or one it
made. The stores native code asks of Go (`jitStoreElem`, `jitStoreSparse`,
`jitKeyedWrite`'s of an index) refuse a marked object too: made there, the
break would invalidate the very code that asked, which would then go on
past the store in code that no longer holds; refused, the store is the
interpreter's, at the code's exit, in a frame of its own. Once broken, the
realm's code is compiled without the prototypes (`jitArrayProtos`,
`jitFeedback`'s `ArrayProtos`), and its arrays' elements so added in Go,
which walks the chain at each. The baseline
tier and the native handlers keep their checks: they are their inline
caches', as Sparkplug's are. Tests: `TestJITDepsBreakLazy` breaks a test's
dependency from a native callee, the breaking frame, an inlined callee and
past an inlined frame's skipped contexts, and before the install;
`TestJITProtoElementsMidLoop` puts an element on the chain at a loop's turn
-- from its own frame, a callee and an inlined one, each tier, idle and
marking, the loop reading holes, pushing, storing past the end or asking
in -- and `TestJITNoElementsBreaks` between runs, each way, with the
changes that must not break it and another realm's break.
`TestStoresBesideAnIndexUpTheChain` has every interpreter and tier store
beside each kind of property an index up the chain can be, there before,
put there as the value is made and midway through a loop, and
`TestPrototypesWatched` says what breaks the protector.

A keyed read native code makes by its cell (`ssa.OpElemCell`) that finds
no element there asks Go (`GoElemCell`) before it leaves. An index past
the array's length, or a hole, is undefined where nothing up the chain can
answer (`jitElemAbsent`): each object on it ordinary or an array, with no
element and no index in its table -- an index below 2^31, which an atom
carries (`atomIndexTag`): a larger one is a name in a table, which neither
that look nor the protector's watch counts as an index. A number no atom
carries as an index -- negative, as `s[s.length - 1]` of an empty stack
reads, fractional, NaN, infinite or from 2^31 up; -0 is index 0 -- names a
property by its string, which `jitNegAbsent` answers undefined for an
Array with no sparse elements whose chain is the realm's Array.prototype
and Object.prototype, when none of the three has a key such a number can
be the name of: one starting with a digit or a minus sign, NaN or
Infinity. While the protector stands it says whose prototypes the two's
are, but nothing of such a key, which is a name. That a layout has none
is found by a look at its keys and kept on the layout as a mark
(`shapeNumberless`), which `jitNegKeys` alone sets and nothing clears:
only on a layout whose keys stay as they are -- a shared one, and the
two prototypes', remembered first, so that the next key gives the
prototype another layout, without the mark (`shapeAddedAlone`). The look
is over at most `negOwnKeys` (8) keys of an array's. A unique layout the
array may change in place is looked at at each read, and a loose one, a
dictionary's, is refused. Anything else leaves, Go reading it as the
interpreter does. Tests: `TestJITNegativeIndexAnsweredInPlace` and
`TestJITNegativeIndexOwnKeysAnsweredInPlace` count no exit, marking or
not; `TestJITNegativeIndexSeesItsKey` puts the key where each check
looks -- on either prototype, on the array, on a prototype it was given,
added to a shared or a unique layout -- after the code has answered
undefined. `TestIndicesPastAnAtoms` reads, asks for and stores indices
on either side of 2^31, the property on the object, on a prototype or on
none, and `TestNumbersThatAreNoIndex` does so with numbers that are no
index, of arrays with layouts of each kind and of another realm's.

## The execution boundary

**Entry.** `enterSSA` is `NOSPLIT|NOFRAME`. It tail-jumps into the code with
the context block in a register, and the code returns with a plain `RET` to
`enterSSA`'s Go caller. Native code:

- never moves SP or touches the frame pointer;
- never executes a call instruction: it calls another function's native code
  by jumping there, with that level's context, and Go by jumping to `callGo`
  (`abi.Context.GoOp`);
- uses Go's ABI0, not the platform C convention, on every OS.

**Calls of Go.** To the Go runtime, `callGo` -- and so each of the VM's
routines native code jumps to as it jumps to `callGo`, for leaves, for other
calls of Go and for BigInts' operators (`LeafFast`, `GoFast`, `BigFast`),
which call the VM's Go directly, and the barrier's `storeRef` -- is a
function the Go function that entered the code called: its frame and return
address are all a traceback, a stack scan or the stack's growth meets. Go
may do anything there, run JavaScript included, and the code goes on where
Go says.

**Polls.** Every back edge decrements the interpreter's back-edge counter
(`Context.BackEdges`), and so does register code's start (`ssa.OpPoll`),
where every call enters it -- a native caller's, which no interpreter's
call counts, above all -- as V8's prologue checks its interrupt budget:
a recursion with no loop, run natively, is checked as the interpreter's
calls check one. When the counter runs out, the code calls Go (or, under a
stress budget, exits to it), which checks for cancellation, `Halt` and the
memory limit, gives a new budget, and lets the code go on -- at a loop's
back edge, once it has brought the frame's registers up to date (see
[Native code on the register frame](#native-code-on-the-register-frame)).
The call is the budget's alone: the collector's marking changes nothing of
it.

For a while after a poll that found nothing to do, the code gives itself the
budgets it spends (mir's `edgeSpare`, out of line; `abi.EdgeTicks`, some 30
microseconds): a loop of a few instructions comes to the end of one every half
microsecond, and the call of Go there was a seventh of its time. It does so
where the count ended by counting: it is 0 then, or, where a register has it,
the word in memory is still what it was loaded from. The while is time, not
turns, by the processor's counter (amd64's time-stamp counter, arm64's
virtual one), read where a budget is spent alone: Go's collector waits for
native code to come to Go before it stops the world, and a loop whose turns
miss the cache polls at every budget as it would with none of this. A counter
that stands still or is too coarse to tell a budget's time gives none either.
A virtual machine that traps the read, as few do, makes it cost more than the
call it saves.
The poll's code leaves the counter in the runtime's stamp (`Runtime`'s
`edgeStamp`) for the next to compare with, and Go keeps it there only where
nothing is due (the VM's `jitEdgesSpared`): it is 0, and the next spent budget a
poll, once anything makes a check due (`setBackEdges`), a host's function was
called, which may have cancelled the run, or the host set a context or a
channel. A stop from another goroutine, which writes 0 to the counter of back
edges, is met at the end of the budget under way.

A run whose code learned what to be compiled again for, or was replaced, leaves
at a poll of a loop of its own (`jitRegReopt`, `jitRegPollOSR`), and most back
edges may be those of the loops its turns call. So while it waits for one, a
poll in a native callee's loop leaves no stamp, and the end of a run that Go
entered for it clears the one that run's polls left (the VM's
`jitRunAwaitsPoll`): each budget is a poll, and one of them comes to fall on the
loop's own back edge. It waits for `jitPollsAwaited` polls at the most, and no
more once the compile was refused or put off.

At a poll the code goes on after, Go does once each time the collector has
run what an interpreted back edge does (the VM's `jitPollSweep`,
`sweepStaleSlots`): it clears the stack from its top up, the frames and the
saved arguments of the calls that have returned, and the contexts past the
polling level's, where native calls that ended left their closures,
receivers, results and records. A loop that ran natively to the program's
end had kept, from every call it made, whatever nothing had written over
since: Are We Fast Yet's DeltaBlue the planners of earlier runs, an eighth
of its live heap. The stack's top is where native code itself keeps it (mir's
`callEntry`, and `savingCall` past the registers it saves), at the end of
all the polling level goes on with or an exit of it names; the next callee's
window starts there, and the handlers find the level's core below it. So a
slot of a frame that still runs is never cleared, even one its code has done
with; V8's frames differ there, whose optimized code tells the collector
which of its spill slots hold a live reference at each call. The package's
tests sweep at every poll, check the top against the frame the level's code
has, and leave in each slot and context cleared an object no reader gets by
with (`jitPollSwept`). Recursion that never loops polls at its entries,
where its code runs natively; interpreted, it sweeps nothing before the
turn's end, whichever tier called it. docs/calls.md, "What a returned call
leaves", says what the engine keeps of a call in every tier.

A back edge ends in its poll's test, which jumps to the header while the
budget lasts, and past it a jump to the poll (mir's `edge`): a turn makes one
jump. Where the edge has more to do after the poll, as on entering another loop
that counts in a register, the test jumps to the poll instead.

A loop with no other loop's header in its body, that makes no native call
-- its calls, if any, all of Go (mir's `goCallOnly`) -- none of them a
call of Go made on every turn, and whose turn is shorter than the
counter's load, decrement and store, counts the budget in a register of
its own (mir's `findBudgets`), loaded where the loop is entered and stored
back where Go may read it. A call of Go on every turn would store the
register back on every turn, through its stub and back, which costs more
than the counter in memory (microbench's `int_to_string`, 1.5% slower):
a call that is a call of Go each time it is made (`goEachCall`; not a
push, a pop or an allocation the code makes in place, which calls Go on
its slow way alone) in a block on every path from the header to a back
edge (`turnOrder`'s order of the body: a block no edge of the body
passes over) leaves the loop in memory, and the scan of its body stops
there. A loop with calls of Go takes the register only where that costs
its turns no load: the allocator gives every value a block on its every
turn reads (`loopReads`) a register before the budget (`held`), and the
budget counts in memory where none is left; a value read only on some
turns, beside a call of Go there, weighs against it by cost. A loop of arithmetic alone weighs the budget's
register against the values made before it by cost, as the counter's
store-to-load chain would bound its turn
(`TestBudgetKeepsRegisterOverLoopBound`). V8 counts no budget in a
register; the rule is ours. Weighed by cost, a loop with calls had its
bound, read every turn, loaded from its slot each time
(`string_at_negative`, 12% slower on a Ryzen 5 3600). turnChain's tables, by value ID, are the workspace's, kept from
compile to compile with stamps and never cleared. Such loops and their
bodies come from a search for strongly connected components over the
function (`innerLoops`): the body of a loop with no other header in it is
its header's component once the edges into headers that are not back edges
are gone, and it is the whole body unless a block the header reaches comes
into it other than at the header. Such a block is reached from some header
without those edges, which the search notes as it goes, and only then does
a second search, of the function's own components, say whether it is the
loop's: where a loop is in another or follows one, not in a function of
one loop. The pass is linear in the function however deep its loops nest,
and its table is one entry a block, two with the second search. The `quickjs_verify` build checks it against
a walk of each loop's own on every compile (`budgetsRef`).

The register's count is the memory counter's, exactly. It is stored back
(`budgetFlush`, a store only where a turn was taken) wherever the count
leaves the code's hands: before every call of Go, through the one pair of
hooks every call of Go native code makes goes through (`goLeave`,
`goBack`, which empty the register after the call, so that the next back
edge reads the counter Go left); at every edge out of the loop, or at the
start of a block of its own a way out goes to (`flushIn`, not a loop's
header, whose back edge polls before it); at a block of
the loop that returns or exits, a generator's yield from a loop of its
header alone among them (`leaveLoop`); and at every exit's stub, through a
wrapper in front of the exit's own stub (`budgetReal`). A call Go refuses
goes on at the exit's own stub, the count Go's since the call, or at the
call's own code where Go restores every register, having done nothing,
the register still the counter's. The cold paths a loop's code adds go on
in its loop, those a cold path makes once outside it outside (`giveCold`),
and the routines the code's paths share are emitted outside every loop.
These ways keep the count by
construction; where `mir.CheckBudgets` is set -- every test binary of the
JIT's packages and the VM's, the `quickjs_verify` build and
`QJS_JIT_STRESS`'s check -- the emission check that keeps C2's count
(`c2Check`, below) proves it: code where the register holds turns not
stored back is a state of its own, the store ends it, and a jump from code
of the loop's state to code of another, a way out of the code through a
register or a return in that state, or a refusal's way that does not match
the call's panics (an `AllocationError`). A compile with no C2 loop makes
no check otherwise, and spends nothing on it. `TestJITBudgetInRegisterCounted` compares the work Go counts,
what it reads of the counter at every call of Go and the counter after with
the same code counting in memory (`mir.Options.NoBudgetRegs`).

A loop whose budget is not in a register, that calls no function (an
await's call aside: its suspension leaves the loop, its resumption enters
it again), and whose header has an int32 phi `i` that the back edge gives
`i + 1` in a register, polls by `i` (mir's C2: `c2.go`, `amd64_c2.go`,
`arm64_c2.go`): its back edge compares `i` with the context's due turn,
a load and a compare, with no store. The context holds the turn the
loop's count was last charged at (`abi.Context`'s `C2Base`) and the due
turn (`C2Due`): the turn the count would be spent at, or `abi.C2Span`
turns on, whichever comes first, never past the last turn an int32 holds
(`abi.C2DueAt`). At the due turn the cold path charges the turns since
the base to the counter, makes the turn the base, and polls if the count
is spent -- at the same back edge and with the same header state as the
memory poll -- or else sets the next due turn. The loop's entries (an OSR
entry and an await's resumption among them) set the base and the due
turn, through a routine per way of reading `i` the compile's ways in
share; an edge out of the loop and each of its exits charge the turns
since the base through the routine of the ways out, an exit through a
wrapper laid just before its stub (`c2Stub`); a call of Go from the loop
stores `i`, marked, in the context's `C2Turn`, and Go charges its turns
and makes it the base before it reads the counter (`C2Take`, at every
entry of Go a C2 loop reaches: not the leaves' call path, `jitLeafGo`,
since a C2 loop makes no call but an await's), and sets the due turn
from the count it leaves as it goes back into the code (`C2Give`). So
the counter Go reads at every call, and the turns at which the loop
polls, are the memory poll's, turn for turn. Contexts are a level's: a
C2 loop run by a call of Go from another, or by a recursion through one,
has its own base and due turn. Where the emitted code does not keep the
count -- a jump from code of a loop to code outside it other than its
edges, a way out through a register or a return in a loop's code, a way
Go sends a call back to in another state than the call's -- a check of
the labels bound and the jumps and ways out taken in each stretch of a
loop's code (`c2Check`; the assemblers' `Binds`, `Leaves` and jump logs,
which `c2Mark` sets only there) has the compile emitted again with that
loop polling in memory. A jump into a loop's code from code outside
every loop is not looked for: only an entry makes one, and every entry
is an edge, which puts the code in the loop's state before it jumps.
`TestJITC2CountsExactly` compares what Go reads and the count after with
the same code compiled without C2 (`mir.Options.NoC2`).

A poll is a pause, not an exit, whether it calls Go or exits: how often one
comes is the budget's, not the code's. The code entered again after a
poll's exit goes on with the stretch the poll paused -- judged neither as a
stretch of its own (`jitSSAStats`' `resumed`) nor as one begun at the loop
it polled at -- an inlined callee's poll counts nothing against its
inlining, and a native call a poll unwinds is not its callee leaving
(`jitRegUnwind`, above). Counted as exits, a stress budget of three back
edges had made `forEach`'s code stretches of three turns, judged slow, and
its callbacks callees that left at every call, each called by Go.

**Not a safe point.** Generated code is never a safe point. SIGURG, Windows'
`SuspendThread` and SIGPROF see a PC outside Go's text:

- preemption retries until Go code runs again;
- a profile sample counts as external code.

The back-edge budget, and the calls of Go, bound how long the goroutine can
delay a stop-the-world pause.

**Most faults kill the process.** Go makes a panic only of a memory fault at an
address below 4096, which `Runtime`'s recover turns into an error; any other
ends the process.

- On Unix that is so wherever the instruction is.
- On Windows Go asks that it be in the program's text, and the exception of one
  in native code went unhandled. A handler of ours is asked first
  (`fault_windows_amd64.s`): where an access violation below 4096 was at an
  instruction in a code range, it writes the address of a function of the
  program's in the instruction's place, and Go's handler makes the panic. Native
  code never moves SP, so that the panic is of the function that entered it. The
  ranges are a list that the handler reads without a lock (`codeSpans`).
- The ranges are those of every arena: the JIT's and, as its compiler places
  code in arenas of the same kind, the WebAssembly engine's. The interpreter's
  native handlers and the linked routines are the program's text, where Go sees
  to a fault by itself. So the handler is added with the first range, and a
  process has none that runs neither, whatever it was built with. It stays then:
  neither a runtime's `Close` nor the last range's end removes it.
- The system writes the processor's state on the goroutine's stack for it. Go
  leaves some 5 KB of the stack free, enough for the 4 KB of a CPU with AVX-512.
  On one with AMX it is some 11.6 KB, for which a stack that has not grown yet
  has no room, and the process ends then, as at any other address. That is so of
  a nil dereference in Go's own code too (golang/go#81238). A check for more room
  at each entry would be three to five instructions there, for a bug that no
  program should meet, and would do nothing for Go's code; a Go that sizes what
  it leaves by the CPU mends both.
- `TestFaultInNativeCode` does not run where the CPU has AMX and Windows has
  enabled it (internal/amxtest's `AMXEnabled`), and nor does any other test that
  faults on purpose, as the case of internal/vm's `TestCutShortKeepsNoCage` whose
  panic is a fault. The skips are to go once the lowest Go this module builds
  with has that mend. Everywhere else the first holds all of this, and that the
  process ends where the stack has no room.

So a backend bug can take down the host. The defences are verification and
differential testing (see [Validation](#validation)).

## The code cache, budgets and memory

**The cache.** Each runtime keeps its own cache, weakly keyed by the shared
bytecode function and the realm the code is for (`jitKey`); shared bytecode
carries no JIT state. Register code's entries are the cache's `regCache`, by
those keys, with the links native callers call them through (`regLinks`) and
what their code learned (`regLearned`); a template's `closureCode` holds its
current code (`jitReg`) for the calls Go makes. An entry goes when its
function does (`jitKey`'s `gone`), when the runtime releases its JIT, and
when it is compiled again -- closed then unless a run is still in it. A
gone function's entry, state and lowering go at the cache's first look
after the collector's cycle that collected it, the cells its typed arrays'
sites learned into (`lowered`) with them (`flush`, at the next
return to the host or back-edge check; `regDropGone`), as the megamorphic
cache is emptied, and at each look of the cache's (`regAge`): no call
reaches its code again, and what the code holds -- the holders its guards
compare with, the closures it inlined -- would otherwise stay alive until
a compile wanting room made a look. An entry a run or a compile still
holds (`regInUse`) waits for a later cycle. While the cache's clocks are
held (`JITHoldClocks`, `seesCollections`) the cycles make no such look:
the room it makes is the collector's timing's.

**Realms.** Code is its realm's, as V8's optimized code is its native
context's (`jitKey`): its pools hold that realm's objects, and it is
compiled against that realm's prototypes and functions. A program run in two
realms warms up and compiles twice, and a call of another realm's function
leaves native code for Go to switch the realm. A function of another realm
compiled because native code calls it is compiled in its own realm, not the
caller's (`jitRegCompile`). Code never meets a realm it
was not compiled for, so that nothing in it checks.

A realm a host drops is reachable from what the JIT keeps of it -- the pools
of its functions' code, what they learned, the closures their calls met --
however its key holds it, so the flush lets go of it (`regFlush`): a realm
none of whose code was used and none of whose functions ran since the
flush's last look (their `regLifeUses`) has its functions' state let go of,
with their entries with no code and their programs (`regLetGoLife`); its
code goes as any unused code does. One that has only gone quiet warms up
again if it runs again. Its key gone, the rest goes with it (`regAge`).

**Refusals.** A refusal is an entry with no code, and marks the template
refused (`closureCode`'s `jitRegRefused`), so that its samples ask nothing
more -- but a function of host operations alone (`hostOnly`), which is asked
again at a budget's end once something it was judged on has changed: a call
it makes is native now (`jitRegCallsNatively`), or its lowering's hints are
new (`jitRegHostOnlySame`). Nothing changed, its budget begins again and
nothing is asked: asked at every budget's end, a disposer Go calls at each
turn of a `using` loop was refused 20,971 times in one run. Native callers'
calls still compile it for them (`LowerRegInline`). Code of any length is placed (see
Allocation). A compile the budget has no room for leaves
no entry, and is not compiled again until the cache has let some code go
(its `life`'s `deferred` and `generation`), so that a function the budget
has no room for is not compiled again at every call Go makes of it.
Deferred, the function warms up again -- its budget begun anew, which its
back edges and calls count down (`jitRegArmEdges`, `jitRegArm`) -- before it
is asked for again, and an ask finds the deferral by a lookup
(`jitRegForAs`): with its budget left spent, every turn of its loop and
every call of it would ask again. A first compile asks for the room its code
is likely to hold (`perInstr`) before it lowers anything; a compile again of
a function whose code the cache holds asks only for the room its last
compile was short of (`reoptRoom`). Placed, the code takes the room of the
code it replaces -- the cache's, with the code kept beside it for a loop, or
that loop's code -- as given back, that code held meanwhile (`busy`,
`regRoomFor`), so that a large function's code is not counted twice and its
compile again refused for the room its own old code holds. No function is
refused for its deoptimizations (see [Exits and
deoptimization](#exits-and-deoptimization), "Deoptimizations end at their
sites").

**What a compile will hold.** The VM weighs it before it asks for a
compile (`jitCompiles`, `jitCompileBytes`): 512 bytes an instruction and 64
a slot, of what the code, its descriptions and its program take -- 260
bytes an instruction at the median of the V8 suite's, Octane's and AWFY's
functions, 421 at the 99th percentile. A function whose estimate is past
the budget is not compiled; like a deferred one, it warms up again and is
asked for again once each budget is spent. The budget bounds what the JIT
holds, not a compile's working memory, which is linear in the function's
size as what it holds is (`TestJITCompileLinear`): some 131,000
instructions are compiled at the default budget, 16,000 at 8 MiB,
whatever their slots. The estimate counts the register code's
instructions, each 20/17 of one of the stack bytecode the front end once
made, the unit the shares were measured in, and its registers.

**Hints.** A template's hint, a slot of the cache's hint table (not a pointer),
names its function's link for generic calls, which native code finds a callee's
code by (`regHint`, `abi.HintTable`); the slot holds the function's address
too. Compiled code has no slot's number in it: a generic call loads the hint
from the callee's template each time it is made (`ClosureHint`), so only
templates name a slot. A slot that a template still names is given to no other
link. One whose link was let go of (`regUnhint`) is set aside (`hintLeft`),
empty, until one walk of the templates has each that names an empty slot name
none (`regForgetHints`), and is then free for any link, its old function's too.
The walk is made where the table is full and a quarter of it or more is set
aside, before it would grow (0.1 to 0.4 ms with 24,500 templates that each have
a slot). It goes by the templates' records, so a template with none is given no
hint (`setHint`), and one that died has none when it is given a record again.
The hint lives in what a template's closures share (`closureCode`), so the
closure holds nothing of the JIT's. Go finds a function's link by it too
(`regLinkOf`), before the map of links, by the slot's link and its key: a link
is in its slot only while the map has it. The table grows only in room made for
its growth (`regHintGrowth`, `makeRoom`); where there is none, the link has no
slot for now and a generic call of the function is Go's until a later link
finds the room. When the OS denies executable memory, the runtime marks the JIT
unavailable for good.

**Debugger.** Runtimes made `WithDebugger` never run native code.

**Allocation.**

- A runtime's code lives in its `Arena`'s code range (`coderange.go`):
  address space the arena reserves at its first placing (or its
  `Prefill`, as the JIT state is made), twice the runtime's JIT budget
  (`jitBudget`, `jit.NewArenaFor`) and at most 4 GiB, committed a chunk at
  a time: 256 KiB on linux and windows, 1 MiB on darwin. Twice, because
  the budget counts the code's bytes, and its chunks hold more: a chunk's
  end that no function fitted into, a long function rounded up to whole
  chunks, the room released code leaves until the rest of its chunk goes,
  the spares. A range that fills all the same has the arena reserve
  another past it, so that no placing fails for want of a range; the
  budget, not the range, is what the flush holds code to. A WebAssembly
  module's arena (`NewReusingArena`), which has no budget of the arena's,
  reserves ranges as it places, each as large as all before it.
  Each function is placed after the last at 64-byte alignment
  (`TestJITArenaMappings`). A function longer than a chunk gets chunks of
  its own one after another in the range, a whole number as long as it,
  which no other code shares, so that releasing it decommits them at once,
  rather than leaving its megabytes committed for the few kilobytes of
  others placed after it, which no budget would count. The code after it
  goes on in the shared chunk.
- A shared chunk counts its code's bytes page by page. A page below the
  chunk's last placing that releases leave with no code is given back to
  the system at the flush's next look (`Arena.DiscardFreed`,
  `discardCode`), each run of such pages in one call: on linux
  `MADV_DONTNEED`, on windows `MEM_RESET` and out of the working set, on
  darwin `MADV_FREE_REUSABLE`. Between two looks, a flush age of the
  program's running time apart, the pages released stay resident, and a
  chunk given back before the look is given back whole, not page by page.
  Its protection stays, so that the chunk stays one mapping (a read-only
  run had split it in three, counted against linux's limit of mappings),
  and the page stays readable, since the walk reads any address of a
  chunk in use, and no code is placed in it again until the chunk is
  given back: placing writes only from the page the chunk's last placing
  ends in on, and a chunk with a reservation open at a look is left for a
  later one, its room lying below that point. So
  the memory a chunk holds follows the code it holds, and no code moves
  (`TestArenaDiscardsFreedPages`).
- A range has a liveness word for each chunk, set while placed code may
  lie in it and cleared before the chunk is decommitted or kept as a
  spare. Go finds the call a frame record's continuation is of by it
  (`Arena.CodeWord`): a range check, the chunk's word, then the call
  marker before the continuation, read in place. A stale continuation
  into a chunk given back is refused, never read (`TestArenaCodeWordReleased`).
  Two runtimes' arenas have ranges of their own, and neither reads the
  other's code (`TestArenaRangesApart`). The tables are a word and a byte
  a chunk: 2.5 KB for the default budget's 128 MiB range on linux and
  windows, 640 bytes on darwin.
  So code of any length is placed, its branches in reach across all of it
  (see [Branch reach](#the-backend)); its footprint, its length among it, is
  counted against the budget as any code's, and code the budget has no room
  for is deferred as any compile is (`TestLongCodePlaced`, `TestJITLongCode`).
- Placing a function makes the pages it touches writable, copies it,
  flushes it and seals them read/execute again. Pages are never writable and executable at
  once, and published code is never patched. Other code in those pages does
  not run meanwhile: an arena is one runtime's, and its native code always
  returns to Go before Go compiles anything.
- `PlaceRawApart` and `NewSSACodeApart` place code while other code of the
  arena runs on other threads, for the WebAssembly JIT's compiles in the
  background and the workers' of register code: from a page boundary past
  everything placed in the last chunk, or in a new chunk, on pages no code
  is in, the codes of one call together (on darwin as `PlaceRaw` would place
  them, since there code is written while other code in its page runs); code
  placed after packs after them as usual. Those pages may have been
  executable before: a chunk used again held code. Under `LayoutSeed` a
  batch begins a drawn offset under 4 KiB past its page boundary, as a
  chunk's first code does, so that a benchmark's placements move the code
  compiled in the background too.
- A chunk is given back to its range when the last function in it is
  released: kept committed as a spare, writable and filled with traps, up
  to two of them, so that the next placing writes no fresh page (on darwin
  only once no chunk is left that never held code), or
  decommitted (`VirtualFree`'s `MEM_DECOMMIT` on windows, `madvise` and
  `PROT_NONE` on linux, `MADV_FREE_REUSABLE` on darwin, whose MAP_JIT range
  is mapped whole at its making and committed by first touch). A goroutine
  of the arena's makes its spares ahead of the first placing and after each
  taken; a flush of the JIT's that finds none taken since its last
  decommits them (`Arena.DropIdleSpares`). A closing runtime gives back
  its arena's ranges if no code or reservation remains (`Arena.ReleaseEmpty`).
  A goroutine filling a spare finishes the release after its last write.
  A background compile taking a chunk meanwhile cancels that release.
  Otherwise the ranges go with the arena, which every code placed in it
  keeps alive (`runtime.AddCleanup`). Placements and releases take the
  same lock.
- Windows flushes the instruction cache with `FlushInstructionCache`.
- Darwin calls libSystem's `sys_icache_invalidate`, once a placing
  (`memory_darwin.go`). The routine of `flush_darwin_arm64.s`, `ic ivau`
  with barriers over 64-byte lines, is kept for a test's comparison of the
  two.
- On arm64 either flush makes every core's caches right, and drops what the
  core that placed the code had fetched ahead. It does not reach the
  instructions another core has fetched already from that memory, which it
  drops at a context synchronization event of its own. So code in pages that
  ran before is given out only once every thread of the process has had one
  since the flush (`Arena.synchronize`): on Linux by `membarrier`, on darwin
  by `thread_get_state` of each, the host's own threads included, one call
  for all that wait. Where Linux refuses `membarrier`, no native code is
  placed (`policy_linux_arm64.go`). Code in pages that never ran, at
  addresses that never did, waits for nothing, being flushed before it is
  sealed. On darwin such a page is made executable once, for good, and a
  placing begins on one, the rest of the page before it left unused, while no
  more than a quarter of the arena's pages is left so (`leavesRest`).
  On a CPU whose exception return is no context
  synchronization event, for which XNU can be built, the argument for
  darwin has a hole. [docs/instruction-sync.md](../../docs/instruction-sync.md)
  gives the rule, its grounds, what remains and what it costs.

  What would come next is for darwin, where each wait stops every thread that
  runs: a runtime's own code need not wait, if the reader synchronizes. Each
  way into native code, a return from a call of Go as much as an entry, would
  compare the thread it is on (`TPIDRRO_EL0`) with the one the runtime last
  synchronized on, and pass an `isb` where they differ; installing code would
  forget that thread. An entry is no such event by itself: Go may go on with a
  goroutine on another thread without entering the kernel. V8 has the thread
  that runs an isolate's JavaScript flush its code, and JavaScriptCore has the
  thread that installs a worker's code pass an `isb`: each has one thread run
  a runtime, so neither has its writer wait. For WebAssembly's code, which
  other threads reach from code already running, V8 lets them run the old code
  meanwhile, and JavaScriptCore synchronizes them once, for gates whose direct
  branch a new tier rewrites; here the writer would go on waiting.
- Linux on arm64 does what libgcc's `__clear_cache` does
  (`flush_linux_arm64.s`): `CTR_EL0`, which Linux lets user space read,
  gives the smallest data and instruction lines and whether either step is
  needed (IDC, DIC); each data line is cleaned to the point of unification
  (`dc cvau`), a barrier, each instruction line invalidated (`ic ivau`), a
  barrier, and an `isb`. Code is mapped read/write and sealed read/execute
  by `mmap` and `mprotect` as on linux/amd64 (`memory_unix.go`); the arena
  reads the page size from the OS, and its 256 KB chunks are whole pages on
  4, 16 and 64 KB kernels alike. `TestRewrittenCodeRuns` rewrites a function
  in place thousands of times and runs each, which a missing or short flush
  fails on hardware (an emulator such as qemu sees writes to code without
  one).

**Darwin policy.** The tier refuses hardened or code-signing-enforced
processes (`ErrUnavailable`, `policy_darwin.go`), entitled or not: under
the hardened runtime, Apple's documents say,
`com.apple.security.cs.allow-jit` lets a process map one `MAP_JIT` region,
and the tier maps one for each arena (each runtime's, each reusing arena's,
and more as a range fills; `memory_darwin.go`'s `reserveCode`). macOS 26.5.2
mapped a second one for a program so signed; the refusal stays, since that
is not promised. Linux has no policy of its own to ask
(`policy_linux_arm64.go`).

**Not the script's memory.** The memory meter never counts the JIT, so a
script's measure, and whether it fails with `ErrMemoryLimit`, is the same
with the JIT on and off. The JIT has a budget of its own (`jitBudget`):
`WithJITMemoryLimit`'s if one is given; else 64 MiB, or an eighth of the
runtime's memory limit where that is smaller. Every program measured fits
the default -- Octane's Typescript peaks at 21 MiB, Octane run whole in
one runtime at 44 -- and the WebAssembly engine's is the same. It is a
ceiling: the flush gives back what has gone unused, while the runtime runs
and as it returns to its host.

**The budget bounds all the JIT holds** (`jitState.held`), as V8 bounds its
code and what describes it by memory, not by a count of functions:

- each entry: its machine code as placed, its entries' offsets and its
  exits' descriptions (`SSACode.Footprint`), what it was compiled with and
  what it has learned, and its object pools with the objects made for them;
- the programs it lowered, one lowering a function (`ir.Program.Footprint`);
- the contexts native code runs in, the hint table, the links, and code a
  suspended call of Go still holds.

Not counted: the arena's free space between live functions, which it does
not reuse until a chunk empties, and the workspace a compile is made in,
which is the process's, the runtime's only while it compiles. Runtime
construction allocates nothing for the JIT.

**Register code in the budget.** Register code counts in what the JIT holds
(`regHeld`, in `held`), against the one budget, and is aged, reclaimed and
flushed: its uses -- Go's entries, the runs
it went on in, native callers' calls -- date it (`regAge`), and a compile
makes it young (`jitRegEntry`'s `used`, its epoch); `makeRoom` reclaims it
with theirs, refusals first, then code unused this epoch and the one before,
least recently used first (`regVictims`, `regReclaim`); and `flush` drops
code unused between two of its looks (`regFlush`), a flush age of the
program's running apart (`jitFlushAge`, `flushNow`), which it takes at a
back edge's check, before a compile and as the runtime returns to its host
with no frame running (`jitReturned`, from `endTurn`), so that an idle
runtime gives back what it no longer runs -- code used is code that
ran, and the callees of code used, inlined there (its keep's `inlined`, what
it learned of its calls) or called natively (its keep's `links`), whose own
uses do not count those runs. What a function with no code learned goes as
that of one whose code the flush drops (`regForget`), once it has not run and
no code inlines or calls it that was used since the last look, runs now, or is
parked (`jitParked`'s `inlined`): the code of some a collection let go of,
others never had any, a caller's code having inlined them, or theirs refused.
It names other functions' code -- two that call each other name each other's
-- and so keeps functions, and their keys, that nothing else does.

A function's state (`regLearned`, a `jitEntry`) counts too: the entry and
what it learned, its pools' objects among it (`regAccount`, `regCounted`),
counted as it grows where its code joins a callee's callers
(`regJoinCallers`), as a compile caches its code, and at every look of the
cache's. A compile is placed only in room for its code and for what it had
the state hold besides -- the pools of the literals, closures and
constructions it makes, filled as it was built (`jitRegPlace`); and the
state is held busy meanwhile, no victim of the room its own compile makes
(`regLifeSpare`). It is made in the room for it (`regLearnedOf`); where
there is none it is kept all the same, uncounted, and counted once its
function's compile asks for its room with the code's (`jitRegRoomAhead`) or
at the cache's next look, which then makes the room among it -- it is made
at its function's first sample, after its first run, and refused, a loop
driving a program's phases had had no code once the first phase filled the
budget. The state of a function the cache holds nothing for is reclaimed
with the refusals, least recently made first (its `serial`, which orders its
function's refusal and programs among theirs too, `regVictimSerial`: ties
left to the cache's maps had a full budget's compiles differ from run to
run), and so is a refusal's with it; a state reclaimed when listed leaves
the floor as it was, which a stream of functions each taking another's room
had otherwise made every compile list the cache again. Code let go of so has
its function warm up anew (`regLetGo`), and compiled again it is compiled
with what its function learned that holds no object, which outlives its code
(`regLearned`): the sites whose speculation failed, the reads and the
arithmetic that met other kinds, where Go went on, the lowerings' hints,
the sites' deoptimizations and which sites are at their top for them. The
callees its calls met, the closures it inlined, the pools its constructions
and literals took objects from go (`regForget`): a pool keeps every object
it handed out, and a closure everything it captured, so kept with a
function whose bytecode outlives them they would keep a finished program's
heap alive, for every later collection to mark again. A closed entry
drops what its code read by address and the targets it was compiled for
(`regClose`); a run's end clears its contexts' records up to the first
context that no call ran in and, with no native code running, the stand-in
frame of a callee's call of Go (`calleeFrame`). The
cache knows a function by its key, not its templates, so a template's code
(`jitReg`) is code only while the cache holds it (`jitRegEntry`'s
`cached`): the template's next call, or its native callers' next call of Go,
finds code let go of and has its closures have none (`jitRegLetGoOf`), the
runs it had counted kept (`jitRegInvoked`), and the native callers' call
compiles it for them again (`jitRegNativeCalleeN`) -- a call in tail
position they left to Go for the stack's depth too (`jitRegTailAsks`),
whatever verdict on Go's entries (`entrySlow`) the code had. A callee let go of
had warmed up: one too long to inline is not taken for one warming up
(below) and is compiled for its native callers at their next call of
Go.

Code is in use, and never let go of, while it runs as Go knows it -- a run
of it, a level of a native call of it Go found, a compile of its function
in the background (`regRunning`) -- or while a native call of it has not
returned, which the frame records say: the call entries write them,
optimized code marking no context, and the cache looks for the function
among the levels the walk finds by them, down from the top of each
stretch (`regCalled`, `regCalledFns`, `jitScanLevels`). So code
under a native frame that is not running -- a program's functions after the
program, which native callers call -- is let go of for a compile asked under
another program's native frame, or flushed there. Code replaced while a run
or a call is in it is closed once the last leaves it (`dropped`,
`regClose`).

**What keeps optimized code under native calls.** Code is let go of only
where no level runs it (`regInUse`): Go knows of none itself
(`regRunning`), and the walk finds none (`regCalled`). A look that may let
go of many codes -- the flush, the room made, the retired code closed, the
state's release (`regLookBegin`) -- walks the levels once for all it asks
of: it runs no script and enters no native code, so that no call begins or
ends under it.

Go knows itself of the runs it entered or took over (`regRuns`; an
entry's `runs` and `busy`), of the levels it found and holds (`levels`,
through `jitRegLevelAt` and each unwinding), of those a call of Go put off
(`regLevelsOf` over the lazy levels), of a compile in the background, and
of code a frame was given away from by a tail call, held until its stretch
ends (`regGiveHeld`).

The walk (`jitScanLevels`) starts at the top of each stretch, a context
whose next context holds no native call it made (`jitRegLevelTops`):

- one marked `abi.LiveCall`, which optimized code never writes: the
  handlers' bridge marks the level it enters (`bridgeIn`), the root of a
  stretch of its own, and clears the mark at the level's end (`levelEnd`);
  Go marks the views it makes of levels. One whose context names no code
  of its own is a breach (`jitRegCodeNamed`), visited as a level of any
  function: every function is called while it stands;
- a run's own, whose code is the run's, or, where a native callee's call
  of Go wrote the context (mir's `frameOut`), the code the context names.
  Every way native code leaves for Go writes the window, the operands'
  first and the code's id there first.

From the top it goes down by the frame records the call entries write
below each window (`jitRegWalk`), to a run's own window or to a record no
optimized code wrote, whose level the handlers or Go called. A caller's
code is found by the marker before the address its callee's record returns
to, so the walk relies on that code not being let go of, which is what it
answers. A frame given away by a tail call keeps its record: the walk goes
from it to the giver's caller. A record's address stays the level's, since
the VM's stack never moves.

Optimized code writes the records, the headers and the context's words,
no mark: a native call shares its caller's context. In Go a level's words are
written through `jitLevel` alone (`TestLevelWordsThroughLevelView`), its
mark cleared only where Go takes the level over or its caller goes on in
its own context. The function a level runs is that of the closure in its
frame's header, which a native entry, and Go for a run, write; in the
package's tests a context whose code is another function's panics
(`selfStrict`).

`TestJITWalkScans`, `TestJITWalkScansPastABridgedLevel` and
`TestJITWalkScansThroughGenerators` compare the walk with the levels'
contexts, as every test of the package does at each question
(`scanCheck`, `walkCheck`); `TestJITRunContextNamesTheTop`,
`TestJITLevelNamesItsCode`, `TestJITLevelCodeLetGo` and
`TestJITSelfIdsGivenBack` hold the rest.

Baseline code is kept by a rule of its own (`blOnStack`, "Memory" of the
baseline tier): an address in it that a frame's record holds, or that a
native context holds while the code waits for a call of Go it makes with
no exit.

A link (`regLinks`) is counted by the code that calls through it
(`jitLink`'s `refs`, `regHoldLinks`: once for each entry's keep, as it is
placed and as it is closed), and is let go of once its function has nothing
in the cache, no code calls through it and no compile under way -- on the
runtime's goroutine (`regBuilds`) or in the background -- asked for it
(`regUnlink`); a call Go makes for a native caller gives a function a link,
for a generic call to find it by its hint (`regHint`), only if the cache
holds something of it (`regLinkIfCached`). A link let go of empties its slot
of the hint table (`regUnhint`), which is given to another link once no
template names it ("Hints" above).

A function's programs (`regLowered`, one lowering for the kinds that share
its program, another for a forwarding callee's) are a cache its compiles are made from, which the budget can
always reclaim: each is the cheapest victim (`jitVictimLowering`), whatever
its function's entry, but for the program the function's code was compiled
from, which that code holds and which goes with it (`regLoweringSpare`,
`regTrimLowering`); the flush lets go of those no compile asked for since
its last look (`regLowerLook`); a compile of the function under way keeps
them (`jitLowering`'s `busy`, a pending job). A compile that asks for one
let go of lowers it again (`jitRegLower`). A compile refused the room for
its code drops its function's programs.

A callee too long to inline that is still warming up is not compiled at
its first call from native code unless its caller calls it often, as
told under the tier-up above (`jitRegLongWarming`, `jitRegCalledOften`);
otherwise it warms up as any function does, so that long functions run
once a frame, as Mandreel's are, do not take the budget.

**What code holds.** An address in code -- a constant of its instructions, a
word of its descriptions of exits and calls -- is no reference to either
collector, Go's or the engine heap's; an object's Ref in it is none either.
Every object code compares a value with by address, or reads or
writes through one, is held for it, strongly, for as long as the code may be
entered, returned to or left through an exit: were it collected, its address
could be a new object's, which the comparison would take for it. Code made
invalid runs on where a run is in it, and compares again; so what it holds
goes when it is closed (`regCloseUnused`), not when it is invalidated. The
VM's tests look at each code in the cache as a runtime's turn ends, and fail
where it has an address nothing of these holds (jit_heldcheck_test.go). They
read the constants where the code has them, among its data and, on arm64, in
its moves (`mir.Code`'s `Text` and `Data`), and take each of an address's
size, from 2^32 up to 2^47, for one, but the numbers the compiler tells them
(`mir.NumberWord`): two offsets packed in a word, an operation's word, a
loop's mark, the bits of a BigInt or of a set of names. One neither told nor
in the program, the heap or the codes' memory fails them too, so that a new
kind of such a number is found wherever the heap lies. A new kind of site
that names an address adds what holds it here, and there:

- its keep (`jitFeedback`, the entry's `keep`): the shapes (`shapes`); the
  objects guards and calls compare with or read, prototypes and callees
  (`holders`); the cells of bindings and of prototype chains' validity
  (`cells`, `chainCells`); the links it calls through (`links`), and the
  functions of those links (`fns`), whose register code a call known by its
  code compares (`ssa.CallSite`'s `ByCode`) and whose own address a
  generator's step does (`ssa.GenStep`'s `Fn`): a link names its function
  weakly; the closures of the callees it inlined, or
  makes in an exit's frames, or called before they had code (`inlined`,
  `made`, `linked`); its pools; typed code's function tables; and, by their
  numbers, the names of its own function and those its instructions have
  (`names`, `learned`, "The names in code");
- the code itself (`jit.SSACode`): its exits' and calls' descriptions and the
  constant global bindings it reads;
- its realm's intrinsics, and its runtime's cells and strings, which a run of
  the code has; a private member's key, which the runtime's atoms hold; the
  heap of typed code, which its register code holds.

What the code holds goes with it, and so must each word that names it. The
descriptions of calls are named by the contexts too, by address alone:
`CallState`, `CallLast`, `GoState`, `GoLast` and `FrameMap`, and the copies of
them the In words keep (`InLevel`, `InCmpSt`). A call that is over stays named
until the next one in the context, so closing a code first clears each of
these words, in every context, that names one of its calls
(`jitForgetCalls`). The VM's tests overwrite a closed code's descriptions and
fail where a context names one (jit_closedcalls_test.go).

Three addresses are compared and not held. The code's own function: the frame
that runs the code holds it, and held by its own code, a recursive function
would live for as long as the cache keeps the code. A callee's environment
and realm, compared with its function's: code runs in the one realm it was
compiled for (`jitKey`), and a function has one environment for good, its
module's -- a module's body is compiled for the one module, an eval's at each
eval, and a script's has none -- so that the function held answers for both;
held, they would keep a dropped realm. And what Go learned of a call's
callees (`abi.GoCallState`'s `JITInSeen`), where a match with another only
has Go make the call without learning.

A function is held for a call at the code's install (`holdFns`), from the
link's key, whose weak pointer was made as the compile asked about the
function (`regLinkOf`): one collected since, in a background compile, has the
code refused, whatever is at its address by then. It keeps its register code,
its constants and the functions inside it, and no object of a realm; the
aging of functions' ASTs, which goes by their compile (`regcomp.ASTGroup`),
does not ask who holds them. Two functions whose codes call each other hold
each other until one's code is let go of, unused or for room.

**Parking** (`jitRegPark`, `jitRegUnpark`, internal/vm/jit_idle.go). Code
holds strongly what it reads by address -- its calls' targets, the
prototypes and shapes its checks compare, the functions and closures it
calls and inlined, the cells and pools it reads ("What code holds") -- and
so does what its function learned (`jitLearned`): held so, code compiled while a
program ran kept that program's objects alive as long as the code lived,
and the cache, which holds code by its function's key, kept the code
whether or not anything else reached the function. A library function's
code held a finished run's closure as its call's target, and through it
the run's heap; zlib's code its 128 MB heap. V8 holds such objects weakly
in its code and feedback and deoptimizes code whose objects die, at the
collection that finds them dead. Here the code of a function that lives
holds its objects strongly while it may run (`traceJITFeedbackStrong`) and
weakly only while it cannot: for what Go's collector frees -- closures,
layouts, functions' bytecode -- there is no such point, a cleanup or a
finalizer running after the collector found the object dead, on another
goroutine, by which time a sweep may have given its memory to a
new one that code comparing the old address would take for it.
As the runtime returns to its host with no frame running, the
cache parks as many entries as the program's running since the last
parking ended pays for at 200 times what each entry of that parking --
its walk, the unparkings since and the compiles again of the code it
lost -- cost (`jitReturned`, `parkDue`, `parkEach`, `jitParkPays`: what
parking costs besides came to some one and a half times that, so
parking's share of the running is some 1 to 2%; a turn too short to
measure parks nothing, and the first parking, which nothing measured
before, all the code), a cost measured by a clock that resolves
microseconds (`parkSpan`, internal/spanclock), since Go's on Windows
moves at the timer's tick and read most parkings as costing nothing,
which had the runtime park at nearly every return. It parks the least
recently used first, by the epoch the cache last saw each used at
(`regUsedAt`, `jitRegParkSome`), as code ages, so that no parking costs
more than the running before it paid for while the cache's code is
parked a slice at a time, the code a program has stopped running first:
paced by the last parking's cost whatever it parked, a parking of one
function's code had made one of seventeen due after a fiftieth of the
running that paid for it, and Octane's DeltaBlue, run once after
Richards, parked its 17 to 23 functions at its end, inside its time. It
parks only code no
run, native call or compile uses, valid or invalidated: out of the cache
(`regParked`), its link cleared, so that native callers call Go, its entry
marked not cached, so that its templates' calls take the path code let go
of takes; and every pointer to a closure, a shape or a
function's bytecode its entry, its keep and its function's learned state
hold becomes a weak pointer of Go's, its slot cleared (`jitParked`), the walk
going into the structures the entry owns alone (`jitParkInto`) and no other.
The engine heap's objects they name by Ref stay named there, unmarked: a
major collection that finds one of them dead notes the parked code as dead
(`sweepJITParkedMajor`, `jitParked`'s `heapDead`).
What a function learned is its own to clear: a record it
takes from a site's cache, which goes on being read, is copied whole, its
lists arrays in it (`jitDeepRead`, `jitDeepAdd`), and the package's tests
look after a parking that no slot it cleared lies in memory a cache,
another function's state or cached code reaches (`jitParkedCheck`). The
walk goes by plans (`jitParkPlan`), one a type, made
once for the process at its first parking from the types' fields, each
the offsets of what a value of the type holds, walks into or empties, so
that a parking reads no type's description; and a parking makes each
object's weak pointer once, however many slots hold it -- Octane's code,
114,000 slots, holds 4,900 objects. A walk by reflection of each value
had cost a parking of DeltaBlue's 14 entries 170 us on a Ryzen 5 3600,
two thirds of it reflection's and a third the weak pointers'; by the
plans, 57. A pool is its function's learned state's, kept across that
function's compiles and taken by the code of the function and of every
caller that inlines it, each listing it in its keep's `pools`: a parking
parks only the pools of the parked function's own state, and of those
only the ones no code the cache keeps takes (`regPoolsInUse`, a look at
each kept entry's list). A parked pool is emptied of the objects made for
it, what its source holds held weakly; it is put back as the first code
that takes it is -- an entry unparked, or code put in the cache
(`regPoolsTaken`) -- and filled again from its source when that code
next runs out; one whose source's objects died is cut loose, of no
source, when the last parked code goes (`regPoolsLetGo`), so that Go
makes its objects. No code that may run fills a parked pool
(`jitRefillPool` leaves such a site to Go): emptied under code that ran
on, its source cleared, a pool had been filled with objects of no source
-- `new Array(n)`'s arrays plain objects, a literal of constants' arrays
empty. Code allocates only from sites wholly alive, as V8's optimized
code holds its `AllocationSite`s strongly, its weak objects only maps,
receivers and contexts, and deoptimizes code one of whose weak objects
died. Its function's learned
state, which other functions' compiles read, is a copy that holds no
object meanwhile (`regForgotten`). No compile is under way then: the
parking waits for the background's. The first use after -- Go's call of
the function (`jitRegEnter`, `jitRegHot`), a native caller's call of it,
which leaves for Go (`jitRegLetGoOf`), a compile asked for it
(`jitRegForAs`), a caller's compile that reads what it learned
(`jitCalleeLearned`, which every callee's feedback is made through,
`jitCalleeFeedback`) -- unparks it: every weak pointer's `Value`, nil from
before its object's memory can be reused, is read once, the pools' with
the entry's, into a list that holds what they point to until the last slot
is written (`jitParked`'s `take` and `put`); all alive, and no object of the
engine heap's found dead, the slots
are written back, the learned state too with what the copy learned
meanwhile (`regRemembered`), and the code goes back into the cache with
its link, no compile made; one dead, the code is let go of as the flush
lets code go, and the function warms up anew. No comparison against an
address an object no longer has is made. Code parked a flush age and
unused is let go of at the next return (`regAgeParked`), however many
parkings came between, but the callees of the cache's code (its keeps'
`inlined` and `links`), as the flush keeps them, parked another flush age;
and parked code is the first `makeRoom` takes. The cadence is parking's
cost, not the flush age: parked once a flush age of the program's running,
the code a program's last turn compiled had stayed held when the turn
ended within a flush age of the last parking -- after Octane, Typescript's
code and some 190 MB of its heap, in most runs on one machine and none on
another. Active code pays nothing:
its entries are tested as before, and a parked one takes paths code let go
of took already, once. The parking also drops `makeRoom`'s list of
victims, an epoch's, which had kept the entries it listed past the turn.
After Octane in one runtime the JIT's live heap is the interpreter's and
some 50 MB in every run, against 250 to 280 MB more before.

**Making room** (`makeRoom`). A compile asks for room for what its entry
will hold before its code is placed. The cache reclaims, in this order, each
least recently used first: parked code; lowerings (a register function's, but for the
program its code holds); refusals remembered; code not used in the last two epochs (old, as V8
flushes code by age); the workspaces. Code used within two epochs, code that
runs, and an entry being compiled are never reclaimed. If all it may reclaim
would not make the room, it reclaims nothing and the compile is refused: the
function runs in the interpreter until some code is old. An epoch is a
collector cycle, or 50 ms.

The cache holds no more than its budget whenever it returns to the program.
A compile, refused or not, ends with a settle (`settle`): past the budget --
the programs its callees lowered, the states its callers joined -- it takes
young code too, the least recently used first, none that runs. A look of
the cache's (`age`, the flush) counts what it holds anew -- every state
measured again, grown by what its code learned at its exits, and the states
kept with no room for them -- and outside a compile or a background
compile's install, whose end settles, it settles at once (`keepWithin`):
at a function's first sample, a link's hint, the contexts' growth, a
regular expression's compile, a back edge's flush.

**Release.**

- `ReleaseClosed` releases code once native frames have unwound; code a
  suspended run still uses stays until the run leaves it, and a level Go
  runs beside native callees pins its code (see [Native
  calls](#native-calls)). Where a panic or a goroutine's exit unwound the
  runtime's calls, their runs, levels and pins stay counted; once the
  outermost call into the runtime has ended, none of them goes on, native
  code having left no address on the goroutine's stack, and the release
  clears them first (`leaveJIT`, `TestJITUnwoundCodeReleased`). A state so
  broken that its release panics is dropped whole; a runtime of the tests
  fails then, and where the release kept the state (`leaveFailed`).
- A failed release keeps ownership for a retry.
- A cleanup (`runtime.AddCleanup`) on each `SSACode` and `RawCode`
  releases the code of a runtime the host dropped without `Close`, once
  the collector finds the code unreachable; `Close` stops it. Not a
  finalizer: an `SSACode` reaches its function, its closure and its
  targets, and through them its runtime and the cache that holds the code,
  and a finalizer's object in such a cycle is never collected -- nor
  anything it reaches, so that every such runtime had stayed in memory.

## What a compile allocates

A compile's garbage costs twice: once to make, and again in the
collector, whose marking a JIT-heavy program then runs under for longer.
So the compilers keep their working memory from one compile to the next,
and make on the Go heap only what the code they make keeps. What they
reuse is reset at a fixed point, and nothing the code keeps points into
it. None of it changes what a compile makes: the same machine code in
both tiers, which `compilediff native` (the optimizing tier's code and
arm64's of the same SSA) and the baseline tier's dumps (`QJS_BLDUMP`)
compare between two builds.

**The optimizing tier's workspace.** Each compile takes a `jit.Workspace`
from the pool -- on the spot, or on its worker in the background -- and no
two compiles share one ([The backend](#the-backend), "Workspaces"). In
`ssa`'s half:

- The `Func` itself is the workspace's (`Workspace.funcs`), and so are
  its lists -- `Entries`, `InlineWork`, `Inlined`, `Unresumed`,
  `Peeled`, `Unentered`, its call sites and the values' argument lists (`refsOf`,
  `siteOf`, `oneSite`). What the VM keeps of a `Func` it copies out before
  the workspace goes back: the entries' shape (`jitRegShape`) and what
  placing the code takes. A job in the background lets go of its `Func`
  and the backend's code as its install ends.
- The builder is the workspace's one, reset at each build; its
  transient lists and maps (the frames' inlined and peeled sets, the call
  maps) are pooled in the scratch and cleared as the build ends
  (`scratchUsed`). A provisional build that falls back to an earlier
  `Func` has both in the arenas at once, neither writing the other's.
- The dominator tree is the workspace's one: `dominators` writes it, and
  a tree holds until the next call. Nothing changes the blocks after
  escape analysis, so `Optimize` keeps its tree across scalar
  replacement's rounds unless the entries change.
- Escape analysis keeps its virtual objects, their states and its plans
  in the workspace's slabs and tables by value ID, not maps, and visits a
  slot node that many frame states share once a classification
  (`nodeSeen`), rewriting only the slots that hold a virtual object.
- Passes return at once where they have nothing to do: `Optimize` leaves
  its substitution table as it is after a round that replaced nothing,
  `knownFacts` visits again only the blocks with a kill, `unboxPhis`
  rejects a phi while it collects them, `rematerializeUpvalues` looks at
  a block's leading phis alone (the sweep after it runs where it ran
  before: wherever a tagged phi and a captured binding's read are),
  `liveBits` has a path for one word of slots, a function whose frame
  states fit one leaf of the slot tree (`maxSlotHeight` 0) takes the
  leaf's paths, a frame knows which of its pcs a loop holds from one
  backward pass (`frame.inLoop`), and a site's host is a byte the build
  reads in line (`builder.host`), asked of the feedback once.

In `mir`'s half:

- The call states' and Go calls' lists, the cells, the rehoming search's
  buffers, the budget stubs' maps and the cold items are the workspace's
  buffers. `finishExits` gives the code arrays of their own, as long as
  what they hold, and the buffers go back cleared; a compile that does
  not finish leaves them cleared at the next rewind. The code's footprint
  (`jit.CodeFootprint`) counts what it holds, so exact arrays count less
  than the doubled ones did.
- The encoding (`abi.Encoding`), a copy of which the compile reads, is
  kept from one compile to the next while its bytes are the runtime's.
- An exit description's inlined frames are a run of the exit frame's
  `Inlines`; a run equal to one already written for an exit (any of the
  frame's, by a hash of its frames) is that run, and a call state's runs,
  which Go writes, are never shared. This changes where a description's
  frames are, not what they are (`TestExitInlines`).
- A cold path is a typed item (`amd64Cold`, `a64Cold`), a value in the
  workspace's buffer with the labels and operands it needs, not a closure:
  a closure that captures what its code reads escapes to the heap, an
  object a cold path. The compiler's list of cold paths holds a nil for
  each item, so that items and the closures the rarer paths still are run
  in the order they were queued -- the k-th nil the k-th item -- and a
  cold path queued while one runs comes after them all, as before.
- `callState` takes the slots to skip as bounds, not a predicate, and a
  call's setup is a method of a value on the stack (`callSetupSite`,
  `callSetupGen`), copied only into the rare cold closures that need it.
- Liveness reads each block's successors as they are, takes a block's
  operations sorted as they are made (`LiveBuilder.ApplySorted`) and
  skips the union where a set equals its neighbour's; `findLazy` keeps its
  flags in one byte arena.

**The feedback's scratch.** A synchronous compile's feedback --
callees' feedback, inline sites, call sites, property cases and
additions, the answers' tables, the root feedback's lists -- is drawn from
the runtime's compile scratch (`internal/vm`'s `jitCompileScratch`), slabs
of chunks whose pointers stay valid for the compile. Placing the code
copies out what it keeps of the root's lists (`detachScratch`), and the
compile's end clears every pointer it left (`release`), so that the
scratch keeps none of the compile's objects alive. A compile made while the scratch is taken, and a compile in the
background, use the heap. A deep addition's chains are arrays of
`jitAddDepth`, a primitive's chain likewise, and a function's polymorphic
sites are kept sorted by pc and searched in halves (`jitPolyAt`). What
stays one allocation per question is what the code keeps: a constant's
cell, made for each read so that the code's references are its own, and a
known read's cache.

**The assemblers.** `Ensure`'s test is `HasRoom`, which callers make in
line; growth, out of line, records that the buffer outgrew its room.
`Bind` and `Offset` are within the inliner's budget. amd64's encoders write
an instruction's bytes through one bounds check of a fixed window; its
`Finish` takes a direct pass where no jump was shortened and builds the
shortening rounds' tables only where a jump is still open after the first.
Its first walk shortens each jump that fits a byte with every other jump
long -- all that V8's x64 assembler shortens, which assembles a function
twice and shortens in the second what fit in the first
(`FinalizeJumpOptimizationInfo`, `is_optimizable_farjmp`) -- and keeps
open those that may fit once others are; its rounds then shorten those,
each round what fits as the rounds before left the code, until one
shortens none (Go's assembler goes the other way: every forward branch
short at first, the function assembled again while one overflows). A
chain takes a round a link: an addition's tests of its operands
(`stringAddCall`), conditional jumps a few bytes apart to its one call,
the farther fitting only once the nearer are shortened, take three
rounds where code without them takes one, and 5 is the most a compile
of the V8 suite, Octane, Are We Fast Yet or the micro-benchmarks takes.
The first round takes each open jump's displacement from one sum over
the jumps shortened and open; each after it takes off it only what the
jumps the last round shortened between the jump and its label remove,
walking the jumps still open and those just shortened, not every jump
again. Made anew each round, the sums had made the encoding of
`TestJITCompileLinear`'s hints shape at 8,000 statements, whose
additions are those chains, 37 times the steps at 1,000, whose
additions a string builder makes and which take one round; it is 15
times now, for 12 times the jumps, the code the same.
arm64's loads and stores of a scaled offset, a 48-bit `MovImm` and a
branch in code without pools take a direct path, and `FinishInto` copies
the words at once on a little-endian host; `ReserveInto` makes the code in
the caller's buffer, as amd64's does. `TestCompilerInlining` holds the
small functions the compilers call for every instruction within the
inliner's budget.

**The baseline tier's compile.** Its buffers are a zone's, reserved with
room for a dense function's whole compile -- 256 bytes an instruction on
amd64 and 208 on arm64, about Mandreel's densest -- so that the suites'
compiles grow none (`archReserve`, `ReserveBytes`); a cold item (48
bytes, one dispatched by a switch for the common kinds) and a stub (24)
are appended in the room reserved (`laterK`, `stub`, their growth out of
line), and the zone's answer of whether a type holds pointers is a cache
of the process's (`zone.Alloc`). The caches' kinds and keys are tables the
VM fills (`Template.ICKinds`, `SiteKeys`), the operations a template owns
and the jumps' kinds are tables made once, and nothing of a compile is
made on the Go heap (`TestBaselineCompileOffHeap`). An instruction's
labels are numbered from its pc (`pcLabel`, `pcEntry`), after the shared
routines' in shared code, with no table of them. The register cache keeps
masks of the registers it holds and of the dirty ones, and the dirty
slots' write-back descriptor as three words it updates at each change
(`cache.go`; `TestCacheMasks`), so that a miss's descriptor is a lookup
by those words (`descTab`) and a block with nothing dirty writes nothing
back; an entry's loader is a chain of one load a step, each step found by
its next step's label, its register and its slot in one word
(`loaderStep`). A batch is compiled on one compiler, the process's
(`blCompilerGet`), which keeps its zones from one compile to the next and
gives back what a large function grew past its keep when the batch ends
(`Trim`, `zone.Trim`); a compile on it makes the code a new compiler
makes (`TestBaselineReusedCompilerSameCode`). A compile past the batch's
reservation (`ErrNoRoom`) keeps its code: the batch is copied out of the
reservation and the code after it, not compiled again.

**Stamps.** The baseline tier's longer templates -- a property read of
each cache kind, a method read, an own property's write, a slot's move,
a global's read and write (in shared code in each of the three ways a
site checks its epoch: held, holding for the block's later sites, alone),
a captured binding's read, a constant's load, a value's truth at a
conditional jump, an equality of two registers the cache does not hold,
an owned call and its continuation, an array's element read and write, a
typed array's element read and write of each element type, a primitive's
method, a receiver's store, a megamorphic read -- are recorded once per
layout from the compiler's own calls and copied after (`Stamp`, in
`asm/amd64` and `asm/arm64`): the bytes the calls emit, the operands
added into the fields they change, the branches to labels outside noted
as fixups. A stamp is recorded on a compiler of a pool's (a `sync.Pool`,
so that compiles in the background record apart), made a new compiler's
state but for its buffers before each recording (`recorder`). A stamp is recorded over each operand's range of one
encoding (`amd64Slot8`, `amd64Slot32`, ...), at the range's ends, one past
its low end and its middle, and serves only operands in it; one past them
is emitted by the calls. Where a jump of the stamp's to a label bound
behind it would be short in the calls' code (`CanStamp`) the stamp does
not serve, nor in unsized code, a debugging run or with `NoStamps`; on
arm64 a stamp serves code with pools too where no pool falls due within
it and none of its branches is to a label past its reach (the pools after
it may then fall elsewhere than the calls' would, the stamp's own
branches queued for none, which moves no branch out of reach). The
stamps are the process's, made under a lock and read with an atomic flag,
for the one layout a process's compiles use. The shorter sequences -- a
stub's miss and link, a routine's two jumps, an entry's word, address and
jump, a loader's step, on amd64 a number's arithmetic and on arm64 a
closure code's element's address -- are written by fused encoders
(`EmitStubMiss`, `EmitStubLink`, `EmitRoutine2`, `EmitEntry`,
`EmitLoader`, `EmitArith`, `EmitCCElem`), each the bytes of
the plain encoders it stands for with one check of the buffer's room. A
jump to a label bound behind it is written at once, in amd64's sized
code and in arm64's within its reach, with no fixup, since no code
emitted before it moves. `TestStampsAsEmitted` and
`TestAMD64StampsAsEmitted` compare each stamp with its calls over its
operands' forms, `TestAMD64OwnedContNextBehind` the continuation's with a
label behind it at every distance about a short jump's reach,
`TestFusedStubs`, `TestFusedStubsBound` and `TestFastStubs` each fused
encoder with its sequence, and
`TestBaselineStampsSame` the micro suite's every compile with one made
without stamps (`Template.CheckStamps`).

**What holds it.** `TestJITCompileWork` holds the optimizing tier's
bytes and steps to a record, `TestBaselineCompileOffHeap` the baseline
tier's heap to none, and `TestWorkspaceMetadata` the workspace's answers'
heap after warm-up. A cache the compile keeps must be keyed by all its
answer depends on, and memory reused must not be reachable from what the
code keeps: a constant cell shared by two reads had the code load one
address for both, a different constant pool, and kept the closure's
constants alive with it (`TestJITSSAConstantCellsAreTheCodes`).

## The write barrier and the marking rule

**The rule: native code does the same work whether the collector marks or
not.** The collector is Go's, which marks while the script runs; the engine
heap's own collections run only in calls of Go, never beside native code. A
path compiled natively stays native while the collector marks: it
stores its pointers into Go's memory through `storeRef` (below), takes objects from its
pools as the paragraphs below say, and goes on. It never tests the
write-barrier flag to leave native code, call Go instead or make an object
by Go's hand, nor to leave to Go what it writes as it leaves, an exit's
records (`recordsTail`, below). The rule holds for every new native path,
and a path that cannot yet keep it is not compiled natively.

It has one exception, which no path makes and the embedder chooses: a
runtime that waits while the collector marks (`WithGCYield`, deprecated, on by
default where the process has one P; `writebarrier.go`). Its point is to give the
collector the P for the marking, so its native code's calls of Go take
Go's way while the collector marks -- the routines' rare work
(`jitStubEnter`, `jitStubCall`), `jitGoFast`'s calls and leaves, the
string routines -- where the runtime waits before it goes on. It is
bounded: only where the runtime can wait (one P and the option on,
`gcYieldState`'s `wait`) and only while the collector marks
(`jitStubMarking`; the string routines read the context's write-barrier
flag); elsewhere every such call takes its fast way. The work native code
does is the same either way; what changes is that the runtime pauses at
those calls. `TestJITSameWorkWhileMarking` runs its runtimes with waiting
off, so that it checks the rule itself.

The reason is more than the calls themselves. Work that leaves native code
only while the collector marks makes code look slow, or makes it exit and be
compiled again, at whatever moment a collection happens to run, and
allocation-heavy programs mark much of the time. A test of a native path
checks it while the collector marks (`jitMarkingForTest`) as well as
plainly. Holding the collector off in a test only hides a breach of the
rule.

**The engine heap's barriers.** A store of a value into an object may make
an old object name a young one, which a minor collection must find. Native
code stores the word, and then, where the value may be a reference and is
one, asks what Go's own stores ask (`internal/heap/barrier.go`):

- of a property, a cell or any other object of one owner, the owner's
  `FlagLogged`: set -- the object is young, or remembered already -- there
  is nothing to do; clear, the owner is remembered (mir's `heapObjBarrier`);
- of an array's elements, or of properties in a store of their own, of more
  than 512 slots, whether the store is young; an old one's card is marked
  (`heapElemBarrier`, `heapPropBarrier`); a smaller one is remembered whole;
- of many slots written at once -- an array literal's, a rest's, a copy's --
  the same, once for them all (`heapElemRangeBarrier`).

For a fixed slot inside the object the code tests the owner's
`FlagLogged` first. Only an unlogged owner takes the out-of-line
test of the stored word's tag. Both that test and the routine that
remembers the owner return straight to the instruction after the
barrier. A separate property store may be carded and needs its own
check even when the owner is logged.

The slow paths are two routines each code shares, which save the registers
the code allocates and call the VM's Go through the context
(`rememberObjRoutine`, `elemBarrierRoutine`; `Context.RememberObj`,
`ElemBarrier`); they collect nothing. No collection runs between a store and
its barrier, since none runs beside native code. A number, a boolean or
undefined has no barrier, nor has anything written to the value stack -- a
register, a keep cell, a call's window, its records -- which is a root every
collection visits. An object taken from a pool may have been made old by a
collection while it waited there, so what native code writes into it has the
barrier too, unless it is a primitive.

**Go's barrier.** What native code stores of Go's pointers into Go's memory
is little: the keys, the layout and the record a for...in's cursor walks
(mir's `forInStart`), the header words an exit keeps in the context's
`InWords` (`keepRoutine`), a block of cells given back to its pool and the
context's `LevelCellsKeep` (`cellsBack`, `storeByFlag`), and a template the
baseline tier's budget notes as due. Such a store tests the runtime's
write-barrier flag first, as compiled Go does. While the collector marks, it
jumps to `storeRef` (`entry_*.s`), which, as `callGo`, is
to the Go runtime a function the code's Go caller called, and calls
`storeRefGo`, a nosplit Go function that stores the word, so that the
compiler's barrier shades the pointer it overwrites and the one it writes. A
routine each code shares saves the registers the code allocates and restores
them after; `storeRef` keeps only the context's register (amd64: the word's
address in AX, the pointer in CX, where to go on in R11, the context in DI;
arm64: R15, R17, R16 and R0, with the link register). The flag cannot change
between the test and the write: Go sets it only with the world stopped,
which native code, never a preemption point, is not. Native code does not
emulate the barrier's buffer: its contents would have to reach the collector
before any safepoint Go could stop the goroutine at.

**Native calls.** A native call is made natively whether the collector marks
or not, with no barrier in its setup: what it writes -- the caller's
records, the callee's frame past the VM's stack's top, the arguments a
callee that keeps them finds in its frame's argument area (mir's argsEntry),
the callee's locals made undefined, the call's frame record below the
callee's window -- is the value stack's, and its words in the context are
values, addresses and numbers (TestJITArgumentAreaShades counts no store of
Go's barrier).

**Context words.** A context holds in its Args and GoArgs, its saved
registers (Regs, XRegs) and its records words that may be an earlier call's,
naming objects a collection has freed since. A collection visits those in
use alone: the arguments by their count, the operands of the call of Go
under way (`jitGoArgsHeld`), the registers its safepoint map names. Go reads
those words as values only through `jitGoArgsView` and `jitArgsView`, and
no callee given such a view writes through it;
TestNoValueStoresIntoContextWords fails on any other conversion of them
to `Value` in the package, and a view's words are cleared when the view
goes (`jitViewEnded`): with its run's others, or as its level ends.

**The frame record.** A level's call entry writes the interpreter's frame
record (docs/calls.md, "The frame record") below its window, as V8's
prologue writes its frame's linkage, in the shape the handlers' records
have: the continuation (where the call returns to in the caller's code,
in the call entry's callRet) at window - 32, the call's word at - 16 and
the caller's window (its locals' register at the entry) at - 8
(mir's frameRecord). The call's word is the
handlers' address of the call in its register code; an optimized caller
gives its operands' first (each call site's callWord, RBX on amd64, X19
on arm64), its call being the state its continuation names. So the
record names the caller's level whole: Go finds the code its
continuation lies in, and the call's state, by the call marker laid
just before the continuation, read where the runtime's code range says
the address lies in a chunk that holds code (jit's Arena.CodeWord): the
marker's code id names the entry (the VM's regSelves), and its index the
call, taken where the entry's code holds the continuation at that call's
offsets (SSACode.CallOf). And the caller's
window and operands in the record's words (the VM's jitRegWalk), as a
machine's return address and frame pointer name a caller's frame, with
no search. The call marker (abi.CallMarker) is 8 bytes of data before
each native call's continuation and before its lazy prefix: the code's
id (the VM's jitRegEntry.self) and the call's index among the code's
calls -- a continuation's of a call that goes to `linkIn` linked, the
index's top bit set and the call's description's address in the 8 bytes
before it (abi.CallMarkerLinked, `linkTail`'s) -- which nothing executes: what comes before it is an unconditional
jump -- the call's own, a native call being a jump, or the lazy prefix
before it -- and no branch goes to it (on arm64 a nop, never run either,
aligns the data to 8 bytes where it would not be, and marker and label are
one run, which no pool of veneers parts). The walk takes the
marker's call only where the entry its id names has that id still and
its code holds the continuation at the call's Cont or Lazy, so that an
id a dropped code gave back and another took names no code but the one
placed, and a continuation of a code given back is refused. mir.Code's
Data lists the markers' offsets, which the encoder verifier, jitprof
and compilediff native step over or compare apart (the id is the
runtime's, numbered as codes come and go). The package's tests compare
the marker's answer with the binary searches it replaces (regCodeAt,
and SSACode.CallAt over each call's Cont and Lazy), refusals included,
at every walk (jitTestConfig's markerCheck). Each native call has a lazy
prefix of its own, a jump to the code's lazy exit laid before it, where
a deep call in tail position returns (tailReturn) and where Go sends a
return into code made invalid (jitLazyFrames), so that a patched record
still names its call. The package's tests check, wherever Go reads the
levels of native calls -- each call of Go, exit, throw taken, level
found, stack trace, run entered and patch -- that the records name each
level (jitTestConfig's walkCheck): by the records alone, as production
reads them, and in the view checks' lane (QJS_TEST_VIEWCHECKS) as the
contexts do too (TestJITWalkMatchesContexts): the innermost run's levels
whole at a trace and a patch; at an exit, a run entered, a throw and an
unwinding's start its top 256 and those below that no such check has found
as they are now, and the whole walk at a run's first of each and at one in
16 (jitWalkMarks), so that a recursion which exits at each level is checked
in work that grows with its depth (TestJITWalkCheckLinearInExits); the one
level an unwinding makes a frame of or ends, and the top level at a call of
Go and while the native loop unwinds, alone. An outer run's levels were
checked as it ran, and native code changes them again only once it runs
again; by the records alone, a stack trace and a patch, which read every
run's levels, check every run's, a trace once for all the put-off calls it
makes frames of. A call of Go changes lower levels only on a path that ends
in an exit, an unwinding or a trace, which checks them first, so every level
is checked before Go uses it, and the check's work grows with an
unwinding's depth, not with its square (TestJITWalkCheckLinearInUnwinding),
nor with the number of runs a recursion through the interpreter stacks.
Go's scans of every level (the VM's jitScanLevels: the functions native
calls run, the code a cache's room keeps, the returns sent to lazy
prefixes) walk down from the top of each stretch of levels: a level
whose next context holds no native call it made (jitRegLevelTops). A
level the handlers' bridge entered is marked a native call's too
(`LiveCall`) and takes the next free context, which is the one past a
run's top level where that level called by the handlers (jitIn) and Go
has made its view: it is the root of a stretch of its own (its
context's `Native`), never the callee of the level before it
(nativeCalleeIn). Taken for one, it left the run's levels with no top,
and every scan missed them.
The entry writes the record last, once the frame's registers are in the
context. The call site writes
none of it: written by each caller, the stores had been at every call
site, the window kept in an SSE register for them, and asm_fib's calls
7.5% slower on a Zen 2. The bridge, which
enters a level from the handlers with their record written, gives the
call entry the words that record holds -- the handlers' continuation,
call and caller's window -- which the writes leave as they are. The handlers' records also hold the caller's closure (- 24); an
optimized level's closure is its header's, and Go reads a record's
closure and call words only of the handlers' records (a check in the
package's tests, nativeRecordCheck). Every slot a native frame writes
reads as a valid Value to what walks the stack -- the memory meter, a
collection, stack traces: a code address or a window's reads as a number
(TestJITRecordSlotsReadAsValues).
The callee returns through the record as every tier returns, the
handlers' retPop too (returnTail): the window that ended in R8, the
continuation from it - 32, the caller's window into the code's window
register, RSI, the value in retNum (RAX; on arm64 X4,
X1, the value in X15), the context its own, the caller's too,
copied into R9 (X5) for the handlers' continuations (a level Go entered
returns to Go) -- two loads of the record, as before it had the
handlers' shape.
An optimized continuation takes the value and the window from the
registers and reads nothing else of the record; a handlers' one, the
interpreter's, `blCont`, `jitBack`, `levelBack`, keeps the value in the
scratch, takes the window into R12 and reads the record's call into RBX
(nativegen's contIn) before it makes the caller's state again.
A generator's level that a loop's step or a call of next resumed runs on
the generator's own values, with no record below them: its record lies
below the room genFrame makes past the step's frame (W, the level's
base), in the step's frame's last four slots, written as a call entry
writes one, and its return reads it from there, R8 (X4) that room's
start, its operands' first less a constant of the code. The VM finds a
level's continuation, to rewrite it or to go on there, by jitCallBack,
below the level's base. A level
the handlers entered returns to their continuation as any return does,
R9 (X5) its context, which mir's return leaves there (the handlers'
return leaves 0): the continuation's one test of it, and the level's end
(nativegen's levelEnd) where it is set (docs/calls.md). The record
lies in the caller's frame's last four slots (abi.RecordRoom), which every
code's frame has past its values and its header (mir's recordBase), as the
interpreter's record lies in its caller's register file below the window.
That no value lies there is held by a check too: jit.ExpandCall and
CallSlots panic where a call's state reads a slot its record lies in
(abi.CallState's RecordSlot). The levels Go
unwinds into the native loop's frames (jitUnwindBegin) write their records
in the same slots.
The result goes from the return's register, or from `RetValue` after Go
finished a callee that left native code, into the caller's keep cell (and a
`super()`'s into its `This`), plainly. So Go resumes native callers, and they
call on natively, whether the collector marks or not.

**What a level reads as its own.** Every level of a run's native calls
runs in the run's context, which each native call writes its callee's
words to: a word a level reads as its own after a nested call comes from
its header, taken at its entry, or its frame's registers, never from the
context at the moment of the read. The words, by where each comes from
(mir's ownBase and ownDisp read the header's where the code lays it, the
context's otherwise; amd64.go, arm64 alike):

| Word | Read by | Where it comes from |
|---|---|---|
| this | slotAddr, runCold, sourceAddr (LevelThisNum); lexThisAt | header: only a derived constructor has a this slot, laid under ssa.Func's This; every other level's this is its window's register 1, which arrows take (LexThisReg, the VM's jit_ops.go) |
| instance | callSetupSite, windowSuper (LevelInstanceNum) | header: super() only, a derived constructor's |
| function | superParent (LevelFunction) | header: a derived constructor's |
| tail frame, frame's this | tailDeep (LevelTailFrame, LevelFrameThis) | header, under hdrTailsSelf |
| argument count | call, argRead, frameMade (LevelArgc) | header, under FrameArgs, filled by argsEntry (the count a caller gives with `abi.ArgcInPlace` set, the bit taken off); a level Go entered reads `InWords.RootArgc`/`RootArgs` written by `jitForwardEntry` (ownArgs, loadOwnArgc), separate from `Context.Argc`/`Args` which native calls share as a transit buffer |
| upvalues, cells, closure, loop, depth | everywhere | header words only |
| a generator's sent value, entry | genFrame, genCall | the context, at the step's entry, before any call |
| a callee's this (CallThis) | windowSetup, windowForward, callSetupGen | written by the caller just before the call, read at entry |
| Locals, Stack, Base, Code, Regs, ReturnTo, ResumeBase, RetValue, In, the GoArgs family | the exits, calls of Go and returns | transit: written just before Go or the callee reads them; a level takes its window back from its record or registers after a call |
| BackEdges | the polls | the run's interrupt budget, shared by design |
| new.target | super()'s setup and new_target (LevelNewTarget); Go's frames | header: laid for a derived constructor and for any code that reads new.target or makes an arrow that does (bytecode.Function's UsesNewTarget, ssa.Func's NewTarget), taken from the context at entry, which leaves none there (derivedEntry) |

Go reads a level's words for the frames it makes of it the same way:
new.target from the header (jitLevelHeaders, for jitRegPushLevel), a
construction's receiver from the
window's register 1, where every construction's call setup writes it
(jitRegConstructs), and a callee frame's this from register 1
(jitCalleeFrame). Read from the run's context, a class's constructor that
read new.target after a construction of its own saw the nested one's,
and a construction Go finished after one returned the nested instance
(TestJITNewTargetAfterNestedConstruction,
TestJITConstructionAfterNestedDerivedConstruction); a context of each
level's had kept them apart. TestJITLevelWordsAfterNestedCalls holds the
rest against nested calls: receivers arrows capture, arguments read
natively and by Go after nested calls with arguments and a forwarding
apply, arguments.callee, super's home object, a generator's state across
another's. A change to what the context holds, or to what a level reads
from it, is checked against this table.

**The order of a call's writes.** An object a
call takes from a pool goes to the call's keep cell only once every operand
is read, as a call's result does: an operand may be read from that very
cell, where the call kept the object it made the turn before -- `v = [v]`
in a loop (mir's `arrayLiteral`). A loop's step writes its keep cell
plainly, whatever it steps to: an array's element, a Map entry's, a
`for...in` key off the layout's keys the cursor walks, or the VM's string of
an array's index (mir's `iterStep`, `mapStep`, `forInStep`, `forInIndex`),
and an element read by a key (`keyedRead`). The cell holds one value of the
code's own, so the one it overwrites is a definition of that value nothing
reads again.

**Reading before writing.** What an exit or a call writes over the frame it
reads first: a call in tail position's operands go into `GoArgs` before the
frame is written over; and of an exit's records
(`recordsTail`) the first pass reads every value they write into the
records themselves -- one record may read a slot another writes -- and the
second writes them, one word each. So an exit writes its
frame natively, and a yield suspends its generator natively, whether the
collector marks or not.

**What Go applies.** Go applies records only where native code never wrote
them, the same whether the collector marks or not: a native call's caller's
state, which the call describes rather than writes
(`abi.Context.CallState`), Go expands (`jit.ExpandCall`) and writes when the
callee leaves native code (on a register frame, `jitRegApplyRecords`); and
an exit that leaves its frame to a description (`abi.ExitDescriptor`) Go
writes from it (`jit.ApplyExit`). Nothing is Go's for the marking's sake,
and nothing leaves native code for it: code is compiled only with `storeRef`
(`abi.Encoding.StoreRef`).

**Waiting for the marking.** A runtime made with `WithGCYield`, in a
process with one P, waits while the collector marks (`gcYieldNow`), so that
Go's idle mark worker marks at full speed rather than a quarter of the P.
It waits only where Go runs already -- after native code has returned to Go
(`jitRegStretch`), at the top of a call of Go from native code
(`jitHostCall`), in a pool's refill and at the interrupt check -- never by
leaving native code: the code does the same work, with or without the
option, marking or not.

`TestJITSameWorkWhileMarking` holds the code to the rule: every test of
the micro-benchmarks is run with native code seeing the collector idle and
marking, and must make as many calls of Go, leave as often, have the
interpreter finish as many runs and have Go apply as many records in both.
Its list of known breaches only shrinks. The collector is held off so that
only the flag differs, a few tests in each hold. The process's memory
limit still makes it collect once the heap reaches the limit, and a
collection in one run and not the other empties the megamorphic cache and
clears weak maps' entries in that run alone. So runs that a collection
entered are not compared; they are made again
(`TestJITSameWorkWhileMarkingSeesCollections`).

## Regular expressions

A runtime made `WithJIT` compiles a regular expression's pattern to machine
code, on amd64 and arm64, as V8's Irregexp compiles one: the first match
over a kind of subject is the matcher's, and the second makes the code
(`nativeAfter`, V8's tier-up). The kinds are an ASCII string's bytes and a
string's UTF-16 code units, each with its own count, its own code and its
own refusal. Under `QJS_JIT_STRESS`'s threshold the first match makes it.
The code is placed and entered as `RawCode` (`raw.go`, `enterRaw`), with a
context of the regexp package's own, and keeps the execution boundary's
rules.

**The code** (`internal/regexp/native_gen.go`) is the whole search, not one
attempt: it resets the captures, counters and marks, passes over the
positions no match can begin at -- the pattern's first units a word at a
time, a class's a unit at a time -- and under each attempt pushes its
failure address. The first instruction saves the start in capture slot
zero, where failure reads it to advance to the next position. Neither
bound of the whole match needs resetting or undoing. Each of the program's
instructions is made as the matcher's run does it, in registers: the
position a pointer into the subject, a backtracking stack of its own whose
choice points are the addresses of the code that resumes them, and whose
group, counter and mark writes push the code that undoes them, as V8's
code does, rather than a trail. A required literal is still found by Go
(`strings.Index`): the code returns when the search has passed where it was,
and Go finds the next and enters where the code left off. What a character
matches is worked out as runs of code points when the code is made
(`native_sets.go`), from the matcher's own tests: a few runs by comparisons,
ASCII by a 128-byte table, the rest of the BMP by a two-level bit table or a
compare tree. One generator writes both machines' code through a macro
assembler (`native_masm.go`), as Irregexp's writes through its
`RegExpMacroAssembler`, so every instruction's code changes on both at once.

**The same work as the matcher.** Steps are counted exactly as the matcher
counts them, so the 100M-step budget fails at the same instruction and the
interrupt check is asked at the same step. The code returns to Go to grow
its stack, for a check or the budget, and every `nativePoll` (65,536) steps,
since it is never at a safe point. A pattern the code does not do -- a
lookaround, an instruction that reads leftwards, a backreference under the
`i` flag over UTF-16 -- is refused for that kind of subject, and matched by
the matcher.

**Placing it.** The VM gives the regexp package a host (`regexp.NativeHost`,
`internal/vm/jit_regexpnative.go`), so that `regexp` imports nothing of
the JIT's: `Place` puts the code in the runtime's arena and `Room` counts it
against the JIT's budget, making room as a function's compile does. Code the
budget had no room for is remembered by its size, and asked for again every
`nativeRetry` (64) matches before it is made again. A pattern's code is
given back by a cleanup whose argument holds only the code and the host's
count, never the host: the host reaches the runtime, and so the pattern, and
would keep every JIT runtime alive.

**Calling it from native code.** `RegExp.prototype.exec` and `test`, and
`String.prototype`'s `replace`, `replaceAll`, `match`, `split` and `search`
called with a RegExp, are leaves (see [Built-ins and
leaves](#built-ins-and-leaves)): native code calls them without a frame,
for any pattern, global and sticky ones included. A match that would fail
-- its step budget spent, the check's interrupt met -- errs with nothing
written (`errRegExpLeafAgain`), and the call is made again with a frame,
which throws; the match already found past the budget is remembered
(`regexpLeaf.spent`), so it is not made twice. The leaves' checks ask
whether `RegExp.prototype` and `RegExp` are as the realm made them
(`propsIntact`), which a pristine layout answers at once, as V8's
protectors do, and every way of changing a watched property clears.

**The routines.** A leaf's call of one of the seven, of the arguments it
takes -- one for exec, test, match and search, one or two for split, two
for replace and replaceAll -- jumps to a routine of its own
(`ssa.CallSite`'s `LeafKind`, mir's `leafTarget`, `abi.GoStubRegExp*`)
rather than to `LeafFast`: machine code for amd64 and arm64 that
`internal/vm/internal/regexpgen` lays from package vm's layout, linked
into the binary (`internal/vm/regexproutines`), as V8's RegExp builtins
are code of its CodeStubAssembler and Torque. On arm64 the linker aligns
the routines' block to 64 bytes, so growth elsewhere in the binary keeps
their instruction offsets within a cache line. A routine makes the whole
call as Go's leaf does, or goes on to `LeafFast` with the call as it
found it, before it has written anything a script can see. It makes it
where the RegExp is one the realm made (its shape the realm's first
RegExp's, `jitRegExpRealm.initShape`), `RegExp.prototype` is pristine,
split's RegExp's species `RegExp` itself (`RegExp`'s shape pristine),
the subject a string -- a rope it flattens, and a UTF-16 string's code
units it keeps with it, through Go (`jitRegExpRefillStub`) -- `lastIndex` a
number, its property writable, and a replacement a string; and goes to
Go for a function replacement, the `d` flag's indices, more than 31
capture groups, a memory meter or a test's hooks, and a pattern the code
does not do. It reads `lastIndex` with ToLength where the flags
say, backs a `u` or `v` search up out of a surrogate pair, and finds the
matches as the matcher's search would: a literal, a class or a
case-folded literal by its own scans, 32 bytes at a time with SSE2 or
NEON. An ASCII literal scan uses the first set bit in the two
comparison masks to locate the candidate. On arm64 each matching
byte contributes four set bits, on amd64 one. The remaining bytes
of a longer literal are still checked at the candidate. Other
patterns enter the pattern's code, which goes
back to the routine at its end (`regexp.NativeCtx`'s `retAddr`) rather
than to Go. Then it writes `lastIndex` and the realm's legacy statics
(`legacyRegExp`), and makes the result: exec's array with `index`,
`input` and `groups` from the realm's pools of match blocks (one to four
captures; more, one allocation each) and its groups objects (a layout
shared by up to eight names, `groupsLayout`). An ASCII subject's pieces go
into exec's array in one loop, which copies up to 16 bytes in place and
tells of the array once, after the last of them: an allocation never
collects, so that no collection comes between two pieces, and only an
array made again (`RMarkReuse`) is old
(`TestJITRegExpFillsCaptures`). It makes match's and split's
arrays from pools of plain arrays (one to eight elements), replace's
string from pooled blocks of 32, 80, 144, 272, 520 or 1024 bytes or one
allocation, the pieces a template's `$$`, `$&`, `` $` ``, `$'`, `$n`,
`$nn` and `$<name>` name; and the substrings of a UTF-16 subject as
canonical WTF-8, a cursor walking its code units and its bytes together.
When an offset precedes the cursor, the routine walks back by whole
code points or starts over if the beginning is closer. In particular
the first capture after each whole match no longer costs a scan of
the prefix. A cut inside a pair leaves the cursor on a boundary.
When the subject or replacement is wide, the length pass records each
nonempty piece's byte address and length on the matcher's backtracking
stack, free once matching ends. The arguments keep both strings alive
across allocation. Up to 128 pieces copy from those records in order.
Beyond that the copy walks the spans, converting the subject's offsets
to bytes after saving the last match in code units.

A global call's matches are kept as their spans in a buffer of the
runtime's (`jitRegExpScratch.spans`, 512 inline, doubled through Go,
given back past 16,384) until the last is found, so that nothing is
written for a call that goes to Go halfway. A result nothing reads
(`RMarkDead`), exec's array made again in its last memory (`RMarkReuse`)
and a literal's RegExp given back to its pool (`Give`) are as the Go
leaf's. A replacement whose joins would pair a surrogate's halves, or
cut a supplementary code point, goes to Go before anything is written.
The routines do the same work whether Go's collector marks or not
(`TestJITSameWorkWhileMarking`).

The replacement parser scans literal text up to the next `$` in one
run. While parsing, `saveRunAt` records the closing `>` of a named
reference. A failed search sets it to -1 so that later `$<` sequences
stay literal without rescanning the suffix. Other substitutions still
apply. Match collection reuses the slot after parsing.

A global match and a global replacement by plain text need each whole
match's bounds but only the final hit's groups, for the legacy statics.
The Go matcher writes a new hit over the previous hit's groups only on
success. The native replacement routine searches past them, since even a
failed attempt can write capture slots. Its output stride (`saveN`) starts
at the full capture width (`saveWidth`). When the offsets would need a
larger buffer, a plain replacement packs the hits in place, reduces the
stride to two slots and slides each subsequent hit over the preceding
one's groups. Templates with substitutions keep each hit's captures.

For a global replacement whose subject could exhaust even
the largest native offset buffer, the routine gives the call to the leaf
when the retained buffer fills. On long subjects the leaf and interpreter
consume completed batches of matches. For plain text they store the gap
before each run of adjacent hits, its length and its replacement count as
unsigned varints in blocks. This keeps the offsets for only one batch,
even when match lengths vary. The last hit stays with the matcher until
the legacy statics have been written. The output length in code units is
known before any text is copied.

For substitutions the matcher ends a batch on a complete hit. The
consumer measures the gaps and the referenced groups in code units and
bytes, storing differences between successive offsets as signed varints.
A single batch needs no encoding. After the last hit has supplied the
statics the consumer reuses its space to decode one hit at a time. It
checks the result length before reserving the output. Cuts through a
surrogate pair count each exposed half separately, and the string builder
joins halves that become adjacent. Callbacks and custom exec results
still follow the ordinary replace loop.

For a global match longer than the routine's retained offset buffer
can hold at one hit per unit, the Go leaf counts a literal's matches
and fills the array with one string. For a wide subject, match and
replace check before preparing its UTF-16 units whether the leaf can
search its bytes instead. Exact literals contain no surrogate, so a
byte match cannot cut a pair. For a non-ASCII literal this path applies
when the maximum number of hits exceeds the retained buffer. The
leaf uses the literal's byte length to copy gaps and its code unit
length to compute the result length and the final match's offsets.

For a single class on ASCII the leaf keeps ranges of nearby matches
and fills the array with the runtime's character strings. Both paths
share replace's scan and leave a sticky pattern to the ordinary loop.

**The routines' poll.** A routine's entry gives it `nativePoll` steps,
and every entry of the pattern's code in its loops spends from them, one
step for the entry and the code's own: a global match, replace or split
runs natively no longer than one match may before native code goes back
to Go, and past them the routine goes to Go, which makes the whole call
again with its own poll. Where the runtime can be interrupted -- an abort
channel, or a context that can be cancelled, as qjs's always can -- the
routines run as well, with the same steps: a match past them goes to
Go, whose matcher asks the check, and the global loops count the
interrupt counter down between their matches as Go's ticks do, calling
Go for the check where it runs out (`jitRxRefillTick`). On the routines'
paths an entry only finds whether the runtime can be interrupted; the
rest of the check's work -- a stopped runtime's refusal, the mark that
has the loops tick, a test's switch -- and each tick past its flag's
test are laid after every routine (`emitCold`), so that the paths keep
their code, and the points they run through are pinned at their offsets
modulo 4 KB (docs/optimizing.md, "The layout lock"). A stop leaves lastIndex and the legacy statics where the
specification's steps leave them at the point it lands, the same on
every tier: those of the last match a global loop made, lastIndex past
it, or, where it made none or the call is of one match, as they were
(lastIndex 0 where a global match or replace has written it first).
A routine that finds the stop in its loop goes to Go marked
(`jitRxFlagStopped`), its matches where Go reads them, and the leaf
commits what Go's loop would have and returns the stop (`jitRxStopped`);
the call made again with a frame stops at its first tick. A test's
switch stops a loop after a given count of matches on every path
(`testConfig.regexpStop`, `jitTestConfig.rxStop`).

## The baseline tier

The baseline tier gives a template machine code of the register code as
it is, one template an instruction, between the interpreter and the
optimizing tier: no SSA, no speculation it must undo, a compile of a
fraction of a microsecond an instruction. It is
`internal/jit/baseline` (the compiler) and `internal/vm`'s
`jit_baseline.go` and `jit_baseline_tc.go` (when it runs, where its code
goes).

**The compiler.** `baseline.Compiler.Compile` walks a template's
instructions once. For each it emits the template the compiler owns
(`op`), or a jump to the instruction's handler (`handler`). An owned
instruction's fast path is the handler's fast path for the kinds the
template's feedback says it meets -- the operand lattice, the element
lattice, the inline caches' kinds and keys read at the compile
(`Template.ICKinds` and `Template.SiteKeys`, a byte and a word a site,
which the VM fills as it makes the template; `ICKind` and `SiteKey`, a
function each, for a caller that gives no tables) -- and anything else is a
**miss**: the instruction run by its handler. A miss and a handler run
end where every handler ends, in the table's dispatch of the next
instruction, whose entry in the **baseline table** is the **resume stub**:
it jumps to that instruction's code by the template's **pc map**
(`closureCode.jitBLMap`: the code's address, then an offset for each
instruction), so the frame goes on in baseline code at any pc. Where the
template has no baseline code the stub goes back to the feedback table.

**Calls.** call_w, call_method_w, their tail calls and new_w are made by
the **owned variant**'s handlers (`native_owned_<arch>.s`, nativegen's
`owned`, built with the JIT alone; vm's `native_owned.go`), which write
the code's continuation as the callee's record's return and enter the
callee at its template's entry word: docs/calls.md, "Calls baseline code
makes", "The entry word" and "Code a record returns into". The code
writes its block back before the call; a call left to Go goes on by the
resume stub, as any exit; returns run by their handlers, through the
table.

**Throws.** Every continuation a frame record's return names has a
second address 16 bytes before it, the continuation's handler search;
Go enters it where the caller's handler table catches the throw its
callee ended with, and drops a frame with no handler itself:
docs/calls.md, "Throws". In baseline code each owned call's
continuation has its own (`throwPrefix`).

**Calls between the tiers.** The interpreter's and baseline code's calls
of optimized code (the bridge) and optimized code's calls of callees with
none (`jitIn`) are the native loop's: [Native code in the VM's
loop](#native-code-in-the-vms-loop).

**Blocks and the register cache.** The compiler holds numbers in XMM4 to
XMM15 within a block (`cache.go`): a slot read as a number is loaded
once, checked to be one (`cmp r10,[slot]; jbe; movsd`), and kept; a
number written is kept dirty and written back at the block's end, at a
miss (by a descriptor of the dirty slots, one routine a compile), before
a handler run and before a jump. A block starts at a jump's target, after
a jump and after an instruction its handler runs (`blocks`, `target`,
`templated`); `jump` panics where a target is no block's start. Each
instruction whose block holds slots has an **entry** that loads them
from the frame, which the resume stub enters. Where a slot it loads is
no number -- a site compiled before it ran, whose code holds its result
in a register, meeting a string, an object or a BigInt -- the entry runs
its instruction by its handler, as a miss with nothing to write back,
the frame staying in the baseline table: the rest of the block runs by
the handlers, each entry failing in turn while the slot is no number,
and the next block, which holds nothing at its start, is the code's
again. No frame goes on in the interpreter's table but one whose code
was dropped. A loop of one block keeps its numbers in registers across
its back edge (`loops`, `prologue`).

**Routines.** What many sites share is laid once a compile, past the hot
code: the engine heap's barriers (a cell's, a property's, an element's;
`layBarrier`), megamorphic reads
and writes (the realm's shared cache, the object's own table, its
indexed table), prototype reads, primitives' methods, appends and hole
fills, typed arrays' reads and stores, string equality, the learning of
a lattice byte, ToInt32 of a number past 2^63. A routine's way back is
R14.

**Two numbers first.** A relational comparison whose site met anything but
numbers once -- a string, an object, null, or a BigInt, which another runtime
of the same code may have met -- may meet numbers alone from then on. Native
code compares two numbers itself there before it calls Go (ssa's
`numbersFirst` and `compared`): each operand that is no constant is tested by
its word against the numbers' limit, the left one first, and the first that is
no number leads to the one call of `GoCompare`. A NaN is a number: the
comparison answers it, false. A comparison's value is a phi of the two
answers; a branch tests each where it is made (`threadBooleans`), so that two
numbers make no boolean. A site of strings, objects or BigInts pays two
instructions, or four where the left operand is a number.
`TestJITCompareNumbersAfterOtherKinds` compares every form with the
interpreter in each tier, and `TestJITCompareNumbersCallNoGo` counts the calls
and the leaves: none. `==`, `!=`, `===` and `!==` keep no such mark.

**Comparisons of objects.** A relational compare-and-branch whose
operand lattice has met what is no number is a call of Go's comparison
from the code (vm's `nativeBLCompare`, through callH with no exit, as the
BigInt operators' generic paths call Go), and so is the miss of a compare
of a register and an upvalue, which has no lattice, and of a loose
equality: no exit and no handler run. An operand's conversion may run
script -- its valueOf, which may assign a binding it captured, a frame
slot the block holds -- so the block's slots are written back before the
call and none is held after it; the code goes on at the branch's target's
start or after it. A backward branch taken counts its back edge and spends
the interrupt budget in the call. What Go does not finish there -- a throw,
a back edge whose budget is spent -- it finishes at the instruction's exit
(`toExit`), where `rsCompare` throws the error or takes the branch the call
made (`regState.pend`) rather than compare again.

**Feedback.** Baseline code records what the feedback dispatcher records,
byte for byte (`TestBaselineFeedbackSame`): an instruction whose lattice
byte lacks what its fast path meets learns it out of line. A site whose
lattice has met what its template never handles -- strings at an
arithmetic site, BigInt or float16 elements, string keys -- is left to
its handler at the compile rather than missing at every run.

**Both architectures.** The compiler writes amd64's instructions through
package `blasm`: on amd64 the amd64 assembler itself; on arm64 an
assembler of the same instructions in arm64's, on the registers arm64's
register interpreter keeps for amd64's (RAX..R9 X0..X5, RBX X19,
R12/R13/R15/R11/R10/RDI X20 to X25, R14 X15; X6, X16, X17 its own; X7
the barrier flag). The flags are amd64's as arm64 can have
them: each branch's condition is chosen by what set them -- a compare, an
addition, a test, a float compare -- and a branch on flags nothing known
set panics at the compile. CVTTSD2SI's 1<<63 is made from FCVTZS's
saturation. arm64's feedback dispatcher has amd64's resume stub and
table switches.

**When.** A template is given baseline code when it has spent its
baseline budget, 8 runs of its length in its runs or its back edges
(`jitBLRuns`), in batches of about 1,024 instructions placed
together (`jitBLEnqueue`, `jitBLCompileBatch`; V8-like: V8 compiles its
batch at 4 KB of estimated code, 7 bytes a byte of bytecode, about 585
bytes of it, counting a function again each time it is enqueued as a
template due again is counted here; 1,024 register instructions are some
145 KB of code), in the background where
the runtime compiles there (`blJob`), installed at a check
(`jitBLDrain`). `JITBaselineFirst` compiles at a template's first run.
The budget is counted in a word of the template's own (`closureCode`'s
`blLeft`), apart from the optimizing tier's: the feedback dispatcher's
returns add the run's work -- the returning instruction's position, as
V8's Return spends a function's budget -- and its back edges their
distances, and the add that overflows has spent it (`blArm` arms it at
the budget's end less the work). The handler then notes the template in
the runtime's ring (`Runtime.blDue`, `blDueAMD64`/`blDueARM64`, through
the write barrier's routine while the collector marks) and goes on: Go
is not entered for it. Go reads the ring at its next stop -- a check of
the optimizing tier's, an interrupt poll, a return to the host
(`blDrain`, `blDueOf`) -- and asks for the code: the function's where the
runtime has it, else the template queued for its batch, as V8's tick
enqueues a function for its batch compiler. With the tier alone the
interrupt budget is cut at a due (`blDuePoll`), so that the next poll
asks, and a template waiting for its batch comes due again after as much
work again, which counts towards the batch once more; beside the
optimizing tier, whose checks ask again for a template that waits, its
code's polls stay as they were. A kept callback whose optimized entry
was judged slow bypasses those checks. Its ordinary interrupt poll
counts a waiting template towards the batch again and lets the next
entry use the code the poll installed (`regCallback.poll`).
A full ring leaves the template to come
due again after a little more work. The Go table counts the budget at
returns only (`blTick`): a runtime the Go table runs has no baseline
code. The optimizing tier's checks are armed as without the baseline
tier, which with both tiers on, the default (`WithJITBaseline`,
`Config.JITNoBaseline` false), compiles at its own budget as without.

**One code for every template.** The code is the function's: one for
its register code in a runtime (`blCodes`, which holds the register code
weakly), which every template of the function runs -- a program run
again, a function's closures made anew -- as V8's Sparkplug code is its
SharedFunctionInfo's. What a template has of its own -- its operand
lattice, its counts, its back edges' work, its constants and its global
sites' epochs -- the code reads through the context's closure code as it
runs (`Template.Shared`; `Layout.CtxCC` and its CC offsets), its cache
entries by R15 as the handlers do: two dependent loads (the context's
closure code, then the slice's data) where the code had an address, at a
constant that is no number and a lattice guard, and one at a back edge
and a call's count. A block's global sites find their template's epochs'
base and the global epoch once and keep them in the context (its fv word
and a scratch word, `epochsHold`) -- as Sparkplug reaches its feedback
through the frame once, not through the closure at each site -- so that
a site loads both from the context and compares: the register cache's
state, cleared wherever the cache resets (every call out of the block,
after which another frame may have set the words) and past the block's
last global site (`lastGlobalInBlock`, one scan answering every site of
the stretch), found again at every entry into a pc where it is held, by
one routine of the compile's (`epochsRoutine`), and in a loop of one
block found by the prologue and held to the back edge. A block's only
global site finds the two for its own compare and keeps neither, so that
the instructions after it need no entry that finds them. What the
compile makes of
feedback is the compiling template's,
and every fast path it chooses is guarded, so that another template's
feedback only misses. A template is given the code at its first run
where the function has it, or else at its budget's check (`blAdopt`,
`blGive`), with its counts and epochs made where it has none, and the
compile's lattice ORed into its own: the code records only at sites
whose feedback the compile had not met, so the bits it takes as recorded
must be the template's too (V8-like: Sparkplug's code records at every
site). A drop takes the code from every template given it. Typed code is
its template's alone.

**The names in code.** A property site's code, of either tier, compares
keys with the number of the name it reads (`Template.SiteKeys`, the
sites' `Key` of ssa), and the heap frees the number of a name that a major
collection finds nobody has, for another name to be given. The code outlives
the template it was compiled from, whose names no collection visits once
it has died, so it holds them itself, by one count for both tiers
(`jitState.namesHeld`, `holdNames`, `letGoNames`), which a major collection
visits (`visitHeldNames`): baseline code those of the template it was
compiled from (`blUse.names`), from its install until it is dropped, and a
batch in the background from the copy its workers compile until it is
installed or let go of; optimized code its function's own
(`jitFeedback.names`) and every one whose number its instructions have
(`jitFeedback.learned`, of `jitNamesIn`), from its install until it is
closed: a callee's that it inlined, and a key that a site met at run time,
which may be no template's and which no layout need have by then -- a store
by a constant key has no test of the key, and its number alone says which
property it is where no layout fits. A compile under way, on the spot or in
the background, has the keys its questions about its sites were answered
with (`jitFeedback.learned`, `jitRefList.names`), which a collection
meanwhile visits. A site holds no name: an element read's has the text of
the key it met beside its number (`jitSiteKey`), and the number is asked
whether it still stands for the text before it is used (`siteKey`).
A template that a collection found dead is not compiled:
its names' numbers may be others' by then (`jitBLCompileBatch`). In a heap
with checks the names of a template given code are compared with the code's
(`blGive`, `jitCodeOfTemplate`), and each major collection, having freed the
numbers of dead names, looks up every one that code has in it, as the
emitters were given it (`Template.SiteKeys`, `ssa.Func.Names`): one that the
code does not hold, that is free, or that is another name's than at the
code's install, is a panic that names the function (`checkCodeNames`).

**Feedback.** The code's property sites feed the optimizing tier as the
handlers' do: a miss is the handler's, which fills the site's entries,
until the site gives them up (`MaxFills`); only then does a site compiled
for many shapes probe the realm's shared cache (`layMegaRead`,
`setPropOther`). A store that one of the entries answers, the site's own or
a polymorphic one, by an own property or by an addition, is no miss
(`setRoutine`). Compiled to probe it once its entries had been filled
twice, a site had kept the two shapes it had at the compile, and the
optimizing tier, compiled for them, was deoptimized at every other:
Octane's Typescript with both tiers made 680 optimizing compiles and 324
deoptimizations (127 of them read/poly, 40 read/mega, 34 write/poly),
560 and 201 without the baseline tier, 561 and 200 with it now.

**Typed code.** Typed code (asm.js's T) has a mode of its own
(`typed.go`, `Template.Typed`): each T operation's template over its
raw slots, nothing held across instructions, a miss only where the
typed handlers leave to Go; the ordinary operations it holds run by
their handlers through the **typed baseline table**
(`native_typed_baseline_<arch>.s`), whose resume stub reads the typed pc
map (`closureCode.jitBLTypedMap`). A linked module's functions are given
it at the link (`jitBLTypedCompile`), before the optimizing tier's
compile there.
Its back edges spend the interrupt budget and count nothing
(`countsEdges`): the optimizing tier compiles typed code at the link and
asks for no count of its work.

**No word of the process's is written.** Native code of any tier, the
handlers and the routines write only what the context, the closure code or
the template gives them, never a package variable: every runtime's threads
would take its cache line from each other, at each turn of a loop. The
addresses of the process's variables that code is given, to read or to
compare with, are listed with their use in tests that fail for one more:
`TestNativeCodeWritesNoProcessWord` (the encoding, the native contexts, the
optimizing tier's constants on amd64; the WebAssembly engine has its own),
`TestBaselineTemplatesShareNoAddress` and `TestAssemblyNamesNoVariable`.
`BenchmarkTypedBaselineRuntimes` runs a loop in one runtime and in sixteen
at once. What the instances of one WebAssembly module share is not covered:
its baseline code counts calls in words of the module's (`TierCounter`).

**Memory.** The code marks itself used at its entry from the table (the
pc map's entry 0 is a mark before pc 0's code) and where a back edge
spends its budget (`blUse.used`). The flush lets go of code unmarked
between two of its looks (`blFlush`); the code of a register code
collected -- a program dropped -- is given back as the tier next looks
(`blDropDead`), and a program kept keeps its code for its next run until
it ages. What the code holds, with
its maps (`blBytes`), is bounded apart from the optimizing tier's budget,
by a quarter of it (`jitBLShare`, `blBudget`), and never takes that
tier's room, as V8 charges Sparkplug's code to none of its optimizing
compilers: a compile its bound has no room for reclaims baseline code,
the least recently used first, none young (`blMakeRoom`, `blVictims`,
whose epochs count the collector's cycles as V8's bytecode ages), and
where that makes no room the template runs in the interpreter until its
next check finds some. Counted in the one budget, the baseline code of
Octane's run in one process -- 11.7 MiB of 32 by its end -- had the cache
drop 1,725 functions' optimized code in Typescript. Its frames go on in
the interpreter, and the template is given code again once hot again.
Code a frame record's return address points into -- a call its code
made whose callee has not returned -- is kept by both (`blOnStack`, a
look at the words of the stack in use, which the flush, the room
made and the state's release each read twice at most, for the first code
they ask of and for all the rest: `blLookBegin`), as a collector keeps the
code a frame on the stack runs. So is code that waits for a call of Go made
with no exit (`nativeBLProp`, `nativeBLCompare`): its context's `after`
holds the address it goes on at, until the code, gone on with, clears it,
whatever the call came to
(`TestBaselineHeldAcrossGoCalls`, `TestBaselineHeldAcrossGoThrow`).
Every way to drop baseline code asks, a collected module's code among
them (`TestBaselineDeadCodeHeld`).

**Typed code's memory.** Typed baseline code is tracked apart
(`blTypedCodes`, an entry for each typed code, holding its typed
register code, its two templates and the closures it was made for
weakly), by the same rules. It marks itself used at its entry
(`closureCode.jitBLUsed`); the flush lets go of it unmarked between two
looks (`blFlushTyped`), makeRoom reclaims it with the ordinary code, the
least recently used first (`blTypedVictims`), and a collected module's
code is given back as the tier next looks. A frame record's return
address keeps it, as it keeps ordinary code (`blOnStack`); no frame
holds a native pc in it otherwise, across an exit or a call of Go of its
own that may run script, of which it makes none
(`TestTypedMakesNoScriptCall`) -- a frame goes on through the typed
baseline table's resume stub, which reads its template's map at every
dispatch. Let go of while its module lives, the code is made again at its next call: its templates'
map holds `blTypedDueMap` (1); the resume stub, meeting it, notes the
template in the due ring (`Runtime.blDue`, through the barrier's routine
while the collector marks), clears the word, and the frame goes on in the
typed table; Go's next stop compiles it again (`blTypedDueOf`) as its
link did, within the tier's bound. A compile again that finds no room
waits, its templates on the typed table, until code is let go of
(`blTypedRequeue` hands it back to the ring, or marks it due again
where the ring is full); a ring that is full leaves the word, and the
next call notes it.

**Tests.** `TestBaseline*`: each owned operation against the
interpreter, idle and while the collector marks; the micro suite's every
benchmark (`TestBaselineMicroSuite`), under a stress that makes every
Nth owned instruction a miss (`QJS_BLSTRESS`, `TestBaselineStress`) and
with both tiers under the JIT's stress (`TestBaselineTieredStress`);
transitions (generators, callbacks, async functions), the flush and the
budget, typed code. test262 runs with `-conformance.jit
-conformance.baseline`, every function given baseline code at its first
run.

## Native code in the VM's loop

Native code of every tier runs inside the register interpreter's one
loop, `nativeDrive` (vm's `native_run.go`; docs/register-interpreter.md):
the loop enters native code, and native code comes back to it after
anything only Go does, which goes on there and enters native code again
where the top frame is. Its frames are the record chain in the VM's
value stack (docs/calls.md, "The frame record"), each of one of three
kinds, told by the native context, never asked at a call: a handlers'
frame, a baseline frame, or an optimized **level** -- an optimized
function's frame, with its native callees and the frames it inlined
inside it, described by its contexts (`abi.Context`, `ssaCtxs`) and its
exits' states. V8-like: V8's tiers share one machine stack and one
dispatch; ours share the record chain and the contexts, native code
never calls or moves SP, and returning to Go is returning from
`nativeEnter`, where Go goes on.

**Levels and stretches.** A level's run is driven a stretch at a time:
one entry of its code and how it left (vm's `jitDrive`,
`jitDriveStepBegin`, `jitDriveRest`; `jitRegStretchBegin`,
`jitRegStretchEnd`), the run's state in the drive, not in a loop's Go
locals. The loop enters a stretch through the feedback block's
`jitLevelEnter` (the native context's `enterAt`): the level's context
holds where (`LevelAt`, its In words' `LevelArg` the context the code is
entered with) -- its entry at a register pc, its resume routine after a
native call, or where a call of Go goes on -- and `retDone` 3, so that
whatever the code leaves for comes back as the level's exit (vm's
`nativeJITExit`). Go handles the exit as its own driver would and has the
loop enter the next stretch (`nativeLevelGoOn`); where the code leaves
the level for good -- a deoptimization, code judged slow, no entry -- the
frame goes on in place, the handlers' (or its template's baseline code)
from the register pc it left at, a frame of the loop like any other.
The Go table and typed code keep Go's own loop (`jitRegGoOnAt` over
`jitDriveStep`), which drives the same steps.

**The bridge: the interpreter's calls of optimized code.** A call
handler's call of a callee whose calls go to the JIT enters its
optimized code by the code's call entry (`jitRegEntry.inEntry`), with no
call of Go: `bridgeCheck` reads the code's entry word
(`jitRegEntry.bridgeWord`), which each event that changes Go's per-call
policy for the code sets (`setBridgeWord`: an install and its link, an
invalidation, a park and an unpark, a flush, a slow judgment and its
retry, a compile due again, a callee left to Go), and asks the runtime's
state itself (the JIT on, a context free, the contexts' stack and
scope), V8-like as a function's code field is set by V8's install,
deoptimization and flush; the handler writes the callee's frame record
as for any call but makes no frame of its own -- V8-like, as V8's `Call`
builtin jumps to optimized code with the frame's linkage alone -- and
`bridgeIn` enters the code in the next free context, whose `Native`
names the native context the call was made on; a level's native return
comes to the record's continuation, whose test of R9 sends it to
`levelEnd`, which lets the level go (docs/calls.md). Calls through
`Function.prototype.call`, constructions -- the receiver made as Go's
construction makes it (`regCtorThis`), the result by the construction's
rule at the level's end,
a constructor whose compile is queued left to Go before its object is
made -- and callees that keep their arguments (copied into the context's
`Args`) are entered so too; a call the check refuses runs in place where
Go would decline the code, or is Go's (`nativeJITCall`). Where a level
the bridge entered leaves for Go -- an exit, a call of Go its code makes
itself but one of an operation that reads its operands alone
(`jitGoOperandsOnly`), which reads no frame and runs no script -- Go
takes it over first (vm's `jitBridgeTake`), its frame made
the handlers' then (`jitBridgeFrame`) where a call of it by the handlers
has not made it already (nativegen's `levelFrame`, a call's frame made
natively at its first `jitIn`; a level that keeps its arguments or is a
construction leaves such a call to Go, which takes it over first): a run of Go's driven by the loop from there, of
the code its context names
(`jitRegCodeNamed`), not its function's, which Go may have let go of
while the level ran. docs/calls.md, "The bridge" and "Judging code the
bridge enters", is its design.

**Runs Go enters.** A run Go enters itself -- a call of Go's, a
built-in's callback, a call the bridge does not take -- is, where the
handlers run natively with the feedback dispatcher and its code makes a
call a native loop serves (a native call, a call `jitIn` may make, a
comparison that may run script: `jitRegEntry`'s `loopCalls`,
`jitNeedsLoop`, from the code's calls), the base frame of a run of the
handlers' own (`jitRegRunLoop`), its stretches entered by that loop and
its exits the loop's. Code that makes none is entered with no loop
(`jitRegRunGo`): a loop's setup, for nothing, had made each of a map's
callbacks dearer. A run Go enters from outside native code -- a host's
call, a built-in's callback -- is a loop of its own, as V8's `JSEntry`
from C++ is an entry frame of its own.

**Optimized code's calls by the handlers.** A call of Go of a function
with no optimized code -- a call of a site the feedback gave no optimized
callee, through `GoStubCall`'s routine, or a native call's call of Go
where its link has no entry, through `savingCall` -- goes, where the level's context names the
runtime's word for such calls (`abi.Context`'s `Region`, the VM's
jitState, set as the context is made), to the feedback block's `jitIn`
(`abi.Encoding`'s `JITIn` and `JITInFast`): one compare of that word at
the site or in the routine. `jitIn` runs the callee on the native
context of the loop that runs the level (the jitState's `inNC`, 0 where
Go's loop runs the run), past the loop's top frame: it makes the
callee's frame as a call handler makes it, its record returning to
`jitBack`, marks the level `abi.ExitNative` and runs the callee in its
tier -- its baseline code from its entry word where its template has it,
the baseline table the context's, else by the feedback dispatcher's
handlers (nativegen's `jitEnter`) -- as V8's optimized code calls a
function's Sparkplug code through its code entry. A callee whose compile
is queued in the background runs so while it waits. `jitBack` makes the
record's caller the loop's top frame again, writes the result to the
call's keep cell and goes on where the call of Go goes on (`GoResume`),
so that the code after the call is the same either way; what it refuses
is the call of Go it was. The callee's frames are the loop's: an exit in
them is the loop's, and a frame Go ends whose continuation is `jitBack`
ends the call as a call of Go ends (vm's `jitInEnd`): the result in the
keep cell, a throw the frame's handler's or the call's exit's, and the
code entered again by the loop at `GoResume`. Here `ResumeGoCall` reads
only the call description's header. `ExpandGoCall` reads the operands
as well when Go still has to make the call.

A native call of register code's of a function, plain or a method's,
made from the level's own code, whose link has no entry, makes no call of
Go first: its cold path (mir's `linkTo`, `linkInSite`) jumps, where the
level's context names the region, to the feedback block's `linkIn`
(`abi.Encoding`'s `LinkInRoutine`) with the call's window as the call
wrote it, its continuation and a description of the call (a
`GoCallState` of the site's own, wired to its learned functions as any);
`linkIn` checks and makes the callee's frame as `jitIn` does, its record
returning to `linkBack`, which returns to the call's continuation as every
native callee's return does (`returnTail`'s registers) -- V8's `Call`
builtin entering a function's baseline code. What it refuses is the call
of Go the path made before, every register as it was (`InLinkFail`). Go's
end of the callee's frame (vm's `jitLinkInEnd`) goes on at the
continuation through the code's resume routine, or, for a throw, at the
call's lazy prefix, whose exit throws it at the call (`jitLazyLeft`);
`jitLazyFrames` sends `InLinkRet`, the continuation the In words keep, to
the lazy prefix as it does a record's. docs/calls.md, "A native call by
the handlers", is its design.

A call in tail position deep in the stack, in a native callee's level,
whose callee the code cannot jump to (no code, a link with no body),
goes, where it would have left at its exit, to the feedback block's
`linkTail` (`LinkTailRoutine`, mir's `tailLink`): the level's frame
given up as its return would, and the call made by the handlers in the
place of the call that made the level -- the one its record's
continuation names, whose call marker is linked (`abi.CallMarkerLinked`:
the call's `linkTo` description laid in the 8 bytes before the marker,
which Code's Data lists) -- returning through `linkBack` to that call's
continuation. Refused (no linked caller's call, frames the caller
inlined between, a callee the interpreter would not give the frame up
for), it goes to the exit with every register as it was. docs/calls.md,
"A call in tail position by the handlers", is its design.

One native context serves every level of its loop's runs, nested, so a
call's state is kept with the calling level's context, in its In words
(`abi.InWords`, whose address the context's `In` holds, apart from the
context, whose stride a native recursion's speed depends on, and held
for the collector by the VM's `jitState`): the native
context the call is made on, its level before, the frame depth, the
depth below which Go makes frames, the next free context, the stack's
top, the loop's level and `retDone`, the contexts' generation, the
level's frame depth, its run, a native comparison's description and
stage, whether a bridged level's frame was counted made, and the level's
words code beneath the call may write in its context (`InLevel`), kept
from the call's set-up to its end. `jitIn` raises the frame depth past
the level's, the next free context past it, and records the level whose
callee it runs (`jitInL`, which names its In words), each put back by
`jitBack`, a refusal and Go's end of the call. The level (`jitLevel`'s
check) -- whose context is its run's, which every level of the run runs
in, and whose In words are the run's while it calls -- is the run's own,
the loop's top frame, its window the context's `Base`'s; or a native
callee's level of it on top, its window the one its call of Go's routine
wrote (the context's `Locals`), whose frame and those of the levels
between, which Go has not made, are made where Go reads one (vm's
`jitInMakeFrames`, below the Runtime's `jitLazyTop`, which `jitIn` raises
past the level's frame), from Go's views of the levels (`jitLevelViews`,
the run's context put back after), at the level's depth word's depth
(`abi.LevelDepth`, past the run's frame, the inlined frames below it and a
built-in loop's frame); `jitIn` raises the next free context past the
views Go may make, by the frames from the run's to the level's; or a level the
bridge entered, which calls on the native context that entered it, its
frame that context's top frame, whose Go frame is counted made while the
call is under way and made only where Go reads one (`In`'s
`InFramed`). It is not typed code, a native callee of a level the bridge
entered that Go has not taken over, or a native callee's with a generator's resumption from it
down to the run's, as its depth word says (`abi.DepthGens`; a
`quickjs_verify` build holds the bit to the kind of the level's function
and its caller's word, `verifyGens`). A level whose function makes
calls in tail position may call so too: a frame given to another
function's code natively has that function's header, which `jitLevel`
reads its closure from (docs/calls.md). A callee's runs count toward its compile as any call's do
(its returns), and leave its next call to Go once its budget is spent;
whether to compile it for its native callers at once is decided as Go
learns it, by its caller's site's call frequency (vm's
`jitRegCalledOften`, `jitCallFrequency`). docs/calls.md, "Optimized
code's calls by the handlers", is its design.

**The native comparison, and operators.** A comparison or an operator
whose operands may run script (their `valueOf`) is the feedback block's
routine (`jitCompare`), which takes the loop's native context as `jitIn`
does (`jitTake`, the call's state written whole), converts an object operand
by its method, called by the native Call -- a frame of the handlers' pushed
past the level's, the level checked at the call as `jitIn` checks it
(`jitCall`, `jitLevel`) -- compares two numbers or computes with them
itself, and leaves what it does not finish to Go with what it did
(`jitCompareRestGo`): [Calls of Go](#calls-of-go), and docs/calls.md, "The
native Call".

**Unwound levels.** Where a native callee's level leaves native code in
a stretch a native loop runs, the level alone becomes a frame of that
loop where Go may finish it alone (vm's `jitUnwindTopBegin`), its frame
record the loop's over its own, which it keeps; when it ends, the loop's
top frame is the run's again, and the loop enters its caller's code where
the call returns to, in the run's context (`jitUnwindTopEnd`), or, where
the caller may not go on so, the levels below become frames of the loop
as below, the caller's first. Otherwise the native calls between the
run's level and it become frames of that loop (`jitUnwindBegin`): each level
given its VM frame, as Go's unwinding gives it one (`jitRegUnwind`), and
a frame record past the one below it, whose continuation is the feedback
block's `levelBack`; the innermost goes on from where it left
(`jitUnwindFinish`), a stretch the loop enters or in place. A level's end
-- its code's return or throw through the loop's exit, or its frame's
return in the handlers, which `retPop` sends to `levelBack` and
`levelBack` to Go as a level's exit (the jitState's `levelRet`) -- pops
its frame (`jitLevelEnd`, which `nativeEndFrame` calls for a record whose
continuation is `levelBack`), and its caller goes on: the level below in
its code where its call returns to, where that code is still valid, else
from its call by Go (`jit.ExpandCall`, `regPending`); after the last,
the run's own stretch (`jitUnwindRoot`). A stretch Go's own loop runs
unwinds by Go's recursion, each level then a loop of its own
(`jitRegRunLoopAt`).

**What nests still.** A run Go enters from outside native code; a frame
the handlers run that enters optimized code at a loop's header
(`jitRegLoopNest`), whose instruction Go runs inside native code
(`nativeCallH`); a level Go unwinds in a stretch Go's own loop runs; and
the Go table's and typed code's runs, which Go's loop drives.

**The census.** What crosses Go between native frames is counted and
`-jitreport` prints it, which `v8bench/jitdiff` compares between two
builds: Go's entries of optimized code by where they came from
(`JITGoEntries`), the levels the bridge entered that Go took over at a
call of Go and at an exit (`JITBridgeTakes`), the runs Go entered that a
native loop drove and those it entered with none (`JITLoopRuns`,
`JITLoopUnneeded`), the loops of their own by kind (`JITLoopRunsBy`),
the levels Go unwound that ran as the loop's frames
(`JITUnwoundLevels`), the bridge's entries and refusals
(`JITBridgeCounts`, `JITBridgeNewToGo`), the calls by the handlers and
those left to Go, by why (`JITInCounts`, `JITInRefusals`), and the code
judged slow by its stretches and by its native callers' calls of Go
(`JITSlowJudged`).

## Typed code

A function of a validated asm.js module has typed code beside its register
code (docs/register-interpreter.md, "Typed code"): each register of one kind
for the whole function, a Value, a raw int32 or a raw float64, the kinds
proven by the validator. The JIT compiles typed code as V8 compiled
validated asm.js, at the module's link rather than through warm-up and
feedback, and with no speculation on the kinds.

**The twin.** The JIT compiles a closure's register code, keyed by its
function, and a function of a module has two codes. A closure linked to its
typed code in a runtime with the JIT therefore gets a twin (the VM's
`asmTwin`): a closure of the same upvalues, realm and call caches, whose
function is a copy of the closure's whose register code is the typed code
(`bytecode.RegReady`), and whose template is its own -- its native code,
its counts, its key in the cache. Typed call sites cache the twin
(`regCallKind`), the typed interpreter runs its frames where it has no
native code, and the JIT compiles it as any register code. A frame of the
twin is the function's to everything that reads one -- its name, its
script, its positions, which its own register code, the typed code, gives
(`Function.PosAt`). A native call checks its callee's function object, the
closure's, and enters the twin's code (`jitTypedTwinOf`).

**Compiled at the link.** The link of a module's closure
(`jitTypedLinked`) links the module's functions the closure calls --
those its function tables hold among them -- then
asks for its twin's code as any compile asks (`jitRegFor`): in the
foreground, or in the background where the runtime compiles there, the
typed interpreter running the function until its code installs -- on the
spot where the background has no room for another compile (`jitJobsMax`),
since nothing asks a typed function's code again; the
compile asks the cache for room as every compile does, and one with no room
or refused leaves the function to the typed interpreter. Typed code's state
is marked `typed`: no stretch, call of Go or exit judges it slow, as none
of them is a speculation's cost. A call through a function table (a call
whose function `ttab_get` read) has the table's functions as its targets
from the first compile (`regTableTargets`), each checked by its object as
a learned target is: validation fixes the table, and its functions are
linked with the caller. Learned a call of Go at a time, each a compile
again, the micro-benchmarks' calls through a table of four had been Go's
for most of a run. A table of more functions than a call checks
(`jitCallTargets`) is called by index (`ssa.CallSite`'s `Table`,
`regTableEntries`): an `abi.TableEntry` for each of its functions -- the
function object, its twin, the twin's captured bindings and link -- and
the call's masked index, which the lowering names on the table's read
(`ArrayRead`'s Key) and the build finds by the function's value
(`tableRead`), has `OpTableCallee` put the entry's address in the
context's `CallTable` right before the call. Past its first functions'
checks, the call's generic path takes the closure and the link from the
entry (mir's `tableCheck`) rather than from the function's hint, checking
that the entry holds the call's function; an entry with no link is Go's
call. Checked one by one, a table's functions past the fourth had each
been a call of Go.

**The lowering** (`compile.LowerTyped`, beside `LowerReg`). A register is a
slot, as `LowerReg` has it, and the ordinary operations typed code holds
(`bytecode.TypedPlainOps`: moves, constants, an upvalue's read, jumps,
`call_w`, the returns) are lowered by `LowerReg`'s code. The raw registers
are raw slots (`ir.Program`'s `Kinds`: `SlotI32`, `SlotF64`, scratch slots
of each kind as an expansion takes them), and the raw operations `ir.Raw`
instructions on them (`ir`'s raw.go), a compare-and-branch an `ir.Branch`
whose `Raw` names the compare (`RawBrI`, `RawBrU`, `RawBrF`). A
function table's element is the table's read at the masked index; a heap
access a `RawLoad` or `RawStore` of its element type, and a module
variable a `RawCellGetI` or `RawCellGetF`, or a `RawCellSetI` or
`RawCellSetF`, of its cell. Only what has no
lowering is refused, by the operation's name, and the function runs in the
typed interpreter.

**The build** (`ssa`'s raw.go). A raw slot holds what every slot holds in
the builder, a value: the box of its float64, or of an int32's conversion.
So unboxPhis, intPhis and truncInts take a raw slot's phis as they take a
number's, and a read unboxes the box the instruction that wrote it made;
no unbox of a raw slot is left to check. The operations are the SSA's
own, with no guard: `OpAddI32`, `OpSubI32`, `OpMulI32` (imul), the
bitwise ones and shifts, `OpCmpI32` signed and unsigned (`CmpUnsigned`),
`OpClz32`, `OpToInt32`, `OpI32ToF64`, `OpU32ToF64`, the float arithmetic,
compares, `OpFroundF64`, `OpSqrtF64` and the roundings, `OpMathCall` for
the other Math functions (`RawMathFeedback`), `OpPowF64` and `OpModF64`,
which Go makes where they are not exact. Integer division and remainder
are instructions of their own (`OpDivI32`, `OpDivU32`, `OpRemI32`,
`OpRemU32`), as V8's asm.js operations `I32AsmjsDivS` and its kin: the
operands widened to 64 bits, sign- or zero-extended, and divided there --
IDIV or DIV on amd64, SDIV or UDIV and MSUB on arm64 -- where no int32's
quotient overflows, so MinInt32 / -1 wraps to MinInt32 and MinInt32 % -1
is 0, and a zero divisor gives 0 without dividing: `| 0`'s results of
JavaScript's, never a fault, on any CPU. A double's `%` is Go's
(`OpModF64`), as V8 calls fmod. A conversion of a value (a parameter,
an import's result) unboxes a number, converts an oddball natively, and
leaves anything else to Go at a host exit, which runs the instruction --
valueOf, which may throw -- and resumes after it. The heap's accesses are
`OpHeapLoad` and `OpHeapStore` of the heap the feedback gives
(`HeapFeedback`, an `abi.HeapCell`): the byte address, its low bits cleared
to the element's size and sign-extended, compared unsigned with the heap's
length -- a negative one is past any length -- and the element read or
written at the heap's base; out of the heap a load gives 0 or NaN and a
store does nothing. The VM keeps every heap native code reads current as
its buffer's bytes move or go (`asmHeapKeep`, `bufferChanged`), so native
code reads the cell with no check of an epoch: a detached heap has a
length of 0. The base and the length are values of their own, the
accesses' last operands (`OpHeapBase`, `OpHeapLen`), and variables of the
build's SSA construction as slots are (`heapOf`), of slots below 0: read
where a block has them, and loaded from the cell only where they are stale
-- at an entry, and after a call (`reloadAfterCall`), which may run script
that detaches or moves the buffer; nothing else changes a cell. Where a
join's predecessors have different ones, the join loads them again rather
than merge them by a phi (`heapMerge`): every one of them is the cell's,
and a phi of them had been moved at every edge of a large function, slot
to slot where they spilled. So a loop that calls nothing loads them once,
before it, its header's phi of them trivial. They are only ever the
accesses' operands, so they live in a spill slot from where they are made
and take no register (mir's `memOperand`) -- a phi of them and its
arguments one slot, their spill class's, which no edge moves -- and each
access compares its address with the length and adds the base where they
are, as memory operands (amd64's `spillOperand`; arm64 loads them), where
it had loaded the cell's address and its word. Given registers,
they had taken from a small loop the one its back-edge budget needed,
which then counted in memory. Neither op exits, and a store stores no
reference, so it has no barrier. A module variable is its cell's
word (`OpCellNumLoad`, `OpCellNumStore` of the cell
`OpUpvalueCell` gives): validation keeps anything but a number from the
cell, so a read is the word as a float64 and a write the word of the
number's box, its NaN canonical, with no barrier and no check.

**Entries and exits.** Typed code is entered at its start, where no raw
slot is live, at its loops' headers by on-stack replacement and after what
Go ran: an entry loads a raw slot raw (`OpLoadSlot` of type Int32 or
Float64, never lazily) into the box the build keeps. An exit writes a raw
slot raw, an int32's bits in its word's low half or a float64's
bits (`abi.ExitFrame`'s `Kinds`, `abi.RawWord`,
`ApplyExit`; a native call's records, `jitRegApplyRecords`), so that every
exit is exact for the typed interpreter, which the VM resumes at the
exit's pc (`runRegFor`), and an instruction Go runs whole is run by the
typed table (`regWholeTyped`).

**Calls.** A call between the module's functions is `call_w` of a window of
Values, made natively: the feedback answers the callee from the binding the
call's register was read from, the callee's twin and typed code
(`jitTypedCallee`). The callee converts its parameters as its code's
prologue says, a number's natively. An import's call is Go's from native
code, and its result, which may be anything, is converted as a value is.
The result of a call of a function of the module -- a function binding's,
which the link checks, or a table's element -- is a number of the
function's declared type, every return of which validation proves: its
conversion is marked so (`ir.RawNumber`, found by the lowering's
`callResult`), and is its word, unchecked (`ssa.OpNumberF64`), with
no check of a tag and no call of Go for a string; a signed int's, which
the call coerces with | 0, converted by truncation alone, with no check of
a number past the int64s' (`ssa.ToInt32Exact`). A box of an integer's
conversion, which is never NaN, is its bits, with no NaN made canonical
(mir's `exactF64`). Ordinary code's native
code calls a function of the module natively too, its site's cache the
twin's though the interpreter marks it a crossing (`regCallCross`,
`jitTypedCross`): the interpreter enters the other kind of code in a code
entry of its own because a native context holds one table, but native
code reads no table, and the callee's heap is its own cell. The window is
Values in both kinds of code, and an exit of the callee's goes on in the
typed interpreter from the frame Go makes of its level, as an exit of a
typed caller's callee does.

**Inlined.** A typed callee is offered as any register callee is (see
[Inlining](#inlining)), its program its typed lowering and its feedback
its own -- its heap, its Math functions' computations -- and the builder
takes it by the ordinary rules, its frequency, the same budgets and its
calls inlined in it, every one, or it is not, into typed code alone
(`ssa`'s `typedInline`), where what it reads of the VM its feedback
answers: a typed build refuses what its feedback does not answer, which
no callee's may make it do. Its module variables are read and written in
its closure's cells, as an inlined callee's captured bindings are
(`rawCell`); its raw values stay in registers, the boxes of its arguments
and its result folded away; its phis are typed code's, int32 wherever
their arguments are (intPhis). Its slots' kinds are the function's past
the caller's, at its window (`frameKinds`): an exit inside it -- a loop's
poll, a guard's failure -- writes its raw slots raw, and Go makes its
frame of its typed code and goes on with it in the typed interpreter (see
[Its exits](#inlining)), as at the root's exits; and so do the records Go
writes a frame from (`jitRegApplyRecords`, by the code's kinds,
`jitRegEntry`'s `kinds`). A recursion is not inlined in itself, nor a
callee whose call of an import, Go's, nothing inlines -- as an ordinary
callee is not.

**What is left.** A call between typed functions natively boxes its
arguments into the window and the callee unboxes them, and the callee
boxes its result, which the caller unboxes: a raw calling convention would
keep them in registers -- the int32s and float64s passed and returned raw,
the callee entered past its parameters' conversions at an entry of its own
for typed callers, its window's Values still written for the frames Go
makes of its level, and a level Go finishes giving its result back raw
where its native caller resumes. A typed function the interpreter answers
without a frame (a leaf, `regCallKind`) is never linked, and runs as the
ordinary code's leaf.

## Zero cost when off

**Without the tag.**

- `jitBuilt` is false, and every hook in the register interpreter's Go
  code is either an empty stub or inside `if jitBuilt`, so it is compiled
  out. The one exception is the native call handlers' test of `jitEnters`
  (below): one handlers' block serves every build, so the test is in it, and
  never holds without the tag.
- The native handlers hold no feedback dispatcher: the binary has plain's
  table and handlers alone (`native_nofeedback.go`).
- In `internal/regexp`, `nativeBuilt` is false (`native_off.go`), and the
  search's hand-off to native code is a branch on that constant, compiled
  out with it.
- `internal/cmd/hotdiff` checks the register interpreter's hot functions:
  compare an untagged `cmd/qjs` at main with one at the change: `runReg`,
  `rhCallW`, `regEnterW`, `regCallSlow`, `regRunFD`, `callObject`,
  `nativeRun`, `nativeLoop` and the native assembly must be the same,
  instruction by instruction. The native handlers are pinned by their
  generated files' staleness tests too (`TestRegNativeGenerated`).

**With the tag, JIT off.**

- A runtime with the JIT off is given plain's dispatcher, the one a build
  without the JIT runs (`nativeDispatch`), which a build with the JIT makes
  as a build without does (`TestRegNativePlainSameWithJIT`).
- The register interpreter pays a check only where a budget runs out, and
  one test of the template's `jitEnters` byte at each call entry -- the
  native `call_w` and `call_method_w` handlers, `rhCallW`'s hit,
  `regEnterW`, `regEnterScoped` and the tail call's -- behind `jitBuilt` in
  Go; no other handler tests anything for the JIT.
- The JIT's fields are in what a template's closures share (`closureCode`'s
  `jitCodeFields`, empty without the tag): `closure` is 56 bytes in both
  builds (`TestClosureSizes`).
- `Runtime`'s and `Realm`'s JIT fields sit at the end of their structs, so
  no offset the interpreter reads moves. `TestJITFieldLayout` checks both
  builds. The native handlers read the fields whose offsets the tag moves
  relative to a base no tag changes (`rtBase`, `ccBase`), so that one
  handlers' block serves every build.
- Measure the remaining flag tests with `placements`.

## Validation

```sh
go test ./internal/jit/... ./internal/vm                      # untagged
QUICKJS_REQUIRE_JIT=1 CGO_ENABLED=0 go test -tags quickjs_jit ./internal/jit/... ./internal/vm .
go test -tags quickjs_jit -race -count=1 ./internal/jit/...
go test -tags quickjs_jit -gcflags=all=-d=checkptr=2 ./internal/jit/... ./internal/vm
(cd internal/jit/verify && go test -tags quickjs_jit ./...)   # encodings, both arches
TEST262_DIR=/path/to/test262 go test -tags quickjs_jit ./conformance \
  -run TestConformance -count=1 -timeout 60m -args -conformance.jit
```

| Check | What it holds |
|---|---|
| `TestJITRegNative` (internal/vm) | Functions run so, the collector seen idle and marking. |
| `TestJITSameWorkWhileMarking` (internal/vm) | The marking rule, over the micro-benchmarks. |
| `ir.Validate`, `Evaluate` | The atomicity rule, on every program and as it runs. |
| `CheckAllocations` (mir) | Every compile's allocation against liveness computed again; the VM's tests turn it on. |
| `TestJITObjectLayout`, `TestJITFieldLayout`, `TestClosureSizes` | The fields native code reads, and that the tag moves nothing the interpreter reads. |
| `verify` | Both targets' encodings against `golang.org/x/arch`'s disassemblers, and the register rules. |

- `QUICKJS_REQUIRE_JIT=1` fails a native test job that would otherwise pass
  by falling back: internal/jit's tests where the platform has no backend,
  and those of internal/vm, the root package and conformance, at their end,
  where a runtime made with the JIT has none (`jitRequired`,
  `hostaccess.JITRequired`), as where the heap cannot scan the goroutine's stack.
- `QJS_JIT_PADJCC=1` (v8bench's `-jitpadjcc`) has every amd64 compile pad
  its hot jumps off 32-byte boundaries (abi.CPU's `PadJCC`), as only the
  Intel cores with the JCC erratum do otherwise: the padded layout run and
  checked on any machine, AMD's and CI's included; `QJS_JIT_PADJCC=0` has
  none pad, on those Intel cores too, for timing the padding against the
  same code unpadded. A test sets its own runtimes' `jitTestConfig.padJCC`
  instead (`TestJITCPUVariants`).
- The VM's JIT tests force promotion and assert native entry, so they can't
  pass in the interpreter.
- The JIT's tests run under `-d=checkptr=2` (CI's native-boundary job) and
  `GODEBUG=gccheckmark=1`, for the heap read in place.
- `-conformance.jit` keeps the normal thresholds, under which few test262
  tests reach native code. `QJS_JIT_STRESS=threshold,budget=3,deopt=7`
  compiles every function at its first call, polls every three back edges,
  and finishes every seventh poll's invocation in the interpreter; register
  code follows its threshold through `jitCallThreshold` (1), a function's
  first check compiling it (`jitRegHot`). `background=K` added compiles
  in the background, in every JIT runtime, and installs each compile exactly
  K checks after it was handed over: the window between build and install,
  the same in every run; `miss` with it has every register compile's worker
  leave its build as one that asked what its snapshot was not asked, built
  on the runtime's goroutine at its install, from feedback asked anew;
  `takeback` with it gives no compile to a worker, in place of the schedule,
  each taken back at its function's second ask, the path every compile takes
  where every worker is busy. The
  differential tests run so among their settings, and the background tests
  under `-race` (`-run 'Background|Differential'`).
- `compilediff native` compares two builds' compiles, and `jitprof` (in
  `verify`'s module) joins a CPU profile with the code, both from `v8bench
  -jitcode`'s file (docs/tools.md). The file is written by
  `vm.JITCodeHook`, which every compile calls.
- `v8bench -jittier FILE` writes the tier trace, V8's `--trace-opt` and
  `--trace-deopt`: a line for each compile placed, with what it was for
  (first, callee, deopt, learned, flushed, again, `+osr`), and each
  deoptimization that invalidates code, with what failed -- a property
  site by its kind and what it was -- unfed, the code compiled with no
  feedback for it, or by what its cache held, mono, poly, mega -- or
  the instruction -- the code's age in invocations' worth (`jitRegAge`),
  the budget before the next compile, and where it failed, the function's
  own instruction or an inlined callee's by its register pc (`top` where
  the site was at its ladder's top already); and prints each benchmark's
  counts of them, with the most deoptimizations of one function and at
  one site. `vm.JITTierHook` writes it, called at placing and at
  `jitRegInvalidate`, never on a hot path.
- arm64's backend is checked on CI's Linux and macOS arm64 jobs and under
  qemu (`GOARCH=arm64 go test -exec qemu-aarch64`).

An owned addition with a statically string-valued prefix carries its operand order through
SSA to the Go addition helper. It shares the interpreter's backwards-growing
ASCII prefix buffer. Forward string-builder specialization excludes these calls.
