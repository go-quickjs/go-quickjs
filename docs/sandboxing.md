# Sandboxing

A runtime has no I/O, no network access, no timers, no filesystem and no module
loader unless the host adds them. There is no `require`, no `process`, no
`fetch`. `Date` reads the clock through an injectable hook rather than the
process clock. Everything in [the standard library](stdlib.md#the-standard-library) is
something a host hands over deliberately, and the [qjs](qjs.md#the-qjs-command)
command hands over only what its flags name.

`WithoutCodeGeneration()` removes `eval` and the `Function` constructor. Neither
grants a script a capability it does not already have — code it could `eval`, it
could also write inline — but both defeat review of the source a host is about
to run, which matters when that source is audited before use.

Bounds are set at construction:

```go
rt := quickjs.New(
    quickjs.WithMemoryLimit(64<<20),
    quickjs.WithStackSize(1<<16),
    quickjs.WithMaxCallDepth(1000),
)
```

A script that holds more than its memory limit is stopped, and the call
running it returns `quickjs.ErrMemoryLimit`, which the script cannot catch.
The runtime measures its own heap by walking it, as QuickJS does, once the
process has allocated a quarter of the limit since it last did. Between
walks, what the engine makes for the script is charged as it is made -- an
allocation whose size the script chose before it is made, a join, a
template, JSON text, a spread or an array filled from an iterator as it is
written, a built-in's result once it is made -- and a charge that would
cross the limit measures the heap at once. So a value doubled a few times
over in a short loop is stopped as surely as one grown a little at a time.

What the limit counts is what the script holds: the objects, strings, arrays
and buffers it can still reach, each counted once, at the sizes the engine
lays them out in. It is not what the script has allocated over its life --
a script that makes and drops far more than its limit runs to its end -- and
it is not what the process takes from the system. A string cut from another
shares its bytes where it is at least a quarter of them, and is then counted
with the whole of the other, which it keeps; a shorter one is copied:

- Garbage is not counted. Memory the script has let go of is free as far as
  the limit is concerned, though the runtime has not yet collected it. Nor is
  what a function under way will not read again, a variable or an argument it
  is done with (`TestMemoryLimitDeadRegisters`), or what the engine keeps to
  run the script faster, its code and its caches, with the JIT or without
  (`TestMemoryMeasureIsTheScripts`).
- What the host holds of the script's values, a `Value` it has not dropped, is
  counted with the rest.
- A script needs a little of its limit free. One that has met the limit and
  left less than a 32nd of it free four times in a row is stopped, though what
  it asked for last would fit: each measurement would come a few allocations
  after the one before.
- The process takes more than the limit, which counts what is alive and not the
  pages that hold it. The runtime lets its heap grow before it collects, moves
  no object, so that a small one can keep the 128 bytes it lies in, and
  measures the heap with lists of its own. Fifteen scripts, each stopped at a
  limit of 64 MB, on Linux and Windows, with the JIT and without, had taken the
  process to:

  | The script | The process's peak |
  |---|---|
  | fills an array with objects, arrays, strings, numbers, closures or buffers, or a `Map` | 80-230 MB |
  | keeps one small object or string of the twenty it makes, and drops the others | 120-225 MB |
  | the same with objects, where it makes 20,000 before it drops any | 240-345 MB |
  | gives one object a property under each of 600,000 names | 250-320 MB |

  So five times the limit is the worst that was found, and no bound: size a
  host by what its scripts take.
- A small object, a string or a short array takes about half of what it did up
  to v0.50, and the limit counts what they take: a script can hold about twice
  as many under the same one. A host that wants what a limit allowed before can
  halve it.
- `GOMEMLIMIT` (`runtime/debug.SetMemoryLimit`) is a goal for the process, not
  a bound: near it Go's collector and the runtimes' run sooner, but what is
  alive may pass it. To bound the process, use what the system has for it.
- Each runtime has a heap of its own and a limit is for one, not for the
  process.

### What a host makes for a script

A Go function that makes something for the script whose size the script chose,
or that a file or an answer has, asks for the room first:

```go
rt.Set("random", func(n int) (quickjs.Value, error) {
    if err := rt.ReserveMemory(int64(n)); err != nil {
        return quickjs.Value{}, err // the script is stopped, whatever is returned
    }
    b := make([]byte, n)
    rand.Read(b)
    return quickjs.NewTypedArray(rt, b, quickjs.TransferMemory)
})
```

`ReserveMemory` returns `ErrMemoryLimit` where the bytes would take the script
past its limit, before they are made, and stops the script as an allocation of
its own would; without it they would be there first, and the script stopped
after. The bytes count until the script's memory is next measured. From then on
what the script was given counts, so nothing is to be given back for bytes that
were never made, and what the host keeps for itself does not count.

### The JIT's memory

The optional JIT (`WithJIT`) holds memory of its own, its machine code
above all, which the script's limit does not count: a script measures the
same with the JIT and without, and meets its limit at the same point. For one
that runs WebAssembly see docs/wasm.md, Memory limits.
`WithJITMemoryLimit` bounds the JIT's memory: 64 MiB by default, or an
eighth of the memory limit when one is set; the runtime's WebAssembly code
has a budget of that size of its own. When it is full, the JIT drops the
code that has gone longest unused, once it is old; while all of it is in use, a
function newly hot runs in the interpreter. A lower limit makes the JIT
slower for programs with many hot functions: 600 of them, which hold 4.5 MB,
took 2 times as long under 2 MB and 2.5 times under 1 MB, against 2.9 times
without the JIT. Lower it to run many runtimes in one process, or where
memory is tight.

The limit is a ceiling, not a reservation: a runtime holds what its
program's hot code takes, and code unused for about a second of the
program's running is given back, as the runtime runs and as it returns to
its host. Every program measured fits the default: Octane's Typescript, the
TypeScript compiler compiling itself, holds at most 21 MB, the whole of
Octane in one runtime 44 MB. A larger program -- a framework, a bundle of
thousands of functions -- may need more; with too little room the JIT
spends its time dropping code and compiling it again (under 8 MB
Typescript has 907 functions' code dropped and 608 compiles refused in a
run). Time such a program under a larger limit and keep the one past which
it runs no faster.

Measured against what lives in the runtime's heap and in Go's after a full
collection of both, the estimate is within 15% for every kind of value a
script can hold -- objects, arrays, strings, Maps and Sets, typed arrays,
closures, BigInts, dates and regular expressions -- on 64-bit and 32-bit
platforms alike, and `TestMemoryMeterAccuracy` keeps it there. An object or
a string is counted at its size in the runtime's heap, and what it has in
Go's as Go's allocator rounds it. A regular expression's compiled program is
counted once however many RegExps share it.

So is the language a script means when it formats something without saying
which language to format it in -- what `Intl` answers with when it is given no
locale, and what `Date`'s `toString` and `toLocaleString` write in:

```go
rt := quickjs.New(quickjs.WithLocale("de-DE"))
rt.SetTimeZone(time.UTC)   // and the zone its local-time methods use
```

`Math.random` draws from a generator of the runtime's own, seeded from the
process's source; `rt.SetRandomSource(src)` gives it a `math/rand/v2`
source of the host's instead, one number drawn from it at each call.
`quickjs.WithRandomSeed(n)` makes the sequence the same on every run, and
node's for the same seed (`node --random-seed=n`); the command-line
equivalent is `--random-seed=n`.

**A clock or a random source must never run script.** What a host gives
`rt.SetClock` and `rt.SetRandomSource`, and `stdlib` as `Config.Random`, is
host code that answers with a time, a number or bytes and does nothing else.
It must not call into the runtime in any way: no `Eval`, no call of a
JavaScript function, no reading or setting of an object's properties. The
engine calls it in the middle of a built-in such as `Date.now`, `Math.random`
or `crypto.getRandomValues` and promises nothing about script run from it. A
host that wants script to decide the time, the numbers or the bytes runs that
script beforehand and has the clock or the source hand out the results.

A host whose thread must not be suspended -- an event loop's, as a
browser's main thread is -- says so with `rt.SetCanBlock(false)`:
`Atomics.wait` then throws a `TypeError`, and `Atomics.waitAsync` is
still there.

Standards-conforming behavior is the default. A host that needs exact Node.js
compatibility for known Node divergences can opt in with
`quickjs.WithNodeQuirks()`; the command-line equivalent is `--node-quirks`.
In `Intl` and Temporal each divergence is one of go-intl's named ones, from
the Japanese `h12` preference and the Islamic eras to the time zones
`Intl.supportedValuesOf` lists and two roundings of Temporal the standard
fixed after temporal_rs 0.2.3; go-intl's [compatibility
profile][go-intl-compat] lists them, with what the standard and Node each
answer. In the language it follows V8: strict code may assign to a call,
which is a `ReferenceError` when it runs rather than a `SyntaxError`, and a
function declared in a block is hoisted over the arguments object and over a
function an enclosing block declares with the same name, and a script's
functions and vars are created in the order they are written rather than the
functions first. Where the two agree, both modes answer as Node does.

Left unset, the runtime takes the language the machine is set to -- the user's
locale on Windows, `LC_ALL`, `LC_MESSAGES` or `LANG` on a Unix machine, and
English where none of them says -- which is what every other engine does, so
that a program run twice in the same environment is not given two different
answers. A server that formats for somebody else should set it rather than
inherit it.

Runaway recursion raises a catchable `RangeError` rather than overflowing the
goroutine stack. Deeply nested source is rejected at parse time for the same
reason — a goroutine stack overflow cannot be caught, so it would take the host
down — and so is deeply nested JSON, which `JSON.parse`, `JSON.stringify` and a
reviver all walk by recursion: a document may nest 100,000 deep on a 64-bit
platform and 50,000 on a 32-bit one, and one deeper throws the `RangeError` of
runaway recursion. A panic anywhere inside the engine is caught at
the `Eval` boundary and returned as `ErrInternal`: a host running untrusted code
must not be taken down by the code it is sandboxing. The direct calls --
`Value.Call`, `Get`, `String` and their like -- have no such boundary: a panic
under them reaches the host, unless they are made inside `Runtime.Try`, which
returns it as `ErrInternal` too.

This does not hold for every memory fault inside the JIT's code, which only a bug
in the engine causes. Such a fault is returned as `ErrInternal` only where the
address is near zero, since Go makes a panic of no other: any other ends the
process. On Windows with a CPU that has AMX (Intel's Xeons since Sapphire Rapids)
one near zero may end it too: the system writes 11 KB of the processor's state on
the goroutine's stack, which has room for them only once it has grown. Run untrusted code in a process of its own, or without the JIT, which is
off unless the runtime is made `WithJIT`. Without the JIT such a bug is less
likely, not impossible: only a process of its own keeps it from the host.

Wall-clock bounds come from a `context.Context`, which the interpreter polls as
it executes, so an infinite loop is interrupted rather than hanging the process:

```go
ctx, cancel := context.WithTimeout(context.Background(), time.Second)
defer cancel()

_, err := rt.EvalContext(ctx, `while (true) {}`)
// errors.Is(err, context.DeadlineExceeded)
```

`EvalFileContext` does the same for a script with a name, which is what its
stack traces call it: `at main (app.js:12:5)` rather than `<eval>`.
`CallContext` and `CallWithThisContext` do it for a function called from Go
(see [Deadlines](embedding.md#deadlines)).

An interruption is deliberately **not** catchable from script, so a sandboxed
program cannot defeat its own timeout with `try`/`catch`. A regular
expression that backtracks catastrophically is stopped as any other long
computation is: where the host can stop it -- a context with a deadline or
a cancel, an abort -- a match runs, as in V8, until the host does, and is
asked whether to stop every few thousand steps of its work, a backreference
counting a step for each character it compares. Where the host can stop
nothing, the match gives up on its own after a hundred million steps, about
a second, with a `SyntaxError` ("regular expression is too complex"). A
host that sets a context without a deadline, as one that only listens for
signals does, has given it no limit: give the runtime a deadline for one.

What the standard library gives a script is the host's to bound, beyond the
runtime's memory limit, which counts the script's heap and nothing else:

- `Workers.Max` caps the workers running at once, those a worker starts
  counted with the rest: 64 unless the host says otherwise.
- A program started through `child_process` runs until it ends, as in Node,
  unless the script passes a timeout or the host sets `Run.Timeout`; a
  sandbox that runs programs should set one.
- `Fetch.Allow` is asked about every request, each a redirect leads to
  included, and `Fetch.MaxBodyBytes` caps a response.

A runtime a sandbox runs should not be made `WithDebugger`: whoever attaches a
debugger to it can read and change anything the script can, and run code of
their own in it, code generation turned off or not. The inspector listens on
the loopback interface unless told otherwise; see [Debugging](debugging.md).

[go-intl-compat]: https://github.com/go-quickjs/go-intl/blob/main/compat.go
