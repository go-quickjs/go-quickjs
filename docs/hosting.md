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
where a host releases what it holds for the script. `Close` is never for
another goroutine: that one closes the channel given to `AbortOn`, and the
runtime's own goroutine closes it.

A runtime that a host drops without `Close` is given back once Go's collector
has found that nothing refers to it: its heap, its compiled code and its
WebAssembly memories. The engine has a cycle of the collector run when the
runtimes have come to hold as much, since the last one, as was live in the
process then (`GOGC` percent of it), as Go does for its own heap; so a host that
makes a runtime for each request and drops it holds, for a while, about as much
again as it has live. `Close` gives the memory back at once, and the next
runtime may take it over, which is faster than a cycle. The `OnClose` hooks of
a dropped runtime do not run. Three things to know:

- With `GOGC=off` (`debug.SetGCPercent(-1)`) and no `GOMEMLIMIT` no cycle is
  asked for: the host's own `runtime.GC()` finds the dropped runtimes.
- With a `GOMEMLIMIT` (`debug.SetMemoryLimit`) the runtimes' heaps count
  towards it beside Go's memory: near it the dropped runtimes are looked for and
  the scripts' garbage is collected sooner. It is a goal, as it is for Go: what
  is alive may pass it. `WithMemoryLimit` stops a script at a limit.
- What refers to a runtime, a `Value` of its included, keeps all of it.

### A runtime that waits

A runtime keeps memory for what its script is to allocate next, and garbage until
its next full collection. One that is left alone does not keep them for long: eight
to sixteen seconds after its last call a goroutine of the engine's collects it whole and
gives the free memory back, if the script has allocated a megabyte or more since
that was last done. So does one whose calls do little, as a timer's each second. A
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
into a pool that is to stay small, or before the process is measured or frozen. The
next call takes fresh memory from the system, so that it is not for between two
requests that follow each other closely.

## A runtime on a CPU of its own

Go's collector marks while the program runs. With cores to spare, that work
runs on them and a script hardly notices it. A host that gives each runtime one
CPU -- a prefork server of single-threaded processes, or a container with one
-- has none to spare: marking shares the thread with the script, and a cycle's
marking took 12 ms rather than 1.5, so that the script runs under the write
barrier for much of its time. Rendering a React page, the collector is marking
for 42% of a render at `GOMAXPROCS=1` and 10% on 32 cores. Two settings change
that, and neither needs anything of the engine; an option of the engine's,
below, does it for a runtime.

Collect between requests, which is the better of the two: turn the collector's
pacing off, collect when no request is waiting, and keep a memory limit, so
that a request that outgrows it is still collected.

```go
debug.SetGCPercent(-1)
debug.SetMemoryLimit(512 << 20)

for served := 1; ; served++ {
    handle(<-requests, rt)
    if served%4 == 0 {
        runtime.GC()
    }
}
```

Or, with no change to the host's code, make every collection stop the world,
by `GODEBUG=gcstoptheworld=1` in the process's environment: a script is paused
while the collector marks, and never runs under the barrier.

One process, `GOMAXPROCS=1`, 800 renders of a 107 KB page by React 18:

| | With the JIT: a second | median | 99th percentile | Without: a second | median | 99th percentile |
|---|---|---|---|---|---|---|
| Go's default | 94 | 10.4 ms | 21.8 ms | 64 | 15.8 ms | 24.8 ms |
| `gcstoptheworld=1` | 107 | 9.6 ms | 18.3 ms | 75 | 13.2 ms | 21.3 ms |
| `runtime.GC()` after each | 98 | 8.5 ms | 16.3 ms | 74 | 12.0 ms | 20.6 ms |
| `runtime.GC()` after every fourth | 111 | 8.6 ms | 16.3 ms | 80 | 12.0 ms | 20.7 ms |

How often is the host's to choose: fewer collections take less time and more
memory. On this page, which allocates 5 MB a render, collecting after every
fourth took a heap of 33 MB against the default's 23 without the JIT, and the
same 47 MB with it. A collection after each request is the simplest, and the
heap the smallest, at the price of a whole cycle for each.

Neither is for a process with more than one CPU, or more than one runtime:

- Stopping the world on 32 cores took 3% longer than Go's default.
- A collection is the process's, so stopping the world stops every runtime in
  it. Thirty-two runtimes on one CPU, in test262's runner, kept taking each
  other's turns: a test that finishes in moments had waited 30 seconds.

The engine has a third way, for a runtime rather than the process: have it
wait (`WithGCYield`), and when the runtime finds the collector marking -- at an
interrupt check, or where the JIT's code returns to Go -- it sleeps until the
marking is done, and Go marks with the idle CPU at full speed. The script
pauses for a mark phase, as under `gcstoptheworld=1`, and no other goroutine
is stopped. On a Ryzen 9 at `GOMAXPROCS=1`, Go's default, `gcstoptheworld=1`
and `WithGCYield(true)`:

| | Go's default | `gcstoptheworld=1` | `WithGCYield(true)` | its longest wait |
|---|---|---|---|---|
| V8 suite | 736 ms | 634 ms | 649 ms | 20 ms |
| V8 suite, with the JIT | 439 ms | 378 ms | 388 ms | 20 ms |
| A React render (`v8bench -bench ssr`) | 631 ms | 542 ms | 563 ms | 19 ms |
| The same, with the JIT | 683 ms | 596 ms | 611 ms | 12 ms |

It wins only while the CPU would otherwise be idle. Beside a goroutine that
spins, the CPU goes to that goroutine while the runtime waits, the marking
goes on at a quarter of the CPU, and the runtime waits that much longer: the V8
suite took 12% longer with `WithGCYield(true)` than without it, and a single
wait up to 115 ms. It does nothing at more than one CPU.

So a runtime waits by default, but watches its waits for that cost, by Go's
own accounts. How long a wait takes tells nothing: Go's idle mark
worker does not look for timers, so a waiting runtime's sleep returns only when
the worker stops -- at the marking's end, or when Go preempts it after 10 ms,
as it does a goroutine holding the CPU. Alone on a Ryzen 9 9950X3D2, one poll
lasted the rest of a mark phase, up to 22 ms; beside a spinning goroutine, 8
to 28 ms.
What Go did with the CPU meanwhile tells: it marks with an idle CPU, or
leaves it idle, only while no goroutine is runnable, so either while the
runtime waited (`/cpu/classes/gc/mark/idle` and `/cpu/classes/idle` in
`runtime/metrics`) proves the CPU was free. Beside a spinning goroutine it was
free for none of any wait, on Windows and Linux. Alone, the idle marking by
itself was often near none -- at one CPU, Go's fractional mark worker, which
runs whatever else wants the CPU, often did the marking and the CPU then sat
idle until the phase ended -- but with its idle time, the CPU was free for a
quarter to all of every 32 ms of waiting over five suites' runs.

Once the process's waits add up to 32 ms, the CPU free for under an eighth of
them has found it taken. The process's runtimes then stop waiting for the 8
mark phases after, twice as many after each further such finding up to 64,
and try again, so that a goroutine that stays costs about 32 ms of waiting in
65 phases; a finding that the CPU was free puts the backoff back at 8. A
process pays its first 32 ms beside such a goroutine before it knows -- the
cost of the probe. Short processes feel it most: beside a spinning goroutine
at one CPU, a fresh process running two bundles (`v8bench -bench fresh`) took
3.7% longer than not waiting, against 15.9% for `WithGCYield(true)`; the V8
suite 2.3% against 25.4%. The
waits are summed, not judged one by one, because Go measures the CPU's time
with its own clock, which on Windows moves every 15.6 ms unless a program asks
for more, and adds a phase's idle time to its accounts only at the next
phase's end: alone, single waits of up to 20 ms read no free time, while sums
of 24 ms or more always read some, and a goroutine holding the CPU leaves none
however the clock moves. The runtime measures its waits with the performance
counter on Windows. The backoff is the process's, not each runtime's: a
runtime made beside a busy goroutine takes it up rather than waiting as long
again. It does not wait where `GODEBUG=gcstoptheworld` stops the world already.
`WithGCYield(true)` waits regardless, for a process that gives its one CPU to
one runtime at a time; `WithGCYield(false)` never waits, as
`qjs --no-gc-yield` does.

Waiting also tightens Go's pacing. While the runtime waits, the script
allocates nothing during the marking, so the heap ends a mark phase where it
began it (42 to 42 MB, against 45 to 55 MB without waiting), and Go sets the
next goal at twice what is live rather than twice what is live and what the
script allocated meanwhile. The peak heap is lower, and the cycles come more
often and mark less each. At one CPU, with the JIT, on a Ryzen 9 9950X3D2:

| | cycles, without waiting / waiting | MB marked, all cycles, without / with |
|---|---|---|
| fresh bundles | 50 / 67 | 1201 / 1198 |
| Are We Fast Yet | 101 / 142 | 2972 / 2940 |
| A React render | 13 / 15 | 160 / 154 |
| Octane | 12 / 13 | 1395 / 1542 |

Where most of the heap dies between cycles, the marking adds up to the same;
where a large live heap stays, an extra cycle marks it once more, as in
Octane's.

So a single benchmark's figure can move either way while the total gains, with
where a cycle falls. In the V8 suite at one CPU, RegExp's row took 10% longer,
its own runs unchanged, because the cycle that had fallen after it fell inside
it once EarleyBoyer's cycles, 29% faster, ended sooner. On a Ryzen 5 3600,
Splay's row moved in one build and not in another. In the first it took 141 to
167 ms waiting, against 113 to 125 ms without: a cycle that had fallen after
Splay, when its tree was dead, fell inside it and marked the whole tree, 68
MB. In the second, with the JIT's calls of Go taking their fast way, it was
level (144.2 ms, against 143.4), and the suite took 5.6% less time (424.4 ms,
against 449.8). Splay run on its own was not slower (a median of 181 ms
waiting by default and 185 ms always, against 204 ms without). Octane, where
waiting marked 10% more in all, took 4.8% less time on the 3600 (4950 ms,
against 5197), its rows moving both ways with where the cycles fell --
EarleyBoyer 57% faster, Splay 46% slower -- and its long benchmarks run on
their own were not slower (Gameboy 969 to 977 ms, against 987 to 994; zlib
2329 to 2424, against 2412 to 2429).

`GOGC` trades in the same way, more plainly: `GOGC=400` took 20% off fifty
renders at one thread, and the peak heap went from 60 MB to 136.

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
