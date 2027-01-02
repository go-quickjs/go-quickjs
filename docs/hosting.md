# Building a host

## Work that finishes on other goroutines

A runtime belongs to one goroutine, but a host's timers, reads and requests
finish on others. `AsyncWork` is how their results come back: it is Node-API's
async work, and Deno's op. Work is started on the runtime's goroutine, results
are posted to it from any goroutine, and every function posted is called
exactly once:

- with `nil`, on the runtime's goroutine, when the runtime next runs its jobs,
  in the order posted, each followed by the microtasks it queued;
- with `ErrClosed` if the runtime closed first, which is where the work
  releases what it holds;
- with `ErrWorkDone` if the work had already ended.

Nothing else drops one: not a loop that stops, not an interrupted script, not
another function that panics. A timer, and a whole event loop:

```go
rt.Set("setTimeout", func(cb quickjs.Value, ms int) {
    w := rt.StartAsyncWork() // keeps the runtime busy until it ends
    time.AfterFunc(time.Duration(ms)*time.Millisecond, func() {
        w.Complete(func(err error) { // Post, then Done
            if err == nil {
                cb.Call()
            }
        })
    })
})

for rt.Busy() {
    select {
    case <-rt.Wake():
        if err := rt.RunJobsContext(ctx); err != nil {
            return err
        }
    case <-ctx.Done():
        return ctx.Err()
    }
}
```

Work with one result that settles a promise -- a query, a request -- is
what `rt.Go` does with an `AsyncWork` (see [Async functions written in
Go](embedding.md#async-functions-written-in-go)). A source of many results,
such as a socket, calls `Post` for each and `Done` when it ends. `Unref` stops work keeping the runtime busy, as `unref()` does in
node. `AbortOn` stops whatever the runtime runs once a channel closes, which is
how a parent ends a worker from another goroutine.

### Async context

The runtime holds one async context value, and the engine carries it to where
queued work runs: a promise reaction (a `then`, an `await`) runs in the context
it was registered in, a job in the one it was queued in, and what is posted to
an `AsyncWork` in the one the work was started in. `AsyncContext` reads it and
`SetAsyncContext` sets it. The value is the host's, and opaque to the engine.

This is what `AsyncLocalStorage` is built on, as node's is since node 24 and as
the TC39 AsyncContext proposal has it. The standard library's
`node:async_hooks` keeps a map from each storage to its store in the context,
and gives the same answers as node 26 for stores through `await`, `then`,
microtasks, timers, `Promise.all`, `snapshot`, `AsyncResource` and
`enterWith`. A host that runs callbacks of its own takes the context when it
starts the work and sets it around the callback, as the standard library's
timers do.

### Closing a runtime

`Close` may be called from inside the runtime's own script, as `process.exit`
would be, and then ends it as node ends a worker: the script stops at that
call, running no `catch` and no `finally`; what was posted to an `AsyncWork`
is called with `ErrClosed`; the runtime's `Context` is cancelled; and the hooks
`OnClose` registered run, newest first, before `Close` returns. Those hooks are
where a host releases what it holds for the script. A `Value` is not to be read
after it ([Embedding](embedding.md#before-the-runtime-is-closed)). `Close` is never for
another goroutine: that one closes the channel given to `AbortOn`, and the
runtime's own goroutine closes it.

A runtime that a host drops without `Close` is given back once Go's collector
has found that nothing refers to it: its heap, its compiled code and its
WebAssembly memories. The engine has a cycle of the collector run when the
runtimes have come to hold as much, since the last one, as was live in the
process then (`GOGC` percent of it), as Go does for its own heap; so a host that
makes a runtime for each request and drops it holds, for a while, about as much
again as it has live. `Close` gives the memory back at once, and the next
runtime may take it over, which is faster than a cycle. What a request reads of its
runtime belongs in a [scope](embedding.md#what-a-read-costs): then there is no `Value` for
Go's collector to find, neither before the `Close` nor after it. The addresses that the
memory had stay the process's until Go's collector has marked once more, which
only a limit of the address space (`ulimit -v`) counts, or a system of 32 bits, and
are used again before that. There a `Close` that has more than 128 MB of them wait
runs the collector, and waits for it, a tenth of a second at the most; on a system of
64 bits it never waits. On a system of 32 bits the addresses that Go's own heap once
had stay Go's, so a host whose heap was large leaves its scripts less memory for as
long as the process lives. The `OnClose` hooks of a dropped runtime do not run. Three
things to know:

- With `GOGC=off` (`debug.SetGCPercent(-1)`) and no `GOMEMLIMIT` no cycle is
  asked for: the host's own `runtime.GC()` finds the dropped runtimes. Where the
  system refuses a new runtime its memory, one is run all the same.
- With a `GOMEMLIMIT` (`debug.SetMemoryLimit`) the runtimes' heaps and the JIT's
  machine code count towards it beside Go's memory: near it the dropped runtimes
  are looked for and the scripts' garbage is collected sooner. It is a goal, as
  it is for Go: what is alive may pass it. Past it, while a cycle that will free
  some is under way, a script that takes more memory waits for that, 10 ms at a time
  at the most, which a machine whose CPUs are all taken comes to. `WithMemoryLimit`
  stops a script at a limit.
- What refers to a runtime, a `Value` of its included, keeps all of it.

### A runtime for each request

A new runtime for each request keeps the requests' scripts apart. What such a host can do
to serve many:

- **Compile once.** `Compile` the script as the host starts and run the `Program` in
  each runtime ([Compiling a script once](embedding.md#compiling-a-script-once)).
- **Close each runtime** as its request ends, `defer rt.Close()`. The memory of a small
  one then serves the next, with no call of the system for it.
- **Read its values in a scope**, or with `Decode`, before that.
- **Give each goroutine its own.** Runtimes on different goroutines do not wait for
  each other's scripts.

Go's collector needs no setting where the host has some megabytes alive on Go's heap itself,
as most have. Where it has next to nothing there, Go collects each time some 4 MB
are in use, its least. Scripts' objects are not on that heap, but a runtime takes some
300 KB of it, so that the collector runs for every few of them. A higher `GOGC`
(`debug.SetGCPercent`) spares such a host most of that, for a little memory. Runtimes a
second, each of a script that keeps 1,000 small objects, without the JIT, on a Ryzen 5 3600 (6
cores) under Windows, and the process's peak memory:

| | 4 goroutines | 12 goroutines |
|---|---|---|
| 8 MB of the host's own alive | 5,820, 43 MB | 7,680, 73 MB |
| next to nothing | 2,680, 22 MB | 4,240, 34 MB |
| next to nothing, `GOGC=200` | 5,330, 27 MB | 6,130, 48 MB |
| next to nothing, `GOGC=300` | 6,620, 31 MB | 7,480, 57 MB |
| next to nothing, `GOGC=400` | 7,170, 36 MB | 8,610, 76 MB |

`GOGC` is for the whole process: a host with much on Go's heap pays for it with
as much garbage again, and gains nothing here. So leave it alone unless measuring your own
program says otherwise, and set a `GOMEMLIMIT` beside it where memory is short.

### A runtime that waits

A runtime keeps memory for what its script is to allocate next, and garbage until
its next full collection. One that is left alone does not keep them for long: eight
to sixteen seconds after its last call a goroutine of the engine's collects it whole and
gives the free memory back, if the script has allocated a megabyte or more since
that was last done, and an eighth of what it has in use; about two minutes after it,
if less. So does one whose calls do little, as a timer's each second. A
runtime that waits in an event loop, or in a pool, needs nothing of the host for
that, and costs nothing while it waits: no goroutine and no timer is left once it
has been collected. Where the whole process is still, Go's collector is run once
after that, for what the scripts left on Go's heap and for the values the host was
given and has dropped, unless it is off (`GOGC=off`) or has more than 256 MB to
scan. A hundred runtimes with the standard library, their scripts done, held 400 MB
so, 4 MB each.

The host's calls and that collection keep out of each other's way. One that comes
while the runtime is being collected waits for the step under way to end, some
milliseconds, and the rest is made once the runtime is idle again. No function of the
host's and no script runs on that goroutine: the callbacks of a
`FinalizationRegistry` wait, as others' work does, for the runtime's own to run its
jobs, and a loop is woken for them.

A panic there, which is a bug of the engine's, does not end the process. A loop is
woken for it, and the host's next call into that runtime has it, as a panic of the
call's own: a script and `Runtime.Try` return an error of `ErrInternal` with its value
and stack, another method panics, and the runtime is closed from then on. `Close`
returns as ever, and other runtimes go on.

Call `Runtime.GC` where that is too long to wait: as one of many runtimes goes back
into a pool that is to stay small, or before the process is measured or frozen; and
`runtime.GC()` before it, both three times in a row, where the host has dropped values
that held much ([The collector's pace](embedding.md#the-collectors-pace)). The next call
takes fresh memory from the system, so that it is not for between two requests that
follow each other closely.

## A runtime on a CPU of its own

A host may give each runtime one CPU: a prefork server of single-threaded
processes, or a container with one. Two collectors work there. The runtime's own
collects what the script made, on the runtime's goroutine however many CPUs there
are ([The collector's pace](embedding.md#the-collectors-pace)). Go's marks what is
on Go's heap while the program runs, on a CPU that is idle, and with one CPU on the
script's.

The second needs no setting. Little of what a script makes is on Go's heap:
a render of a 107 KB page by React 18 puts 59 KB there, 97 with the JIT, so that a
cycle of Go's came once in 35 renders, and once in 55 with the JIT, and took about
a millisecond of CPU. 800 renders after 200 to warm up, one process on one CPU of a
Threadripper PRO 9985WX, against Go's default, medians of three runs, all but the
first row's with `WithGCYield(false)`, for which see below:

| | Renders a second | With the JIT |
|---|---|---|
| Go's default | 133 | 280 |
| `GODEBUG=gcstoptheworld=1` | 133, -1% | 281, 0% |
| `runtime.GC()` after each | 123, -8% | 215, -23% |
| `runtime.GC()` after every fourth | 130, -2% | 231, -17% |
| the runtime's `GC()` after each | 123, -8% | 279, 0% |
| the runtime's `GC()` after every fourth | 130, -2% | 296, +6% |

What a host can move out of its requests is the runtime's own collection, by
`Runtime.GC` where no request waits. After each request that costs more than it
saves, or as much, for it also gives back the memory that the next one takes again.
What Go's collector takes beyond this is for the host's own data, and `GOGC` is for
that. But do not turn it off to spare a script the marking: its cycles find what the
script's dead objects had on Go's heap, and the values the host has dropped.

`WithGCYield` has a runtime at `GOMAXPROCS=1` wait while Go's collector marks, so
that it marks at full speed, and without the option a runtime waits so where
nothing else wants the CPU. `WithGCYield(false)`, and `qjs --no-gc-yield`, never
wait. A cycle's marking, a millisecond or two of work, then goes on beside the
script for 10 to 20 ms on Linux and up to 80 on Windows, with a quarter of the CPU,
and the script stores each pointer through Go's write barrier meanwhile. The same
renders on one CPU of a Ryzen 9 9950X3D2 under Windows, whose clock steps by half a
millisecond there, medians of seven runs:

| | Renders a second | 99th percentile | Longest |
|---|---|---|---|
| waits, the default | 159 | 8.0 ms | 8.8 ms |
| never waits | 155 | 11.5 ms | 12.9 ms |
| waits, with the JIT | 342 | 5.0 ms | 6.3 ms |
| never waits, with the JIT | 307 | 5.5 ms | 8.0 ms |

On Linux the renders a second were the same with the wait and without. So the wait
stays, by the rule above. The option is deprecated and goes in v0.52.0, and
`--no-gc-yield` with it.

## The JIT's baseline tier

With `WithJIT`, a runtime runs two tiers: the baseline tier, which gives a
function code made from its register code by templates once it has run
about eight times its length, and the optimizing tier, which compiles the
functions that stay hot. The baseline code is the function's, shared by
every closure of it in the runtime, so a program run again compiles
nothing anew; it never deoptimizes, and it records what its sites meet
for the optimizing tier as the interpreter does.

`WithJITBaseline(false)` turns the baseline tier off, the optimizing tier
then compiling alone, as Node's `--no-sparkplug` does; `qjs --no-baseline`
is the same for the command. What the tier costs against the optimizing
tier alone, on a Ryzen 5 3600:

| Workload | On the runtime's goroutine, one thread | On the goroutine, default | In the background |
|---|---|---|---|
| EvalBundle, a bundle evaluated anew | +6.0% | +5.3% | -1.0% |
| ProgramBundle, a bundle run again as a Program | +1.1% | +7.6% | -5.4% |
| FirstRender, a fresh runtime's first React render | +0.4% | -0.3% | 0.0% |
| Octane's Typescript, first run and steady | +1.7% | +1.4% | +1.0% |

Code kept on a runtime, whose functions run warm rather than hot, gains:
v8bench's fresh workloads of kept code ran 1 to 3% faster with the tier
(KeptRender and KeptProgram 3.0% faster than before this landing with both
tiers, 1.6% with the optimizing tier alone). Turn it off for a host that
runs each program once and briefly, or where the memory its code takes --
held to a quarter of the JIT's budget, and no more peak heap in
ProgramBundle at one thread, 31.7 to 31.8 MB with both tiers against
31.7 MB with the optimizing tier alone -- counts for more than the
warm-up.

## A standard library of your own

[The `stdlib` package](stdlib.md) is built on the engine like any other host.
One of your own, in a module of its own, uses the public API: a script of the
library's makes what is easier said in JavaScript, and is handed the Go functions
it needs as arguments, so that no program sees them.

```go
var consoleJS = must(quickjs.Compile("<mylib:console>", `(function (write) {
    return { log(...args) { write(args.map(String).join(" ")) } }
})`, quickjs.WithoutDebugger()))

func Install(rt *quickjs.Runtime, out io.Writer) error {
    make, err := rt.RunProgram(consoleJS)
    if err != nil {
        return err
    }
    console, err := make.Call(func(line string) { fmt.Fprintln(out, line) })
    if err != nil {
        return err
    }
    return rt.Set("console", console)
}
```

- `Compile` the library's scripts once, for all runtimes of the process, and
  `WithoutDebugger`: whoever debugs a program sees the program, not the library,
  which runs at full speed.
- Ask `ReserveMemory` for the room before making bytes whose number a script or
  a file chose, so that [the memory
  limit](sandboxing.md#what-a-host-makes-for-a-script) holds for them, and hand
  them over with `TransferMemory`, which copies nothing and leaves the script
  free to send them to a worker.
- A function that looks at the `Bytes` of an argument, and is done with them and with it,
  calls the argument's `Release`, in a `defer` say. The bytes of a WebAssembly memory last until
  then, or until the runtime is closed: copy what is to last longer, before the `Release`.
- Return a promise for what takes time, and settle it through an
  [`AsyncWork`](#work-that-finishes-on-other-goroutines) or `rt.Go`.
- Export what a program is to import with `SetModule`; `Set` makes a global.
- `ReserveMemory(0)` says whether a runtime is there to be used: `ErrClosed` once
  it is closed, or what `New` had no memory for.
- Release what the library holds in an `OnClose` hook.

[examples/hostlib](../examples/hostlib) is such a library, with its tests: a
console, a function that makes bytes, one that reads a file, a module of both,
and the event loop, in 150 lines. Copy it and replace what it does.

## Moving values between runtimes

`Serialize` and `Deserialize` are structured cloning, what `structuredClone`
and `postMessage` do: a value is serialized in one runtime into a `Serialized`
that belongs to none, handed to another goroutine, and deserialized in the same
runtime or another. Shared references and cycles come out as they went in, an
`ArrayBuffer` listed in `Transfer` moves rather than being copied, and a
`SharedArrayBuffer`'s memory is shared, so two workers given one see each
other's writes.

```go
data, err := a.Serialize(v, &quickjs.CloneOptions{Transfer: []quickjs.Value{buf}})
// on b's goroutine:
w, err := b.Deserialize(data, nil)
```

A `Serialized` is deserialized once; `Copy` makes another, for a message sent
to many. What cannot be cloned is a `*DataCloneError` with V8's message, which
a host throws as a `DOMException`. A host's own objects take part through a
`CloneCodec`, which turns them into tokens and back, and `SetCloneBrand` marks
an object the host made as cloned through the codec, as an empty object, not
at all, or only by transfer.
