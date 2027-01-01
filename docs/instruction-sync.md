# Synchronizing instruction fetch on arm64

What has to be true before a thread runs code that another thread, or it itself
on another core, has just placed, and how `internal/jit` makes it so
(`fetchsync.go`). It serves both engines: the VM's JIT and the WebAssembly
engine place their code through the same arenas.

## The problem

Placing code writes it and flushes it (`flushCode`): `dc cvau`, `dsb`, `ic
ivau`, `dsb`, `isb`. That makes the caches of every core right, and drops what
the *writing* core has fetched ahead. It does nothing about instructions another
core has fetched already. Arm's manual (Arm Architecture Reference Manual for
A-profile architecture, ARM DDI 0487, issue N.a, section B2.7.4.2) says of them:

> The PE might have fetched the instructions from memory at any time since the
> last Context Synchronization event on that PE.

> In the absence of a Context Synchronization event, there is no limit on the
> number of times such an instruction might be executed without being refetched
> from memory.

What such a core holds is what the memory was when it fetched: a trap, zeros,
or a released function's code. Running it is a crash or a wrong answer. No such
failure has been seen, here or in the tests of Simner et al. ("ARMv8-A system
semantics: instruction fetch in relaxed architectures") but for one CPU's fault
and one anomaly under investigation.

No reader of ours synchronizes itself, and not all of them could:

| Reader | Loads the address from | Enters by |
|---|---|---|
| A runtime's goroutine, its own code placed on the spot | a Go field | an entry from Go, perhaps on another thread than placed it |
| A runtime's goroutine, code a worker placed | a Go field, at the install, on this goroutine | an entry from Go |
| Native handlers, a function's entry word | a word the same goroutine wrote | an entry of the handlers from Go, then a jump |
| WebAssembly, several threads on one module | the link table | an entry from Go, or **a call by native code already running** |
| Any native frame, after Go did something for it | its own return address | a return from Go, perhaps on another thread |

## The rule

Code is published -- its address stored where any reader may load it -- only
once

1. its bytes are written,
2. they are flushed, and
3. no core can hold an instruction fetched from its pages before the flush, or
   every thread of the process has had a context synchronization event since.

Then no reader needs anything, whoever it is. A thread that is not running, or
not yet made, has its event as the kernel starts it.

`Arena.place`, `placeApart` and `Reservation.Place` return code of the type
`flushed`, which holds what 3 still asks: 0, or the number of the
synchronization that must have finished. `Arena.synchronize` waits for it,
outside the arena's lock, once a batch. `flushed.run` alone gives the code out,
for `RawCode` and `SSACode` to be made of, and panics where it has not finished;
that check is in every build. If the system fails to synchronize, the code is
given back and the placing fails (`ErrUnavailable`), as where memory is refused.

## Pages that never ran

3's first half holds, on Linux, for pages that have never been executable, if
the flush comes *before* they are made so (`arenaMem.seal`). The manual, section
D8.4.4:

> If a memory region is execute-never at the current Exception level, then
> speculative instruction fetch from that memory region is prohibited.

So before the seal no core has fetched from there, and after it whoever does
finds the caches right. (The order is the same on amd64, where it costs
nothing.)

**A page that was executable is not such a page**, even with its translation
gone. Section D8.17 says of a complete TLB invalidation that "no new memory
accesses using the in-scope old translation information are architecturally
performed": new ones. What was fetched before stays fetched, by the two
sentences above, until the core's own event; and unmapping gives other cores
none. Linux says the same of its own mappings, where it follows the invalidation
with an `isb`, "Discard any instructions fetched from the old mapping"
(`arch/arm64/include/asm/tlbflush.h`).

What never ran is a fact the arena keeps (`ranPages`):

- a bit a page of each range, set by `arenaMem.protect`, the one place that
  makes a range's pages executable, and never cleared while the range is
  reserved: not by a release, a discard, a decommit, nor as the chunk becomes a
  spare;
- `rangesRan`, for the whole process: once any arena gives back a range that
  held code, the system may hand those addresses out again, so every range
  reserved later counts as having run, whole.

**Named remainder: other code of the process.** A host may unmap a library, or
another JIT's code, and the system may give an arena those addresses. We cannot
know. A stale instruction would then have to survive, in some core, from before
that unmapping, through our reservation, commit, write, flush and seal, with no
interrupt, system call or thread switch on that core in between. Nothing in the
architecture forbids that. A Go program without cgo unloads no code on Linux.

### On macOS

`MAP_JIT` memory can be mapped executable from the start, for every thread but
the one that has its write window open: then no page is ever fresh. So a range
is mapped readable and writable alone, and pages are made executable one run at
a time, as the first code in them is sealed: written, flushed, `mprotect`. The
argument is Linux's, and so are `ranPages` and `rangesRan`. XNU allows it:
`vm_map_protect` (`osfmk/vm/vm_map.c`) lets memory mapped for a JIT become
writable and executable at once, and refuses any later change of such pages.
Hence what differs from Linux:

- **A page stays executable for good.** Code placed in one later is written in
  the thread's window, while other threads run the code beside it, and waits.
- **Apple does not promise it.** The process tries it once, on a page it keeps
  (`executableLater`). Where that is refused, ranges are mapped executable as
  they are made, and all code waits. An ad hoc signed program under the
  hardened runtime with `com.apple.security.cs.allow-jit` alone was tried on
  macOS 26.5.2: the call works there too. Without that entitlement `MAP_JIT`
  itself is refused. (The JIT refuses hardened processes anyway,
  `policy_darwin.go`.)
- **The placing makes the first access** (`enterPages`), a write of a word that
  the page holds already. After `mprotect` the page table still says not
  executable, until a fault mends it. Where two threads fault at once, to run
  code there or to write more in a window, macOS 26.5.2 fails one with a bus
  error: `TestRunWhileWritten` ended so in each of 60 processes, and in none of
  60 with the write. Why is not known: the open source of XNU does not show it.
- **Pages are chosen for it.** Every wait visits each thread. So a placing
  begins on a page that never ran, the rest of the one before it left unused,
  while no more than a quarter of the arena's pages is left so (`leavesRest`);
  and chunks that never ran are taken before those that did, which are given
  back rather than kept as spares. The share bounds the cost: ten thousand
  functions of 1.8 KB take 24 MB, where packed they take 18, and with a page
  for each they would take 146. A program of ten functions takes one page
  more.

## Every thread synchronized

`arenaMem.syncFetch` numbers the calls. A flush that ended before a call began
is served by it, whoever made it: those who wait at once share one, each finding
as it gets the lock that the call it needs has finished.

**Linux:** `membarrier(PRIVATE_EXPEDITED_SYNC_CORE)`. It returns once "all its
running threads siblings have executed a core serializing instruction", and
architectures "are required to guarantee that non-running threads issue core
serializing instructions before they resume user-space execution"
(`include/uapi/linux/membarrier.h`); on arm64 that is the exception return. It
interrupts only the CPUs that run a thread of this process now.

**macOS:** `thread_get_state` of each thread of the task. It stops the thread
and waits until it is on no CPU (`thread_get_state_internal`, `thread_stop`), so
that it is switched in again before it goes on, and returns by an exception
return. WebKit does the same for its WebAssembly threads
(`Thread::barrierInstructionCache`). What this does to a host:

- **Every thread of the process is visited**, also those that run no Go. Each
  that runs is taken off its CPU for a moment. A thread with a deadline of its
  own, for audio say, is delayed by it at each placing: a host that cannot bear
  that runs without the JIT, or compiles before such a thread starts.
- `task_threads` gives a port right for each thread and a list in memory of its
  own; both are given back at each call.
- A thread that has ended meanwhile is no failure. The calling thread has not,
  so a call that reaches no thread at all is one.

**The hole on macOS.** The exception return is a context synchronization event
by default (`SCTLR_EOS`). XNU can be built for a CPU where it is not
(`ERET_IS_NOT_CONTEXT_SYNCHRONIZING`; which those are is not in the open
source). There a thread switch asks for an `isb` where the outgoing thread is of
the same address space (`osfmk/arm64/pcb.c`,
`machine_switch_pmap_and_extended_context`; `locore.s`). Where it is another
process's, the switch of page tables is left to do it, and no `isb` is in the
part of that which is open. For such a CPU the argument is not complete.

## The registration on Linux

A process registers once before its first `membarrier` of this kind. In a
process with threads that waits for `synchronize_rcu`: 3.4 to 7.6 ms on a
Neoverse-V3. Nothing waits for it that need not:

- It is asked for when a placing first meets pages that ran, on a goroutine of
  its own (`fetchSyncReady`), and when a range is reserved after one was given
  back. A process whose code all goes in fresh pages never registers.
- Until it is done, code goes in pages that never ran, if the arena has any
  (`arenaMem.avoids`): a placing that would join a page begins on the next, and
  a chunk that ran is not taken while others are free. The rest of the page is
  not used again.
- Only where there are none does a placing wait: a second runtime, made after
  one that ran code closed, that compiles within those milliseconds.

**What remains.** The call cannot be interrupted, and Linux reports a process
gone only when all its threads are. So a program that ends within the 3 to 8 ms
after the first placing that met such pages ends that much later. `Close` of a
runtime does not wait. Measured under WSL2 on amd64, with a build that
synchronizes there too, where the registration takes about 30 ms, 150 processes
each: `Close` 71 us at the median against 73 without the registration (compiles
on the spot), 228 against 324 (in the background); the process gone 39 ms after
`Close` against 2 and 5 ms. On arm64 the exit is not measured.

Counted with the same build on linux/amd64, compiling in the background, a
process a benchmark:

| Processes | Registered | Placings that waited for it | Placings in fresh pages | after a synchronization | Left unused, most in one process |
|---|---:|---:|---:|---:|---:|
| 7 small scripts, 3 times | 3 of 21 | 0 | 46 | 0 | 3 KB |
| V8's suite, 3 times | 3 of 24 | 0 | 765 | 0 | 299 KB |
| Octane | 7 of 15 | 0 | 1,577 | 40 | 304 KB |
| Are We Fast Yet | 14 of 14 | 0 | 417 | 2 | 3 KB |
| SSR | 1 of 1 | 0 | 85 | 2 | 5 KB |
| SSR, 20 fresh runtimes | 1 of 1 | 0 | 3,335 | 4,231 | 5 KB |
| Web Tooling | 1 of 1 | 0 | 3,354 | 3,555 | 30 KB |

In 7 of 10 runs looked at, a regular expression's code asked for it, placed on
the spot in the page of the one before; in the others code installed on the
program's goroutine, asm.js code, or a chunk used again. RegExp places 117 codes
while that machine's registration, 17 to 19 ms, is under way.
With 64 KB pages each of those would take a page, up to 7 MB in such a program.

## Where it is refused

Only arm64 Linux asks (`membarrierRefusal`): amd64 needs no call, and macOS has
nothing to refuse. `membarrier` without this command is a kernel before 4.16,
whose arm64 configuration first has it (`ARCH_HAS_MEMBARRIER_SYNC_CORE`), or
gVisor, whose `sys_membarrier.go` has no case for it. A seccomp filter may
refuse the call; Docker's default profile allows it.

There no native code is placed at all, by `executablePolicy`
(`policy_linux_arm64.go`), as on macOS under the hardened runtime, and the
interpreter runs everything, its native handlers included. That is the one place
that decides it.

`MEMBARRIER_CMD_GLOBAL`, which Wasmtime falls back to, promises memory
ordering, not a serializing instruction. Visiting each CPU by
`sched_setaffinity` is not sound in a sandbox that only pretends to.

## What it costs

How often it is asked for, counted on linux/amd64 with the build that
synchronizes there too, compiling on the spot, all of a suite's benchmarks in
one process:

| | Synchronizations | Pages sealed |
|---|---:|---:|
| V8's suite | 190 | 234 |
| Octane | 1,286 | 2,086 |
| Web Tooling | 6,476 | 10,771 |

A Neoverse-V3 with Linux 7.0, four CPUs, 4 KB pages; medians of two passes:

| | |
|---|---:|
| `membarrier`, 0 to 64 other threads asleep | 0.20 us |
| with 1, 2, 3 threads running | 2.1, 2.3, 2.6 us |
| A page made writable, written, made executable again | 3.9 to 8.1 us |
| The registration, once a process | 3.4 to 7.6 ms |

Many running threads on many cores are not measured: the call interrupts each
CPU that runs a thread of the process, and there were four.

On an Apple M5 Max a wait takes 16 us at the median in a process of 6 threads,
38 beside 2 busy goroutines and 190 to 300 beside 8, with single ones of 10 ms.
That is why code goes on pages that never ran there. One short run of the call
alone, the machine in light use:

| `thread_get_state` of all, median, other threads: | 1 | 4 | 16 | 64 |
|---|---:|---:|---:|---:|
| asleep | 4.1 us | 6.9 us | 17.6 us | 47.4 us |
| running | 11.5 us | 35.7 us | 706 us | not measured |

The last figure is the weak case: a process with 16 running threads pays 0.7 ms
a placing, and every thread is stopped for it. The collector's workers are such
threads while it marks. By these figures Web Tooling's synchronizations would
take 17 ms on that Linux machine with three threads running.

On the M5 Max, Octane, a process a run, against the same build with no wait at
all (twelve rounds in turns on the spot, twenty in the background; the median of
the times, and the median of the rounds' differences):

| | on the spot | in the background |
|---|---|---|
| every placing waits, as before | +4.1 %, +2.8 % | +5.2 %, +4.6 % |
| pages that never ran, a quarter left unused | +0.2 %, -0.8 % | +2.6 %, +1.8 % |
| the same without its waits | | +1.5 %, +0.9 % |
| a page for each placing, executable from the start, no wait | | +1.1 %, +0.7 % |

On the spot 206 placings of 1,509 are left that wait, 4.6 ms where it was 32.
In the background it is 113 on the runtime's thread, 2.0 ms, and 162 on the
compiler's, 7.8 ms, where it was 173 and 1,347, 3.6 and 67 ms. So of the 2 %
left there about half is these 275 waits, and the rest that the code lies on
more pages, as the last line's does; these shares are about as large as the
noise, 1 % either way. Web Tooling's 6,500 waits are 2,600: it uses its 128 MB of addresses
up, and chunks used again wait.

The memory, by a replay of each program's placings: Octane holds 2.2 MB more
code at the mean and Web Tooling 7.1 MB, 0.5 % and 0.8 % of their processes'
400 and 890 MB. The footprints the system gives differ by less than two runs
of one build do. Web Tooling's resident memory grew more, from about 940 MB to
980: probably pages given back (`MADV_FREE_REUSABLE`), which stay resident until
the system wants them, but that is not proved.

## Other ways

- **The reader synchronizes**: an `isb` at each way into native code, 8 to 11 ns
  at 22 places, 17 million times in Web Tooling. It misses WebAssembly's links
  that running code loads. With a mark compared instead (0.87 ns, nothing on an
  M5 Max) the mark must belong to a thread, as only a thread's synchronization
  is carried along when it changes CPUs. On macOS a thread has a slot for it
  (`TPIDRRO_EL0`), and that is what a program that compiles while many threads
  run would get; Go sets no thread register on Linux without cgo.
- **Released chunks made fresh**: one synchronization as a chunk that ran is
  made a spare would serve all code placed in it later. It saves a call of
  0.2 to 2.6 us beside `mprotect` calls that cost more.
- **V8** (b3a4945) has no thread wait. An optimized function's code is made on
  the isolate's own thread (`OptimizedCompilationJob::FinalizeJob`), whose
  flush ends in an `isb`. WebAssembly's threads may run the code before a
  while longer, which stays until it is collected
  (`wasm/jump-table-assembler.h`).
- **WebKit** (1e2590c) has both sides. For JavaScript the thread that installs
  a worker's code passes an `isb` (`DFG::JITFinalizer::finalize`). For
  WebAssembly a module's entry gates wait for every thread that runs it, by
  `thread_get_state`, once; a new tier rewrites a gate's direct branch, and a
  thread sent to new code by an address passes an `isb` of its own
  (`CalleeGroup::tryCreateEntryGates`).
- Both have one thread run a runtime's JavaScript, unless the host moves it. A
  goroutine may go on on another without entering the kernel, so here neither an entry from Go nor a
  return to native code is an event. The reader's side for a runtime's own
  code is then the mark above, by thread
  ([internal/jit/README.md](../internal/jit/README.md)).
- **Wasmtime** flushes and calls `membarrier` on arm64 Linux, and has nothing for
  macOS. **Linux** interrupts every CPU after a flush of its own
  code, "so that they undergo a context synchronization event"
  (`arch/arm64/include/asm/cacheflush.h`).

## amd64

Nothing is done. Intel's manual (vol. 3A, 14.6) has the hardware do it: a write
to a prefetched instruction invalidates the prefetch queue, and a write or a
snoop of a decoded one the trace cache. Its rule for cross-modifying code
(11.1.3), a serializing instruction on the other processor, is for "the
currently executing code segment of a second processor", and it is the letter of
that rule we do not follow where a chunk is used again. AMD's manual has not
been read. arm64 Windows has no JIT.

## What holds it

No test can show the fault itself. What is held:

- the panic of `flushed.run`, above; `TestFetchSyncLeftOut` leaves the call out
  after each kind of placing;
- under the `quickjs_verify` tag, on amd64 too (`fetchcheck_on.go`): a record of
  its own, by address for the whole process, of every page made executable and
  every byte flushed before that. A placing that goes without a synchronization
  panics unless its pages were made executable once, by it, and its code was
  flushed before. `TestFreshPages` makes each of the two mistakes and expects
  the panic; checks every kind of placing, before the system is ready and after;
  and gives a range back and reserves another at the same address;
- `TestFetchSyncShared` and `TestFetchSyncAtOnce` count the calls,
  `TestFetchSyncFails` has the system refuse.
