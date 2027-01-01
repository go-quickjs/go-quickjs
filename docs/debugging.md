# Debugging

A runtime made `WithDebugger` can be debugged as Node is: Chrome's DevTools,
VS Code, or any other client of the
[Chrome DevTools Protocol](https://chromedevtools.github.io/devtools-protocol/)
attaches to it, sets breakpoints, steps, looks at the stack and its
variables, evaluates code in a paused frame, and sees what the console
writes. It is for development: a debugger can read and change anything the
script can, and run code in it.

## With qjs

`qjs` takes Node's flags:

```
qjs --inspect app.js            # a debugger may attach while it runs
qjs --inspect-wait app.js       # wait for one before running
qjs --inspect-brk app.js        # wait, and stop at the first statement
qjs --inspect=9230 app.js       # another port; or host:port
```

It prints where it listens:

```
Debugger listening on ws://127.0.0.1:9229/0f2d5e1c-6a1b-4f5e-9d2a-3c4b5a6f7e8d
For help, see: https://nodejs.org/en/docs/inspector
```

- **Chrome:** open `chrome://inspect`, which finds a target at
  `localhost:9229` as it finds Node's, and click *inspect*.
- **VS Code:** attach to it with a launch configuration of type `node` and
  request `attach`, or run the program from VS Code's JavaScript Debug
  Terminal with `--inspect-brk`.

A file is named to the debugger by its file URL, as Node names it, so that a
breakpoint set in the editor's copy of a file lands in the program's. A
worker is a target of its own, listed beside the program's. The standard
library's own scripts -- the console, the web APIs, the module loader -- are
not shown, and a step never stops in them.

The server listens on `127.0.0.1` unless it is told another address, and
refuses a request whose `Host` header is neither an address nor `localhost`, so
that a web page cannot reach it by DNS rebinding. Listening anywhere else lets
whoever can reach the port run code as the program.

## In a host

A host makes the runtime with `quickjs.WithDebugger()`, and serves it with the
[inspector](../inspector) package. One server serves any number of runtimes,
each attached as a target of its own:

```go
rt := quickjs.New(quickjs.WithDebugger())
defer rt.Close()

srv, err := inspector.Listen("127.0.0.1:9229")
if err != nil {
	return err
}
defer srv.Close()

target, err := srv.Attach(rt, inspector.Options{Title: "app.js"})
if err != nil {
	return err
}
log.Println("debugger at", target.WebSocketURL())

// Optionally, wait for a client, and stop at the first statement.
if err := target.WaitForDebugger(ctx, true); err != nil {
	return err
}
_, err = rt.EvalFile("app.js", src)
```

`Attach` and `WaitForDebugger` are called on the runtime's goroutine, as
every runtime method is. What a client asks is done there too:

- while the runtime is paused, by the pause, which serves the clients until
  one says to go on;
- while it runs a script, at its next interrupt check;
- while it waits for work, as a job of the host's event loop -- the standard
  library's, or any loop that runs the runtime's async work.

A host that runs no loop has a client's requests done the next time a script
runs.

A target ends when its runtime is closed, or when `Detach` is called; closing
the server detaches every target. A client that disconnects takes its
breakpoints with it, and a pause it was attending to goes on.
`Options.ScriptURL` names scripts to clients -- `qjs` makes a file URL of an
absolute path -- and `Options.URL` and `Options.Title` say what the target is.

## Source maps

A script's last `//# sourceMappingURL=` comment is told to the debugger as V8
tells it, and the debugger does the mapping: VS Code reads the map and shows
the original source -- TypeScript, say -- and breakpoints set in it land in the
compiled script; Chrome's DevTools does the same with a map it can load, which
an inline one, a `data:` URL, always is. As with Node, the target does not load
a map for DevTools (`Network.loadNetworkResource`).

Code an `eval` or a `Function` call compiles may name itself with
`//# sourceURL=name`, as bundlers and tools do: a debugger lists it by that
name, a breakpoint set by the name stops in it, and a stack trace calls it so,
as V8's do -- `at eval (generated.js:1:7)` rather than where it was evaluated.

### Stack traces

An error's stack can be mapped too, as Node's `--enable-source-maps` maps it,
with or without a debugger: `qjs --enable-source-maps app.js`, or a runtime
made `WithSourceMaps`. Each frame in a script that names its map is placed in
the source it was compiled from, and called by the name the map gives it:

```
Error: too big: 150
    at add (/proj/src/app.ts:3:11)
    at Calc.push (/proj/src/app.ts:9:34)
```

where the compiled script alone says `at a (/proj/dist/app.js:5:15)`. A host
gives the loader that reads a map: `nil` reads only one inline in the script,
and `quickjs.ReadSourceMap` reads them as Node does, from the file a relative
URL names beside the script too, and none of a script in `node_modules`:

```go
rt := quickjs.New(quickjs.WithSourceMaps(quickjs.ReadSourceMap))
```

A map is read the first time a stack in its script is written, once; until
then, and in a runtime made without the option, nothing is read or kept. A
script's own `Error.prepareStackTrace` gets the frames as they are, as Node's
does.

## What it costs

A runtime made without `WithDebugger` compiles none of this and pays nothing
for it, and one that nobody samples or records pays nothing for the
[memory's](#memory) part.

A runtime made with it compiles every script, module, program and eval for a
debugger: each statement, each loop's test, a `for` loop's update and a
`for`-`of` or `for`-`in` head is a place the code can stop. The program runs:

- **in the interpreter only,** without the tier that turns a function's
  bytecode into closures;
- **with a test at each statement,** until a debugger asks to stop somewhere.

It takes 1.1 to 1.5 times as long as it would otherwise, and with any
breakpoint set, 1.1 to 1.9 times. A closure keeps more of its surroundings
alive, since a debugger may show any of them.

## Memory

Go's heap profile does not see a script's objects, strings and closures: they
lie in a heap of the engine's own. Two ways show which functions of a script
allocate, and what holds the memory it has.

### In Go's format

A runtime made `WithHeapProfileRate` samples what its scripts allocate, with a
debugger or without, in the interpreter and in the JIT's code:

```go
rt := quickjs.New(quickjs.WithHeapProfileRate(512 << 10)) // a sample in 512 KB, as Go's own
...
rt.GC() // what is dead now is in use no more
f, err := os.Create("heap.pprof")
if err != nil {
	return err
}
defer f.Close()
if err := rt.WriteHeapProfile(f); err != nil {
	return err
}
```

`go tool pprof heap.pprof` shows it as it shows Go's: what is in use
(`-sample_index=inuse_space`, which it starts with, or `inuse_objects`) and all
that was allocated since the runtime was made (`alloc_space`,
`alloc_objects`), by function, script and line. The figures are estimates from
the samples. An object is `(host)`'s if the host made it while no script ran;
where a profile has met more than 4,096 stacks, those with nothing in use any
more are counted together as `(other stacks)`.

`WriteHeapProfile` is called on the runtime's goroutine, as every method is. In
a runtime made without a rate it returns an error that says so, and writes
nothing, also while a DevTools client samples the runtime.

At one sample in 512 KB a script that does nothing but allocate takes 1% longer.
The rate can be as low as 1, where every object is sampled, for a test or a small
program.

What is exact:

- **Functions** are, those of built-ins and those the JIT has inlined included.
  In the JIT's code alone a built-in such as `forEach`, whose loop the JIT has
  made a part of its caller, is not named: its callback is its caller's, and so is
  what it allocates. Two things more are booked by less: a string made of a
  number, where the code makes some in several functions inlined in one, and a
  BigInt of more than 50 bits that the code had kept as a machine word, are
  the function's that the others are inlined in.
- **A line** is that of the instruction that allocates, or of the last one
  before it that can throw: the engine keeps no place for one that cannot. An
  array literal of constants is on the line of the call before it, say. On a
  processor other than amd64 and arm64 the interpreter notes fewer places, and a
  literal may be on the line its function begins on. Where the JIT inlined one
  function by several calls, a caller has the line it begins on.
- **The JIT makes objects ahead,** up to 128 of a kind at once, and they count
  as they are made.

### In DevTools

The *Memory* panel works on a runtime made `WithDebugger`, as on Node:

- **Heap snapshot:** all that is reachable, with its size and what holds it, a
  buffer's bytes and a map's table, which lie on Go's heap, included; what the
  engine keeps for functions' code and layouts is a figure of its own. An object
  has one id for as long as it lives, so that two snapshots can be compared.
- **Allocation sampling:** as above, at the interval and the stack depth that
  the client asks for. DevTools' is 32 KB.
- **Allocations on timeline:** each 50 ms, or as long as it takes to spend no
  more than a quarter of the time on it, the engine looks at all that lives and
  tells what is new since the look before and what has died of the old. What dies
  between two looks is in none, as in V8. With stacks, every allocation is sampled.

Each client has its own samples, recording and ids, which end with it, and
none touches another's or the host's. `Runtime.getHeapUsage` tells the size of
the heap and of what lies outside of it, and `HeapProfiler.collectGarbage`
collects.

`takeHeapSnapshot`'s `captureNumericValue` and `exposeInternals` are accepted
and change nothing, and the console has no `$0` for the object looked at.

The runtime stands still for a snapshot and for each look of the timeline, and
a snapshot takes memory of Go's while it is made, 3.6 times the heap's. For 6.5
million objects in 200 MB of heap, on a Ryzen 9 9950X3D2, a snapshot takes 1.4 s
and 740 MB, and a look 0.17 s; for a tenth of that, a tenth. The text goes to
the client in parts of a megabyte. Node 22 takes longer and more: 6.6 million
objects, written to a file on one machine by both, took it 10.5 s and 3.8 GB, and
this engine 1.5 s and 0.8 GB.

On a server, so:

- Leave the sampling of [Go's format](#in-gos-format) on, which costs about 1%,
  and look at its profile first. It says who allocates what is in use, and
  stops nothing.
- Take a snapshot of a runtime that serves nothing just then: its goroutine does
  nothing else meanwhile. The process's other runtimes go on.
- Have four times the heap's size free below the container's limit, or the
  process may be killed while the snapshot is made. A snapshot of a small heap
  that shows the same leak says as much.

## What it supports

| | |
|---|---|
| Breakpoints | by URL, by URL pattern, in a script; conditional; set before the script loads; turned all on or off |
| Stepping | into, over, out; pause on request |
| Exceptions | pause on all, or on uncaught: those no `catch` on the stack catches |
| The stack | each frame's function, location, `this` and scopes -- local, closure, `with`, the script's top-level declarations, global |
| Values | objects and their properties, accessors without calling them, prototypes, a promise's state, a proxy's target and handler |
| Evaluation | in a paused frame, reading and changing its variables; in global scope; `callFunctionOn`; changing a variable |
| The console | each call, with its arguments and where it was made |
| Memory | snapshots of the heap, sampling of what allocates, the allocation timeline ([above](#memory)) |
| Scripts | their source, the places a breakpoint can go, a source map's URL, a name given by `//# sourceURL=` |

Not yet: async stack traces, restarting a frame, live editing.

CPU profiles are out of scope for now: go-quickjs is first an engine to embed,
and a host profiles the program it is part of with Go's own tools -- `pprof`
sees the time a script takes as the engine's -- while a client that asks the
inspector's `Profiler` domain to profile is refused.

Where V8 can stop at an expression inside a statement, the engine stops at the
statement; and a closure's scope shows every variable around it, where V8 shows
only those the closure uses.
