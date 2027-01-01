# Known issues

KI-01 to KI-60 were found by a review of the engine, the standard library and
go-intl in September 2026, after v0.5.0, and were fixed in order of the harm
they allow; later issues are numbered as they are found and filed under their
severity. KI-81 to KI-96 were found by an engine review in November 2026, and
KI-97 to KI-99 while its findings were reproduced and fixed. Each issue was
reproduced unless it is marked *plausible*. The commit that fixes an issue
names it: `git log --grep KI-01`.

- **P0**: a script can corrupt the engine, crash the host process, or reach
  past a boundary it should not.
- **P1**: a script can defeat a limit -- a deadline, a memory bound -- or make
  the host hang or leak.
- **P2**: a wrong result that code can observe.
- **P3**: a small divergence from the specification or from Node.

Paths are relative to this repository; `go-intl:` paths are in
[go-intl](https://github.com/go-quickjs/go-intl).

## P0: corruption, crashes, escapes

### KI-01 Suspended generators and async functions share frame state with later calls
- **Where:** a generator's resumption (`internal/vm/generator.go`,
  `reg_generator.go`) restores `handlers` and `openUpvalues` into a pooled frame
  and saves them back sharing the same backing arrays. The next call at the
  same depth truncates and appends to them (`reg_call.go`).
- **Effect:** a suspended function's catch handlers and captured variables
  are overwritten. The result is a Go panic that closes the runtime, or wrong
  results.
- **Repro:** an async function that awaits inside `try/catch`, while another
  function with a `try` runs at the same depth; or closures over `let i`
  across `yield`, which give `[3,1,2]` for `[0,1,2]`.
- **Status:** fixed. The frame lets go of the slices when the generator
  suspends or ends (`detachSuspended`).

### KI-02 `WithMemoryLimit` is not enforced
- **Where:** `internal/vm/runtime.go`, whose accounting had no callers. The
  limit is now `internal/vm/memory.go`'s (`measureMemory`, `memoryMeter`).
- **Effect:** with a 1 MiB limit, a script can allocate gigabytes of arrays,
  strings and buffers. qjs's `--memory-limit` does nothing either.
- **Status:** fixed. The runtime measures its own heap by walking it from its
  roots, once the process has allocated a quarter of the limit since it last
  did, and before a buffer, a repeated or padded string, or a join that
  doubles a rope. A script over the limit stops with `ErrMemoryLimit`.
  Native loops that allocate without ever reaching an interrupt check are
  KI-16's.

### KI-03 Strings have no maximum length
- **Where:** `internal/vm/string.go` (`Concat`), and `padStart`, `padEnd` and
  `repeat` in `builtins_string.go`.
- **Effect:**
  - A rope's length wraps: doubling a string past 2^63 gives length 0 or a
    negative length.
  - Flattening a huge rope, or `"x".padStart(2**40)`, ends the process with
    a fatal out-of-memory that nothing can recover from.
  - `padStart(Infinity)` panics, which closes the runtime.
  - `repeat`'s cap counts code units, not bytes.
  - On 386, a length past 2^31 turns negative.
- **Expected:** V8 throws `RangeError: Invalid string length` above 2^29 - 24
  code units.
- **Status:** fixed. Strings are limited to V8's length, with V8's message, at
  every place one can grow past it: `+`, `concat`, templates, `repeat`,
  padding, the joins, `String.raw` and `replace`. Typed-array `join` and a
  string pattern's `replace` also stopped building a rope node per piece,
  which cost many times the text they held.

### KI-04 Unbounded Go recursion ends the process with a fatal stack overflow
- **Paths that recurse in Go with no depth limit:**
  - proxy `get`/`set`/`has` forwarding, through a cycle or a long chain
    (`builtins_proxy.go`, `vm_property.go`)
  - calling a chain of bound functions (`callObject`)
  - an async generator's request queue
    (`finishAsyncRequest → pumpAsyncGenerator`)
  - `JSON.stringify` re-entered from `toJSON`, and `JSON.parse` from a
    reviver
  - `Array.prototype.flat` over proxies
  - `IsCallable` and `isConstructor` on a proxy chain
- **Also:** `WithMaxCallDepth(400000)` exhausts the Go stack before the
  depth limit is reached.
- **Effect:** `fatal error: stack overflow`, which `recover` cannot catch.
- **Expected:** Node throws `RangeError: Maximum call stack size exceeded`.
- **Status:** fixed. Recursion that no frame counts -- proxy forwarding, bound
  functions, JSON's nesting and its reviver, `flat` -- is counted against a
  limit sized to the Go stack, as the call depth now is too, whatever a host
  asks for. A proxy records whether it is callable and a constructor when it
  is made, and an async generator's queue is served in a loop.

### KI-05 A typed array's `sort`/`reverse` go through replaceable `Array.prototype` methods
- **Where:** `internal/vm/builtins_typedarray.go` (`toSorted`, `toReversed`,
  `sort`, `reverse`).
- **Effect:** a replaced `Array.prototype.sort` receives the engine's
  internal array and can put a hole in it. The hole reaches `toNumber`, which
  recurses forever: a fatal stack overflow.
- **Also:** a replaced `Array.prototype.reverse` turns a typed array's
  `reverse` into a no-op.
- **Status:** fixed. The four methods work on the view's own values, and
  `toNumber` refuses a kind it cannot convert rather than recurring.

### KI-06 Huge array-likes are materialised
- **Effect:**
  - `Array.prototype.slice.call({length: 2**32-1})` writes every hole out.
  - `unshift` on an array of length 2^32 - 1 interns an atom per index.
  - Both end the process out of memory.
- **Status:** fixed. A result counts the holes it is given and becomes sparse
  past a short run of them, and reading or deleting an index past 2^31 on an
  ordinary object makes no key for a name that was never one. Walking such an
  array-like still takes as long as it does in V8, which a deadline stops.

### KI-07 The atom table only grows
- **Where:** `internal/vm/atom.go`.
- **Effect:** every string used as a key is interned for the runtime's
  lifetime, even when it is only read. The same goes for every symbol key and
  every index at or above 2^31. A script that only reads `o["k"+i]` grows the
  heap without bound.
- **Status:** fixed for keys that are only read, tested or deleted -- by
  `[]`, `in`, `delete`, `hasOwnProperty` and `Object.hasOwn` -- which make no
  atom for a name that has none, unless a proxy or a module namespace on the
  chain has to be asked. A key a script writes keeps its atom for the
  runtime's life, as before; the memory limit counts the table.

### KI-08 ShadowRealm isolation escapes through `CallSite`
- **Where:** `internal/vm/stacktrace.go`. An anonymous native frame, such as
  the ShadowRealm wrapper, is skipped without hiding the frames past it.
- **Effect:** code inside a ShadowRealm that sets
  `Error.prepareStackTrace = (e, s) => s` gets the outer realm's `this` and
  functions through `getThis()` and `getFunction()`.
- **Status:** fixed. A trace made on one side of a ShadowRealm's boundary
  hides the frames on the other, both ways, and a built-in frame a trace
  leaves out hides its callers as one it shows does.

### KI-09 An exception from one runtime can be rethrown into another
- **Where:** `marshal.go` (`throwGoError`).
- **Effect:** a `*quickjs.Error` a Go function returns is rethrown as it
  is, even when it came from another runtime. The receiving script then
  holds the other runtime's objects and can run its code on the wrong
  goroutine. Since v0.5.0, `Call`/`Get`/`Set`/`New` return `*Error`, which
  makes this easy to hit.
- **Status:** fixed. An exception of another runtime crosses as an `Error`
  with its message.

### KI-10 `Intl.NumberFormat` given a numeric string with a huge exponent
- **Effect:**
  - `format("1e-100000000000")` ends the process out of memory, and
    `"1e-999999999"` allocates 2 GB.
  - `"-1e9223372036854775807"` overflows the engine's exponent and panics.
- **Expected:** V8 throws `Error: Internal error. Icu error.` when the
  leading digit is below 10^-999999999.
- **Status:** fixed. go-intl 4b0b612 counts the zeros instead of writing
  them, the engine holds an exponent where adding to it cannot overflow, and
  ICU's bound is a Node divergence: the standard formats the number, and
  `WithNodeQuirks` throws V8's `TypeError`.

### KI-11 Waiting on shared memory that grew after it was shared panics
- **Where:** `internal/vm/sharedmem.go`. `wait` and `waitAsync` index the
  memory by its length when it was shared.
- **Repro:** `sab.grow(16); Atomics.wait(new Int32Array(sab), 2, 0, 1)`
  after sharing an 8-byte growable buffer.
- **Effect:** index out of range; the runtime is closed.
- **Status:** fixed. Both read the memory at its current length.

### KI-12 A data race on the shared empty string
- **Where:** `internal/vm/string.go`. `codeUnits()` writes the `u16` cache
  of the process-wide `emptyString`.
- **Repro:** runtimes on different goroutines running
  `"".replace("", "$'")` race.
- **Status:** fixed. The empty string caches nothing.

### KI-13 Freezing the global object doesn't freeze `Intl` and `Temporal`
- **Where:** `internal/vm/builtins_intl.go`, `temporal.go`. The lazy
  accessor replaces itself with `setOwnRaw`, and its setter ignores `this`.
- **Effect:** after `Object.freeze(globalThis)`, reading `Intl` makes the
  property configurable again, and `globalThis.Intl = 5` succeeds.
- **Status:** fixed. Redefining the property, or freezing or sealing the
  global object, first makes it the data property it stands for; the getter
  replaces only its own configurable accessor; and the setter respects its
  receiver. Building `Intl` also stopped defining its constructors,
  `NumberFormat` and the rest, as globals.

### KI-67 Native code read a closure's template from a run since collected
- **Where:** the JIT's feedback, `internal/vm/jit_feedback.go`
  (`CalledClosure`) and `jit_loop.go`. A closure native code does not
  make stood in a frame state as the address of its template in the
  constants of the closure the code was compiled from, one run of the
  program; the entry kept neither.
- **Effect:** a use after free, with the JIT, in any program run more than
  once, in one realm or several. Once the compiling run was collected, an
  exit read freed memory into the frame: `TypeError: 7.04892706e-316 is not
  a function`, or `fatal error: invalid pointer found on stack`.
- **Status:** fixed. The code keeps the template in a cell of its own, as it
  keeps string constants (`jitTemplateCell`, `jit_template.go`).
  - Test: `TestJITMadeTemplateOutlivesItsRun`.

### KI-81 A counted quantifier nested in an optional one never ends
- **Where:** `internal/regexp/exec.go`, the matcher's counted loops
  (`opCounterInc`, `exitOfCounterLoop`) and its empty check
  (`opEmptyCheck`), and the matchers made from it, `exec_ascii.go` and
  `exec_utf8.go`; `compileRepeat` (`compile.go`) lays the loops out.
  KI-39 guarded a counted quantifier's iterations past its minimum. A counted
  quantifier whose body can match nothing, inside another whose minimum is 0,
  still backtracks for good.
- **Effect:** the match never ends, and its capture trail and backtracking
  stack grow by gigabytes a second, which over an ASCII subject the memory
  limit does not see (KI-84). A deadline stops it, holding what it grew by
  then. Without one -- qjs, which can always be stopped by Ctrl-C and so has
  no step budget, or a host whose context is only ever cancelled -- the
  process ends in Go's `fatal error: out of memory`, which nothing can
  recover: some 50 GB in, in one run. A host that cannot stop the script
  gets KI-17's budget, `SyntaxError: regular expression is too complex`,
  for a pattern whose answer is `null`.
- **Repro:** `new RegExp("((a?){2}){0,2}x").exec("a")`; so
  `((a?){2}){0,3}a` on `"aa"` and `(([a-z]?){2,}){0,3}[a-z]` on `"abc"`.
  `((a?){2}){0,1}x` on `"a"` ends, with `null`. The same in the interpreter
  and with the JIT.
- **Expected:** `null`, `["aa","a",""]` and `["abc","ab","b"]` at once, as
  Node answers.
- **Status:** fixed. The cause was not the empty check but the inner loop's
  count: `opCounterInit` set it to 0 at each of the outer loop's iterations
  without keeping the count it had, so that backtracking into an earlier
  iteration's inner loop resumed with a later one's count, ran iterations
  it had run, and left the same choice point again. The entry now keeps a
  count it replaces for backtracking to put back, in the matcher and in
  native code (`native_gen.go`); a loop entered for the first time has 0
  and keeps nothing. 55 nested cases agree with Node in each matcher, in
  native code, and under the step budget.

### KI-82 A Value of one runtime is taken by another
- **Where:** `quickjs.go` (`Runtime.Set`), `marshal.go` (`encodeValue`,
  which `Set`, `Encode` and a call's arguments go through), `value.go`
  (`Call`, `Equal`) and `extend.go` (`SetModuleValues`). A `Value` holds its
  runtime, but nothing compares it with the runtime it is handed to. Only
  structured clone refused a foreign value, and KI-09's fix a foreign
  exception.
- **Effect:** the other runtime's object is read through the receiver's
  shapes and atoms: a property it has is not found, and `JSON.stringify` of
  it serializes something else. A function handed across runs its own
  runtime's closure with the receiver's state, and called from both
  runtimes, each on its own goroutine, races: the race detector reports
  `regOf` (`internal/vm/reg_call.go`). A host that keeps runtimes side by
  side -- a pool, plugins, a runtime for each request -- and passes a value
  it kept from one to another corrupts both.
- **Repro:** `v, _ := a.Eval("({a: 41})")`, then `b.Set("x", v)` returns nil;
  in `b`, `x.a` is `undefined`, `Object.keys(x)` is `["x"]` and
  `JSON.stringify(x)` is `{"x":41}`. A function of `a` set in `b` and called
  from both, under `-race`, races.
- **Expected:** an error from `Set`, `Encode`, a call given a foreign
  argument, `Equal` and `SetModuleValues`, as clone gives one.
- **Status:** fixed. A `Value` already carried its runtime; every entry that
  takes one now compares it with the runtime it is handed to and returns
  `ErrForeignValue` for another's: the encoder, which `Set`, `Encode`,
  `NewArray`, a call's arguments, a promise's settling, `SetModule` and a Go
  function's result go through, and a call's receiver, `Equal`,
  `SetModuleValues`, `Throw`, `DetachArrayBuffer` and `Serialize` with its
  transfer list. The zero `Value` is no runtime's and is taken by any.
  - Test: `TestForeignValueRefused`, `TestForeignValueRefusedConcurrently`.

### KI-83 A rooted filesystem writes through a link out of its root
- **Where:** `stdlib/fs.go`, `fsHost.resolve`. A path that exists is
  resolved with `EvalSymlinks` and checked again. One that does not is
  checked as written, on the reasoning that it cannot be a link; but its
  parent can.
- **Effect:** with `FS.Root` set and a link inside the root to a directory
  outside it, reading through the link is refused, but writing, making a
  directory and renaming through it reach outside the root.
- **Repro:** `root/link` pointing at `../outside`.
  `fs.readFileSync("link/secret.txt")` throws `link/secret.txt leads outside
  the permitted root`; `fs.writeFileSync("link/pwned.txt", "x")`,
  `fs.mkdirSync("link/newdir")` and
  `fs.renameSync("inside.txt", "link/moved.txt")` succeed, and all three
  are made in `outside`.
- **Expected:** each refused: the nearest ancestor that exists resolved and
  checked, then the rest of the path joined to it.
- **Status:** fixed. A path that does not resolve has its nearest ancestor
  that does resolved and checked, and the rest joined to what it resolved
  to (`resolveMissing`); a `..` in the rest, or a component of it that
  exists all the same -- a dangling link, a loop -- is refused. A link to
  the root itself still leads into the root.
  - Test: `TestFilesRootConfinesWrites`.

## P1: limits, hangs, leaks

### KI-14 Interrupts are turned into values
- **Where:**
  - `thrownValue` (`promise.go`) turns a cancelled context into a
    rejection.
  - Closing the iterators an exception leaves drops what their `return`
    throws, an interrupt among it: the register interpreter's
    `iter_close_throw` (`rhIterCloseThrow`, `reg_table_cold.go`).
  - The interrupt counter is re-armed after reporting, so `DrainJobs`'s
    per-job check rarely sees it.
- **Effect:** a script past its deadline, or a terminated worker, keeps
  running. `.then(spin).catch(again)` loops for good.
- **Status:** fixed. An interrupt is remembered once seen: every check after
  it reports it, no function starts, and the job queue stops. The host's
  next call starts afresh, without the jobs the stopped script left, and a
  `node:vm` timeout stops only the run it bounds.

### KI-15 A nested `Runtime.Eval` clears the outer deadline
- **Where:** `quickjs.go`. `evalIn` resets the context to nil on return, and
  drains the job queue in the middle of the outer script.
- **Effect:** a Go callback that evaluates, as `stdlib.Inspect` does,
  removes the caller's timeout.
- **Status:** fixed. A call made from inside a running script runs under the
  script's context as well as its own, restores the script's after it, and
  leaves the script's jobs for its turn.

### KI-16 Native work that a deadline cannot stop
- **Regular expressions:** an `exec` may take 100M steps with no interrupt
  check. Compiling is quadratic in group nesting (`internal/regexp`).
- **Loops without an interrupt check:**
  - `Array.prototype.fill` on an array-like (`arrayLike.set` never ticks)
  - `indexOf` on non-ASCII strings, which is also quadratic
  - `toUpperCase` of a huge string
  - `7n ** 9999999n`
  - `JSON.stringify` of 1e7 elements
  - `Intl.getCanonicalLocales` on a huge array-like
  - module linking, which is also quadratic
- **Status:** fixed. `fill` on an array-like, `JSON.stringify`'s walk and
  Intl's locale lists check for an interrupt; `JSON.stringify` is held to
  KI-03's longest string. A regular expression's match checks for one where
  the host can stop the script, and compiling one is linear, as are
  `indexOf` and `lastIndexOf`. A BigInt is held to V8's 2^30 bits, checked
  before the work where it can be. Linking modules is linear, with the
  loader asked once for each import. `toUpperCase` of a string as long as
  one can be, and BigInt `**` within the limit, take a few seconds that
  cannot be interrupted, as they take V8 somewhat less; that is accepted.

### KI-17 The regular expression step budget rejects ordinary patterns
- **Effect:** `/z/.test("a".repeat(6e7))` and `/a*z/.test("a".repeat(2e4))`
  throw `SyntaxError: regular expression is too complex`; Node returns
  `false`.
- **Fix:** an interruptible matcher (KI-16) removes the need for the budget.
- **Status:** fixed where the host can stop the script -- a context with a
  deadline, or an abort, as qjs always has: there a match has no budget and
  takes as long as it does in V8. A host that cannot stop the script keeps the
  budget, which is all that stands between a catastrophic pattern and a hang.

### KI-18 The job queue gives up after a million microtasks
- **Where:** `internal/vm/promise.go`.
- **Effect:** a legitimate loop of 1.1M `await`s fails with an uncatchable
  "the microtask queue did not drain".
- **Status:** fixed. The queue has no count; a chain that queues itself
  forever is stopped by the host's deadline, as a loop is.

### KI-19 A Go error that wraps a cancelled context can't be caught
- **Where:** `marshal.go`, since 98da02a.
- **Effect:** `throwGoError` matches any error wrapping `context.Canceled`
  or `DeadlineExceeded`, so an embedder's `http.Client` timeout ends the
  script instead of throwing an `Error`.
- **Status:** fixed. Such an error passes through uncatchable only when the
  runtime's own context has ended or it has been aborted.

### KI-20 `terminate()` doesn't stop a worker waiting in a host call
- **Where:** `stdlib/worker.go`. The worker's `Loop` context is its
  runtime's, not the terminate context.
- **Effect:** a program started with `execFileSync` runs to the end, and
  the worker posts again after it was terminated. Code after `close()` or
  `terminate()` runs until the next interrupt check.
- **Status:** fixed. A worker's loop context ends when it is terminated, so a
  program it runs is killed and nothing it posts after is delivered. A web
  worker's `close()` lets what is running finish, as the HTML standard has it.

### KI-21 `Loop.Close` doesn't end a `Run` that a worker holds
- **Effect:** the worker's exit notice is posted to the closed loop and
  dropped, so the hold is never released. `Run` waits until its own context
  ends.
- **Status:** fixed. `Run` and `RunUntil` return once the loop is closed.

### KI-22 BroadcastChannels of a closed runtime stay registered
- **Where:** `stdlib/messaging.go`. Only a worker's shutdown unregisters its
  channels.
- **Effect:** each channel keeps its runtime's heap reachable, and every
  later broadcast of that name queues on it without bound.
- **Status:** fixed. A channel stops being registered when its runtime's
  context ends.

### KI-23 Ports inside messages that are dropped are never closed
- **When messages are dropped:**
  - posting to a closed port
  - closing a port with messages queued
  - a worker ending with messages unread
- **Effect:** the ports inside those messages are left entangled with no
  owner, so a started peer holds its loop forever. Node closes them.
- **Status:** fixed. Every place a queue or a message is dropped closes the
  ports it carries.

### KI-24 A closed runtime's `waitAsync` waiters absorb notifies
- **Where:** `internal/vm/sharedmem.go`.
- **Effect:** asynchronous waiters stay in the list after their runtime
  closes. `Atomics.notify(i, 0, 1)` wakes a dead waiter instead of a live
  one, and each dead waiter keeps its runtime's heap reachable.
- **Status:** fixed. A runtime keeps its waiters, and `Close` takes them off
  their lists.

### KI-25 `Atomics.wait` timeouts above about 9.2e12 ms end at once
- **Where:** `internal/vm/sharedmem.go`. The conversion to a `time.Duration`
  overflows, so `wait(..., 1e300)` answers `"timed-out"` immediately.
- **Status:** fixed. A timeout past what a `time.Duration` holds is forever.

### KI-26 qjs's Ctrl-C can't interrupt a running callback
- **Where:** `cmd/qjs/main.go`. `Loop.Run` checks its context only between
  tasks.
- **Effect:** `setTimeout(() => { for (;;) {} })` can't be interrupted, and
  neither can `--timeout`.
- **Note:** Node can't interrupt such a callback on Ctrl-C either.
- **Status:** fixed. A loop's callbacks run under the context the loop runs
  under, so `--timeout` -- and qjs's Ctrl-C, which cancels the same context --
  stops one that never returns.

### KI-27 Operations whose cost grows quadratically
- **Strings:** concatenating a surrogate pair's halves flattens the whole
  string each time. *Fixed: the halves come off the ends of the ropes.*
- **Proxies:** creating a proxy walks the whole proxy chain. *Fixed with
  KI-04.*
- **`bind`:** the "bound bound ..." name is copied in full each time.
  *Fixed: the name is a rope, and messages show its first KiB.*
- **Intl** (go-intl):
  - `ListFormat` of many items
  - Thai and CJK word segmentation
  - `Segments.containing`
  - `Segmenter.segment()` also splits the whole string up front
  - *Fixed in go-intl 9b59e27, all but the last: a list is written from
    the front, and the breaks and boundaries are searched. Splitting up
    front costs one pass over the string per `segment()`, not more.*
- **Temporal:** a Chinese-calendar `until` over the whole date range steps
  one month at a time. Node hangs here too. *Fixed in go-intl v0.4.0: each
  month is balanced from the one before rather than from the first year,
  and the whole range in months takes a tenth of a second.*
- **Status:** fixed, but for `segment()` splitting up front, which is
  linear.

### KI-28 32-bit platforms truncate lengths and offsets
- **Panics on GOARCH=386:**
  - `[1,2,3][2**31]`
  - `a[2**31+5] = 1` and `a.length = 2**31`
  - `new ArrayBuffer(2**31)`
  - `Array.prototype.sort.call({length: 2**31})`
  - `String.raw({raw: {length: 2**31}})`
- **Wrong results:**
  - `fill` above 2^32 does nothing
  - `"a,b".split(",", 2**32-1)` gives `[]`
  - `lastIndex` above 2^32 wraps
  - `splice` on a length past 2^31 throws
  - a typed array offset or `set` offset of 2^32 becomes 0
- **Status:** fixed. The module builds for 386 and arm, and
  `TestLengthsPastAnInt32`, run with `GOARCH=386`, pins the cases. A string's
  longest there is V8's for 32 bits, 2^28 - 16. `sort` and `String.raw` of a
  length of 2^31 take long, but V8 runs out of memory on the first and grows
  without bound on the second.
- **Found later, fixed:** `splice` and `toSpliced` on an array-like longer
  than 2^31 cut what was left of it past `start` to an int before clamping
  the count to delete, so a count of 2^53 - 1 became -1: `toSpliced` threw
  "the result would be too long" for a result of two elements, `splice`
  created its species of the wrong length, and a count of 2^32 removed 2
  elements. Four test262 files failed on 386 for it. The count is clamped
  as a 64-bit integer, and `TestLengthsPastAnInt32` pins the three cases.

### KI-65 A realm lives as long as its runtime
- **Where:** `internal/vm/realm.go`, what the runtime keeps of a realm.
- **Effect:** a realm a host had dropped was not collected, with the JIT or
  without it: of twenty realms made with `NewRealm`, each running one script,
  twenty were alive after two collections, and a host that made a realm for
  each request grew until it closed the runtime. A heap dump's paths named
  what held them:
  - the runtime's list of every realm's leaf built-ins (`leafFns`), which
    held each realm from the moment it was made;
  - the last realm's Math functions (`powFn`, `atan2Fn`, `hypotFn`,
    `randomFn`), which also left the JIT no intrinsics in the realms before
    it;
  - the layouts the runtime kept of iterator results, regexp results and
    arguments objects, and its table of the primitives' methods, each
    holding the last realm to use it, or the first;
  - its megamorphic caches, of reads, additions and the in operator, up to
    an entry's worth of realms each;
  - a registration's cleanup, which the collector holds whatever else is
    alive, and which held the registry, its callback, the callback's realm,
    and so the target that had to die for it to run;
  - with the JIT, entries' pools and feedback, the megamorphic cache and
    what its contexts last ran with.

  Shapes went on counting against the shape tree too: a literal's root,
  counted as its site first ran, was never given back, and a realm made for
  each run of a program filled the tree in some tens of thousands of runs.
- **Status:** fixed. What caches what a realm's code found is the realm's, and
  goes with it; a cleanup holds its cell weakly, and a registry is kept by the
  realm of its callback; a realm's literals' roots no longer stay in the tree's
  count (KI-66); the JIT's cache lets go of a realm none of whose entries ran
  between two of its looks, a second of the program's time apart
  (`jitFlushRealms`), and it is compiled again if it runs again.
  `TestDroppedRealmsAreCollected`, `TestRealmsPerRequestAreCollected`,
  `TestJITDroppedRealmsLeaveTheCache` and `TestShapeBudgetRealms` pin it. What
  remains is by design, as V8 holds what its caches hold weakly and this
  engine's caches cannot:
  - Code of another realm that has read a dropped realm's objects holds their
    layouts, and so the realm, in its sites' caches until they are filled
    again, one realm for each entry at most.
  - With the JIT, a dropped realm stays until the runtime next looks, which it
    does as it runs: a host whose runtime has gone idle keeps the last realms
    it ran, and a host making realms at a thousand a second keeps a second's
    worth.

### KI-66 Running one program again and again fills the shape tree
- **Where:** `internal/vm/vm_shape.go` (`siteRoot`, `shape.child`) and
  `internal/vm/shapebudget.go`.
- **Effect:** each run of a compiled program prepares its code anew
  (`prepare`), so each object literal has a new root and new shapes grown from
  it. Those are garbage once the run's closures are, but the tree's count keeps
  them, against the realm's `Object.prototype`, which in a runtime's only realm
  is never collected and so never gives them back. A script of two literals,
  run in one realm, reached 40,004 shapes at 10,000 runs and the 65,536 of
  `maxShapes` by 20,000. From then on no object is given a shared layout: each
  has a layout of its own, which no cache can remember, whatever it runs. A host
  that runs one `Program` for each request in one realm gets there, and so does
  one that calls `Eval` for each, with new bytecode each time; a realm for each
  request does not, its `Object.prototype` giving its shapes back (KI-65).
- **Status:** the growth is fixed; what the fixes cost is not, and the
  regressions marked open below are to be fixed. A literal's root and the
  shapes grown from it hold one another, and are garbage together, so they are the tree's to count, not
  their prototype's: a sweep counts what lives anew (`sweepShapes`), and a
  root is out of the count once the code that made it stops running
  (`settleSites`): there is one for each literal of the code that lives, which is no growth
  the count is there to stop. So the two-literal script holds 32 shapes at
  2,000 runs, where it held 12,000, and at any number after. On top of that a
  `Program` makes no shape for a run after its first: a realm keeps a root for
  each of its literals, as the layout of its `Object.prototype` keeps the roots
  of other objects made on it, and each run's caches start from them
  (`rerun.go`), so that a run's objects have the layouts the last run's had
  and code compiled in one run holds for the next. The two-literal script's
  allocations fall from 17 to 7 a run. `TestShapeReruns`,
  `TestShapeRerunsAlternating`, `TestShapeFreshCodeRuns`,
  `TestShapeAfterReruns`, `TestProgramRerunsMakeNoShapes`,
  `TestProgramRerunsLetGo` and `TestJITProgramRerunsKeepLayouts` pin it. A
  literal that names its keys goes further, in any code: a realm keeps a root
  for those keys, and new code makes none of its shapes
  (`literalkeys.go`), each root held for as long as code or an object has
  it (`TestFreshCodeMakesNoLiteralShapes`, `TestLiteralKeysMadeUp`). So does `{}`,
  whose root is the realm's for no keys, of a fixed room of four, as V8's
  empty literals are made of the Object function's initial map: objects built
  alike from `{}` at any site of any code share their layouts
  (`TestEmptyLiteralsShareAcrossCode`, `TestLiteralLayoutsShareAcrossSites`,
  `TestFreshRunsOfTwoLiteralsStayBounded`, `TestEmptyLiteralRoomIsFixed`,
  `TestJITEmptyLiteralsShareAcrossSites`). The room a `{}` site's objects are
  made with is the site's, learned from its own objects and kept in its cache
  entry, as V8 keeps a literal's AllocationSite in its feedback vector, the
  map shared (`TestEmptySiteLearnsItsRoom`, `TestJITEmptySitePoolLearns`,
  `TestEmptySiteProgramRerun`). What remains:
  - Shapes are taken back by a sweep of the tree (`sweepShapes`), which counts
    what lives and needs a collection to have run since the last. Until one
    has, the tree grows on, its count bounded only by `maxShapes`, 4,194,304
    shapes, a guard against a runaway; no object is given a layout of its
    own for the tree's count short of it. New code's literals that name their
    keys, and `{}`, make none. The tree learns of a collection from a cleanup the collector
    runs (`runtime.AddCleanup`); it had asked a weak pointer, and Go's
    `weak.Pointer.Value` keeps what it gives alive through a cycle it is
    called in while the collector marks, so that a full tree, asking at
    every object it made, kept its mark alive through every cycle and was
    never swept again.
  - A sweep is a pause, and only a program whose tree passes 49,152 shapes
    (`firstSweep`) has one; the next is due at twice what the last found
    alive, so that a sweep's cost over the shapes made since is constant.
    On a Ryzen 5 3600 the first, which makes every transition weak, took 19
    to 27 ms for 49,152 shapes; while a program goes on making layouts and
    dropping them, a sweep of 5 to 18 ms followed every 20,000 to 25,000 new
    shapes (`TestShapesReclaimed`). On a Threadripper PRO 9985WX a tree of
    1,082,403 shapes alive took 324 ms at its first sweep and 150 to 173 ms
    at each after, some 0.15 us a shape (`TestShapeSweepPause`).
  - A realm's roots for literals' keys, and a `Program`'s, stay for as long
    as code or an object has them, and are never made anew while they live;
    what grew from them goes at a sweep once no object, cache or code holds
    it.
  - Objects that live, of literals of new code that say no list of keys -- a
    spread, an accessor, a computed key, `__proto__` -- hold their sites'
    roots and what grew from them. `{}` had too, until it took the realm's
    root: Octane's CodeLoad, which evaluates a library anew some thousands of
    times and keeps each copy's namespace object, a `{}` given 51 keys, had
    filled the tree with 1,128 copies of one chain, and every object made
    after it in the runtime had a layout of its own, which no cache
    remembers, so that Box2D and Typescript ran slower after it than alone.
    With the JIT, the objects a native construction's pool held then shared
    one such layout, each adding its keys to the others' table, until each
    was given its own (`jitPoolRoot`, `TestJITPoolObjectsTreeFull`).
  - Layouts that no longer live go: the tree's transitions are V8-like, weak
    once a sweep has walked them (`shapebudget.go`). A sweep, first at
    49,152 shapes and then at twice what lived at the last, makes every
    transition it walks weak, an entry of the tree's `weakEdges` by the
    shape it leaves and its edge, and counts what it finds; a transition
    followed again holds its shape again. V8's
    transitions are weak always, the collector clearing a transition to a
    map nothing else reaches (`src/objects/transitions.h:67-74`;
    `MarkCompactCollector::ClearPotentialSimpleMapTransition` and
    `ClearFullMapTransitions`, `src/heap/mark-compact.cc:3527`, `:3841`),
    and a map's transitions are bounded only by `kMaxNumberOfTransitions`
    (`transitions.h:150`), 1,536, as a layout's are here (`maxShapeFanout`),
    counting those to layouts something keeps that live, a sweep's weak ones
    among them. A layout past
    its root had been bounded at 64, and each sweep had begun its count
    again, so that which objects had layouts of their own was the sweeps'
    timing (`TestShapeFanoutCountsWhatLives`). A sweep drops, with no weak
    pointer, the transitions to layouts nothing keeps -- no cache, code or
    program, no second object -- and an object of a dropped layout moves to
    the layout the tree holds for its keys when something would keep it, as
    V8 migrates an object off a deprecated map: a layout only its objects
    hold costs no weak pointer, and its identity is its keys', not its
    pointer (`TestShapeDropMovesBeforeKeeping`, `TestShapeSweepTiming`, which
    runs programs with sweeps and without and compares their layouts and
    what each read met). Here transitions are strong
    until a sweep: a Go weak
    pointer costs some 0.3 us to make and 7 ns to follow, and
    `shape.next`, which native handlers and the JIT read directly, stays a
    pointer. Before, a sequence of programs, each with layouts of its own
    under roots that live long -- a prototype's, which its layout keeps
    with every transition out of it -- filled the tree for good: the Web
    Tooling Benchmark's acorn, Babel, babel-minify and babylon left it
    full for esprima, every object of which had a layout of its own
    (`TestShapesReclaimed`, `TestShapeSweepKeepsIdentity`,
    `TestShapeSiteRootAfterFull`, `TestJITShapeSweep`).
  - Open, a regression to be fixed: what a one-object layout costs. The
    micro-benchmarks `json_parse_new_layout` and `json_stringify_new_layout`
    give each object a key no other has, and so a shape in the tree, where a
    layout bounded at 64 transitions had given it a layout of its own. They
    had taken about twice as long (+72% and +114% with the JIT, +65% and +94%
    without, on a Ryzen 5 3600), most of it the weak pointer each such shape
    was given at a sweep and its marking. With the sweep's drops, against the
    same code with the bound at 64, collector on: `json_parse_new_layout`
    +11.5% in its second call and +6.7% in its first (instructions counted
    under qemu), `json_stringify_new_layout` +4.8% over both (sampled by
    instructions), where the weak pointers had made them +78% and +21%. What
    is left is the shape held strongly until a sweep, which every collection
    marks (most of parse's), and its entry in its parent's `more` map, made
    and looked up (most of stringify's). Two ways remain: a lower
    first sweep (the tree's floor of 49,152), at the cost of sweeps for
    programs of few layouts, or no entry in `more` for a layout one object
    took, made one only when a second does.
  - `forward_call0` with the JIT, level alone at eight places of the JIT's
    code, takes 4 to 12% longer in its first pass after
    `json_parse_new_layout` and `json_stringify_new_layout` in the same
    process, the collector off as well: the sweep's layouts above, kept
    (a live heap of 62 MB against 43).
  - An ordinary object's plain index keys are in a record of its own, not
    in its layout (`ordelems.go`), V8-like, as an array's elements are:
    kept as names, they had made a table of character codes or a map of
    numbers a layout for each key, 21,000 of the 49,400 shapes Web
    Tooling's bundle held after loading. `TestWebtoolingRuns` holds the
    tree to a quarter more shapes than layouts by prototype and named keys
    after each tool (`TestOrdinaryIndexRecord`).
  - Open, regressions to be fixed: what that record costs, against the keys in
    the layout (Ryzen 9 9950X3D2, two placements, earlier figures in
    brackets). Making it had been an allocation more: `prop_create`,
    +16 to 17% with the JIT and without [+20% and +14%]. A record of
    indices below 63 is its slot's word, a bit for each index, and their
    values packed (`ordelems_word.go`), and an object of a {} site that
    learned its objects' indices is made with room for them in its own
    allocation (`newShapedRecord`): `index_write`'s objects, given 16
    indices a third dense, make one allocation of 352 B, where a dense
    record with holes grew from 16 values to 40 to 76, 4 allocations and
    2,403 B, against main's 1 and 291; `prop_create`'s one of 384 B
    against 2 and 544, main's 1 and 352. What is left is the record's slot
    and the room of four names every {} site's objects start from. A
    store of an index the record lacks looks for it in the table only
    where the layout may have an index there (`mayHaveIndex`, a
    shared layout's keys read once): `index_write`'s stores take 943
    instructions without the JIT, main's 943, and `prop_create`'s
    objects 9,951 against main's 9,602.
    A parsed object of index keys is two allocations, the object and its
    record's values, rather than one: `json_parse_index_keys`, +50% with
    the JIT and without [103 to 109 ns to 136 to 172 on a Threadripper PRO
    9985WX] before the word, 16,434 B a document of 100 objects against
    22,834 before and main's 14,834.
    JSON.stringify writes each index's key for each object, where it wrote a
    layout's text made once: `json_stringify_index_keys`, +18 to 23% [49 to
    61 to 78 ns there]. Writing the record's keys in `writeLayout`'s own
    loop with the names does not take it back: that loop costs 134.7
    instructions a key and `writeWordRecord`'s 134, the tick, the output's
    limit, `needsApply` and `encode` taking most of both, and the record's
    value read there cost 36 more (+8.1% with the JIT). An object spread copies the record for each object,
    natively: `prop_clone`, +15 to 21% with the JIT, +32% without [6.9 to 7.3
    ns to 8.7 to 8.9 there], and `prop_delete`, level to +3% [34 to 40 ns
    against 33 there]. On a Ryzen 5 3600 at four placements, with the JIT
    and without: `prop_create` +13.9% and +20.3%, `prop_clone` +22.0% and
    +36.9%, `json_parse_index_keys` +60.5% and +61.9%,
    `json_stringify_index_keys` +24.4% and +24.0%, and `prop_delete` -2.7%
    and -2.1%.
  - `JSON.parse` asks about index keys only of an object that may have one.
    `parseObject`'s loop is the same as before the record. An object leaves
    it at a key the walk cannot take:
    - a key that begins with a digit goes to `parseObjectFrom`, which keeps
      index keys apart and takes their scratch at the first one;
    - any other key, one the object has twice for one, goes straight to
      `parseEntries` (`TestHotCodeIsPlain`).

    When every key was asked, the questions cost 3.5 to 8% more instructions
    on the rows of objects without index keys. Without the JIT they cost 13
    to 19% more time on `json_parse_unique`, `json_parse_varied` and
    `json_parse_duplicates`. Hardware counters on a Ryzen 9 9950X3D2 showed
    the branch predictor misled in the parser's own functions:
    - the decoder corrected predicted branches about seven times as often
      (72 million in a run against 11);
    - the cycles in which the decoder handed on nothing rose by half.

    The rows are back at the base's counts since, within 0.4% under qemu.
    `json_parse_duplicates` is too, with the JIT and without: -0.5% and
    -3.1% on average over eight placements (Ryzen 9 9950X3D2), and +1.6%
    and +0.3% over four on a Ryzen 5 3600, slower at no more than two.
  - Open, regressions to be fixed with those:
    - Objects whose keys begin with a digit but are not indices, dates for
      one, where the hint misses: 5.8% more instructions than without the
      record, since each such key is asked whether it is an index.
    - `json_parse_index_keys`: 25.9% more instructions, and 51% more time
      with the JIT and 48% without (eight placements, Ryzen 9 9950X3D2),
      60.5% and 61.9% (four placements, Ryzen 5 3600).
  - The place of the parser's and encoder's code. The changes above moved
    hot functions with their code the same:
    - the parser's by 64 to 352 bytes;
    - JSON.stringify's quoting by 96, the record having grown the
      encoder's layouts.

    The rows that ran them took the base's instructions to within 0.4%
    under qemu, but were slower:
    - On a Ryzen 5 3600, at four placements, without and with the JIT:
      `json_parse_dict` 20.5% and 20.3%, `json_stringify_unicode` 25.4%
      and 27.6%, and `json_stringify_escapes` 9.4% and 5.8%.
    - On a Ryzen 9 9950X3D2, at eight placements: `json_parse_records`
      +3.0% with the JIT on average (+4.9% at worst) and +2.0% without;
      `json_parse_unique` +2.3% with the JIT (+6.4% at worst), level
      without. Hardware counters show cycles within 2% of the base's and
      retired instructions within 1%. But 10 to 21% more of their ops came
      from the decoder rather than the op cache, for example 3,834 million
      against 3,165 for `json_parse_records` with the JIT at one placement.
      The counters were taken at four placements for `json_parse_records`,
      two with the JIT and two without, and at one for `json_parse_unique`.

    The layout lock holds both at `59758bb37`'s offsets since (PV, PS, PN,
    AN and JQ, docs/optimizing.md). On the Ryzen 5 3600, without and with
    the JIT: `json_parse_dict` -1.9% and +1.4%, `json_stringify_unicode`
    -0.7% and +1.1%, `json_stringify_escapes` -1.0% and -2.0%,
    `json_parse_records` +1.0% and +1.0%.
  - `json_stringify_proto_changes` with the JIT, +4 to 5% at two
    placements, is the place of the JIT's code: alone in its process it is
    level, and moving only the JIT's code (`V8BENCH_JITPAD`, ten offsets)
    moves both builds by 6 to 12%, the tip about 3% faster on average.


### KI-68 Code run once stays for what it left in a realm's tables
- **Where:** `internal/vm/vm.go` (`templateObject`), `vm_shape.go` (`chainCell`)
  and `sourcemap.go`.
- **Effect:** a host that runs new code for each request -- `Eval`, a `Program`
  of its own, a direct eval or `new Function` in a loop -- grew until it closed
  the runtime, in what a table kept of each request's code:
  - A realm's template objects were by the function, held strongly, so that
    code with a tagged template was never collected, nor its script and
    source: 3 KB a run for a line of code, 61 MB in 20,000 runs, and 22,000 of
    22,000 functions alive.
  - A runtime with a source map loader kept each script that named a map and
    wrote a stack, with the map: 500 B a run with a map that failed to load,
    and all of a parsed map with one that loaded.
  - An object's list of the prototypes whose chains go through it was cut down
    only when the object changed, which `Object.prototype` does not: 25 B for
    each class new code made and read through.
- **Status:** fixed. A site's template object is the same for as long as its
  code can run, as every closure holds its function, and goes with it: the
  realm's table is by the function's address and holds it weakly
  (`templateSites`), so that a site evaluated again pays a lookup and a weak
  read, 7 ns a site more, and no `weak.Make`. The source maps' table holds its
  scripts weakly, and both tables and the list are looked through as they
  double, so that what is dead is dropped for what is added. So 20,000 runs of
  each add nothing to the heap. `TestTemplatesLeaveWithTheirCode`,
  `TestTemplateObjectsLastAsLongAsTheirCode`, `TestTemplateObjectsByRealm`,
  `TestTemplateEntryOfACollectedFunction`, `TestProtoUsersOfGoneCode` and
  `TestSourceMapsLeaveWithTheirScripts` pin it. What remains:
  - A private name, as a symbol used as a key, has an atom for the runtime's
    life (KI-07): a class with `#p` evaluated for each request costs 117 B
    each, whatever made it.
  - Each `delete` of a global leaves a tombstone in the global object's table,
    29 B, which stays: a site of a global keeps its slot for good, and a name
    added again goes last, as the standard's order has it.
  - A module stays in its realm's module map for as long as the realm, as the
    standard has it, so `EvalModule` with a new name for each request grows, by
    3 KB for a line.
  - A debugger lists every script it has seen, for as long as the runtime.

### KI-77 A substring is counted without the string it holds
- **Where:** `internal/vm/memory.go`, `string`, and what cuts a string out of
  another: `String.Substring`, `JSON.parse`, whose strings with no escape are
  slices of the document, and eval, whose strings and names are slices of its
  source.
- **Effect:** the walk counts a string at its own length, and an ASCII string
  cut out of another shares its bytes and keeps all of them alive. Sixty 11 MB
  strings each cut down to two characters, under a 32 MB limit, leave 715 MB
  of live heap and no error. Node's sliced strings hold their parents too,
  but are counted with them and are not made below 13 characters.
- **Status:** fixed. A cut is an object of its own on the engine heap that
  holds its parent, the string whose bytes it reads, and a parent held so is
  counted as any live object is. It is made only of 64 bytes or more, at least
  a quarter of the parent's; a shorter one is copied (`AllocSliceString`,
  `internal/heap/string.go`). Under a memory limit one below half of its
  parent is copied too (`keptSlow`, `strcut.go`).
  - The bound: a cut keeps at most four times its size, twice under a limit.
    A cut of a cut names the first parent, so that a chain of halvings
    cannot creep past the rule.
  - `s = s.slice(1)` stays linear: it shares until it is below half, copies
    once and shares again, and copies at most twice the string in all.
  - KI-77's sixty strings cut to two characters now leave nothing live, so
    that there is no error to give; cuts past half of each share, are
    counted, and end in `ErrMemoryLimit`.
  - `JSON.parse` under a limit keeps to the same rule, and gives every string
    its own allocation: a string of a batch held the rest of the batch (4 KB
    of text and 32 Strings) at no count. So does a regexp's match: a String
    in the room of a match array held the array and its input.
  - Other ways a string came to hold more than it said: eval's and Function's
    constants, names, templates and regexps were slices of their source, and
    outlived the code (`ownCode`); `Function.prototype.toString`, a reviver's
    `context.source`; and text that came back from Go with no mark, a Symbol's
    description, a RegExp's source, `normalize` of ASCII (`ownText`). The
    walk's own lists held what it last saw (`TestMemoryWalkKeepsNothing`).
  - Native code cuts by the same rule without a limit (`emitRoutineSubstring`,
    `internal/vm/internal/stringgen`). Under one its substring, slice and
    substr call the built-in, which keeps to the limit's, and native regexps
    are refused.
  - Tests: `TestStringCutsUnderALimit`, of every built-in that returns a cut,
    `TestStringCutChains`, `TestStringCutBound`, `TestStringCutLoopStaysLinear`,
    `TestStringCutsOfKI77`, `TestStringCutsOfAProgramRunAgain`,
    `TestHeapSliceRetentionRatio`, `TestJITCutsUnderALimit`.
  - What remains: live code is not counted, so that a function made by eval or
    Function holds its source at no count, as it did (KI-62's rule for what is
    the program's). A host function that cuts a Go string it was given and
    returns the piece holds the whole, as anything a host holds does.

### KI-84 The memory limit does not see a match's stacks over an ASCII subject
- **Where:** `internal/regexp/footprint.go`, `matcher.footprint`, which
  KI-62 added. It counts the matcher's captures, trail, stack and counters,
  but not those of the matcher over an ASCII subject's bytes
  (`matcher.bytes`, `exec_ascii.go`), which matches every ASCII string, nor
  what a native matcher holds.
- **Effect:** a RegExp keeps its matcher's stacks as large as its longest
  match left them, and over an ASCII subject none of it is counted. Under a
  32 MB limit, 500 kept regular expressions, each matched once against 4,000
  `a`s, took the process to 287 MB with the interpreter, and to 317 MB and
  the end of the script with the JIT, with no `ErrMemoryLimit`. Over the same
  subject with one character past ASCII the script stopped with
  `ErrMemoryLimit` at 75 MB. One match's growth goes unseen too: KI-81's
  pattern passes a 64 MB limit by gigabytes over `"a"`, and is stopped by it
  over `"aĀ"`.
- **Repro:** with `--memory-limit 32m`,
  `var keep = [], subject = "a".repeat(4000); for (var i = 0; i < 500; i++) { var r = /(a|b)*c/; r.test(subject); keep.push(r); }`.
- **Expected:** `ErrMemoryLimit`, as over a subject that is not ASCII.
- **Status:** fixed. `matcher.footprint` now counts the stacks of the
  matcher over bytes it holds and the backtracking stack of the native code
  each ran (`nativeRun.footprint`). The repro stops with `ErrMemoryLimit`,
  at a 74 MB peak with the interpreter and 61 MB with the JIT, and one
  match of `/(a|b)*c/` over 20 million ASCII characters under a 64 MB limit,
  which had ended the process in Go's `fatal error: out of memory`, stops
  with it too (`TestMemoryLimitCountsRegExpStacks`,
  `TestFootprintCountsTheMatcherOverBytes`,
  `TestFootprintCountsTheNativeStacks`).

### KI-95 An event loop keeps a timer for every wait
- **Where:** `stdlib/loop.go`, `Loop.Run` and `Loop.RunUntil`, which make a
  timer for the next one due each time they wait and `defer timer.Stop()`
  inside their loop: the deferred call, and the timer it holds, stay until
  `Run` returns, and the timer is not stopped when another case of the
  `select` wins.
- **Effect:** a loop with a timer pending grows by about 600 bytes each time
  it wakes for anything else: work a host posts, a promise settled on
  another goroutine, a message. 700,000 wake-ups held 401 MB, all let go
  when `Run` returned. A server's loop that runs for days leaks without
  bound.
- **Repro:** `setTimeout(() => {}, 3600e3)`, then `Run` on one goroutine and,
  on another, `Post` a function and wait for it to run, 700,000 times; the
  live heap after a collection grows in proportion.
- **Expected:** a heap that stays flat: each wait's timer stopped when its
  `select` returns.
- **Status:** fixed. Both loops wait in one function of their own
  (`Loop.wait`), whose deferred `Stop` runs when it returns, whichever case
  won (`TestLoopWaitsKeepNoTimers`).

### KI-98 A typed array's iterable source is not counted, and is cut at 2^22 values
- **Where:** `internal/vm/builtins_typedarray.go`: the TypedArray
  constructors and `%TypedArray%.from` collect what an iterable gives into a
  Go slice before the view is made, as IterableToList says, which the memory
  limit's walk does not see and nothing charged; the constructor refused a
  source past 2^22 values (`maxTypedArrayCollectedLength`), `from` none.
- **Effect:** under a 32 MB limit, `Uint8Array.from` of an iterator of 30
  million steps took the process to 1.6 GB and finished; one that never
  ends takes the process down whatever the limit. And `new
  Float64Array(new Array(5e6).fill(1))` threw `RangeError: the typed array
  length is too large`, where `Float64Array.from` of the same array, and
  Node, make 5,000,000 elements.
- **Repro:** `qjs --memory-limit 32m` of `let n = 0;
  Uint8Array.from({[Symbol.iterator]: () => ({next: () => (++n > 3e7 ?
  {done: true} : {value: 0, done: false})})})`.
- **Expected:** `ErrMemoryLimit` under a limit; Node's 5,000,000 elements.
- **Status:** fixed. Both collect into one collector (`typedSource`),
  charged to the limit as it grows, as a builder of the script's output is,
  and bounded as a buffer is, at 2 GiB of values (2^27 on a 64-bit
  platform; on a 32-bit one an eighth of that, 256 MiB), past which it is
  a RangeError. It holds them in chunks, 32 values on the stack and then
  heap chunks that double up to 2^16: one slice grown by
  copying needed, near the bound, a block larger than any the heap had
  freed, which a 32-bit process on Windows, 2 GB of address space, did not
  always find -- the end of the process where the RangeError was due. A
  runtime without a limit meets the RangeError after 2 to 3 GiB where it
  had after 64 MB. Tests: `TestTypedArrayIterableSources`,
  `TestTypedArrayFromEndlessIterable`, `TestTypedArraySourceAcrossChunks`.

### KI-107 A function's own caches keep requests that have finished for a while
- **Where:** a site's own cache entries (`propCache`, `propPoly` in
  `internal/vm`), and code compiled for the layouts they name.
- **Effect:** an entry holds a layout and its prototypes, whose methods hold
  what they captured. Where a host's requests each make a class and pass an
  object of it to a shared function, each site of the function keeps the
  four layouts it met before it gave up, for as long as the function runs: 4
  finished requests without the JIT and up to 6 with it, the same however
  many functions every request calls. A function that no longer runs lets go
  of them once the collector has ended two cycles with a turn's end after
  each. With the JIT its code goes first, a second or two after its last
  run, and its caches at the second look after that run, looks coming as
  turns end, past a cycle of the collector's, a minute or more apart
  (`idleAge`): one to two minutes after the run, where turns go on ending
  and the collector runs, at once where the runtime's memory limit would
  stop its script, and at each cycle where more than a quarter of that
  limit is used, or half of the process's. No count bounds
  how many are held till then: each function holds the four or five it
  served last. V8's feedback holds its layouts weakly and so keeps none. What
  stays longer:
  - in a runtime that sits still, or whose turn does not end, all that the
    functions which ran last hold, for as long as it does, however often
    the collector runs: nothing looks but as a turn ends. A server idle for
    an hour keeps them the hour, with the JIT those of its last minute or
    two of requests, and lets go as above once turns end again, from its next
    request on;
  - at the runtime's memory limit, what the functions that have code or run
    hold, which only their own next requests replace. It is counted, so that
    a script that fits without it is stopped with `ErrMemoryLimit`: one that
    holds 24 MB of a limit of 32, whose four functions are each given one
    object of a new class a turn that holds 512 KB, is stopped after three
    turns (v0.49.3 too);
  - what typed register code's sites hold (`regTyped`);
  - in a host that only calls functions (`Value.Call`) and never runs a
    script or drains the jobs, all of it and what its last call left in the
    call caches, until a turn ends.
- **Repro:** a function that calls `o.m(o.a)` three times, given objects of a
  class made for each call whose `m` captures an object, and a `WeakRef` to
  each: `TestRequestsLetGo` and `TestJITRequestsLetGo` pin how many stay
  while it runs, `TestIdleFunctionsLetGo` and `TestJITIdleFunctionsLetGo`
  that none does after.
- **Expected:** none past a collection.
- **Status:** open, bounded by the sites of the functions that run. The
  caches shared by sites, which had kept the last thousand requests, let go
  of theirs (`internal/vm/realm_caches.go`).

## P2: wrong results

### KI-29 Generator and async frames skip part of a call's setup
- **Where:** `internal/vm/generator.go`. The resumed frame lacks `evalVars`,
  `thisRef` and `newTarget`.
- **Effect:**
  - A direct `eval("var x")` in a sloppy generator or async function leaks
    `x` onto the global object.
  - In a derived constructor, an async arrow sees `this` before `super()`,
    fails its own `super()`, and reads `new.target` as `undefined`.
- **Status:** fixed. A generator is set up as `run` sets up a frame, and each
  resumption restores it.

### KI-30 A generator resumed from another realm runs in that realm
- **Where:** `internal/vm/generator.go`. `resumeFull` never switches
  `r.Realm`.
- **Effect:** the generator's own realm's top-level `let` bindings become
  unreachable.
- **Status:** fixed. A resumption runs in the generator's closure's realm.

### KI-31 A non-writable array `length` can be bypassed
- **Where:** `internal/vm/vm_property.go` (`createOwnProp`).
- **Repro:** with `length` made non-writable, `a[5000] = 4` still extends
  the array.
- **Status:** fixed with KI-32.

### KI-32 `Object.preventExtensions` leaves dense arrays growable
- **Effect:**
  - Holes can be filled.
  - `length` can be raised and written past.
  - `arguments` can gain keys.
- **Status:** fixed. `createOwnProp` adds an element only to an extensible
  object, and to an array only below a read-only length.

### KI-33 Proxy invariants are checked against raw properties
- **Where:** `internal/vm/builtins_proxy.go`. The `has` and `ownKeys`
  checks read the target's property table.
- **Effect:** they miss an array's `length`, String indices, a lazy
  `prototype`, dense elements, and a target that is itself a proxy.
- **Status:** fixed. Both ask the target through its `[[GetOwnProperty]]`,
  `[[OwnPropertyKeys]]` and `[[IsExtensible]]`, in the standard's order.

### KI-34 Proxy trap errors are swallowed
- **Where:** `hasProp` on a proxy's target, and the `with`-scope lookups
  (`internal/vm/with.go`).
- **Repro:** `"x" in new Proxy(new Proxy({}, {has() { throw 1 }}), {})`
  answers `false`.
- **Status:** fixed. The proxy half was fixed with KI-04; the `with`-scope
  lookups already passed errors on. What swallowed them was the global
  object's: a read, `typeof` and a strict assignment of a global name now ask a
  proxy on its chain `has` first, as V8 does, and throw what it throws. V8
  asks nothing before a strict assignment, which `WithNodeQuirks` follows.

### KI-35 Own keys list array indices out of order
- **Where:** `internal/vm/vm_object.go`. An index that became an accessor is
  listed after the dense elements.
- **Effect:** `Reflect.ownKeys`, `for-in`, `Object.assign` and structured
  clone read in the wrong order.
- **Status:** fixed. The table's indices are merged among the dense ones.

### KI-36 `for-of`'s array fast path diverges
- **Where:** `internal/vm/iterate.go`.
- **Effect:**
  - Iteration stops at the end of the dense elements, so freezing the array
    or growing it sparsely ends it early.
  - A replaced `%ArrayIteratorPrototype%.next` is ignored.
- **Status:** fixed. The walk goes to the array's length, reading what is
  not in dense storage with a Get, and every array fast path -- for-of,
  spread, destructuring -- steps aside once `next` is replaced.

### KI-37 Views don't see another runtime's growth of a shared buffer
- **Where:** `typedArrayData.count()` and `DataView` storage, and the
  constructors, read the buffer's cached length.
- **Status:** fixed. Both kinds of view, and both constructors, bring the
  length up to date before they measure it.

### KI-38 A `grow` that loses a race to a larger one succeeds *(plausible)*
- **Where:** `internal/vm/builtins_atomics.go`. The length check is made
  outside the memory's lock.
- **Status:** fixed. `grow` checks again under the lock and refuses a shrink.

### KI-39 Regular expression semantics
- **Counted quantifiers:** they never apply the empty-iteration check:
  `/(a|){0,2}b/.exec("ab")` gives `""` for the group, where the answer is
  `"a"`.
- **`/u` matching:** sticky and global matches can start in the middle of a
  surrogate pair.
- **Status:** fixed. A counted quantifier's iterations past its minimum are
  guarded as `*`'s are, and a `/u` or `/v` lastIndex between the halves of a
  pair reads from the first. 408 exec results agree with Node.

### KI-40 `Map` and `Set` keep `-0` as a key
- **Where:** `internal/vm/builtins_map.go`. `set` doesn't normalise the key.
- **Status:** fixed. A key, and a Set's member, of -0 is kept as +0.

### KI-41 `Set.prototype.intersection` works on a snapshot
- **Effect:** changes made by the argument's `has` or `keys` during the call
  are not seen.
- **Status:** fixed. It walks the receiver live, as `forEach` does, and steps
  the argument's keys one at a time.

### KI-42 Number formatting and parsing
- `(-0).toExponential()` gives `"-0e+0"`.
- `parseInt("0x")` gives `0`, not `NaN`.
- `Number("0x…")` and binary or octal strings are rounded twice, as is
  `parseInt` of a long decimal.
- **Status:** fixed. Radix 10 and powers of two are rounded once, correctly,
  and other radices take V8's approximation; 22415 seeded answers agree with
  Node.

### KI-43 `Math` inaccuracies
- `Math.log` of a subnormal is wrong.
- `Math.cosh(710)` and `Math.sinh(710)` give `Infinity`.
- `10**308 !== 1e308`.
- `Math.sumPrecise` loses `5e-324` beside `±1e308`.
- **Status:** fixed. Math's functions are a port of V8 14.6's fdlibm
  (`internal/fdlibm`), and agree with Node to the last bit on 66,000 seeded
  arguments; Go's differed on up to 900 of 3000 per function. `pow` and `**`
  are Arm's, ported from Arm's Optimized Routines under its MIT license:
  glibc ships the same code, which V8 calls on Linux. Node on Windows calls the C
  library's and rounds a few arguments in a thousand near a midpoint the
  other way. `sumPrecise` keeps all 2098 bits a double can span.

### KI-44 Code units counted as bytes or runes
- **`setFromHex`:** its odd-length check counts UTF-8 bytes.
- **`padStart` and `padEnd`:** they count the filler in runes, so a lone
  surrogate filler makes the result short.
- **Status:** fixed. Both count code units, and padding and `repeat` join
  the halves of a pair where copies meet; the hex errors take V8's message.

### KI-45 `Iterator.prototype.take` and `drop` reject counts above 2^53 - 1
- **Status:** resolved as a Node quirk. The standard (and test262) refuses a
  finite count past 2^53 - 1, as the engine did; V8 takes it. `WithNodeQuirks`
  now takes it too. Both modes give V8's message for NaN and negatives.

### KI-46 `toLocaleLowerCase` for tr, az and lt loses the final-sigma rule
- **Status:** fixed. Their loops ask `finalSigma` with the whole string.

### KI-47 Structured clone gaps
- The stdlib's own objects, `Blob` and `URL`, clone silently as `{}`.
- A port whose prototype was changed to `Object.prototype` or null is never
  shown to the host codec.
- An out-of-bounds view is cloned, not refused.
- Enumerability is checked again for each key.
- Two refusal messages differ from V8's: a proxy of a function, and
  `Object(Symbol())`.
- **Status:** fixed. The standard library brands each object it makes with
  how it clones, as Node's do -- unsupported, opaque, a Blob, or needing
  transfer -- in the object's internal slot, which a changed prototype does
  not hide. Out-of-bounds views are refused, enumerability is settled once,
  and the messages are V8's. `CustomEvent`, which the library lacks, is the
  one class Node has that this does not cover.

### KI-48 Messaging semantics
- A listener that throws stops the rest of the dispatch.
- `onmessage` runs after every listener, whenever it was set.
- `BroadcastChannel.postMessage` serializes once per receiver.
- A port in transit when its peer closes never hears `close`.
- `postMessage` on a closed port skips serialization, so it neither throws
  nor detaches.
- `deliver` calls a `dispatchEvent` the script can replace.
- A primitive in a transfer list, and bad `ports` for `MessageEvent`, are
  reported unlike Node.
- **Status:** fixed, as Node has each. A listener's exception is reported
  after the dispatch, as the standard library's `queueMicrotask`'s now are
  (they were dropped); the engine's own `queueMicrotask` hands what its
  callback throws to `OnUncaughtException`, or drops it without one.
  A port in transit already heard its peer close, since KI-23. Node starts
  a port on `addEventListener("message")`, where the HTML standard does
  not; this engine keeps the standard's.

### KI-49 Workers diverge from Node
- `process.on('unhandledRejection')` is overridden.
- A web worker ends on its first uncaught error; the HTML spec reports the
  error and keeps the worker running.
- `close()` cuts the running task short.
- A syntax error is reported as an `Error`.
- `process.exitCode` is ignored.
- **Status:** fixed. `Process.Unhandled` is called only when the script does
  not listen for `unhandledRejection`, in a worker and in qjs; `ExitCode`
  reads `process.exitCode`, which both end with; a compile error is a
  `SyntaxError`; a web worker reports an exception and runs on; and
  `close()` lets the running task finish, since KI-20.

### KI-50 qjs `file:` and `data:` URLs
- `file://LOCALHOST/`, `file://127.0.0.1/`, `file:///C:` and `file:C:/x`
  resolve wrongly, and an encoded `/` is accepted.
- A `data:` URL's `;BASE64` in upper case, unpadded base64 and a stray `%`
  are refused.
- *Plausible:* qjs's own error output doesn't take the lock the workers'
  writes take.
- **Status:** fixed. File URLs are read as node's `fileURLToPath` reads them
  on the platform, data URLs as the Fetch standard reads them, and qjs's own
  output takes a lock the workers' writes take too.

### KI-51 The `Intl` getter can build a second `Intl`
- **Effect:** calling the lazy getter again rebuilds `Intl`, which breaks
  formatters made from the first.
- **Status:** fixed with KI-13. `Intl` is built once.

### KI-52 Temporal constructors take the wrong realm's prototype
- **When:** `new.target.prototype` is not an object.
- **Status:** fixed. Temporal's prototypes are named intrinsics, as Intl's
  are, so another realm's counterpart is found.

### KI-53 BigInts above about 1.8e308 are formatted as `∞`
- **Where:** go-intl has no exact decimal for a BigInt.
- **Status:** fixed. go-intl 781eb48's `ParseExactDecimal` reads one without
  rounding it to a double's range, which `NumberFormat` and
  `BigInt.prototype.toLocaleString` use; a numeric string that large is
  still `∞`, as ECMA-402 has it.

### KI-54 `unwrapFormatter` reads the legacy symbol unconditionally
- **Effect:** there is no `OrdinaryHasInstance` check first, and it also
  unwraps where the spec does not.
- **Status:** fixed. Only the format getters and `resolvedOptions` unwrap,
  after `OrdinaryHasInstance`, and a built-in constructor's name is right in
  V8's receiver messages.

### KI-55 Out-of-range Temporal plain values are formatted
- **Expected:** a `RangeError`.
- **Status:** resolved as a Node quirk. The standard, as test262's
  `temporal-objects-no-time-clip` tests have it, formats them, as the engine
  did; V8 refuses a plain date whose midnight, or a plain date-time, is past
  the instants a Date can hold. `WithNodeQuirks` now refuses them too.

### KI-64 Native code of one realm ran in another
- **Where:** `internal/vm/jit.go`. The JIT's cache was keyed by the
  bytecode function alone.
- **Effect:** a compiled program run in two realms `WithJIT` ran the code of
  the realm that made it hot first. Objects, arrays, functions, arrows,
  regular expressions and inlined callees' objects came with that realm's
  prototypes: `Object.getPrototypeOf({}) === Object.prototype` was false.
- **Status:** fixed. Code is keyed by function and realm, as V8 keeps
  optimized code by native context, and a realm compiles its own.
  - Test: `TestJITRealmsHaveTheirOwnCode`, `TestJITCallsAcrossRealms`.

### KI-69 A function called through `.call` got itself as its `this`
- **Where:** `internal/jit/mir/amd64.go` and `arm64.go`, the native call's
  `setup`. A callee that reads its arguments past its parameters
  (`ssa.CallSite`'s `FrameArgs`) is not given its operands straight, and the
  receiver was read from the slot under the call's callee, where a method
  call has it. Through `Function.prototype.call` that slot holds the function;
  the receiver is the first argument.
- **Effect:** with the JIT, `G.call(recv, ...args)` of a `G` that reads
  `this` and `arguments` ran with `this` being `G`, with no error of its own.
  Once the loop below ran natively it gave `function0`, not `number0`:

  ```js
  function strict() { 'use strict'; return typeof this + arguments.length }
  function run(n) { let s; for (let i = 0; i < n; i++) s = strict.call(i); return s }
  ```

  A `this instanceof G` in `G` was false, and a sum over `this.k` went from
  73350 to 73255. A `G` that does not read `this` had none, so a stack frame
  said `named`, not `Shape.named`. A `G` that uses `arguments` was called so
  only if it had native code when the call site was decided, which happened
  once, so a program could meet the bug in one run and not the next.
- **Status:** fixed. The receiver is read from the slot the call already
  worked out, the first argument for a call through `.call`.
  - Test: `TestJITCallThroughCallFrameArguments`, and
    `TestJITApplyFrameArguments` for `.apply`, which takes another path and
    never had the bug.

### KI-70 A nested loop stopped at a continue before a later test
- **Where:** the closure-tree tier, `internal/vm/ztree_flow.go`,
  `flow.loopShape`. A loop whose body was tests ran as one Go loop, each test
  going on or leaving the loop. A test that went back to the loop's head by
  itself, where it went on to a later test by another way, was taken for a
  way out. `if (a) continue; if (b) break;` is that shape in a `while`, a
  `for...in` and a `for...of`, where `continue` goes to the head; a `for`
  loop's goes to its update.
- **Effect:** in the tree tier, with no error of its own, a loop nested in
  another stopped at its first `continue`, and the code after it ran as if it
  had finished: the outer loop had one thing to go on to from it, and asked
  for no result. A loop alone in its function went on from `runTree`, and
  where the whole function was one structure, whose blocks were dropped, it
  gave back `undefined` or a number left on the stack, or panicked with an
  internal error. This gave `e,e`, where Node gives `2,3,e,2,3,e`:

  ```js
  function f(o) {
    const log = []
    for (let i = 0; i < 2; i++) {
      for (const y of o) { if (y === 1) continue; if (y === 9) break; log.push(y) }
      log.push('e')
    }
    return log.join()
  }
  f([1, 2, 3])
  ```

  Native code was right, so a program's answer could change as it warmed.
- **Status:** fixed (`loopShape` left such a body to the blocks), and the
  tree tier that had it was removed in 388324de, with its test. The
  register interpreter and the register JIT follow a loop's jumps as
  compiled and read no shape into its body. Found by `TestStrAppendRandom`.

### KI-71 A Go call in native code was given what had taken a box's register
- **Where:** `internal/jit/mir/core.go`, `allocate`. A box's word need not be
  kept: about fifteen places in each backend make it again of what it boxes
  (`remat`). What keeps that operand alive to them is a frame state naming the
  box, and a captured local's value is in no state, its slot being its cell.
- **Effect:** with the JIT, a number just stored in a captured binding reached
  a call of Go as whatever had taken the operand's register: `'' + s` gave
  `"0"` and `"1"`, a loop counter's low bit, for `NaN`, with no error of its
  own. A meter sends that call to an exit, which reads the cell, so
  `jitDifferential`, whose runtimes have one, could not see it.
- **Status:** fixed. A use of a box is a use of its operand, in `allocate` and
  in the check of its intervals. Found by `TestJITStrAppendRandom`.
  - Test: `TestJITBoxOperandAtGoCall`.

### KI-72 A template's part that was an addition stayed a number
- **Where:** `internal/jit/compile/lower.go`, `stringConcats`. A template's
  part is converted to a string (a concat of one), which is dropped for what
  is one already. Every `ir.StringAdd` was taken for that, but an addition
  that has met a string once becomes one by that alone (`Hints`'
  `StringAdds`, applied by `regHints` in `lowerreg.go`), and may be given two
  numbers afterwards.
- **Effect:** with the JIT, a template's value was the number itself:
  `` function f(a, b) { return `${a + b}` } `` called with strings until it
  was compiled, and then `f(1, 2)` gave the number 3, whose `typeof` was
  `number` and whose `.length` was `undefined`.
- **Status:** fixed. A conversion is dropped only for what cannot be anything
  but a string, an addition with such a string on a side; what is only taken
  for one still decides who makes an addition, where being wrong costs nothing.
  Found by `TestJITStrAppendRandomMarking`.
  - Test: `TestJITTemplateOfAnAddition`.

### KI-73 A native caller Go resumed read another local's object
- **Where:** what finishes the native calls under one whose callee left
  native code, a generator's resumption among them: now `jitRegUnwind`
  (`internal/vm/jit_call.go`). A value native code took from a frame
  slot read its pointer word through the slot's address for as long as it
  lived, whatever the local had been assigned since, because native code
  writes its frame only at an exit. A native caller whose callee left native
  code had the records of its call applied to its frame, for what reads the
  frame while Go finishes the call, and then went on natively after the call.
- **Effect:** with the JIT, plain JavaScript computed with the wrong object,
  with no error of its own, two native calls deep. This gave 22 for 12 once
  the call in `swap` left native code; the first run of the loop below gave
  240010 for 240000:

  ```js
  var obj = {a: 1}, A = {v: 1}, B = {v: 2}
  function inner(x, k) { const o = x === k ? 1 : obj; o.a = 1; return 0 }
  function swap(a, b, i, k) { var t = a; a = b; b = t; inner(i, k); return t.v * 10 + a.v }
  function run(n, k) { let s = 0; for (let i = 0; i < n; i++) s += swap(A, B, i, k); return s }
  ```

  Both functions must stay calls, not be inlined. Under `WithJITBackground`,
  which `qjs --jit` uses, more calls stay calls: Octane's Box2D stopped with
  `TypeError: cannot read property of undefined`, `t=e;e=f;f=r` in
  `CollidePolygons` taking a transform for a polygon. The run's own level was
  not affected: its records are applied only if it does not go on. Found in
  v0.34.2.
- **Status:** fixed. Go writes a native caller's state into its window
  (`jit.ExpandCall`, `jitRegApplyRecords`) only for a level it finishes
  itself; a level that goes on in its native code after the call has no
  record written over its window (`jitRegUnwind`).
  - Test: `TestJITLevelResumesWithItsSlots`,
    `TestJITLevelKeepsWhatItsCalleeAssigned`.

### KI-74 A compile in the background taken for a refusal
- **Where:** the JIT's decision of a native call's target and its entry of
  hot code, now `internal/vm/jit_call.go` (`jitRegCallSeen`,
  `jitRegTarget`) and `jit_tier.go` (`jitRegEnter`). Each asked a
  compile for code, which on the spot it had on return. In the background the
  same call returned nothing yet, which both took for no. A call whose target
  was an arrow reading `this`, which no empty link may take, was left to Go
  for good, and so was any such call while the runtime had `jitJobsMax`
  compiles in the background. A function compiled once hot had its closure
  refused, and no call entered the code it got.
- **Effect:** under `WithJITBackground`, which `qjs --jit` uses, right answers
  taking longer, by how the compiles fell. AWFY's Richards made 39 million
  calls of Go, at five times its time, in some runs and not others; Towers'
  recursion never entered its native code, a first run of 700 ms for 100.
  AWFY as a whole took 8.4 s for 5.0 s in the foreground.
- **Status:** fixed. A native call's target is chosen by its register code,
  not by whether it has native code yet, and the call goes through the
  target's link (`jitLink`), which is set when its code is installed, in the
  background or on the spot (`regLinkUpdate`); a function's calls enter its
  code once it is installed, and a closure is refused only for a refusal.
  - Test: `TestJITBackgroundCallWaitsForItsTarget`,
    `TestJITBackgroundHotCodeIsEntered`.

### KI-75 JSON.parse left a surrogate pair split between an escape and text
- **Where:** `internal/vm/builtins_json.go`, `parseEscaped`. A string with an
  escape is built up from its pieces, and text and escapes went in as they
  came. Two escapes that make a pair were joined; an escape and text that
  make one, a high surrogate escaped before a low one written as it is or the
  other way round, were not. A document can only have such text if a script
  put a lone surrogate into it, by concatenation, say.
- **Effect:** a string with the right code units and two spellings of its
  character, three bytes each where WTF-8 has one way to write it, which
  compared unequal to the same string made any other way. As a key it was a
  property no read of the pair found. Node joins them.
- **Status:** fixed. An escape of a low surrogate and text that begins with
  one go in by `wtf8.AppendJoin`, as a builder's pieces do.
  - Test: `TestJSONParseJoinsSurrogatePairs`, `TestJSONDifferential`.

### KI-79 A body's var shared the binding of the parameter it shadows
- **Where:** `internal/compiler/func.go`, `compileFunctionBody`. A function
  whose parameters have expressions gives its body a variable environment
  of its own (FunctionDeclarationInstantiation, step 28): a var of a
  parameter's name is a binding of the body's, which starts with the
  parameter's value. The walk had such a var reuse the parameter's slot.
- **Effect:** where the parameter list has a closure or a direct eval, which
  can see the parameter after the prologue, the two were one binding.
- **Repro:** `function f(x, y = () => x) { var x = 2; return y() }` gave 2,
  Node 1; `var f = function n(g = () => n) { var n = 2; return g() }` threw
  a ReferenceError, the var hiding the function's own name from the list's
  closure.
- **Status:** fixed. Where the list has a closure or a direct eval, a var
  of the body that shadows one of its bindings has a slot of its own
  (`bodyVar`), copied from the parameter at the end of the prologue
  (regcomp's `Record`'s `ParamCopies`); a var of the function's own name
  starts undefined (`b9ece15f`). A var that a direct eval in the body
  declares had been the parameter's binding too,
  `function f(x, g = () => x) { eval("var x = 6"); return g() }` giving 6,
  Node 1: such a body now has a scope of its own for what the eval
  declares (`bodyEvalScope`), pushed at the end of the prologue
  (`with_push`'s mark), past the parameters' -- the body's references to
  the list's bindings look there first, as for a name the function does not
  bind, and the list's closures, made before it, never do. test262 caught
  neither: its cases of the separate environment (`scope-paramsbody-var-open`,
  `-close`, the `scope-param-*` cases with an eval in a default) never
  redeclare a parameter.
  - Test: `TestBodyVarsShadowParameters`, `TestEvalVarsBesideParameters`,
    `TestDebuggerBodyEvalScope`.

### KI-80 `o.k += v` wrote its sum over another of the object's properties
- **Where:** the JIT's learning at a deoptimization, `internal/vm/jit_ssa.go`
  (`jitDeoptSeenOp`). `o.k += v` and `o.k++` are register code's `add_prop`,
  whose read and store share one site, the store's. Where native code left
  at it for an object of a shape it was not compiled for, the instruction
  was taken for a read, and the site was filled with what a read of `k` on
  `o` would remember. The interpreter's store then took that entry for its
  own, of the object's shape and with no transition, and wrote the sum at
  the entry's index in the object's own table (`storeCached`).
- **Effect:** with the JIT, and with no error of its own, the sum went over
  another property, and `k` was never added:
  - `k` on no object of the chain, since 6521aac5 (v0.43.0), which let
    an entry for a key found nowhere take a site that held another
    shape's: the sum, NaN, went into the object's first property. Octane's
    Box2D, whose broadphase counts its proxies with `++this.m_proxyCount`
    and never sets it in its constructor, wrote NaN over `m_tree` at a
    world's first proxy. After 18 runs it stopped with `TypeError:
    undefined is not a function` at `this.m_tree.CreateProxy`.
  - `k` on a prototype, at v0.42.0 and before: the sum went into the
    object's property at the index `k` has in the prototype's table.
  - `k` the object's own and read-only, at v0.42.0 and before: the sum
    was written over it.
- **Status:** fixed in 5ff0212e. `add_prop`'s site takes from its read
  only an entry that is the store's too, of a plain writable property the
  object has itself. Any other the store fills itself as it writes.
  Found by Octane's Box2D at 30 runs.
  - Test: `TestJITAddPropAbsent`.

### KI-85 A subclass's promise from `then` settles a turn late
- **Where:** `internal/vm/promise.go`, `promiseThenSpecies`. The derived
  promise is made by one `then` and settled through a second, where
  PerformPromiseThen takes the species' promise as the result capability
  and settles it in the one reaction job.
- **Effect:** a promise of a subclass of `Promise` that `then` made settles a
  microtask after an intrinsic one made at the same time, and a chain of
  them drifts further: a subclass's `finally` is two turns late. The same
  with the JIT and with `WithNodeQuirks`.
- **Repro:** `class P extends Promise {}`, then
  `P.resolve(1).then(v => v).then(() => log.push("subclass"))`,
  `Promise.resolve(1).then(v => v).then(() => log.push("intrinsic"))` and
  `queueMicrotask(() => log.push("qm"))`; `log` is
  `qm,intrinsic,subclass`.
- **Expected:** `qm,subclass,intrinsic`, as Node has it.
- **Status:** fixed. The subclass's promise is now the reaction's result
  capability, which the reaction's one job settles through the
  capability's resolve and reject, as PerformPromiseThen has it, rather
  than through a second `then` on an intrinsic promise. A resolve or
  reject of the capability that throws is the job's exception, which
  reaches the host (`OnUncaughtException`); under `WithNodeQuirks` a
  resolve that throws is followed by the reject, as in Node.
  - Test: `TestPromiseSubclassThenSettlesInItsTurn`,
    `TestPromiseCapabilityResolveThrows`.

### KI-86 `yield*` takes a delegate's `return` that is not a function for none
- **Where:** `internal/vm/iterate.go`, `iterResume`'s `resumeReturn`, which
  takes any `return` that cannot be called for an absent one. GetMethod
  throws a `TypeError` for anything but `undefined` and `null` that cannot
  be called.
- **Effect:** a generator's `return(v)` delegated to an iterator whose
  `return` is `42`, `"s"` or `{}` completes with `{value: v, done: true}`,
  and a `catch` written for the `TypeError` never runs.
- **Repro:** `function* o() { yield* { [Symbol.iterator]() { return { next() { return { value: 1, done: false }; }, return: 42 }; } }; }`,
  then `const it = o(); it.next(); it.return("v")` gives
  `{"value":"v","done":true}`.
- **Expected:** `TypeError: number 42 is not a function` (Node), and the
  same for `"s"` and `{}`; `null` and `undefined` complete as now.
- **Status:** fixed. `iterResume` took any `return`, and any `throw`, that
  could not be called for an absent one; it now takes only `undefined` and
  `null` so, and throws GetMethod's `TypeError` for the rest without
  closing the delegate, in generators and async generators alike. Node 26
  closes the delegate of an async generator's `throw` here; the
  specification and C QuickJS leave it open, as the engine now does.
  - Test: `TestGeneratorProtocol`'s `yieldStarReturnNotCallable`,
    `yieldStarThrowNotCallable` and their async generators' cases.

### KI-87 `for (var i = 0 in o)` under `with` or in an eval has no register code
- **Where:** `internal/compiler/regcomp/record.go` (`NoteWrite`, which bails
  when one identifier is written two ways), `internal/compiler/regrecord.go`
  and `internal/vm/reg_entry.go` (`errNoRegCode`). Annex B's initializer in a
  for-in head writes the binding there and again on each turn. Where the name
  resolves through a `with` object or an eval's var scope the two writes
  resolve differently, the record bails, and the function has no register
  code, which nothing else can run.
- **Effect:** valid sloppy code fails with `internal error: <main> has no
  register code` (`anonymous` for a `Function`'s), which no `catch` sees:
  `Eval` returns it and qjs exits with it. The runtime stays usable.
- **Repro:** `with ({}) { for (var i = 0 in {}) {} }`;
  `new Function("with({}){for(var i=0 in {}){}}")()`; and
  `function g() { eval("for (var j = 0 in {}) {}") } g()`. Without `with`
  or the eval, and with `let` or no initializer, the loop runs.
- **Expected:** all three run, as in Node.
- **Status:** fixed. The initializer resolves its name before its value is
  made and writes through that reference, and each turn's store resolves the
  name anew: a probed name's two writes, which the record could not hold for
  one identifier. The walk now walks the initializer as the write of an
  identifier of its own and tells the register form of it
  (`Record.NoteForInInit`); `TestAnnexBForInInitializer`. With
  `WithNodeQuirks` the initializer, as a var statement's, resolves its name
  after its value is made, as V8 does, and writes the var where it deleted
  the with object's property (`TestNodeQuirksLanguage`).

### KI-90 A `v`-mode class under `i` is complemented before it is folded
- **Where:** `internal/regexp/classset.go`, `classSetValue.complement`, which
  complements the set's own ranges, keeps `foldCase` and folds the
  character matched against it afterwards. With the `v` flag a class's
  operands are case-folded before a complement, a difference or an
  intersection is taken (MaybeSimpleCaseFolding).
- **Effect:** under `iv`, a negated class or a difference keeps what folding
  should have taken out of it.
- **Repro:** `/[^k]/iv.test("K")`, `/\P{Lu}/iv.test("K")` and
  `/[\p{Lu}--K]/iv.test("k")` are `true`. `/[^k]/iu.test("K")` is `false`,
  as it should be.
- **Expected:** `false` for all three, as Node answers. `/\P{Lu}/iu.test("K")`
  is `true` in both: the `u` flag folds after the complement.
- **Status:** fixed. Under `iv` each operand of a class is now kept as its
  case closure, every code point that folds as one of its members, before
  any complement, difference or intersection is taken (`foldOperand`), and
  `\P{...}` is the complement of the property's closure: the operations on
  closures give the closure of the specification's folded sets, which the
  matcher, folding what it reads, tests as it did. 3,000 random class
  expressions under `v` and `iv` answer as QuickJS does over 33 subjects;
  Node differs on 163 of them, where V8 leaves the Kelvin sign and the long
  s out of `\p{ASCII}` folded and folds a `\q{...}` string of one character
  to its folding alone, against the specification
  (`TestClassSetFoldsOperands`).
  `WithNodeQuirks` follows V8 in both (`regexp.CompileNodeQuirks`), and
  answers as Node does on all 3,000, and on 3,000 more with more strings of
  one character (`TestNodeQuirksRegExpFolding`).

### KI-97 `v = [v]` in a loop makes an array that holds itself, with the JIT
- **Where:** the JIT's code for an array literal (`internal/jit/mir`'s
  `arrayLiteral` and `arrayElements`, amd64's and arm64's). The register code
  is right (`move r5, r3; new_array r6, r5 x1; move r3, r6`) and both
  interpreters answer right. The literal is a call whose array goes to its
  keep cell, and the code wrote the array there before it read the
  elements' pointer words; in the loop the element is the array the same
  literal made the turn before, whose pointer word is read from that very
  cell, so it read the new array instead. A generator's arguments, written
  while the collector marks (`genMakeMarking`), did the same: `v = g(v)`.
- **Effect:** once the function is compiled, the new array's element is the
  new array itself, and the array it should hold is lost. `v = [v, i]` and
  `const old = v; v = [old]` do the same; `v = {p: v}` and `v = Array.of(v)`
  do not. A 5,000-deep array built so made `JSON.stringify` throw
  `TypeError: converting a circular structure to JSON`, which is how it was
  found. v0.40.0, v0.42.0 and v0.43.0 do the same.
- **Repro:** `function f(d) { let v = []; for (let i = 0; i < d; i++) v = [v]; return v }`
  with `--jit`, background compiles or not: `const a = f(1000); a[0] === a` is
  `true`; `f(500)` is right; and of 5,000 calls of `f(3)`, 4,742 are wrong.
- **Expected:** `false`, as without the JIT and in Node.
- **Status:** fixed. The array, and the generator, go to the keep cell only
  once every operand is read: held in a register meanwhile, or, while the
  collector marks, written into while its pool still holds it
  (`TestJITLiteralHoldsWhatItReplaces`).

### KI-113 A deep recursion runs out of the value stack early with the JIT
- **Where:** the JIT's native frames (`internal/jit/mir`, `internal/vm`'s
  `StackEnd`). Recursion is bounded by the number of frames
  (`WithMaxCallDepth`, 8,192 by default) and by the value stack all frames
  share (`WithStackSize`, 524,288 slots by default). A native frame holds the
  slots of its registers, of the values it keeps in memory and of the deepest
  chain of callees its code inlined, and where those are many it takes more
  than the stack has for each of 8,192 frames: some 70 slots in the function
  below, 99 in one with 15 inlined method calls.
- **Effect:** with the JIT, such a recursion throws `RangeError: maximum call
  stack size exceeded` before the depth it reaches in the interpreter: after
  7,501 calls of the function below, and after 5,306 of the one with 99
  slots, where the interpreter makes 8,188 of either. The error can be
  caught, and the depth is there again after it. Up to v0.50.1 a frame held
  the slots of every inlined callee, not of the deepest chain alone.
- **Repro:** with `--jit`:
  ```js
  function V(x, y) { this.x = x; this.y = y }
  V.prototype.add = function (o) { return new V(this.x + o.x, this.y + o.y) }
  V.prototype.scale = function (k) { return new V(this.x * k, this.y * k) }
  function go(n, p) {
    if (n === 0) return p
    var q = p.add(new V(1, 2)).scale(0.5)
    return go(n - 1, q).add(q).scale(0.5).add(new V(n, 1)).scale(0.25)
  }
  for (var i = 0; i < 3000; i++) go(30, new V(0, 0))
  go(8000, new V(0, 0)).x
  ```
- **Expected:** 2285.7496598639455, as without the JIT.
- **Note:** give the runtime a longer value stack: `WithStackSize(589824)`
  (`qjs --stack-size 589824`) is enough for the function above to reach the
  default depth, and 819,200 slots for the one that takes 99 a frame. A slot
  is 8 bytes, 6.6 MB for the larger, for each runtime.
- **Status:** open.

### KI-117 An element another agent adds to a growable SharedArrayBuffer reads undefined at first
- **Where:** `internal/vm/builtins_typedarray.go`, `getElem` and `setElem`,
  which take the buffer's extent as this runtime last looked at it.
- **Effect:** where another agent, a worker or another runtime, grows the
  buffer, a typed array over it that follows its length gives `undefined`
  for a new element, and drops a write to one, until the script has read the
  array's `length` once. In the interpreter and with the JIT alike.
- **Repro:** `const a = new Int32Array(new SharedArrayBuffer(16, {
  maxByteLength: 24 }))`; a worker grows the buffer to 24 bytes and stores 5
  in the new elements; `a[4]` is `undefined`.
- **Expected:** 5, as in Node.
- **Note:** read the array's `length` once after a growth is announced.
- **Status:** open.

## P3: small divergences

### KI-56 Intl details
- `DurationFormat` reads fields in the wrong order.
- `Collator.prototype.compare` is a new function each time.
- A compound unit gets "Internal error" instead of V8's message.
- Numeric strings are trimmed of U+0085. *Fixed with KI-10.*
- Lone surrogates compare equal.
- `supportedLocalesOf(…, null)`'s message differs.
- `new Intl.Locale("en-u-fw").firstDayOfWeek` is `""`.
- *Plausible:* `temporalTime` computes sub-milliseconds wrongly for a
  negative instant.
- **Status:** fixed, as V8 has each, but for `firstDayOfWeek`: test262 wants
  `""`, as the engine gave, and `WithNodeQuirks` now gives V8's `"true"`.
  Lone surrogates are weighed by code point in go-intl afe5892. A negative
  instant's sub-milliseconds were already right.

### KI-57 go-intl data
- `DisplayNames` `"weekOfYear"`.
- `"und-Zzzz-ZZ".maximize()`.
- `minimize()` with the `Zzzz` script.
- **Status:** fixed in go-intl v0.3.1.
  - `dayPeriod` and `timeZoneName` had no names either. All three are
    CLDR's `week`, `dayperiod` and `zone`.
  - `Zzzz` and `ZZ` count as missing subtags, as UTS #35 says.
  - `WithNodeQuirks` keeps ICU's answer, go-intl's `UnknownSubtags`: a
    locale that names all three subtags maximizes to itself. Standards mode
    gives `en-Zzzz-US` → `en-Latn-US`; Node gives `en-Zzzz-US`.
  - Test: `TestIntlUnknownSubtagsAndFieldNames`.

### KI-58 A cyclic `join` throws
- **Effect:** `a.push(a); a.join()` throws `RangeError`; V8 returns `"1,"`.
- **Note:** this is not a specification violation.
- **Status:** fixed, in both modes, as every engine does.
  - A join or `toLocaleString` (Array's or TypedArray's) of an object whose
    own join is under way already is `""`.
  - V8, SpiderMonkey and JavaScriptCore agree (Chrome, Node, Firefox,
    Safari, Bun).
  - The standard has no cycle check. `ToString` of an element that is an
    array calls `join` on it again, so a self-holding array ends only in
    stack exhaustion.
  - An element that joins its array once more differs from the standard:
    `"1,"` here and in every engine, `"1,1-x"` in the standard. No test262
    test covers it.
  - Test: `TestJoinCycle`.

### KI-59 The conformance agent harness hangs on a failing test
- **Effect:** an agent blocked in an infinite `Atomics.wait` ignores
  cancellation, and an agent's errors are dropped.
- **Status:** fixed.
  - Each agent's runtime is aborted when the pool stops, so its callbacks
    and waits stop with it.
  - An agent's first error is thrown to the main agent from `getReport` and
    `sleep`, and it fails the test.
  - Tests: `TestAgentPoolStopsAWait`, `TestAgentPoolReportsErrors`.

### KI-60 Host job details
- `notify` calls a host's `post` while holding the memory's lock.
- `HostJobsReady` keeps a stale signal after a loop is attached.
- **Status:** fixed.
  - `notify` tells asynchronous waiters once it has let go of the lock.
    This also removes a deadlock between a notify and a runtime closing.
  - `HostJobsReady` signals only while jobs wait. Attaching a loop and
    running the jobs both clear it.
  - `TestWaitForAges` had relied on the stale signal.
  - Tests: `TestNotifyDeliversUnlocked`, `TestHostJobsReadyAfterRun`.

### KI-61 A value doubled in a short loop escapes the memory limit
- **Where:** `internal/vm/memory.go`; the template literal's join
  (`concatParts`, `reg_slow.go`), `Array.prototype.join`, `JSON.stringify`
  and spread.
- **Effect:** with a 16 MB limit, `` s = `${s}${s}` `` or `s = [s, s].join("")`
  twenty times gave a string of 84 million characters, `a = [...a, ...a]`
  ran on until the process itself was out of memory, and
  `Array.from({length: 2e7})` was allowed. Each writes out as much as its
  inputs hold in one step, and the heap was only measured from the interrupt
  check, about once every thousand back edges: a loop of twenty turns never
  reached it.
- **Status:** fixed. What the engine makes at the script's bidding is
  charged as it is made, not only measured now and then:
  - a builder of script output -- the joins, `replace`, a template literal,
    `JSON.stringify`, a list read from an array-like, the values of a spread
    call -- charges what it holds as it writes, all of it, since nothing
    the walk can reach holds it yet;
  - what a built-in returns is charged at its size, and what a spread adds
    to an array, so that an output a few times its inputs cannot be
    repeated past the limit;
  - a charge that takes the estimate over the limit measures the heap, and
    a result the script already held is not counted twice.
  - A built-in writing as many elements as a length the script gave --
    `Array.from` of an array-like, `fill`, the change-by-copy methods --
    reserves them before it writes them, and `Array.from` of an iterator
    charges its result as it grows. They had been charged by their result
    once it was made: `Array.from({length: 2e8})` under a 16 MB limit
    allocated 12.8 GB before it was stopped.
  - Tests: `TestMemoryLimitDoubling`, `TestMemoryLimitResultsCountedOnce`,
    `TestMemoryLimitBeforeTheElements`.

### KI-62 The memory limit undercounts regular expressions and dates
- **Where:** `internal/vm/memory.go`. The walk counts only the engine's own
  types and skips those of other packages, which are shared or the host's:
  Intl's formatters, the compiled bytecode. A RegExp's compiled program is
  in `internal/regexp`, and so is not counted; part of a Date is held the
  same way.
- **Effect:** measured against Go's live heap after a full collection,
  10,000 regular expressions take 12.3 MB and are counted as 1.7 MB, and
  100,000 dates take 19.5 MB and are counted as 11.5 MB. A script that
  keeps making regular expressions under a 64 MB limit took the process's
  heap to 678 MB before it was stopped; objects or strings stop at 90-117 MB.
  Everything else is counted within 10%.
- **Status:** fixed.
  - The regexp package says what a pattern takes (`Regexp.Footprint`): its
    compiled program, which the RegExps made from one pattern share and the
    walk counts once, what each holds of its own -- its matcher, whose
    stacks a long match leaves large -- and the pattern it was cloned from.
    A class still in a shared Unicode property table does not count the
    table, which is the package's.
  - A Date's state is counted at its size; what it refers to is the time
    zone's, shared by every Date.
  - 10,000 regular expressions are now counted at 0.90 of their live heap,
    dates at 1.00, and a script making regular expressions under a 64 MB
    limit stops with a 121 MB heap, as objects and strings do.
  - Test: `TestMemoryMeterAccuracy`, which holds the estimate within 15% of
    the live heap for fifteen kinds of value. Before the fix, regular
    expressions were at 0.14, one pattern made many times at 0.70 and dates
    at 0.59.

### KI-63 Intl.Locale's newer test262 tests
- **Where:** `internal/vm/intllocale.go`, go-intl's `localeinfo.go`.
- **Effect:** test262's newer Intl Locale Info tests failed on a current
  checkout (macOS CI): `new Intl.Locale("en-u-co").collation` was `"true"`
  and `getCollations()` `["true"]`, where the standard has `""` and `[""]`,
  and so for `nu`; and `getTextInfo().direction` was `"ltr"` for scripts of
  no direction of their own (`Zyyy`, `Zinh`, `Brai`, `Zzzz`), unregistered
  or private use ones (`Aaaa`, `Qaaq`), and languages whose script cannot
  be found (`tlh`, `abcdefgh`), where the standard has `undefined`. Node
  v26.10 answers as the engine did.
- **Status:** fixed, as two go-intl divergences, `TrueKeywords` and
  `LeftToRightDirection`: the standards mode answers `""` for a keyword with
  no value, in every getter and list, and leaves a direction no one knows
  undefined; `WithNodeQuirks` answers `"true"`, ICU's `"yes"` in the lists,
  and `"ltr"`, as Node does. The `firstDayOfWeek` keyword of KI-56 now goes
  by the same divergence. Test: `TestIntlLocaleStandard`.

### KI-76 JSON.stringify read the space before the replacer
- **Where:** `internal/vm/builtins_json.go`, `stringify`.
- **Effect:** the standard reads the replacer, which for an array means its
  length and elements, and then the space, whose `valueOf` is the script's if
  it is a Number object. A proxy or a getter there and a `valueOf` saw each
  other's effects in the wrong order, and a revoked proxy as the replacer
  threw after the space's `valueOf` had run, not before. Node has the
  standard's order.
- **Status:** fixed. Test: `TestJSONStringifyReadsReplacerFirst`.

### KI-78 Symbol's own properties came in a different order each run
- **Where:** `internal/vm/builtins.go`, `initSymbolBuiltins`.
- **Effect:** the well-known symbols were defined by ranging over a Go map, so
  that `Object.getOwnPropertyNames(Symbol)` and `Reflect.ownKeys(Symbol)` gave
  another order in each process, and the atoms of those names, which the JIT
  compares a key with, had other numbers. Node's order is the same every time.
  `Symbol.for` and `Symbol.keyFor` came after them, too, where Node has them
  first.
- **Status:** fixed: Node's order. Test: `TestSymbolPropertyOrder`.

### KI-88 A typed array made by length is held to 2^28 elements
- **Where:** `internal/vm/builtins_typedarray.go`, `maxTypedArrayLength`
  (`1 << 28`), checked against the length a constructor is given, so that a
  request no machine can hold is refused before anything is allocated.
- **Effect:** `new Uint8Array(2**28 + 1)` throws `RangeError: the typed
  array length is too large`: a byte array past 256 MiB cannot be made by
  its length. A buffer that size can, and a view over it
  (`new Uint8Array(new ArrayBuffer(2**28 + 8))` has 268,435,464 elements),
  so the bound refuses only one way of asking. No document gives it.
- **Expected:** Node makes it, of 268,435,457 elements, and a
  `Float64Array` of as many, 2 GiB.
- **Status:** fixed. A view made by its length is bounded as a buffer is,
  at 2 GiB of elements' bytes (`maxBufferLength`): 2^31 bytes, 2^30
  16-bit elements, 2^29 32-bit and 2^28 64-bit ones, past which it is a
  RangeError before anything is allocated, and within which the memory
  limit decides. A view made from another of narrower elements is bounded
  the same way, and reserved from the limit, where it had been neither. A
  `Float64Array` of 2^28 + 1 elements stays refused, as a buffer of its 2
  GiB and 8 bytes is; C QuickJS bounds both at 2^31 - 1 bytes, and Node at
  what the machine can allocate. Test: `TestTypedArrayLengthIsTheBuffers`.

### KI-89 JSON nests at most 10,000 deep
- **Where:** `internal/vm/builtins_json.go`, `jsonMaxDepth` (10000), the
  bound of `JSON.parse`, the reviver's walk and `JSON.stringify`, which
  recurse; KI-04 put a bound there for the Go stack's sake.
- **Effect:** `JSON.parse` of arrays nested 10,001 deep throws `RangeError:
  JSON nests too deeply to be parsed`, and `JSON.stringify` of an array
  nested 10,000 deep `RangeError: a structure nested this deeply cannot be
  serialized` (9,999 is serialized). Generated trees and serialized ASTs go
  deeper, and no document gives the number.
- **Expected:** Node parses and serializes arrays nested 100,000 deep.
- **Status:** fixed. The walks had a bound of their own beside the one
  KI-04 sized to the Go stack (`maxGoRecursion`), which they also counted
  each level against; now they count against that one alone, two levels
  as one, since a level holds a few times less of the stack than a call:
  100,000 levels on a 64-bit platform and 50,000 on a 32-bit one, then
  `RangeError: maximum call stack size exceeded`, the error of runaway
  recursion, which docs/sandboxing.md gives. Node's parse and stringify
  are not recursive, and take any depth; its reviver and a replacer
  function stop short of 100,000, and C QuickJS short of 10,000. Test:
  `TestJSONNestingIsBounded`.

### KI-91 TextDecoder replaces bad UTF-8 by the wrong number of characters
- **Where:** `stdlib/webapis.go`, `TextDecoder.decode`, which reads a
  sequence's length from its lead byte and replaces either all of it or one
  byte, not the Encoding Standard's maximal subpart, and does not hold the
  byte after `E0`, `ED`, `F0` and `F4` to its narrower range.
- **Effect:** the number of U+FFFD, here and in Node, which has the
  standard's:
  - `ED A0 80` (a surrogate): 1, Node 3; `E0 80 80`: 1, Node 3;
    `F4 90 80 80`: 1, Node 4; `C0 80`: 1, Node 2.
  - `F0 9F 98` at the end: 3, Node 1; `F0 9F 98 41`: 3 and `A`, Node 1 and
    `A`; `E2 82 41`: 2 and `A`, Node 1 and `A`.
- **Expected:** Node's counts.
- **Status:** fixed. The decoder is the Encoding Standard's: a lead byte
  gives the range of the byte after it, a byte out of range ends the
  sequence, whose start is one U+FFFD, and is read again as a lead; a
  stream's byte order mark may be split across chunks too. Test:
  `TestTextDecoderMaximalSubpart`.

### KI-92 The parser counts a flat chain as nesting
- **Where:** `internal/parser/parser.go`, `maxNestingDepth` (1000), which
  `enter` counts for each member access or call of a chain as for each
  parenthesis.
- **Effect:** `a` followed by 999 `.b`, `f` followed by 2,000 `()`, and 999
  nested parentheses are rejected with `SyntaxError: the expression nests
  too deeply`; 998 `.b` parse, as does `1+1+…` 10,000 long. The error's
  position is where the chain starts, not where the bound was passed.
- **Expected:** Node parses all of them, 5,000 `.b` and 1,200 parentheses
  among them.
- **Status:** fixed. The chains were the compiler's bound, not the parser's:
  the parser builds a chain in a loop, but the walk recursed a level a link
  and counted each against the 1,000 levels it allowed, and its analyses
  before it, which counted nothing, overflowed the goroutine's stack at a few
  million links (`a` and 3,000,000 `?.b`, or 20,000,000 `+a`), as the parser
  itself did on prefix operators, `**`, `new new` and class heritage. The
  parser now bounds the tree's height, which every pass recurses to, at
  10,000 levels, a chain's link a level (`maxTreeHeight`), and its own
  recursion, those four places included, at 2,000 (`maxNestingDepth`), each
  a SyntaxError at the token past it; the walk's bound is above both. A chain
  of additions compiled in time quadratic in its length, looking at its whole
  chain again at each addition, and now does not (`plusChain`). Node's
  limits, which are its stack's, are higher for a prefix operator (8,818), an
  assignment chain (3,086) and nested arrays (2,287), and it has none for a
  chain of additions; `TestNestingBounds`, `TestLongChains`.

### KI-93 `EvalModule` under a name already used runs the module it had
- **Where:** `quickjs.go`, `EvalModuleContext` and
  `compileAndRegisterModule`; `internal/vm/module.go`, `LoadModule`, which
  returns the module a specifier has, with its state, evaluated or thrown.
- **Effect:** a second `EvalModule` under one specifier parses and compiles
  the new source, then drops it and answers with the first module:
  `export const x = 2` gives a namespace whose `x` is 1. A module that threw
  throws again: its corrected source gives the first error. The method's
  comment says neither, so that a host rebuilding a module under one name
  gets stale code or a stale error.
- **Expected:** the new source run, or an error that says the name is
  taken, and the comment to say which.
- **Status:** fixed. A name stands for one module for the runtime's life,
  as the module map does on the web and as the language requires of an
  import resolved twice; the engine keeps each import's module, so that a
  replaced entry would have run against its old imports. `EvalModule` under
  a name the runtime has a module under -- evaluated, failed, imported or
  set by the host -- is an error wrapping `ErrModuleExists`, and parses
  nothing; its comment says so, and that changed source takes a new name or a
  new runtime (`TestEvalModuleNameTaken`).

### KI-94 A closed runtime's values go on working
- **Where:** `value.go`. `Close`'s comment (`quickjs.go`) says every method
  of a closed runtime returns `ErrClosed`, and the runtime's own do. A
  value's methods check only `v.rt == nil`, which `Close` does not clear,
  and `Call` alone asks whether the runtime is closed.
- **Effect:** after `Close`, a value's `Get`, `Set`, `Index`, `Len`, `Keys`,
  `Equal` and `Decode` work on the closed runtime's heap, `Set` writing, and
  give no error; `Call` returns `ErrClosed`, and `New` `RangeError: maximum
  call stack size exceeded`. `Value`'s comment calls a value meaningful only
  while its runtime is open, so this is a host's mistake, but its answer
  should be the one `Call` gives.
- **Expected:** `ErrClosed` from each method that returns an error.
- **Status:** fixed. Each of a value's methods asks whether its runtime is
  closed, as `Call` did, and returns `ErrClosed`; `Len`, `Keys`, `Bytes` and
  `SetCloneBrand` find nothing. A host `Promise` settled after `Close`, which
  dereferenced the runtime `Close` let go of and panicked, returns `ErrClosed`
  too (`TestClosedRuntimesValues`).

### KI-96 qjs reports a module's exception twice
- **Where:** `cmd/qjs/main.go`. The rejected promise of the module's
  evaluation is reported as an unhandled rejection, and the error is then
  reported as the program's.
- **Effect:** a module, by `-m` or a `.mjs` file, that throws prints
  `uncaught (in promise) Error: boom` and its stack, then `Error: boom` and
  its stack again. A script that throws prints it once.
- **Expected:** once, as a script does here and as Node does.
- **Status:** fixed. The evaluation's promise rejected with nothing yet
  taking it, and was reported at the end of the turn before `EvalModule` took
  it as its error. It is the host's while `EvalModule` waits on it
  (`HoldModuleResult`); a module that fails after `EvalModule` has returned,
  waiting on the host, is reported once, as its rejection. A deferred
  namespace's read that throws the module's error no longer reports it as
  well (`TestModuleFailureIsNotAlsoUnhandled`, `TestModuleErrorIsReportedOnce`).

### KI-99 A `v`-mode class takes a range or a string where the grammar does not
- **Where:** `internal/regexp/classset.go`, `parseClassSetBody`, which took
  any operand for `&&` and `--`, and the negations in `parseClassSet` and
  `parseClassSetOperand`, which asked whether the class's value still held a
  string after its operations rather than whether it was written with one.
- **Effect:** two early errors were not made. A range was taken as an
  operand of `&&` or `--`, though the grammar's operands of those
  (ClassSetOperand) are a nested class, a `\q{...}` and a single character:
  `/[a-z&&b]/v` and `/[b--a-z]/v` compiled. And a negated class written with
  what may denote a string compiled where its operations left none:
  `/[^\q{AB}--\q{AB}]/v` and `/[^\p{RGI_Emoji}--\p{RGI_Emoji}]/v` to a class
  of every character, and `/[^\q{AB|c}--\q{ab}]/iv` once its operands were
  folded. The specification decides this by the text: it is a Syntax Error
  for a negated class if MayContainStrings of its contents is true, and
  MayContainStrings of a ClassSubtraction is that of its first
  ClassSetOperand, of a ClassIntersection true only if both operands' are
  (ECMA-262, RegExp's early errors and MayContainStrings).
- **Repro:** `new RegExp("[a-z&&b]", "v")` and
  `new RegExp("[^\q{AB}--\q{AB}]", "v")` return a RegExp.
- **Expected:** a SyntaxError for both, as Node throws. QuickJS throws for
  the first and accepts the second.
- **Status:** fixed. `parseClassSetOperand` reports whether it parsed a
  range, which the operators refuse, and a class's value carries the
  grammar's MayContainStrings, which the negations ask
  (`TestClassSetEarlyErrors`).

### KI-100 The memory limit misses the room an object outgrew
- **Where:** `internal/vm/memory.go`. An object that outgrows the room it
  was made with -- one of a `{}` site's first two, before the site has
  learned its room, or one larger than its site settled on -- moves its
  properties to a table of their own, and the slots in the object's own
  allocation stay there, unused. The meter counts the table but cannot see
  the dead room, since the object doesn't record how much room it was made
  with.
- **Effect:** such objects of 5 to 16 properties are counted at 0.75 to
  0.84 of their live heap. Larger objects are counted closer to their heap
  (0.96 at 20 properties, after the meter's count of a property table was
  corrected). A `{}` site learns its objects' room (`literalkeys.go`), so
  objects that outgrow theirs are rare.
- **Status:** open. Counting the room needs it recorded on the object, for
  example in a byte of `Object`'s padding. That touches the object's
  layout, its equality functions, the inliner's costs and the layout lock,
  so it is an item of its own.

### KI-101 A failed write of lastIndex leaves the legacy statics as they were
- **Where:** `internal/vm/builtins_regexp.go`, `regexpMatch`: exec of a
  global or sticky RegExp writes `lastIndex` after a match, then records
  the legacy statics (`takeLegacyMatch`). Where the write throws -- a
  `lastIndex` made non-writable, a frozen RegExp -- the statics are not
  recorded.
- **Effect:** `RegExp.lastMatch`, `RegExp.$1` and the rest keep the match
  before the call that threw. The legacy RegExp features proposal orders
  it so: RegExpBuiltinExec updates the statics
  (UpdateLegacyRegExpStaticProperties) after its step that Sets
  `lastIndex`, which throws first. V8 records them before the write, and
  Node 26 shows the failed call's match.
- **Repro:** `/(x)/.exec("x"); var re = /(b)/g;
  Object.defineProperty(re, "lastIndex", {writable: false, value: 0});
  try { re.exec("abc") } catch (e) {} RegExp.lastMatch`
- **Expected:** `"x"` by the proposal, which we give; `"b"` in Node.
- **Status:** open, a choice between the proposal and V8 rather than a
  bug: `TestRegExpStaticsWhenLastIndexThrows` pins the proposal's answer.
  A change would go to exec's and the leaves' paths in Go; the JIT's
  native routines leave a RegExp whose `lastIndex` cannot be written to
  them.

### KI-102 A NaN's bytes in a buffer depend on the tier that stored it
- **Where:** a store of a double to a `Float64Array` or a `Float32Array` in
  optimized code (`internal/jit/mir`, the element stores), and an asm.js
  module's store to its heap in every tier (`internal/vm/reg_typed_ops.go`
  and the typed native handlers and templates). Both write the bits the
  register holds. The interpreter and the baseline tier store a value's
  number, whose NaN is always `7ff8000000000000`.
- **Effect:** the element is NaN either way, but a script that reads its
  bytes through another view of the buffer can see them change once the
  function is compiled: amd64's own NaN of `0 / 0` is negative, a NaN read
  from a typed array keeps its sign and payload, and arithmetic hands on an
  operand's. No value holds such bits: a double that becomes a value, a
  property's or an argument, has the one NaN.
- **Repro:** `var f = new Float64Array(1), u = new BigUint64Array(f.buffer);
  function div(x, y) { f[0] = x / y }`: after one `div(0, 0)`,
  `u[0].toString(16)` is `7ff8000000000000`, and after 100,000, compiled on
  amd64, `fff8000000000000`.
- **Expected:** either. The specification leaves a NaN's encoding to the
  implementation at each store (NumericToRawBytes), and V8 does the same:
  in Node 26.10 the bytes of this store change as the function moves between
  its tiers, and are steady with `--jitless`.
- **Status:** open, by choice. A store that compares its double with itself
  and writes the one NaN costs a loop of such stores up to 6% more
  instructions. A test that compares the tiers' bytes takes all NaNs as
  equal, and nothing else.

### KI-103 A class's field initializer shows as a function without a name
- **Where:** a class's fields and its `static` blocks each compile to a
  function of the class, called as any other
  (`internal/vm/reg_ctor.go`, `reg_class.go`). Nothing marks it as code that
  isn't a function to a script.
- **Effect:** `Function.prototype.caller` and a CallSite's `getFunction()`
  hand the script a function that it could not reach otherwise, and
  `getFunctionName()` is null, so that a stack line reads
  `at A.<anonymous>`.
- **Repro:** `function f() { return f.caller } class A { x = f() }
  new A().x` is a function with an empty name.
- **Expected:** null, and undefined from `getFunction()`, as Node gives. Its
  frames are named `<instance_members_initializer>` and
  `<static_initializer>`.
- **Status:** open. The function needs a mark and a name of its own, which
  `caller`, the CallSite and the stack's text read.

### KI-104 A base class without a constructor has no frame of its own
- **Where:** `new` of a base class that has fields and no constructor. The
  constructor made for it has nothing to run, and its fields' initializer is
  called with no frame between it and the caller's (`internal/vm/reg_ctor.go`).
- **Effect:** a stack trace taken in a field's initializer lacks the line
  `at new B`.
- **Repro:** `class B { x = new Error().stack }  new B().x` has one line for
  the initializer, then the caller's.
- **Expected:** a line `at new B` between them, at the class, as Node gives.
  A derived class's constructor has its frame.
- **Status:** open.

### KI-105 getFunction() of an eval's frame gives a function
- **Where:** `internal/vm/callsite.go`, `getFunction`: the code of a direct
  eval runs as a function named `eval`, which the CallSite returns.
- **Effect:** `Error.prepareStackTrace` can hand a script the eval's code as
  a function, which it can call again.
- **Repro:** `Error.prepareStackTrace = (e, s) => typeof s[0].getFunction();
  eval("new Error().stack")` is `"function"`.
- **Expected:** `"undefined"`, as Node gives, and as an indirect eval's
  frame does here.
- **Status:** open.

### KI-106 getThis() of a sloppy function that never reads `this` is undefined
- **Where:** a sloppy function's `this` is made from the call's receiver
  (undefined becomes the global object) only in a function that reads it
  (`Function.UsesThis`), and a CallSite's `getThis()`
  (`internal/vm/callsite.go`) returns the frame's.
- **Effect:** `getThis()` tells whether the function's body mentions `this`.
- **Repro:** `Error.prepareStackTrace = (e, s) => s[0].getThis();
  function f() { return new Error().stack }  f()` is undefined, and the
  global object once `f` has a statement `this;`.
- **Expected:** the global object for both, as Node gives.
- **Status:** open. `getThis` can make the binding from the frame's receiver
  and its function's mode, as the prologue does.

### KI-108 A debugger cannot use a private name the paused function does not
- **Where:** `internal/compiler/debug.go`, `finishDebugScopes`: a place the
  function can stop at keeps a class's private name only where the binding
  that holds its key is among the function's own or those it captured, and a
  function captures only the names its code uses.
- **Effect:** `Debugger.evaluateOnCallFrame` throws a SyntaxError, "private
  name #m is not declared in an enclosing class", for a private field, method
  or accessor the class of the paused method has. Outside the class it throws
  for every private name, and `Runtime.getProperties` lists no private
  members.
- **Repro:** `class C { #m() { return 1 }  uses() { this.#m; debugger }
  none() { debugger } }  new C().uses(); new C().none()`: `this.#m()`
  evaluated on the paused frame is 1 in `uses` and throws in `none`.
- **Expected:** 1 in both, as Node gives. Node evaluates `c.#m()` outside the
  class too, though not `#m in c`, and lists an object's private fields and
  accessors as its `privateProperties`.

### KI-109 A stream's iterator asks at once in the turn of an answer
- **Where:** `next` and `return` of a ReadableStream's asynchronous iterator
  (`stdlib/streams.go`, `values`). A call made in the turn an earlier one was
  answered in waits, by the standard, for a job that answer queues. Here it
  waits where other calls are unanswered, and otherwise asks at once: the job
  would cost every turn of a `for await` some 4,700 instructions, more than a
  tenth of it.
- **Effect:** a `next` has the source's chunk where an error in the same turn
  would have dropped it; one made before a `next` of the answer's own reaction
  is answered before it, not after; and a `return` cancels before what the
  source enqueues later in the turn, which is refused with a TypeError. A
  `for await`, whose every call is made in a job after its last answer, sees
  none of it.
- **Repro:** with `c` the controller of a stream and `it` its `values()`, one
  `next` answered before: `c.enqueue("b"); it.next(); const n = it.next();
  c.enqueue("c"); c.error(e)` has `n` give `"c"`; and `c.enqueue("b");
  it.next(); it.return(); c.enqueue("c")` throws.
- **Expected:** `n` rejects with `e`, and the chunk is taken, to be dropped by
  the cancel. Node's iterator is as here, but for its first call.
- **Status:** open, kept for what the job costs.

### KI-110 Buffer.from of an ArrayBuffer is a copy
- **Where:** `Buffer.from` (`stdlib/node.go`), of an ArrayBuffer or a
  SharedArrayBuffer, with or without an offset and a length.
- **Effect:** what is written to the Buffer is not seen in the ArrayBuffer,
  nor the other way round, and the bytes are held twice. In Node the Buffer
  is a view of the memory.
- **Repro:** `const a = new ArrayBuffer(1); Buffer.from(a)[0] = 1;
  new Uint8Array(a)[0]` is 0.
- **Expected:** 1. `new Uint8Array(a, offset, length)` shares the memory
  here as anywhere; `Buffer.from` of a typed array or an array is a copy in
  Node too.
- **Status:** open, since v0.1.0.

### KI-111 The streams accept, and show, what the standard's do not
- **Where:** `stdlib/streams.go`. Found with the web platform's own tests of
  streams, of which Node passes all but one of those run.
- **Effect:** none for a program that gives a stream what the standard asks
  for. Otherwise:
  - a source, sink, transformer or strategy of the wrong type is taken as if
    it were not there: a null source, a member that is no function, a `type`
    no stream has, a size that is no function; `getReader` takes any mode but
    `"byob"`, and that one throws, since there is no reader into a buffer of
    the caller's;
  - `ReadableStream.from` takes a string, waits for no promise in an array or
    a synchronous iterable but gives it as the chunk, calls `next` once before
    the first read, and does not refuse an iterator, a result or an answer of
    `return` that is no object;
  - `CountQueuingStrategy` and `ByteLengthQueuingStrategy` keep a
    `highWaterMark` as given, not as a number, need no argument, and make a
    `size` of their own, without a name, for each instance;
  - an asynchronous iterator's prototype is not of the standard's shape, and
    its `next()` followed by `return()` asks the source once where the
    standard asks twice (see KI-109);
  - the members kept for the library's own use, whose names begin with `_`,
    are seen on a controller's prototype, and a TransformStream's `readable`
    and `writable` are its own properties;
  - a program that replaces `Promise.prototype.then`, `getReader` or `call`
    sees the library use them, and `pipeThrough` takes an object made with
    the prototype of a ReadableStream for one.
- **Repro:** `new ReadableStream(null)` makes a stream; the standard's
  constructor throws a TypeError.
- **Status:** open.

### KI-112 A typed array's length ignores a getter of a subclass or of the prototype
- **Where:** `internal/vm/vm_property.go`, `getExoticNamed`;
  `internal/vm/typedview.go`.
- **Effect:** `length` is an accessor of `%TypedArray%.prototype`. A getter
  a subclass defines (`class V extends Uint8Array { get length() { ... } }`),
  or one put in its place on the prototype, is not asked by reads of the
  property: `v.length` and `Reflect.get` answer the array's own number of
  elements. Iteration goes by the elements and is right. It was so in the
  interpreter and with the JIT alike. An own property of the array named
  `length` is answered as defined.
- **Repro:** `class V extends Uint8Array { get length() { return 7 } }
  new V(2).length` is 2.
- **Expected:** 7, as in Node.
- **Status:** fixed. A read of the length takes the view's only where it
  would run a realm's own getter (`plainLength`), which the prototypes'
  validity cell says.

### KI-114 A script's memory measures more with the JIT on
- **Where:** `internal/vm/memory.go`, `generic`. The walk that measures a
  runtime's heap for `WithMemoryLimit` means to leave out what the JIT
  keeps, and stops at its state and at its code's entries. From the code of
  each closure it still reaches the description of the function's baseline
  code, and the counts and operand kinds recorded for the JIT; and from the
  runtime, the objects native code has ready for an object literal
  (`siteSamples`). Some small functions also have a register code record
  only with the JIT on.
- **Effect:** the same script measures more in a runtime with the JIT, so
  one near its limit may fail with `ErrMemoryLimit` a little sooner than
  without it. A program of 600 small functions measures 222,049 bytes more
  after each has run once, and 422,449 more once all are compiled, some 370
  and 700 bytes a function; before anything runs the difference is 49 bytes.
  Native code itself is not counted. v0.48.0 to v0.49.3 leave out the same
  and no more, by their source; they were not measured, nor was the version
  it began with sought.
- **Expected:** the same measure with the JIT on and off.
- **Note:** give a runtime with the JIT some room in its limit: a kilobyte
  for each function the script runs, by the figures above, and more for
  large ones, whose records grow with their code.
- **Status:** open.

### KI-115 Under a memory limit, what a function is done with counts until it returns
- **Where:** the registers of the functions under way, all of which
  `internal/vm/memory.go` counts.
- **Effect:** a value a function no longer uses -- a variable not read again,
  an argument of a call that has returned -- can stay in memory until the
  function uses its register for something else or returns, and counts toward
  `WithMemoryLimit`. A script whose functions wait for one another, each done
  with something large, can stop with `ErrMemoryLimit` though what it still
  needs is below the limit. The memory is really held, without a limit as
  well: no answer is wrong, and the limit is not passed. The interpreter and
  the JIT both do it; the JIT can hold more, since the interpreter reuses
  more of the registers of a call's arguments, so that a script near its
  limit may meet it with the JIT and not without. In v0.30.0 and after, and
  not sought before.
- **Repro:** with a limit of 64 MiB, `function f(n) { const b = new
  Uint8Array(8 << 20); const k = b.length; return n ? k + f(n - 1) : k }
  f(20)` stops with `ErrMemoryLimit`. It needs one buffer at a time.
- **Expected:** the answer, 176160768.
- **Note:** set a large value's variable to `undefined` once it is done with,
  or use the value in a function of its own that returns before the next
  call. With either, the example ends within the limit.
- **Status:** open.

### KI-116 A generator kept after its runtime is closed can hold the runtime's value stack
- **Where:** `internal/vm/reg_generator.go`. A generator that suspends takes a
  copy of its registers, and a register no longer in use can still hold the
  record of a call made there before, which points into the runtime's stack of
  values.
- **Effect:** a host that keeps a generator after it has closed the runtime
  can keep the stack's 4 MB too, for as long as it keeps the generator,
  suspended or finished: a stack a runtime where the runtimes were open at
  the same time, one for the process where each was closed before the next was
  made. No answer is wrong, and a host that keeps no generator of a closed
  runtime holds nothing.
- **Repro:** in each of several open runtimes, `function f(n, a) { return n
  ? f(n - 1, a) + 1 : a } function* g() { yield f(20, 1); yield f(20, 1);
  yield 3 }`, a generator of `g` stepped twice, then a second one, which the
  host keeps; then close them all. 4.3 MB a runtime stay, where 0.3 MB do
  with a plain object kept. In v0.49.3 and v0.50.0; v0.38.0 holds 0.3 MB.
- **Expected:** what a plain object kept holds.
- **Note:** take the values out of the generator and drop it before, or as,
  the runtime is closed.
- **Status:** fixed. The stack lies in the runtime's own memory, outside Go's
  heap, which `Close` gives back whatever a register says
  (`TestClosedRuntimesGeneratorHoldsLittle`).

### KI-118 Where the goroutine's stack cannot be read, a built-in's callbacks let go of nothing

- **Where:** `Runtime.mayCollect` (internal/vm/heap_noscan.go), in a program
  whose Go lays out a goroutine's stack in a way the engine does not know: one
  built with another compiler than Go's own or for an architecture the engine
  has no assembly for, or with a Go release that changed it.
- **Repro:** `QJS_NOSTACKSCAN=1 qjs -s x.js`, with
  `new Array(60000).fill(1).forEach(x => { new Array(20000).fill(x) })`.
- **Effect:** no collection runs from the built-in's start to its end, and all
  that its callbacks allocate stays: 9.6 GB here, where otherwise 40 MB are in
  use. Nothing bounds it but the memory limit and the heap's reserve, which end
  the script. A loop of the script's own is collected.
- **Expected:** what a callback let go of is freed while the built-in goes on.
- **Cause:** the built-in may hold references in Go variables, which only the
  stack's scan finds.

### KI-119 A debugger that shows a deferred module's namespace evaluates the module

- **Where:** `Runtime.DebugDescribe` and `Runtime.DebugProperties`
  (internal/vm), which the inspector describes a value with.
- **Repro:** a module `late.js` of `globalThis.ran = true; export const a = 1`,
  and `import.defer("./late.js").then(ns => { globalThis.ns = ns })` in a
  runtime made with `WithDebugger`; then, by the inspector's console, `ns`.
  `typeof ran` is `"undefined"` before and `"boolean"` after.
- **Effect:** to look at the value runs the module, with all it does. The
  program under the debugger goes on otherwise than without it.
- **Expected:** the namespace is described with its module as it was, as the
  other values that a look could change are. `DebugProperties` promises to run
  none of a script's code.
- **Status:** open; the same at d0a94013f.
