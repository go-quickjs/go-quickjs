# The engine heap

The JavaScript engine keeps what scripts make in a heap of its own
([internal/heap](../internal/heap)), in pure Go, with its own collector. This
document says how it works. [writing-vm-code.md](writing-vm-code.md)
has the rules in the form in which one writes code by them;
[jit-design.md](jit-design.md#the-engine-heap-and-its-collector) says why this
collector was chosen and what it gained. The WebAssembly engine's objects are
Go's still, and a collection here [walks through them](#webassembly).

## Contents

- [Overview](#overview): the idea, a figure, the words used
- [Values and references](#values-and-references)
- [The cage](#the-cage)
- [Layouts](#layouts)
- [Allocation](#allocation)
- [What native code may assume](#what-native-code-may-assume)
- [References outside the heap](#references-outside-the-heap)
- [Roots](#roots): the value stack, native frames, Go's stack and memory
- [The write barrier](#the-write-barrier)
- [Collection](#collection)
- [Public values](#public-values)
- [Shapes, atoms, caches and compiled
  code](#shapes-atoms-caches-and-compiled-code)
- [WebAssembly](#webassembly)
- [Closing a runtime](#closing-a-runtime)
- [Buffers](#buffers)
- [Statistics](#statistics)
- [Profiles](#profiles)
- [The memory limit](#the-memory-limit)
- [Checking the collector](#checking-the-collector)
- [What is open](#what-is-open)
- [What is not built](#what-is-not-built)

---

## Overview

### The idea

Go's allocator, its write barrier and its marking set a floor under what an
object of Go's costs, and a value that refers to one takes 16 bytes, because Go
has to see the pointer in it. So the engine's objects lie out of Go's sight, in
memory the engine maps from the operating system. A value is 8 bytes. An
allocation is an addition and a compare. The engine's collector finds what is
alive; Go's never looks there.

Two things follow, and most of this document is about them:

1. **Go does not keep an engine object alive.** Whatever refers to one from
   Go, a field, a local, a captured variable, must be known to the engine's
   collector or be gone when it runs.
2. **The heap does not keep a Go object alive.** Whatever Go data an engine
   object needs is kept in a table on the Go side, and the object names its
   place there.

The collector is StickyImmix: a generational mark-region collector that moves
nothing. Memory is freed by lines of 128 bytes. The mark an object got stays,
and says that it is old. The program stops for a collection, which is one
goroutine, the one that runs the runtime's JavaScript: a pause grows with one
runtime's heap, and no other runtime notices. Background compiles go on; they
read no object.

`internal/heap` owns the mapped memory, blocks, marking, sweeping, the
remembered set and the table of Go payloads. It knows nothing of the VM, which
registers how its structures are traced; `internal/vm` imports it in
`aa_imports.go`, for the layout lock. It has memory files of its own for every
target the project builds (`TestHeapBuildsEverywhere`), since those of
`internal/jit` are built only with the JIT.

### The figure

```
      Go's heap                                the cage (mapped memory)
+------------------------------+        +-------------------------------------+
| public values                |        | immortal pages, read-only           |
|   RootCell, slot table       |--Ref-->|   "" "a" "b" ... "undefined" ...    |
|                              |        +-------------------------------------+
| records                      |        | blocks of 32 KB, lines of 128 B     |
|   shapes, templates, realms, |--Ref-->|   objects, arrays, functions,       |
|   modules, code              |<--no.--|   cells, element stores, strings    |
|                              |        +-------------------------------------+
| externTable                  |        | large objects, more than 8 KB,      |
|   Go payloads: what the      |<-addr--|   on pages of their own             |
|   functions share, promise   |--Ref-->|                                     |
|   state, buffers             |        |                                     |
| job queue, compile jobs      |--Ref-->| value stack                         |
+------------------------------+        +-------------------------------------+

--Ref-->  a reference; the engine's collector must know of it
<--no.--  a record's number
<-addr--  the address of a slot of externTable, which never moves
```

### A value's life

1. Code asks for 32 bytes. `cursor` moves up by 32; the object is *young*.
2. It is stored in an older object. The [write barrier](#the-write-barrier)
   puts the older one on a list, the *remembered set*.
3. After 4 MiB of allocation a *minor collection* is due, and runs at the next
   safepoint. It marks from the [roots](#roots) and from the remembered
   objects, and stops at every old object. What it reaches becomes old, where
   it lies.
4. Lines with nothing marked in them are free for new objects.
5. When the bytes in use are two to three times what the last one left, a
   *major collection* marks everything from the roots, old objects too.

### Glossary

| Word | Meaning |
|---|---|
| **cage** | The address range a runtime reserves for its heap. |
| **`Ref`** | A 32-bit reference: the offset from the cage's base, in units of 8 bytes. |
| **block, line** | 32 KB and 128 bytes. Memory is freed by the line. |
| **young, old** | Made since the last collection; survived one. |
| **bytes in use** | What the marked lines, the large objects, the payloads and the records take. |
| **live bytes** | The bytes of the objects that the last major collection marked. |
| **minor, major** | A collection that takes old objects for alive; one that marks everything. |
| **live color** | The mark that old objects carry now. It alternates at each major collection. |
| **logged** | Header bit: a write to this object need not be recorded (again). |
| **remembered set** | The old objects written since the last collection. |
| **card** | 64 slots of a large element store, with one bit that says "written". |
| **`ValueArray`** | The object that holds an array's elements. |
| **`PropStore`** | The object that holds properties which outgrew their object. |
| **payload** | Go data that belongs to an object, in a slot of `externTable`. |
| **record** | A Go structure the heap names by number: shape, template, realm, module, code. |
| **template** | What the closures made from one function expression share: code, constants, inline caches. |
| **cell** | The home of a captured variable. |
| **safepoint** | A place where a collection may run. |
| **`noGC`** | A count; above zero no collection runs. |
| **value stack** | The registers of all running frames, in one array. |
| **high water** | The highest slot of the value stack used since it was last lowered. |

---

## Values and references

### The 8-byte value

A `vm.Value` is a `uint64`. All bits zero are `+0.0`, which keeps Go's zero
`quickjs.Value` the number 0 ([value.go](../value.go)). A slot that must not
read as 0 is therefore written with `Undefined` or `Uninitialized`.

| Bits | Kind | Notes |
|---|---|---|
| `0x0000_0000_0000_0000 .. 0xFFF7_FFFF_FFFF_FFFF` | float64 | `v < 0xFFF8_0000_0000_0000`, one compare. The one NaN is `0x7FF8_0000_0000_0000`. |
| `0xFFF8_0000_0000_0000` | reserved | Never made: the NaN x86 gives, which nobody made canonical. |
| `0xFFF8_0001_0000_0000` | `Undefined` | |
| `0xFFF8_0002_0000_0000` | `Null` | |
| `0xFFF8_0003_0000_000{0,1}` | `Bool` | false, true |
| `0xFFF8_0004_0000_0000` | `Uninitialized` | a binding not yet initialized |
| `0xFFF8_0005_xxxx_xxxx` | reserved | Never made. |
| `0xFFF8_0006_0000_0000` | `DeletedKey` | a deleted entry of a `Map`, `Set` or `WeakMap` |
| `0xFFF8_0007_xxxx_xxxx` | `RecordNumber` | internal: a [record](#records). 3 bits name its table, 29 are its number. Not a heap reference: the collector marks the record. |
| `0xFFF8_0008_0000_0000` | `Hole` | a hole of a dense array |
| `0xFFF9_0100_xxxx_xxxx` | `Object` | Every heap reference has `v >> 48 == 0xFFF9`, one check. The low half is the `Ref`. |
| `0xFFF9_0200_xxxx_xxxx` | `String` | of any kind |
| `0xFFF9_0300_xxxx_xxxx` | `Symbol` | |
| `0xFFF9_0400_xxxx_xxxx` | `HeapBigInt` | a BigInt outside the short range |
| `0xFFF9_0500_xxxx_xxxx` | `Accessor` | internal: a getter and a setter |
| `0xFFF9_0600_xxxx_xxxx` | `Cell` | internal: a cell |
| `0xFFF9_0800_xxxx_xxxx` | `ElemsRecordSlot` | internal: an object's values under a few index keys, in a `RecordWord` object |
| `0xFFFA_0000_xxxx_xxxx` | `VirtualWord` | internal: an object that native code left unmade, by its home and its number of fields. Only in the description of an [exit](#maps-of-native-frames) and in the words an exit is given; never in a slot a collection scans. |
| `0xFFFC_0000_0000_0000 .. 0xFFFF_FFFF_FFFF_FFFF` | `ShortBigInt` | 50 bits, signed: -2^49 to 2^49 - 1 |

Pointers cannot be kept in the 48 or so bits a NaN leaves: an address may
have 57. Hence offsets.

**Numbers have one form**, the float64: "is a number" is the one compare, and
a number's bits are its float's. An integer has no form of its own, which every
reader of a number would have to tell apart. `===`, `Object.is` and the hash of
a `Map` or `Set` key still treat `0` and `-0` as each asks.

**NaN is made canonical where a float becomes a value:** reads of a `DataView`
and a typed array, WebAssembly results, values a host encodes, results of
native code, and what a deoptimization rebuilds. A copy from buffer to buffer
keeps the bytes (`TestHeapNaNBoxIngress`).

### References

```go
const refShift = 3 * is64Bit // 3 on 64-bit: 2^32 * 8 B = 32 GiB; 0 on 32-bit
// addr = heapBase + (uint64(ref) << refShift)
```

`Ref(0)` is null. `heapBase` is a full `uintptr` and may lie anywhere; no value
holds upper address bits. Addresses of memory outside the cage, a buffer's
bytes or a payload's slot, are full words in their objects and never go into a
value.

In this document a system is 64-bit or 32-bit by its addresses. WebAssembly's
have 32 bits, though a word of Go's has 64 there: its heap is laid out as on 386.

### How Go code reaches the heap

Go code never turns a computed integer into an `unsafe.Pointer` (`go vet`'s
`unsafeptr`), and never does arithmetic on a `uintptr` into Go's heap.

- **64-bit:** by `unsafe.Add(cageBase, off)`.
- **32-bit:** `heapBase` is 0, `refShift` is 0, and a `Ref` is the address.
  The heap is many chunks that do not adjoin. Go reaches each from the first
  mapping, a page the runtime keeps until it closes:

  ```go
  unsafe.Add(firstChunk, int(ref-firstChunkAddr))
  ```

  `checkptr` accepts it: a result outside Go's heap, stacks and data has no
  Go object to stay within. It goes past the letter of the `unsafe` rules,
  which speak of one allocation, so it has a test (`TestHeap32BitSingleBase`).
  It costs one addition a field. A search in a table at each access would make
  the Go handler table, the only interpreter on 386 and arm, several times
  slower.

`Heap.Ptr` does this for a `Ref`. Package vm's hot paths keep a copy of the
base beside the runtime (`heap.Refs`), which saves the loads of the heap and
its cage at each object: a header is read once and handed on
([heap_ops.go](../internal/vm/heap_ops.go)). A payload's bytes are read through
the object's slot of `externTable`, never from an address an object caches for
native code.

On 32-bit a sorted directory of the mappings (`mappingDir`) serves the
verifiers, which check each `Ref` they meet: it refuses an address below an
entry's base before it subtracts, and compares sizes so that no sum can wrap
(`TestHeap32BitMappingDir`). Ordinary access does not use it.

---

## The cage

### Reserving and committing

Each runtime on a 64-bit system reserves one range of addresses, which costs no
memory until it is used: 32 GiB, all a `Ref` can reach. A runtime made while
more than 512 are alive reserves 16 TiB divided by their number, so that
thousands fit 47 bits (`TestHeapDefaultReservation`). On 32-bit there is no
reservation: chunks of 512 KB are mapped as they are needed, each with one block of
32 KB more to align it. A heap of 1 GiB takes 1.06 GiB of addresses so, and 1.13 on
Windows, which gives them out by 64 KB. All runtimes of a process share 2 to 4 GB of
them, of which a small one takes 2.8 MB: its stack and one chunk. Addresses that
Go's heap has once had stay Go's, which gives the memory behind them back and the
addresses never: a host whose own heap was large leaves the scripts' that much less.

32 GiB are the most one runtime's engine heap can have; buffers lie outside. A
wider `Ref` would not fit the 4-byte fields of the [layouts](#layouts).

A cage of 8 GiB or more reserves 4 GiB beyond its size, for [the place it
begins at](#the-goroutines-stack) (`cageBase`): 36 GiB for a runtime without a
limit, 18 TiB for 512 of them, and for thousands at most 24 TiB of the 128 that
47 bits have.

- `heapBase` is aligned to 64 KB, so `addr &^ 0x7FFF` is the block's header.
- Blocks are taken from the cage's low end, large objects from its high end.
  No object lies past reference 0xFFF0_0000 (`objectsEnd`), which are the high
  halves of all values that are no numbers: a scan of [the goroutine's
  stack](#the-goroutines-stack) would take these for references.
- Memory is committed and given back in chunks of 2 MB (512 KB on 32-bit), never by
  the block: on Linux that would use up `vm.max_map_count` at about 1 GiB, and
  Windows reserves by 64 KB. An idle chunk, like a large object's span, is
  given back with `MADV_DONTNEED` on Linux, which leaves it accessible, since
  memory of other rights would be a mapping of its own; by mapping it anew on
  macOS and the BSDs, where `madvise` frees pages at the system's leisure and
  the old contents may be read again; and with `MEM_DECOMMIT` on Windows,
  where `MEM_RESET` keeps the commit charge. Where the system refuses, the
  memory stays the heap's: a chunk's blocks are free blocks still, and a span
  is kept warm, to be cleared as it is taken again.
- What a collection finds idle is not all given back, since the system clears
  each page it gives anew. A major one keeps free blocks for the nursery, or
  for twice what lives if that is more; either kind keeps as much memory of
  dead large objects as was allocated of them from one major collection to the
  next (`Heap.warmLOS`), so that a script that makes a string of 16 MB again and
  again has it in one place, and the steps by which an array grows, most of
  which die old, lie ready for the next array. With marks in steps it is twice as
  much, by the larger of the last two such spans: collections come sooner there and
  not evenly, and the pieces too small for the next object lie unused
  (`TestGrowingArrayTakesWhatDied`, `TestWarmGoesByTwoSpans`). Each is 128 MB at most, and
  what stays was committed before. Under a memory limit, near
  the host's `GOMEMLIMIT` and where the heap collects to be left alone
  (`Heap.CollectAll`), it keeps the first nursery's 4 MB at most, and in the
  last case the tables' spare room on Go's heap goes too
  (`TestCollectAllGivesBack`, `TestLargeObjectsMemoryIsUsedAgain`,
  `TestGrownObjectsMemoryIsUsedAgain`, `TestRuntimeGCAfterAPeak`).
- The last step of a mark in steps gives nothing back, since each piece is a call
  of the system: up to 160 of them were more than a millisecond of the longest
  pauses. What is not to be kept stays committed, with the rest, and is allocated
  from as that is; each minor collection after gives back 8 MB of it at most, where
  what lay side by side is one piece ([lateback.go](../internal/heap/lateback.go),
  `TestLastStepLeavesPagesToMinors`, `TestLatePagesAreUsedFirst`). Where memory is
  short, or the heap is to be made small, all of it goes at once
  (`TestLatePagesGoAtOnceWhereMemoryIsShort`).
- A major collection at a stroke leaves them no such work, since one is made as a turn
  ends, after which the host may not call again. What it has too much of dead large objects
  another goroutine gives back, 8 MB at a time (`trimAside`, `TestTrimmedAside`): the
  system takes a millisecond or more for each, and a script that dropped arrays of 8 MB
  had waited for 160 MB of them in a turn. Where memory is short it waits as before.
- What is kept of the large objects goes back also where the runtime is no
  longer called, and so collects nothing. After each cycle of Go's collector, of
  which a process that does nothing makes one every two minutes, the goroutine
  of the cleanups looks at the heaps that keep such memory (`lookAtWarm`), and
  gives back what its heap has not touched for ten seconds. This and the piece
  before are all that another goroutine does to a heap while the host may be in it
  (an [idle collection](#a-collection-while-the-host-is-away) has it alone): the list
  of these spans has a lock, no object lies in them, and what else there is to
  account for waits for the heap to look for room or to collect (`settleWarm`,
  `TestIdleWarmMemoryGoesBack`, `TestWarmMemoryGivenBackInUse`).
- A chunk's blocks are made one by one as they are first used, the lowest
  first (`Heap.makeBlock`), so that a heap of a few blocks writes no header
  of the others, sweeps none and takes no memory for them
  (`TestUnusedBlocksAreNotTouched`).
- A closed runtime's cage serves the next runtime where its heap was small:
  one chunk, 16 blocks of it used at most. The blocks are cleared, and the
  pages of the large objects and of the value stack given back, first. The
  process keeps eight such cages at most, 4 MB, and releases one that two cycles
  of Go's collector have found unused
  ([cagestore.go](../internal/heap/cagestore.go)).
  A heap with [checks](../internal/heap/gc_checks.go) on releases its cage, so
  that a reference used past its runtime's end faults.
- Where there are no such calls, a heap's memory is Go's. On WebAssembly, whose
  memory only grows and is used though nothing touches it, a heap takes chunks
  of 512 KiB there as it needs them, and lets go of an empty one, which Go's
  collector then frees: an idle runtime takes 5.2 MB, of which the value stack
  is 4. On AIX and Plan 9 the cage is one block of 256 MiB, all allocated at
  once.

### When memory runs out

- **The address space is small** (a tight `RLIMIT_AS`) or the reservation
  fails: the cage takes at most half of what the process may still map, or half
  of the first size the system gives, down to 64 MiB, since Go's heap and other
  runtimes need the rest. A cage smaller than asked for is a limit of that
  runtime, and `Heap.MemoryStats().ReservedAddressBytes` shows it.
- **Every try fails,** or the runtime's setup fails after it: release all that
  was mapped. [`quickjs.New`](../quickjs.go) and
  [`vm.New`](../internal/vm/init.go) return no error, so they return a
  runtime that holds `initErr` (`noHeapError`), which is `ErrMemoryLimit` to
  `errors.Is` and wraps the system's error, if there is one. Each of its
  methods that returns an error returns that one, but those that only read
  source; constructors of values return the zero `Value`, as those of a closed
  runtime do; `Close` returns nil (`TestNoMemoryForARuntime` calls them all).
  What the standard library installs asks first (`hostaccess.Usable`).
- **A running cage is full,** or too broken up for a request, or a 32-bit
  chunk cannot be had. The code that allocates may hold what no root names,
  and much of it has no way to fail, so that an error returned to it would be
  lost. There is one path instead (`Heap.spaceSpent`). An eighth of the cage,
  64 MiB at most, is its *reserve*. The first allocation that finds no room
  beside the reserve opens it and is served from it, and a safepoint is due
  (`TestReserveOpensOnce`). There the VM releases [values the host has
  dropped](#values-a-host-has-dropped) and runs a major collection, which gives
  back every empty chunk. Where that does not do and the host has been given
  values, Go collects, and what the host dropped goes with a second one
  (`TestDroppedGoAtTheReserve`). The reserve closes if twice its size is free
  then, and the script goes on; if not, or if `noGC` is above 0 and nothing can be
  collected, the script is stopped with `ErrMemoryLimit`, and the runtime
  serves the next one (`TestHeapSpentEndsTheScript`), before which it collects:
  once that one runs, its frames on Go's stack, which is scanned word by word,
  lie where those of the script before did and still name what it had.
- **The reserve is spent too,** or the system refuses to commit a page: the
  allocation panics with `ErrMemoryLimit`, which the guard of the host's call
  recovers (`EntryGuard.ExitTo`). The call returns `ErrMemoryLimit`, the
  runtime is closed, since its invariants may not hold, and the process goes on
  (`TestHeapCommitRefused`). A heap without the VM's hook returns the error;
  existing objects are unharmed (`TestHeapCageExhaustion`).
- **A table of [records](#records) has given its last number,** which a `Value`
  has 29 bits for. Its last 4,096 are a reserve like the cage's, opened, closed
  and spent in the same way (`Heap.recordsShort`): a script that keeps as many
  layouts is stopped at a safepoint with `ErrMemoryLimit`, one that comes to
  none before the very last ends its runtime, and no number is given to two
  records (`TestRecordNumbersEndTheScript`).
- **An allocation of a size the script chose** (`reserveMemory`,
  `reserveElems`) that the cage cannot hold stops the script before it is made.
- **On 32-bit** there is no cage, but the chunks and large objects a runtime
  maps come to 1 GiB at most (2 GiB on WebAssembly), or to half of the address
  space where that is less: the rest is Go's, whose allocator ends the process where it finds none.

### Runtimes stay apart

A `Ref` says nothing about its runtime, and the system may give an unmapped
address to another. So every value from outside is checked for its runtime
and for that runtime being open.

### Immortal pages

`""`, the 256 single-character strings, the strings `typeof` answers, two
symbols the engine keeps things under on host objects, and the empty object
that caches use for "absent" never die. They have their hash filled in, the
color *immortal* and `logged = 1`, and lie on read-only pages.

**Every 64-bit cage has its own copy, at the same fixed offset.** A `Ref`
counts from its own cage's base, so one copy for the process could not be
named from two cages. With a copy in each, an immortal's `Ref` is the same
constant everywhere, and comparisons, native code and the generated handlers
need no special case. The process builds the image once. It holds only
offsets, so a new runtime copies it and protects the pages; nobody writes to
them again. One memory object mapped into every cage would save the copy and
need different code on three systems.

**On 32-bit one copy serves the process,** since a `Ref` is an address there.
Its `Ref`s are set once at start: a fixed low address cannot be relied on
(`TestHeapImmortalAcrossRuntimes`).

### Who keeps the mapping

An address into the cage does not keep the `*Runtime` alive for Go. If a host
drops its runtime during the last native call or borrowed read, Go could run
the cleanup that unmaps the cage under it; `noGC` does not hold Go's
collector. So:

1. A heap owns a `*mappingOwner` in Go's heap, with a `mappingSet` that lists
   every mapping: the cage, large objects, 32-bit chunks. The set does not
   refer to the heap or the runtime.
2. `runtime.AddCleanup` on the owner releases the set. So does closing. Both
   call `mappingSet.releaseAll()`, which does its work once.
3. Whatever touches mapped memory, entries to the VM and native code, borrowed
   strings, helpers of the heap, holds the owner and calls
   `Heap.KeepAlive` after the last access or the native return
   (`TestHeapMappingOwnerLiveness`).

### When its addresses go back

An address the system has back may be Go's next. If Go's collector then comes
upon a pointer from before, that is one into its own heap, to an object that is
free or was never made, and it ends the process. Clearing the last pointer is
not enough while it marks: the store that clears one hands the old pointer to
the collector, which looks at it later, and what it has read before is with it
still. So [`internal/addrwait`](../internal/addrwait/addrwait.go) has addresses
wait. By what they were:

| Memory | Pointers there are to it | Its addresses go back |
|---|---|---|
| a 32-bit chunk, a large object on 32-bit | in frames alone, for as long as a function works on it | at once, or, where Go marks, as that mark has ended |
| a 32-bit heap's anchor page, a value stack, a 64-bit cage | also in the runtime, the states of the interpreter, the JIT's contexts: all cleared by closing | as a mark that began afterwards has ended |

The pages of what waits go back at once. The first row is a rule for the code:
**no structure has a pointer or a slice into a chunk or a large object.** What
says where they are, `cageChunk`, `blockMeta`, `losEntry`, has the address as a
number, and a pointer is made of it where it is used (`memAt`, `blockMeta.ptr`).
Without that rule every chunk would wait for a whole mark. One list is excepted: what
a measurement of the memory has yet to visit ([the memory limit](#the-memory-limit)),
runs of values, by pointers. No memory goes back while one is under way. As it ends,
by a panic too, the list is cleared to the end of its room (`memoryMeter.letGo`), and
so is each array that the list has outgrown (`memoryMeter.run`, by which alone it
grows): `append` leaves the old one as it was, dead and with its pointers, and a mark
may be led to it by chance (`TestMeterLeavesNoPointer`). A closure that is a
function's own has nothing of what the function captures until its typed code is
linked, and then the numbers for itself, not a slice into the function
(`Runtime.takeCaptures`). The second row holds for
a runtime that is dropped and not closed too, and for one whose making failed. Its rule:
**what has a pointer into the value stack is cleared before the stack goes back**, what
a panic left as well, so the runtime knows each such thing for as long as it lives. The
states of the frames that Go's handlers run are made in blocks, with those of the frames,
and not one by one (`Runtime.makeStates`, `forgetStates`,
`TestLeftFramesHaveNoPointerToStack`).

- *A whole mark* is needed where structures had the pointer: something dead that
  no list leads to may have a copy. A dead object is not
  marked, but a word of a frame may lead there by chance; what the mark finds
  dead is swept before the next begins.
- *Nothing waits after its mark.* What waits is looked at as each of Go's cycles
  is counted, as more is given back and as a mapping is made. No goroutine stays
  for it, and no cycle is begun, but where the system refuses a mapping while
  something waits: then a whole one is run, and the system asked again
  (`TestHeapsInTurnsWhileGoIsQuiet`). So it is where nothing waits but the
  process has other runtimes, which a host may have dropped: what they had is given
  back, or the mapping is made of it (`TestRefusedRuntimeHasTheDroppedFound`). For a
  heap that grows such cycles have a tenth of the time at the most, where nothing
  waits and no runtime is made between them (`refusedCycle`). On 64-bit a mapping is a runtime's
  cage: where the system refuses the memory for a part of it, as Windows does
  once all processes have as much set aside as there is, no cycle is run, and the
  heap has the refusal. None is run within a collection of the
  heap, nor on Go's goroutine for cleanups or finalizers: the refusal stands
  there. That who asks for memory has no lock, for which others would wait as
  long, is looked at in the tests' builds alone (`gopace.CheckLocks`).
- *Go's heap needs addresses too*, and ends the process where it gets none. So
  a heap's next mapping is made of a range that waits if one fits. Where none
  does and more than 128 MB wait on 32-bit, or an eighth of a smaller space,
  the mapping waits for the end of the mark that runs, and the script that needs
  it stands still for as long as that takes (`TestGoHeapBesideWhatWaits`): no
  limit of the engine's ends it, and it lasts what is left of the mark. The longest
  in 20 runs of that test was 179 ms, beside a chain of four million pointers, which
  Go's collector follows one by one, on a Ryzen 9 9950X3D2.
- *Many runtimes closed one after another* have more wait: a value stack each on
  32-bit, a cage's addresses on 64-bit. On 32-bit Go's heap may want them next, and
  runs no cycle for them. So one is asked for as more than those 128 MB wait; once it
  has ended, another, if an eighth of that was given while it ran (`askIfOver`). Dropped
  runtimes are found by a cycle's mark and give what they had while it sweeps, when no
  other can be asked for: what waits is looked at again as each asked-for cycle is over
  (`gopace.EachOver`, `TestDroppedHeapsGoThoughFoundLate`). The
  `Close` that passes the bound waits for it, for a tenth of a second at the most, and
  so does the one after which no runtime is left, if more than the bound was given
  since there was none before and an eighth of it waits still (`Await`). A host that
  makes, uses and closes one at a time has each made of what the last had, and neither
  asks nor waits. On 64-bit what waits goes with Go's next cycle, whenever that is, and
  no `Close` waits (`TestCloseWaitsWhereAddressesAreFew`).
- *Go is left room.* On 32-bit a mapping is refused, as if the system had, unless
  64 MB of addresses are left in one piece beside it (`roomForGo`,
  `TestGoIsLeftRoom`), or a sixteenth of what the heap may have in a smaller space:
  without any Go can neither begin the thread that its
  collector asks for nor grow its heap, and the process ends where the engine would
  have had an error. They are reserved and released again at each mapping, two calls
  of the system. In between they are not there for anyone else: another heap would be
  refused as if they were gone, so heaps map memory one after the other (`roomLook`,
  `TestHeapsLookForRoomInTurn`), each waiting for four calls of the system at the most
  of each before it, and for no cycle of Go's, which is run with the lock given back.
  Go's own heap does not know of the lock. It could be refused in that moment, if it
  asks for more just then and there are no other addresses.
- *A large piece of Go's memory is asked for first*, where a script can make it as long
  as it likes: the index of a Map or a Set, and the numbers of its entries
  (`heap.MakeForGo`). On 32-bit Go asks the system for each of 4 MB and more by itself,
  and ends the process where there is none. So as many addresses are reserved and
  released again, and looked at for the 64 MB beside them, before Go makes it, with
  `roomLook` held until it has. Where there is no room the script ends with
  `ErrMemoryLimit`, which says what the system said, and the collection is as it was,
  for a host to use on (`TestMapWithNoRoomToGrow`). An index that was to be shorter stays
  as long as it is. A smaller piece comes out of the 64 MB that every mapping leaves. A
  WeakMap's and a WeakSet's table are in the engine heap and are held to its limit.
- *A collection makes no table of where objects begin* on 32-bit. Such a table
  (`goStack.starts`) is a 64th of the heap in one piece of Go's memory, and a collection
  can refuse nobody. So there are two: the one in use, and the one that the next mark of
  the whole heap notes in, which is what the last such mark left. Both are made long
  enough for a chunk before it is mapped, by `heap.MakeForGo`, and where there is no room
  for them the chunk is refused as if the system had (`roomForChunk`,
  `TestNoCollectionMakesATable`). On 64-bit each mark of the whole heap makes its own.
- *What the system refuses to take back* waits with the rest and is given back
  again after each cycle (`TestReleaseRefused`).

`TestNoPointerIntoWhatIsGiven` keeps the rule. As memory goes back it has Go
write down its whole heap (`debug.WriteHeapDump`), the variables and every
frame with it, and looks for a pointer into that memory among all the words
that Go's collector takes for one. A mark notes, too, what is cleared while it
runs, and looks that up before it ends: that no memory goes back till then is
held by `TestGivenWhileGoMarks`.

---

## Layouts

### Blocks, lines and large objects

- **Blocks** are 32 KB, aligned to 32 KB. The header takes 512 bytes and leaves
  32,256 for objects: `MaxBlockPayload`. A block is free, recyclable (it has
  holes) or full.
- **Lines** are 128 bytes, 256 in a block. The block's header has one byte for
  each, so that marking is a plain store. An object marks every line that its
  allocated size touches, first to last. The Immix paper marks only the first
  line of a small object and skips one line at each hole, which is cheaper and
  wastes lines.
- **An overflow block** takes objects of 256 bytes to 8 KB that do not fit the
  present hole, so that they do not use up small holes.
- **Large objects,** more than `MaxImmixObjSize` = 8,192 bytes, have pages of
  their own and are listed in `youngLOS` or `oldLOS`, so that one which dies
  young goes at a minor collection. On 64-bit they lie in the cage and have
  ordinary `Ref`s; on 32-bit each is a mapping. They have the header bit
  `largeObj`, by which allocation, marking and accounting know them, and no
  line map.

### The object header

The first word of every object ([layout.go](../internal/heap/layout.go)):

```
bits  0..7   kind      0..63: an object, and its class (0 object, 1 array,
                       2 function, 3 on the exotic ones);
                       64 on: ValueArray, PropStore, EphemeronTable, RawArray,
                       Cell, RecordWord, HeapBigInt, Accessor, Symbol,
                       FlatASCIIString, FlatUTF8String, ConsString, ThinString,
                       ExternString, SliceString
bits  8..15  gcFlags   bits 0..1  markColor: 00 young, 01 oldA, 10 oldB, 11 immortal
                       bit 2      logged
                       bit 4      hasExtern: it owns a slot of externTable
                       bit 5      largeObj
                       bit 6      carded: a card table follows the slots; fixed when made
                       bit 7      shared: a copy-on-write ValueArray
bits 16..31  by kind: object flags, a cell's state, string flags
bits 32..63  by kind: shape number, a cell's slot, a string's hash,
             the literal site of a shared ValueArray
```

No object holds a Go pointer the heap is asked for: the one address of Go's
memory in an object is its payload's slot, which the table keeps. Each Go type
laid over an object has a `_ [0]func()` field where it is needed to keep the
compiler from making an equality function (`internal/vm/layouteq.txt`).
`TestHeapLayoutOffsets` holds every offset to the constants the emitters use.

### Element stores

A `ValueArray` holds an array's elements, a `Map`'s entries, or many
properties:

```
+0   header
+8   allocCap  u32   slots allocated; never changes
+12  initLen   u32   slots in use; 0 <= initLen <= allocCap
+16  slots     [allocCap]Value
...  cards     if carded: one bit for 64 slots; padded to 8
```

```text
carded    = allocCap > 512
cardBytes = carded ? ceil(allocCap / 512) : 0
allocSize = alignUp(16 + 8*uint64(allocCap) + cardBytes, 8)
```

`ValueArraySize` is the only computation of the size. Allocation, the choice of
space, line marking and accounting use it. It is done in 64 bits and checked
against `MaxValueArrayCap` and the address width before it is narrowed. 1,021
slots take 8,192 bytes and lie in a block; 1,022 take 8,200 and are a large
object (`TestHeapValueArrayBoundsAndCards`).

A storage longer than the heap can hold stops the script with `ErrMemoryLimit`, before
anything is changed: what was to grow is as it was, and the host's next call finds the
runtime good (`TestStorageBound`). `Runtime.elemsFit` asks, before an array or a host's
list grows, `jsMap.add` and `weakMap.set` before a table does. Room to grow into is asked
for only as far as the bound. An array given a longer length, or an element far past its
last, is sparse, as it is anywhere. The heap itself never refuses such a length in
silence: where nothing has asked, `AllocValueArray` ends the host's call as where no memory
is left (`OnExhausted`), and the runtime with it.

From there on the script writes nothing and calls nothing of the host's, whichever code
runs it (`TestNothingAfterTheBound`). What adds an element or an entry reports that it did
not (`objAppendElem`, `jsMap.add`, `weakMap.set`), and a built-in then returns the stop as
its error. A call made without a frame, and native code, leave the store to the
interpreter, which makes it again and has that error.

- **`allocCap` decides what it occupies.** All its lines are marked, also when
  one element is left, so no neighbor is put into its unused room. To give
  room back, a smaller store is made.
- **`initLen` decides what is scanned.** Slots past it are never read. A
  truncation of a private store clears the slots it removes and lowers
  `initLen` (`TestHeapTruncatedStoreExtentAndLiveRange`).
- **`carded` depends on `allocCap` alone,** so a store never changes how it is
  scanned.

**Shared stores.** Constant array literals and whole-array `slice()`s share
one store until somebody writes
([reg_sharedlit.go](../internal/vm/reg_sharedlit.go)). It has `shared`
set, and each array that uses it has the flag `objSharedElems`.

1. Its slots and its `initLen` never change.
2. Any write, push, pop, splice or truncation, in Go or native code, first
   gives the array a store of its own (`OwnArrayElems`), a shorter one for a
   truncation.
3. The new store is filled, then published through the barrier, then the flag
   is cleared. If the allocation fails, the array keeps the shared store as it
   was.
4. The count of copies, which the sharing policy reads, lives in Go, in the
   literal site whose number the store's header has. A store can outlive its
   site, so a site's number is never given again
   (`TestHeapSharedStoreDetachOnTruncate`).

### Objects, arrays, functions and cells

Offsets are in bytes. The class is the `kind` byte, so a class test compares
one byte. Object flags are [`objFlags`](../internal/vm/vm_object.go). Every
class but the ordinary object's has one of the longer headers. An ordinary
object has one when it is made for internal slots, as `Intl`'s formatters and a
host's objects are, and then it has the flag `objHasExt`, which never changes.
So the class and that flag give the length of the header, to the collector and
to everyone else (`TestHeapOrdinaryWithPayload`).

```
Object (16 B header)
  +0   kind      u8    the class, 0..63
  +1   gcFlags   u8
  +2   objFlags  u16
  +4   shape     u32   its layout's number; 0: none
  +8   vals      u32   Ref of the first property slot, inline or in a PropStore
  +12  inlineCap u8    property slots in this allocation
  +13  valn      u8    slots in use, while they are inline; 255: see the PropStore
  +14            u16   room of its record of index keys
  +16  slots     [inlineCap]Value

Array (32 B header)
  +0..15               as above
  +16  elems     u32   Ref of element 0, in a ValueArray; 0: none
  +20  length    u32   dense elements; the store's initLen, repeated here
  +24  arrayLen  u32   the length property, once the array is sparse
  +28  densifyAt u32   when a sparse array is next measured for a dense store
  +32  slots     [inlineCap]Value

Exotic object: Map, Date, RegExp, Promise, generator, arguments, ...; also an
ordinary object with internal slots, marked objHasExt (32 B header)
  +0..23               as an array's
  +24  extern    u64   address of its payload's slot of externTable; 0: none
  +32  slots     [inlineCap]Value

Function (48 B header)
  +0..23               as an array's
  +14  captures  u16   how many; by the 1,024 where bit 2 of funcFlags is set;
                       where bit 1 is, how many values
  +24  extern    u64   address of the slot of its Go side: its template's, or,
                       where the header has hasExtern, its own
  +32  template  u32   template number; 0 for a built-in
  +36  funcFlags u32   bit 0: arrow; bit 1: a built-in with captured values
  +44  realm     u32   realm number
  +48  captures  [n]u32   Refs of the cells of its captured bindings
       this      Value    an arrow's, at the next multiple of 8
  or   values    [n]Value what a built-in captured

Cell (16 B)
  +0   kind      u8
  +1   gcFlags   u8
  +2   state     u16   bit 0: open
  +4   slot      u32   Ref of the variable: this cell's +8 when closed,
                       a slot of the value stack when open
  +8   value     Value the variable, when closed

PropStore, EphemeronTable: as a ValueArray
```

**Properties.** `vals` names the first slot, wherever it is. So a read of an
inline and of an outgrown property is the same two loads: `vals`, then
`heapBase + vals<<3 + 8*idx`. Properties that fit lie behind the header; once
they do not, all move to a `PropStore`. The collector tells the two apart
without a search: `vals` that equals the object's own first slot is inline, any
other is a store that starts 16 bytes before it. `elems` works the same way and
is always in a `ValueArray`. These two fields and a cell's `slot` are the only
references in the heap that do not name the start of an object. The number of
an object's values is that of its layout's keys: `valn`, or the store's
`initLen`.

**A `PropStore` belongs to one object.** Only its owner's scan leads to it. So
a write to a named property logs the object, whose header the code has at hand,
wherever the slot lies. A store of more than 512 slots is carded and takes the
[element barrier](#the-write-barrier).

**The `extern` word means a payload's slot only where the object is a function
or an exotic one, or has the header's `hasExtern`.** An arguments object has no
payload, and native code writes its length property there.

**A typed array has its view behind its header** (`heap.View`, 32 bytes): the
address of its first element, how many it has, its elements' type, whether they
may be written, and the epoch all that is as of. Native code reads elements by
it and nothing of the payload, whose data is three loads further, each waiting
for the one before. The payload's data has the same as Go reads it, and
`writeView` alone copies one to the other. What the view's address points to is
the payload's to keep, as before: no collection looks at a view.

The view costs a typed array 32 bytes here and nothing for rounding: the heap
has no size classes, and an object takes its size in words. Its payload became
smaller in the same change, so that `new Uint8Array(8)`, with its buffer, takes
349 bytes of both heaps for 332, and a `subarray` 198 for 180, without the
array they are kept in.

**Functions.** What makes an object callable is Go's: its payload is a
`funcData`, with the template's code, a bound function's target and a built-in's
Go function. Of a script's function, what it captured lies in the object: the
cells, and an arrow's `this`. Captures never change once the function is
published. The rest is the same for every function of a template, but for the
few that a script gives a name, a prototype or a home object.

- **The functions of a template share one payload** (`sharedFunc`,
  internal/vm/vm_funcshare.go): their `funcData`, their `closure` and an arrow's
  extra. So making one allocates its 48 bytes and its captures, and nothing on
  Go's heap. The slot is the template's. Its record frees it as it dies; each
  function has the record's number, by which a major collection keeps the record
  for as long as one lives. A minor collection need not look: no record dies in
  one.
- **What writes a function's data takes a payload of its own first** (`ownFn`),
  a copy, whose slot is the function's like any other object's: a name or a
  length made a property, `.prototype`, the root its constructions start from, a
  home object, a class's part, `caller`. A function whose maker gives it what
  its siblings have not is made with one (`makesOwn`): the scopes of a `with` or
  of an eval's variables, a derived constructor's binding of `this`,
  `new.target`, the class part of an arrow that reads `super`; and a class's
  constructor. A function with typed code has a closure of its own too, as that
  code is linked to its captures. In Web Tooling's programs 65 of the 4.8
  million functions that uglify-js makes in ten runs had data of their own as
  they died, 145 of typescript's 1.1 million, and 2.4% of prepack's million.
- **A function is its `Ref`.** The address of its data or its closure says at
  most which template it is of. The code that a frame or a level runs is known
  by the closure; the function, by the frame's callee or register 0 of the
  window, by which native code finds the captures as well.
- `rootcheck -shares` ([tools](tools.md#rootcheck)) lists every write into such
  data that is not to a function's own, every comparison of two of their
  addresses -- alone, in a structure, or as a slice is searched -- and every
  map whose keys have one; its test holds the lists to those that are in order,
  each with its reason: what a map by closure keeps is the template's, or its
  key has the function too. A heap that checks itself compares every template's
  shared data with what a new function has (`verifyShared`), at each major
  collection and at the minor ones [that check](#caches).
  `TestSharedFunctions` and `TestJITSharedFunctions` tell two functions of a
  template apart in each way a script can, in every tier.

**What each compare means.** The emitters write their compares where no check
of Go's source sees them. A place asks one of two questions, and each has its
word:

- *The same function?* The object's `Ref`: a call cache's `callee`, register 0
  of a window, a level's `CallCallee`, a site's constant. Needed where the place
  keeps something of the one function: its captures, an arrow's `this`, a
  construction's prototype and root, a home object.
- *The same code?* The closure, or its `closureCode`, environment and realm.
  Enough only where all that the place keeps is the template's, and the captures
  are read through the function that the call was given.

None may ask "the same captures" of a payload, closure or template, which do not
know them. No emitted compare reads the header's template word: only the
collector does.

| Where | The compare | Question | What a sibling gets |
| --- | --- | --- | --- |
| Handlers' `call`, `call_method`, `through`, `tailTo`, `new_w` (`offECallee`) | the cache's `callee` | function | the miss path |
| The miss path of a call (`offClCode`, `offClRealm`, `offERC`) | `closureCode`, realm, register code | code | the entry made its own: `callee` and closure written; an arrow, a bound function and one with an `extra`, whose `this` the entry would keep, go to Go |
| Handlers' `apply`, the JIT's links in, a built-in's callback (`offClRealm`) | the realm | neither | its own code, from its own payload |
| Handlers' generator step (`offClRealm`) | the realm, and the realm's `next` | function, of a built-in | the level is the generator's own |
| Handlers' and baseline code's built-ins (`elemOp`, `charCodeAt`) | a mark or code | a built-in, which no function shares | nothing |
| Baseline code's captures | none | - | read through register 0 |
| `OpSameObject`, `OpObjectIs`, `tableCheck` | the `Ref` | function | an exit, or the next callee; the captures are a constant's |
| `OpSameCode`, `OpCodeIs`, `byCode`, `genericCheck` | `closureCode`, environment, realm | code | the same code; captures through the window's register 0 or `CallCallee` (`OpUpvalueCell`'s `Aux` 3), an arrow's `this` from its object |
| A call in tail position of the frame's own function (`tailDeep`) | the closure, then register 0 against `CallCallee` | function | the jump to its template's tail entry, with its window |
| Tail calls and calls through `call` and `apply` (a site's `Via`) | the `Ref` | function, of a built-in | the ordinary call |
| `super`'s guards | the level's function against the active one | function | an exit: the home object is one function's |
| `genStep`, `genNext` | closure, environment, realm | code | the generator's level has its own window |
| `compile.LowerReg` | none | - | - |
| The inliner, of two sites (`ByCode`, `Callee`) | the code where checked so, else the `Ref` | as the site's check | as the site's check |
| Entry in a loop, and the frame an exit makes | none emitted | - | the frame's register 0 names the function |

`TestSiblingFunctions` and `TestJITSiblingFunctions` have two functions of one
template with other captures meet at each: calls in tail position, calls of
itself and recursion, an inlined callee, a call site, what hands a call on,
constructors, accessors, the built-ins' loops of a callback, entries in loops
and exits, generators and `super`. First comes one of them alone, then the
other, then both by turns.

**Cells.**

- An open cell names a slot of the [value stack](#the-value-stack), which lies
  in the cage. The collector does not follow an open cell to its variable: the
  slot is a root by itself, in every kind of frame. The frame's list of its
  open cells is strong.
- Closing a cell is a store, and the cell may be old. The code copies the
  variable to `value`, points `slot` at it, clears the open bit and runs the
  object barrier on the cell. That happens at `close_regs`, a return, a tail
  call, an exception's unwinding and a suspension, in Go, in the handlers and
  in the JIT (`TestHeapClosedCell`).
- A write through a cell runs the barrier on the cell, open or not. At worst
  that logs one for nothing.
- A suspended generator has no open cells. Its registers leave the value stack
  for its payload, so the suspension closes them; the resumption copies each
  variable back to its register and opens the cell again
  (`TestHeapGeneratorCells`).

**Sizes.** `{x, y}` takes 32 bytes; an empty array 32, its elements 16 and 8
each; a function 48 and its Go side; a captured variable 16.

### Strings

A string keeps the encoding it has: ASCII, or canonical WTF-8 with UTF-16 units
made when they are asked for. Most strings of programs are ASCII, which is the
same bytes in every encoding; Go and go-intl take UTF-8, so nothing is
converted at their border; and the regexp matchers work on these forms.

All kinds share 16 bytes:

```
+0   kind      u8
+1   gcFlags   u8
+2   strFlags  u16   ascii, endsHigh, startsLow; building: native code may
                     still write it, tailed at its end, prefix before its
                     start; nearRead: units read without units16
+4   hash      u32   0: not computed
+8   length    u32   UTF-16 units, at most 2^29 - 24
+12  byteLen   u32   bytes of WTF-8; right for ropes too
```

| Kind | After the 16 bytes | Total |
|---|---|---|
| `FlatASCIIString` | the bytes | 24 up to 8 bytes, 32 up to 16 |
| `FlatUTF8String` | +16 `units16` `Ref`, 0 until built; +24 the bytes, on 8 for the word scanner | 24 and the bytes |
| `ConsString`, a rope | +16 `left`, +20 `right` `Ref` | 24 |
| `ThinString`, a rope made flat | +16 `Ref` of the flat string; `right` is 0 | 24 |
| `SliceString` | +16 `parent`, +20 `units16` `Ref`, +24 the offset in bytes, +28 in units | 32 |
| `ExternString`, bytes in Go's heap | +16 `dataPtr`, for native code; +24 the number of its slot of `externTable`; +28 `units16` | 32 |

- The units are a `RawArray` of `uint16` in the heap, which the collector marks
  and does not scan. Storing `units16` runs the object barrier, since an old
  string gets young units (`TestHeapUnitsKept`).
- Flattening a rope turns it in place into a `ThinString`, through the barrier.
- **Half pairs join.** When the left part ends with a high surrogate and the
  right one starts with a low one, the two of 3 bytes become one code point of
  4: `byteLen = left + right - 2`, while `length` is the plain sum. The
  concatenation joins them, so every leaf stays canonical
  (`TestConcatAcrossSurrogatesAgreesWithUnits`).
- **A slice** is made only of 64 bytes or more and of a parent at most four
  times as large; else the bytes are copied, or a short slice would keep a
  parent of 100 MB (`TestHeapSliceRetentionRatio`). The parent is flat or
  external, never a slice. A cut inside a code point of 4 bytes leaves a half
  pair of 3, which the parent does not have, so that slice is a string of its
  own.
- **A string of the host's** is copied into a flat one. An `ExternString` is
  what native code grows in place, and nothing else: the tail of a loop's string
  builder, and the head of a string that a binding is prepended to
  (`prependString`), whose text ends its buffer and grows down into the room
  before it, `Aux32` bytes. Either is the right or the left part of a rope, and
  only the rope's flag says that it may be written: a string whose `building`
  is cleared -- as something else may hold it now (`str_freeze`) -- is never
  written again, and the next prepend makes a head of its own. What a buffer
  grows by is charged to the heap (`externGrew`).

---

## Allocation

`cursor` and `limit` are words of the heap, whose addresses the handlers and
native code have, with `cursor <= limit` always. Sizes are rounded up to 8
before.

```go
func (h *Heap) AllocImmix(size uint64, kind Kind) (Ref, error) {
    if uintptr(size) <= h.limit-h.cursor { // cannot overflow, as an addition could
        ptr := h.cursor
        h.cursor += uintptr(size)
        ...
    }
    return h.slowAlloc(size, kind)
}
```

- The size decides the space before anything asks whether it fits: more than
  8,192 bytes go to the large objects, whatever hole there is
  (`TestHeapLOSRoutingAndMarking`).
- `slowAlloc` finds the next hole, which need not adjoin, in the present block,
  a recyclable one or a free one, or takes the overflow block.
- **Long bytes begin a line of the cache.** The bytes of a flat string or a
  `RawArray` of 512 to 8,192 bytes start at a multiple of 64 (`padLong`)
  where the hole has the room: what goes through them loads 32 bytes at a
  time, and at any other word half of the loads lie across two lines, for as
  long as the object lives. The gap before it, 28 bytes on average, holds
  zeros only where the object is allocated at the cursor (`alignLong`),
  since `eachObject` goes over it there from the object before. In a hole or
  an overflow block that `slowAlloc` has taken it holds whatever was there:
  the span noted begins at the object (`noteSpan`). A large object begins 16
  bytes past a page, its header's size.
- **An allocation never collects.** It notes that a collection is due
  (`setDue`), which makes the runtime's next poll come at once, and the
  collection runs at that safepoint. So Go code that allocates and calls no
  script may hold references in variables without a word to anyone.
- **What was asked for stands until it is made** (`Heap.Wants`). The runtime's
  two counters, of calls and of back edges, only carry it to a poll, and a poll
  need not be a safepoint: a built-in counts its own work too. So whoever fills
  a counter fills it by `fillCalls` or `fillEdges`, which leave it at 1 while
  something is due and give it its fill once the safepoint has been
  (`TestCountersFilled`). In a section without collections they fill it, and
  the section's end asks again.
- The JIT also has pools: a call of Go makes many objects of one site at once
  (`AllocObjectBatch` and its like), and native code takes them one by one. A
  collection, minor or major, empties the pools, whoever names one: code, what a
  function learned, or a compile under way, which has a pool traced as a pool and
  never what waits in it by itself. So an object just taken is new, and its first
  stores need no barrier (mir's `isTold`). Two kinds keep what they have, and
  native code takes neither's for new: a regular expression literal's, which is
  given its objects back (`poolKeeps`), and that of a call's cells. No collection
  begins while a pool is filled. A checked heap asks this of every pool at the end
  of each collection (`jitYoung.checkPools`).

**Filling the gaps.** No object is moved, and a line stays while one object
on it lives. A script that keeps one small object of the many it makes has
each of them keep a line, 128 bytes for 32, and the blocks take several times
what is alive. Where a major collection leaves the blocks' marked lines at
more than twice the bytes of the live objects in them, and at 8 MiB or more
(`gapsWanted`), they are filled between their objects until the next major
one, not only where whole lines are free
([gaps.go](../internal/heap/gaps.go)):

- `refillBump` takes any block in use. Its holes are then the gaps of 64 bytes
  and more from the end of one object to the beginning of the next, by the
  bits the marks have set where objects begin (`goStack.starts`, which the
  scan of [the goroutine's stack](#the-goroutines-stack) finds objects by).
  They are looked for as the block is taken, not in the collection: it only
  joins two lists.
- The fast path is the same: a gap is a hole, `cursor` to `limit`. An object
  above 64 bytes, which most gaps are too small for, goes to the overflow
  block.
- A line then has old objects and young ones. Age is the object's, its color,
  and never the line's. A line's mark is set for any object on it and cleared
  by no minor collection, so that it stays for the old ones whether the young
  live or die. Nor does a minor collection count more bytes in use for a
  young one that lives in a gap. What died in a gap is found again when the
  block is next taken, which a minor collection allows for each block
  allocated from since the last.
- Since the lines in use do not grow by what a gap takes, the next major
  collection comes once they have grown by as much as is alive, or 4 MiB, and
  not at twice what they were.
- `MemoryStats.GapMajors` counts the major collections after which gaps are
  filled. `Checks.Gaps` has them filled from the first
  collection on, whatever is alive; a heap that poisons finds an object that
  lies in a gap (`checkGaps`), and `TestStressedPrograms` runs each program
  so. Where no stack is scanned, the beginnings are not known and no gap is
  filled.

**Memory is not clean.** A hole holds what its last owners left.

1. Bytes that code may read before it has written them, a `RawArray`'s, are
   zeroed (`AllocRawArray`).
2. Every field the collector reads is set to a valid `Value` or `Ref` before
   the object is published or a safepoint is reached. All-zero bits are the
   number 0, so a slot gets `Undefined`, `Uninitialized` or `Hole`, or lies
   past the count of slots in use (`valn`, `initLen`), which the collector
   does not pass. A card table starts at zero.
3. This holds for a plain bump, the overflow block, the handlers and native
   code alike (`TestHeapRecycledInit`).

---

## What native code may assume

Native code -- the handlers, both compilers' code, the RegExp and string
routines -- reads objects with nothing between it and the memory. What follows
is what it may rely on, and what it may not.

1. **A word whose high half is the tag of an object names an object that is
   there.** No value has the tag with reference 0, and none names a dead object
   while it is reachable, so after the tag nothing is asked. The tag comes
   first: the low half of any other word may be anything. A register that
   nothing has written yet is no value, and may have the word of a call that is
   over; code may copy it but never reads through it.
2. **Then one sum makes its address:** the cage's base, from a register or from
   the context, and the low half times 8. On amd64 the sum may be the
   instruction's own operand, base and index at once; so an element is read
   from the base and `elems + i` without an address being made. On arm64 the
   base has a register, and the same read is an add and a load.
3. **The address stays right as long as the object is alive,** since nothing
   moves, neither objects nor the base. Whether it is alive across a call or a
   poll is what the [map](#maps-of-native-frames) of that place says: a
   register or slot that holds an object without its tag, its `Ref` or, on
   amd64, its address, is marked so, and the object is a root.
4. **Addresses inside an object are not kept.** `vals` and `elems` change when
   an object outgrows its store, an array takes a store of its own, or script
   runs. So a store's address, a bound checked against `length` and an
   element's address are good up to the next call, poll or growth, and are made
   again after it; a buffer's address and length are good as long as
   `typedEpoch` is the same.
5. **`length` of an array is the bound of its elements,** and every slot below
   it holds a value, `Hole` among them. So the bound is checked before the
   store is reached, and what is read is a value to be told apart by its tag.
6. **Equal layout numbers are the same layout** while the code holds the record
   of the one it compares with ([compiled code](#compiled-code)). A cache that
   is empty has number 0, which no object has: one without a layout, as
   `Object.create(null)` makes it, has `heap.NoLayout`, which no cache has
   (`layoutNumber`). So two equal numbers need no test for 0. The table of
   layouts has nil for both. `checkApart` finds an object of number 0, and
   `TestNoLayoutAtAnEmptySite` runs every operation where the two meet.
7. **A payload** is reached by the `extern` word where the class says that the
   object has one: a test for 0, then a compare of the slot's type word, which
   also fails for a slot given up.
8. **What the code has allocated is young and logged,** so that its first
   stores need no barrier, until the next call or poll. An object from a pool
   may be older and has the barrier.
9. **A store of a reference is followed by [its barrier](#the-write-barrier),**
   with no poll between. The barrier wants the address of the object's header;
   a value that is no reference needs neither.

`QJS_HEAP_VERIFY` and `QJS_HEAP_POISON` compile a check into native code
(`Encoding.CheckRefs`): a word that is to be a `Ref` alone and has a tag traps.

---

## References outside the heap

Shapes, closure templates and their caches, realms, compiled code, the job
queue, a function's code and captures, and the state of exotic objects are in
Go. This section says how the collector finds the references in them. Each Go
structure that can hold one follows exactly one of these rules:

| Rule | Meaning |
|---|---|
| **payload** | Go data behind an object's slot of `externTable` ([below](#payloads)). |
| **record** | A Go structure the heap names by number ([below](#records)). |
| **root** | Visited at every collection (`Runtime.traceHeapRoots`, `traceJITRoots`). |
| **swept** | Weak. After marking, an entry that names a dead object, shape or record is removed. |
| **cleared** | Emptied at every collection, minor ones included. |
| **job** | The references of a [background compile](#background-compiles), listed when it is handed over. |
| **scoped** | Lives within one Go call: on [the goroutine's stack](#the-goroutines-stack), or [held](#what-gos-memory-holds). |
| **handle** | A [public value](#public-values): a slot of `hostRoots`, or a place in a [scope's](#scopes) block. |

**What a minor collection may skip.** A collection makes every survivor old.
So whatever it visited holds only old references when it ends, until somebody
writes there. A minor collection therefore skips every holder that was not
written since the last collection. The remembered set rests on this fact, and
so do the *touched* records and the lists of caches and code that took a young
object. Each write that these would miss says so:

| Written | Told by |
|---|---|
| an object, its layout, a cell, an element store | [the write barrier](#the-write-barrier) |
| a payload | the barrier of the object that has it |
| a record | `TouchRecord` |
| an inline cache | its place on `youngCaches` |
| compiled code and what it learned | its place on `jitYoung` |
| a value the host is given | its slot: how many had been given in all before it (`hostRootSlot.no`), and the chunk of slots, by the last there (`rootChunk.given`, `TestHostRootsAreSeenOnce`) |
| another root | nobody: every collection visits it |

### Payloads

Each heap has an `externTable` of slots
([extern.go](../internal/heap/extern.go)): the data, its owner, what it is
charged for. They are made in chunks that never move, with a free list. An
object's header has its slot's address, so that code reaches a payload with one
load, a test for none, and a compare of the data's type; `setExtern` alone
writes it, and what gives the slot up clears it. A string has room for the
slot's number only. `QJS_HEAP_VERIFY` checks that each such address is of a
slot in use that the object owns.

A slot keeps its Go data alive while its object lives, but Go cannot read a
`Ref` in it: the callbacks a pending promise holds, say. So a payload that has
references, atoms or records has a method `TracePayload(v *heap.Visitor)`
([heap_trace.go](../internal/vm/heap_trace.go)), which visits them and runs
when its object is scanned. Whoever writes a reference into it logs the object
([Writes into Go payloads](#writes-into-go-payloads)).

A payload that is weak in part, as a `WeakRef`'s and a
`FinalizationRegistry`'s, visits its strong fields alone: a registry's
callback, its async context, and every registration's held value. The rest
waits for [weak processing](#weak-references).

Data that several objects share, as the source of a RegExp program that many
RegExp objects have, belongs to no one object whose barrier could be run. It
holds a `heap.TracedRef` instead ([traced.go](../internal/heap/traced.go)): a
slot of a table, by number and generation, which is visited only through what
names it. A minor collection visits every slot made since the last one.

### Records

A record has a number, an entry in one of the heap's five tables, a `touched`
flag and a mark for the major collection
([records.go](../internal/heap/records.go),
[heap_records.go](../internal/vm/heap_records.go)).

1. Go code that writes a reference into a record, strong or weak, calls
   `TouchRecord`. That puts it on the list of touched records, once. A new
   record starts on the list. **No safepoint lies between the touch and the
   write,** as with a barrier. A record that is filled in several steps is
   touched at each (`TestHeapTouchAndWrite`).
2. A minor collection visits the strong references of the touched records as
   roots, sweeps their weak entries after marking, and empties the list. It
   looks at no other record.
3. A major collection visits a record when something reaches its number: an
   object its shape; a function its template and its realm; a record the
   records it names, as a shape its parent and a template its code and the
   templates among its constants; and the roots listed below. What the Go
   structures of a record name, it visits: a shape the objects its side names,
   or they would be freed under it. After marking it
   sweeps the weak entries of the records it reached. One it did not reach
   leaves its table (`KillRecord`): its references are zeroed, `recordDead` is
   set, and only then may its number be given again. The Go structure may live
   on for a while, since a Go pointer can still name it; such code tests
   `recordDead`.
4. **Storing a record's number in an object is owed the object barrier,** as a
   reference is, and giving a record another's number, or a name, `TouchRecord`.
   No minor collection drops a record or an atom, and so none needs to be told;
   but a major collection finds a layout by the objects of it alone, and one
   that marks in steps may have been at the object already. An object just made
   needs none, its `logged` bit being set. A cache needs none either: the sweep
   that ends a major collection clears what it names of the dead.
5. The running realm, the runtime's first one and those a call will return to
   are visited at every collection, minor ones too. The first of them needs no
   touch: native code writes its fields. `pushRealm` and `popRealm` alone
   change the running realm. They touch both: the one they leave so that what
   native code wrote there is seen after (`TestHeapRealmSwitch`), the other
   since it is written from then on.
6. **A number held over a safepoint is a root.** A cache that names a shape
   does not keep it, so code that takes a number from one and then runs script
   could store the number of another shape. Where a pointer to a record's
   structure is on the goroutine's stack, the scan finds the record
   (`GoSides`); native code's [map](#maps-of-native-frames) names the registers
   and slots that hold one, and the list of a [compile
   job](#background-compiles) has them (`TestHeapNumberOverAllocation`).
7. **What a record keeps in Go's heap counts as in use.** Only a major
   collection frees a record, and Go's collector cannot free its tables
   before. So the runtime tells the heap what a shape, a template with its
   names, constants, sites and call caches, and a code record take as they
   are made (`RecordGrew`), and gives it back when the record dies
   (`RecordFreed`). A host that evaluates one small script again and again
   makes templates at each run and next to nothing else. Uncounted, they
   brought on no major collection for good (`TestDeadTemplatesAreCollected`).
8. **A Program's templates are kept from run to run.** From its second run in
   a realm on, a Program runs on the templates the last run left
   ([rerun.go](../internal/vm/rerun.go)), as V8 runs a bound script's one
   function again, and so makes none for a major collection to free. A major
   collection that finds the Program has not run since the one before lets
   go of them: they hold its code, which a host may have dropped
   (`TestProgramKeepsItsTemplates`, `TestProgramLetsGoOfItsTemplates`).

**The records that are roots:**

- the runtime's own realm, the running one, and those a call of Go will return
  to (`realmStack`);
- the realms, templates and code of running frames and native levels. The code
  of a level is found from where the level goes on, which is the continuation
  in its frame record or its context, and never through the template: that may
  have newer code by now, or none;
- the realms of queued jobs;
- a record that something outside package vm holds, as a public
  `quickjs.Realm` does: it has a slot of `hostRoots` with the
  `RecordNumber`, released like a [public value's](#public-values).

Any other realm lives only while something reaches a function of it, or a
payload that names it. So a dropped ShadowRealm goes, and so does compiled code
that names its own caller (`TestHeapHeldRealm`, `TestHeapConstructorRoot`,
`TestHeapDroppedRealm`, `TestHeapCodeCycleDropped`, `TestHeapRecordReuse`).

### Caches

**Inline caches are swept, not emptied.** An entry is weak in all it names:
shapes, holders, a callee, a `this`, and so is the initializer's cache. The
one object a site holds is the array an array literal's arrays share
(`isSharedLiteral`). A collection comes every few MiB of allocation, and
emptying would send every site through its slow path many times a second.
Without the sweep a site would compare a dead callee's `Ref` with that of a
new function in the same hole, and run the wrong code
(`TestHeapCallCacheReuse`).

A minor collection frees young objects alone, so it looks only at the caches
that took one since the last: the store lists them in `youngCaches`
([weak_caches.go](../internal/vm/weak_caches.go)). A major one looks through
every cache of the templates that live. A heap that poisons makes the full
search before a minor too, and panics where a cache names a young object and
is not listed (`checkCachesListed`). It does so before each one, but in a
program with 512 functions or more, where the checks would take most of the
time: such a program makes each check that goes over all functions at one of so
many of its minor collections, drawn anew each time (`checksAll`). A heap under
stress makes them all.

**A shape such a cache knows an object by lives as long as its prototype does
without it** (`askCachedShapes`, `keepCachedShapes`), as does what the JIT's
learning has of a site, but for one that is a single object's own: no other
object will have it, so that it goes with its object
(`TestLastStepKeepsNoObjectsOwnLayout`). At most moments a collection comes at,
a constructor whose objects are dropped has none alive; its sites would lose all
they learned at each one, and the next construction would make the shapes anew.
The rule keeps no object alive. V8 keeps such maps for some collections.
(`TestCachedShapesOutliveObjects`) A shape that is kept may lead to another's
prototype. So after two rounds the shapes that are left wait for their
prototypes, with the [pairs of weak tables](#weak-references) (`Await`,
`TestCachedShapesWait`).

**Compiled code and what it learned are looked at by lists.** They are kept by
the function's key (`regCache`, `regParked`, `regLearned`) and are no old
object's field, so no barrier sees what is stored there. A minor collection
frees young objects alone, so it needs what took one since the last collection:
the store lists it in `jitYoung`
([jit_young.go](../internal/vm/jit_young.go)) -- code as it is installed or
parked, a function's learning as it takes a reference, a pool as it is filled
or given an object back -- and the minor marks and sweeps what is listed. Its
work so does not grow with the functions compiled
(`TestJITMinorLooksAtYoungAlone`). A heap that poisons walks all of it before
the minors that check and panics where a young object is in what is not listed, and the
verifying walk of `VerifyMinor` visits all of it (`TestJITUnlistedIsFound`).

**What the JIT keeps is told of where it is written.** The lists serve an open mark
too: the last step passes by what a look ahead found clean and no list names since
([Marking in steps](#marking-in-steps)). A write that tells nobody shows only where a
collection comes at one moment of a few, so the code is checked:
`rootcheck -names` ([tools](tools.md#rootcheck)) finds a write of a name into code, a
learning, a pool, a site's cache or call feedback with no word of it in the same
function, or with a collection possible between the two, and a table of the JIT's
state that no collection reads (`TestEveryNameTheJITKeepsIsTold`). Native code is
outside it. What that writes there is little: it takes from pools, of which no word is
owed, and gives two things back. A RegExp literal's object goes back once its call is
over, and Go lists the pool (`giveAndReturn`). The cells of a function's captured
variables go back as it returns, and need no word: while they are out, each minor
collection finds them by the level that has them, and gives them to the mark. Which
functions emit such stores is a list (`nativePools`), which a test holds to the
emitters' source. The rest of native code's stores go to frames, to tables that each
collection goes through, and to a call's cache, where its template is listed.

The runtime's other tables of shapes and holders (`sharedCache`, `megaOwn`,
`hasCache`, `abi.MegaCache`) are swept as well, so that none keeps a dropped
realm. Its memos of strings, which find a string by its `Ref` or its bytes,
keep what they have: a bounded number of strings.

### Func values

The collector cannot see what a func value captured. So **no func value that
lives on after the call that made it may capture a `Value`, a `Ref`, or a Go
structure that holds one.** What it needs is kept where the collector looks:

- **A built-in's function object holds its captured values**, after its header
  where a closure has the references of its captures (`FuncFlagValues`), and has
  nothing on Go's heap for them. `newNativeFuncWith(name, length, fn,
  captures...)` makes one, and `fn` reads them through the running callee
  (`Runtime.capture`). State that two functions share, as a promise's resolving
  functions do, is one structure both have (`TestHeapResolverKeepsPromise`).
- **A job is a struct** ([`job`](../internal/vm/promise.go)) with a kind, a
  realm, an async context and its values (`TestHeapThenableJob`). Only a host's
  job is a func, which captures public values.
- **What belongs to the realm is read from the realm** the function runs in:
  prototypes and constructors above all.
- **A function given to another goroutine** captures a number. For
  `Atomics.waitAsync` it is a slot of a table in the runtime, which holds the
  promise and is a root (`TestHeapWaitAsync`).
- **Host code** and the inspector capture `quickjs.Value`s.
- **Go code that can outlive an object captures no payload of it** whose
  references are traced: they are freed with the object, and the code would
  read a dead `Ref`.

`TestNoReferenceInFuncValues` holds this. It type-checks package vm and fails
for a func literal that escapes, as the compiler says, and captures a type that
can hold a reference. The files with one that needs none of this are listed
with their number (`knownRemainingClosureFiles`), a list that only shrinks.

---

## Roots

The roots are:

- the [value stack](#the-value-stack), the records of running frames, and the
  contexts of native code;
- the arguments of calls Go makes (`argStack`);
- the handles, and what Go's memory [says it holds](#what-gos-memory-holds);
- the [goroutine's stack](#the-goroutines-stack), word by word;
- the slots of `hostRoots` and the blocks of the open [scopes](#scopes), for
  [public values](#public-values);
- the runtime's fields whose rule is *root*, the job queue among them;
- the [records that are roots](#records);
- the save slots of a RegExp or string routine that is running;
- the references of [compile jobs](#background-compiles) under way;
- the targets of `WeakRef`s kept alive for this turn (`keptAlive`);
- for a minor collection, the strong references of
  [touched records](#records), and the remembered set.

No other realm, template or compiled code is a root. WebAssembly's calls that
are running or suspended lead to [what they hold](#webassembly).

**The lists that a script adds to without end** a minor collection does not read
whole. A script may queue a hundred thousand jobs before the first runs, over which
some thirty minor collections come: were each to look at every job, their work would
grow with the square of their number. What a collection has visited is old, so
that a list notes how many of its entries the last one saw (`seenCount`), and the
next minor one begins past them. That holds as nothing writes to an entry again: a
job that waits is what it was as it was queued, and a request that an async
generator is given meanwhile tells the barrier of the generator. A table, whose
newest entries are nowhere together, keeps a list of what it was given since
(`newRoots`): the symbols of `Symbol.for` and those that are keys, the promises of
`Atomics.waitAsync`, a realm's registries and its templates.

The same goes for a list that one object owns, which a write puts into the
remembered set whole: the reactions of a promise for which a thousand functions
wait, an async generator's requests, a registry's cells, the resources of a stack,
the iterators and the values an iterator helper has. What is written in no order,
an object's index keys and the results of `Promise.all`, notes which entries were
given something (`writtenAt`), up to as many as there are.

The handles are a list of their own: one that is set, or pinned where a scope was
closed, is below what the last collection saw, and takes the number down
(`handlesSeen`). What [Go's memory holds](#what-gos-memory-holds) says of itself what is new
in it: a list whose length is settled, or that grows, by its `seenCount`, as a sort only
moves the values that it has; a structure that is complete is read once
(`holdComplete`); one that goes on being filled keeps a list of the new, as a clone does
of the objects it has met. The lists that a host package holds it may write to at any time, so
that they are read whole (`HoldValues`).

A mark that is open is no collection, and has seen another part of such a list.
[`handOn`](#marking-in-steps) says how it learns of the rest.

A major collection visits all. `TestSeenListsAreNotReadAgain` counts what each kind
of collection is given with N entries and with twice as many. A heap that checks
[what is remembered](#checking-the-collector) gives a visitor all that the roots,
and each owner and record that is remembered, lead to, and another what a minor
collection is given: a young object that the first meets more often is one that
the collection would pass over. So it finds a fault in any such list, without
knowing of the list. What it cannot see are lists that a minor collection reads by
another that holds what is new, where a visitor that looks is given all: the sources
of the RegExps the runtime keeps (traced references), the texts of keys
(`keyStringsNew`) and what the JIT's code names (`jitYoung`). The minor verifier
looks at these, and the checks of traced references and of the JIT's lists.

The lists behind [weak references](#weak-references), which are no roots, are looked
through in the same way. The `this` that an arrow made before `super()` keeps is no
object, so that the binding of it tells no owner: `Runtime.unboundThis` lists such
bindings for the next collection as the arrow is made, as a collection finds one
unbound in a frame, and as an arrow calls `super()` after its constructor has returned
(`listUnboundThis`).

The slots of [public values](#public-values) are not among these: a minor collection
reads them whole.

### The value stack

The value stack is a region of the cage, reserved at its largest size when the
runtime is made and never swept, so an open cell can name a slot by `Ref`. On
32-bit it is a mapping of its own, of 294,912 slots by default where a cage has
1,048,576: each runtime of a process takes those 2.25 MB of its 2 to 4 GB of
addresses, used or not. Its first 65,536 slots are committed then too, and
more as calls come past them: twice as many each time, up to `Config.StackSize`
(`Runtime.growStack`, [calls.md](calls.md#the-stacks-room)). Windows charges a process
for what it has committed, used or not. Nothing is written to it, so that it takes the
memory of the frames a script has had (`TestCommittedStackIsNotTouched`): a slot no
frame has written is zero bits, the number +0. The collector reads and clears no slot
past those committed.

A call that returns clears nothing
([calls.md](calls.md#what-a-returned-call-leaves)), a frame finds its
temporaries as the last user left them, and the interpreter does not clear
bindings that are written before they are read
([register-interpreter.md](register-interpreter.md#the-frame)). So a frame's
window can show references of a frame that is gone. Go tolerates that, since a
stale slot keeps its object. A collector that frees the object and meets the
slot again later would mark whatever lies there now. Two invariants exclude it:

> **S1.** When a collection ends, no slot below the high water, no frame
> record and no native context holds a reference or a record number that was not
> a root of that collection.
>
> **S2.** A raw word on the value stack that decodes as a heap reference is not
> taken for one.

By S1, a stale slot was written after the last collection or named a root of
it; either way its object has not been freed. By S2, a number that native code
spilled cannot pass for a reference in the frame that gets its slot next.

**S1: what a collection does, minor or major, before it marks:**

| Place | What happens |
|---|---|
| From the stack's top to the high water | Cleared, first of all. The top is past all that is in use: the running frame, and what native code has put behind it for a call of Go. A caller's registers above the top are dead: it writes them again before it reads them. |
| Window of an interpreter or baseline frame | Every slot is a root, unwritten ones too. A stale one keeps its object a while longer. |
| Frame of an optimized level | By its [map](#maps-of-native-frames): references are visited, live scalars left, dead slots that look like a reference cleared. A slot that an open cell of the frame may name is a reference in every map. |
| Registers saved behind an optimized frame, for a call of Go | By the map of that call: references are visited, the rest left. |
| Operands written behind them, for Go or a callee | Every slot up to the top is a root. |
| Native contexts | By kind, field by field ([below](#maps-of-native-frames)); what names a dead object is cleared after marking. |
| Handles | The slots past those in use are cleared. |

Then the high water is set to the stack's top or to the highest end of any
running frame's window, **whichever is higher**. Neither alone is enough:

- *The top,* because what an optimized frame has put behind itself for a call
  lies past the end of its window. Those slots were roots of this collection
  and are cleared by none, so they must stay below the mark.
- *The windows,* because a caller's registers can reach past its callee's
  frame, and the caller writes them again without raising the mark
  ([calls.md](calls.md#the-frame-record)).

Code that writes a tagged word at or past the mark raises it first: the entry
of a frame past the frame, a call past the operands it writes behind its own
frame. Native code keeps a copy of the mark in its context (`HighSeen`,
[abi.go](../internal/jit/abi/abi.go)) so as not to ask each time. The
copy may be too low but never too high, so a collection that sets the mark also
sets every context's copy to 0 (`TestHeapStackHighWater`,
`TestHeapStaleStackSlot`, `TestHeapOpenCellInNativeFrame`).

**S2: how raw words are stored** in a spill slot, a register's home or a raw
register of typed code:

| Word | Stored as |
|---|---|
| float64, in typed code's register | with NaN canonical: only a load from the module's heap can give another NaN, and it is made canonical there |
| float64, spilled by optimized code | as it is. A load from a `Float64Array` or a `DataView` gives a NaN of any bits, which is made canonical where the number becomes a value or leaves the code. |
| int32, bool | zero-extended |
| int64, uint64, of a BigInt out of its box | as it is |
| `Ref`, record number | zero-extended |
| address | as it is: below 2^57 it reads as a float |
| a register saved for a call of Go | as it is, whatever it holds, for the call's length alone: cleared once the register has it back |

The last row is for the routine that all of a compile's slow paths share. It
saves the registers the code uses [behind the
frame](../internal/jit/README.md#the-backend) and does not know what they hold;
the map of the call does, and a collection reads the words the map names and no
other. They are the one place where a collection may leave a dead object's
reference, so the routine clears them before the code goes on: a later
frame laid over them would have it in a slot it has not written
(`TestHeapSavedRegisters`, `TestHeapSavedRegistersLeaveNoWord`). A context's
`GoArgs` are the like: a collection reads the operands of the call of Go being
made and clears the rest (`jitGoArgsHeld`).

So a slot of the stack may hold any bits: a script chooses a NaN's, and a
BigInt's. Once a runtime has a JIT (`Heap.HoldsRawWords`), a word of the
stack with a reference's tag keeps an object only if one begins where it says
(`Visitor.VisitLoose`, which asks what the scan of the goroutine's stack knows
of where objects begin), and the memory meter asks the same (`Heap.Begins`;
`TestJITRawNaNsOverACollection`). So it is with a copy of such a word: a
generator that suspends takes its frame's registers with it, unwritten ones
among them (`TestJITRawWordsInASuspendedFrame`).
[A table below](#what-a-collection-takes-from-native-code) has every place.

Go that takes a word off the value stack to put it back later keeps it as a
root meanwhile, whatever it is: a slot its frame has not written holds an
earlier frame's, which the collection between would leave dead in Go's hands
(`jitUnwind`'s records, `jitRegWhole`'s registers).

(`TestHeapRawWordsNeverDecode`)

**What it costs a program that calls much.** A collection clears the slots
reached since the last one: a hundred frames of twenty slots are 16 KB, less
than a microsecond. A deep recursion that allocates pays more, since each
collection visits the whole live stack, though the lower frames have not run:
8 MB each time at 50,000 frames of twenty slots.

**The frame record** is four words, a register each
([`RFrameRecRegs`](../internal/bytecode/reg.go),
[calls.md](calls.md#the-frame-record)):

| Register | Word | For the collector |
|---|---|---|
| 0 | continuation, a code address | reads as a float |
| 1 | the caller's function | a reference |
| 2 | address of the caller's call instruction | reads as a float |
| 3 | address of the caller's window | reads as a float |

### Maps of native frames

Optimized code describes its frame at each safepoint (`abi.SafepointMap`): a
compact bitmap, made by the liveness the allocator has, says of each register
and each spill slot that it holds a **tagged value**, an **object without its
tag** or a **record number**, a **live scalar**, or is **dead**. For a call of
Go it describes the saved registers as well, since a reference may then be in a
register alone.

- **Addresses into a store.** Code that computes `p = elements(arr) + i*8` and
  uses `p` after a call may have dropped the last use of the store before it.
  The rule is: the address is computed again after the safepoint from an owner
  the map names (`TestHeapDerivedPointerSafepoint`).
- **Every frame is seen:** suspended native callers, baseline and interpreter
  frames, and the state of inlined functions that a deoptimization would
  rebuild.
- **Constants are in no map.** A state that an exit rebuilds also names
  references the code has as constants, such as the closure of an inlined
  function. The [code](#compiled-code) keeps them.
- **After script has run,** whether or not a collection did, code loads
  backing addresses again (`elems`, and a buffer's `data` by `typedEpoch`),
  since script may have grown, detached or moved the store.
- **Open cells.** The state for a deoptimization leaves out a register that a
  closure captured, since its cell has the value. On the run's own frame that
  cell is open on the [frame's
  slot](../internal/jit/README.md#closures-and-cells). So a slot that a cell
  may be open on is a reference in every map of the frame.
- **The native context** also carries values between native code and Go. It is
  two structures: `abi.Context`, with operands (`GoArgs`, `Args`) and an exit's
  registers and records, and `abi.InWords`, which the context reaches through
  `In`, with header words kept apart (`Kept`), the arguments of the root level
  (`RootArgs`) and the registers that a few routines save (`InSave`,
  `InSaveF`). A table gives every field a kind: a `Value`, a word some map
  describes, an address or a scalar. A field without a kind fails a test
  (`TestHeapContextFields`).
- **Applying an exit** is a critical section. The frames are half written, and
  objects that escape analysis left unmade are now made. A description says of
  each word whether it is a slot's number, an address, a constant or an unmade
  object (`TestHeapExitMakesObjects`).
- **Every call has a map.** Code calls Go or other code at no place without
  one, made of the allocator's own intervals there: a poll at a function's entry
  or on a loop's edge as much as a call (`safepointAt`; on an edge, what lives
  into the header). A compile that lays a call without one is refused
  (`finishCalls`), and a collection that meets one panics rather than guess. In
  the tests' builds the code writes a word that is no reference into its first
  256 spill slots at each way in (`PoisonSpills`), and a collection fails where
  a map names a slot that still has it (`TestJITPollsHaveMaps`).
- **Calls at which the same lives share a map** (`keepMap`), as those of a
  stretch do that makes and ends no value.

### What a collection takes from native code

These are all the places where a word that native code wrote, or left, is read
by a collection, and what makes that right. A **strict** word is a reference by
construction and is followed as it is. In a heap that poisons, the visit checks
that an object is there (`CheckRef`). A **loose** word may be none, and keeps
an object only if one begins there: at worst an object that is dead, or one
that a number names by chance, lives until the word is written over.

| Place | Taken | Why that is right |
|---|---|---|
| Spill slot that its call's map names, tagged | loose | The allocator's intervals say it is live and written. It is not strict, because the value may be a copy of a register of the frame that nothing has written: code entered in a loop loads the registers, and may spill what it loaded. |
| Spill slot that its call's map names, untagged | strict | Only a guard makes an untagged object (`isRawHeapRef`), of a value it has found to be one. |
| Spill slot that its call's map does not name | not taken | It is dead, or holds a number, an address or half of a BigInt. A word with a tag is cleared (S1). |
| Register saved for a call of Go | as a spill slot | The map of that call names the registers too, and no other is read. A tagged one that names a place where no object begins is a fault though, as a collection leaves no such word behind; the heap that poisons says so (`checkMapped`). |
| Register kept by the routines that link a native call (`InSave`, `InSaveF`) | not taken | What lives across the call is in the slots it is saved in, which the call's map names. The registers are kept for going back to the code if the call is not made. |
| Operands, values and registers' homes of an optimized frame | loose | An exit, a call's state or Go writes them, which makes an inlined callee's frame there. Before that they hold what the stack held. |
| Keep cells, and the call records that hold references | loose | Code writes only values and references there, but one not in use may be old. |
| Call records of numbers alone, or not in use | not taken | A word with a tag is cleared. |
| Header words: closure, cells, `new.target`, function, generator | strict | Read by kind and not by tag (`traceJITActiveLevels`). The code writes them at its entry. |
| Rest of the header, and the frame record | loose | Addresses and small integers. Where the code runs in its caller's window, the caller's registers may lie there. |
| Window of an interpreter's or a baseline frame, and operands past any frame | loose | A register not written yet holds what the stack held. Baseline code keeps a value in no machine register across a call. |
| Raw registers of typed (asm.js) code, in such a window | loose | They are doubles whose NaN is canonical, integers, and values. |
| `This`, `Instance`, `RetValue`, `GenSent`, `Args`, `RootArgs` of a context, and `Ret` at a return | strict | Each is a value that an instruction has read or made, never a copy of an unwritten register. A number is canonical once it is a value. |
| `GoArgs` of a context | strict | By the operation: only where Go makes a call or an instruction whole are they held across a collection (`jitGoArgsHeld`). Every other operation is done with them before anything collects, which a stressed heap checks. |
| `NewTarget`, `Function` and the kept header (`Kept`) of a context | strict | By kind, as the header words. |
| Registers and slots that an exit names | not taken | Go makes values of them, in the frame, before anything collects: applying an exit is a critical section. |
| Registers of a suspended generator or async function (`generator.vals`) | loose | The window as it was, unwritten registers too. |
| Words that an unwinding takes off the stack and puts back (`jitUnwind`) | loose | They are the stack's. |
| Values that Go reads off a frame to finish an instruction, and keeps in variables while it runs script (`jitRegLeftOn`'s callee and receiver, the function `jitRegArrowSeen` learns) | loose | They are on the goroutine's stack. Where no stack is scanned there is no JIT. |
| Words read by a look for code in use (`blReadHeld`, `blHolds`) | not taken | Compared with the addresses of code alone. A number among them keeps code a while longer, and no object. |
| What a RegExp or string routine keeps over a call of Go | strict | It lies in fields of its type (`saveOut` and the like). The routine's raw registers (`pollRegs`) are not taken: they hold offsets, counts and addresses, and the operands and keep cells of the code that called it hold the objects. |
| `argStack` | strict | Arguments that an instruction has read. |
| `leafArgs` of the JIT's state | not taken | The arguments of a leaf, side by side while it runs. A leaf calls no script, so nothing collects before it returns, and none reads them after. |
| The goroutine's stack and registers | loose | [Their scan](#the-goroutines-stack) trusts no word. |
| WebAssembly's frames and stacks | not taken | They lie outside this heap. What names an object of it is a `TracedRef`, by number and generation ([below](#webassembly)). |

A runtime that has no JIT takes the loose words as they are: there only typed
code writes a raw word to a slot, and its NaNs are canonical. A process that
cannot read the goroutine's stack [has none](#where-the-stack-cannot-be-read).

### Go code and the collector

No collection comes while Go code runs that calls no function: an allocation
only asks for one. It comes at a *safepoint* of the script's: a back edge, a call,
the start of a function, the end of a job or of a host's entry, one within
another's call too, wherever the runtime polls for an interrupt; and at any call that Go makes of a function
(`checkInterruptCall`), be it another built-in, which has no safepoint of its
own. A built-in that calls a function, by `toString`, a getter, a `Proxy` trap
or a callback, may so find that a collection has run when the call returns.
What it holds meanwhile is found in one of these ways:

| A reference in | is found |
|---|---|
| the value stack, a frame, a handle, a traced field, a record, a payload | always |
| a variable or an argument of a Go function | by reading [the goroutine's stack](#the-goroutines-stack); where that cannot be, [no collection runs meanwhile](#where-the-stack-cannot-be-read) |
| memory of Go's own: a slice, a struct, a map, a func value's captures | [only if the code says it holds it](#what-gos-memory-holds) |

`noGC` counts what forbids a collection (`EnterNoGC`, `LeaveNoGC`). While it is
above 0, the heap grows, and a collection that is due waits. It is for:

- **a critical section:** a stretch that runs no script and holds a view of a
  [string's bytes](#borrowed-strings), or leaves structures half made, as the
  making of a realm and the applying of an exit do;
- **an entry from outside that runs no script.** Each exported method of the
  root package that can touch the heap or run script opens an `EntryGuard`
  ([entry.go](../internal/vm/entry.go)). One that makes an object, or reads or
  detaches a buffer, raises `noGC` for the time of the call. One that may run a
  script leaves it alone (it is *audited*), were it but for a getter, a
  conversion or a key's `String`: the script may be a program. A getter that drops
  four million arrays had its process at 229 MB with collections held off, and
  has it at 14 MB (`TestEntriesLeaveNoGarbage`). `rootcheck -off` lists where a
  package outside holds them off around what may run a script, and its test holds the
  list empty;
- **an entry from another goroutine** while a frame waits, or another entry
  ([one goroutine](#the-goroutines-stack)), unless every call that waits is
  [known to hold nothing](#calls-that-hold-nothing).

No function lowers the count for another's frame. A host function is audited:
it holds public values, which are roots, so that the handlers of a server run
with `noGC` at 0. `Safepoint` with `noGC` above 0 panics.

### Where the engine waits for the host

A call within a host's call collects at its end as the outermost does
(`EntryGuard.exit`, `nestedSafepoint`): a function of the host's may make and drop
values in one call for as long as it likes (`TestWithinOneCallIsCollected`), and a
mark in steps goes on, and ends, meanwhile (`TestMarkEndsWithinOneCall`). It asks one
word first, whether anything may wait for a safepoint (`Heap.Waits`), which whatever
comes to wait sets (`TestWaitsForWhatIsAsked`). None is made where collections are
held off, nor at the end of a call from another goroutine than the one that waits,
whose stack could not be read, unless the calls that wait
[hold nothing](#calls-that-hold-nothing).

That adds no place where a collection may come: a host's function could always run a
script. What waits for one holds what it needs as it does for a script's:

| Waits for the host | Holds in variables | Holds in Go's memory | Found by |
|---|---|---|---|
| a Go function that script calls (`wrapGoFunc`), its result's and its error's conversion | the receiver, the arguments' slice | the arguments converted, as public values | the arguments' place on the value or argument stack; a public value's root |
| native code below such a call | nothing | registers and spills, in its context | the [maps of native frames](#maps-of-native-frames) (`TestJITHostCallsEndWithACollection`) |
| a built-in, an operator or a getter that calls one | whatever it computes with | its lists | the goroutine's stack; [what says it holds them](#what-gos-memory-holds) (`TestHostFunctionUnderBuiltins`) |
| the text of a map's key, a value's own conversion to script (`encodeReflect`) | the object half made, which has the elements before | nothing | the goroutine's stack |
| a Go sequence's next and its end (`encodeSeq`) | nothing before the call; the key, while the value is converted | nothing | the goroutine's stack |
| a module loader, a module's evaluation in Go, `import.meta`'s | the module that asks, its namespaces | the graph, the modules under way, the capability | the realm's table of modules; `hold`, `PinRef` |
| a handler of rejections or exceptions | the promise, the value thrown | the list of those to report | the handle scope around the list (`reportUnhandledRejections`) |
| a job of the host's, `AsyncWork`'s functions | nothing | the job | the queue's own trace, the job under way with it |
| a finalization callback that is the host's | the cell | the cells to come | the handle scope around the list (`runCleanups`) |
| `CloneCodec`'s three functions | the object at hand | what was met, what was made | `hold` of the serializer, `HoldValues` of what is made |
| the clock, the random source | whatever asked for the time | | collections are held off: they are to call nothing of the runtime |
| the source maps' loader | the error whose stack is asked for | | the goroutine's stack |
| WebAssembly's imports, streaming and modules | the arguments | what an instance refers to | the argument stack; the bridge's own roots |

`internal/cmd/rootcheck` follows the calls from each of these to the host's code and
back (`hostCode`), and `TestCallbacksMayMakeValues` has each callback of the public API
make values, all that is dead overwritten at each one's end.

### Calls that hold nothing

A program may be one call of a host's function that waits for as long as the program
runs, a server's, whose work is script that comes in from other goroutines. A
collection made there reads the stack of its own goroutine, not that of the call that
waits. It is made all the same where every call below that function is known to have no
reference in a variable of Go's that the frames, the value stack, a handle or a root
does not have too.

`Runtime.below` ([entry_below.go](../internal/vm/entry_below.go)) is what is known.
**Who says nothing is taken to hold something**: an entry begins with "holds", and
whatever a function nobody has read runs is held.

- An audited entry that runs a program, a call, jobs or a module says that it holds
  nothing (`SayEntry`), if it is the outermost or was made by the host's own code that
  runs open itself. What runs the script takes that first of all (`levelBegin`) and
  has the levels open.
- They stay open through a script's calls of a script, a base constructor's
  construction, a getter a site reads by its name, a generator's and an async function's
  steps and a job, whose callee and arguments are in registers of a frame, and through a
  bound function and `f.call`, whose arguments are on the argument stack. A site that
  reads `o.name`, or a global by its name, finds a getter that its cache does not name by
  a walk of its own (`siteProp`): `getProp`, which built-ins read by too, calls one held.
  So do a read that is written back (`o.name += 1`), one by a key, `super.name` and
  `this.#name`, and what a proxy or a namespace answers. A caller that may hold closes them
  round the call: a built-in's callback, an operator's conversion, a proxy's trap, a
  derived class's construction, `eval` (`runRegHolding`, `callClosure` and the like).
- A built-in that calls script and has all it goes on with in its frame or in handles may
  ask whether the levels below it are open (`saysOpen`, `calledOpen`), and leaves them so:
  `forEach`, a generator's `next` and the constructor `Promise`. It is told as a host's
  function is, by the site that calls it; called by another built-in it is told nothing.
- A call of a host's function names that function right before it enters it (`sayHost`);
  the host's own code runs open only if the function named is the one entered
  (`NewHostFunction`, `HostCode`). So a function of the engine's own, or a call that was
  refused and made again by a holder, takes nothing said of another.
- While that code runs, what is known says so (`belowCode`). What it calls runs the
  engine's own code first, and may come to a function of the host's with no script
  between. So each entry, and each exported function of package vm that may run script
  (`hostEnter`, `hostLeave`), closes the levels as it begins and puts `belowCode` back at
  its end: where it is not there as the host's code returns, a call of another
  goroutine's is under way.
- A posted function of the host's (`HostWork.PostHost`) and one that `EnqueueJob` was
  given (`EnqueueHostCode`) run open too, the engine's own posts and jobs do not.
- Optimized code is a holder: its registers and its frame's slots are found by the maps
  of its own goroutine's stack. Baseline code is none: it has every value in the
  window before it leaves for Go, and reads it there again after.

The state goes back with each call's return, and with the entry's guard where a panic
or a goroutine's exit passes the calls.

The functions that leave the levels open are a list, each with the reason why it may
(`TestRunRegCallersHoldNothing`, which reads the calls of the package: one that reaches
the loop and is not listed must close them). In the root package's tests every call of
the host's code that runs open has the calls under way read, and panics at one that is
not in `holdsNothing` (`Runtime.WhoHolds`). `TestWhatWaitsBelow` has what is found for
each way to a host's function, `TestCollectionFromElsewhereKeepsWhatWaits` collects
during the wait in each tier, and `TestWorkWhileTheProgramWaits` holds the heap of such
a program to its size.

### The goroutine's stack

A built-in keeps references in variables while it calls script. A collection
made below it reads the stack of the goroutine it runs on
([gostack.go](../internal/heap/gostack.go)). There is one rule, on every
architecture and version of Go: each word between the frame that asked for the
collection and the [host's outermost call](#where-the-hosts-stack-begins), or the
end of the stack where that is not known, is read, aligned to a word, as every form
a reference takes in Go code. What a word may refer to is kept. Nothing is
moved and nothing is written, so that a word which is a number and only looks
like a reference costs memory, not correctness. Every word is read in all of
these ways, whatever it looks like (`scanWord`, `TestStackScanForms`):

- as a reference, in either half of a word of 64 bits. A value has its
  reference in the lower half. A word may have two, and a variable of 32 bits
  may lie beside a half that nothing has written, with the upper half of a
  value or of an address that was there before: what the word as a whole looks
  like says nothing. Any part of an object counts, but of a large one the
  first 4 KB alone (`largeHead`): half of any address of the process would look
  like a reference into an object of hundreds of megabytes. Go code reaches the
  rest by an address; the references it makes by arithmetic or of an address
  are a list that `internal/cmd/rootcheck` keeps, and none is further in. No
  object lies past reference 0xFFF0_0000 (`objectsEnd`), which are the high
  halves of all values that are no numbers;
- as a place in the heap, in bytes from its beginning, and as an address in it:
  of an object, inside one, or at its end. A number of 32 bits beside the upper
  half of an address that was there before is an address too: the cage begins
  half way between two multiples of 4 GiB (`cageBase`), so that beside an
  address of the value stack or of the first chunks, which a frame has most, no
  small number of either sign leads to an object
  (`TestStackScanNumberBesideAddress`). Alone, a small number is a place and a
  reference below the first chunk, which lies 512 MB in or further
  (`firstChunk`); a cage of less than 8 GiB, as a process with thousands of
  runtimes has, reserves a quarter of its size more for that (`lowRoom`). A
  variable of one or two bytes leaves an address but for its lowest bytes, which
  leads up to 64 KB before or behind. Of an address of the value stack it still
  leads to the value stack, which begins at a multiple of 64 KB with an empty
  page below it, so that no address of a slot is a large object's end either
  (`reserveStackRegion`, `TestStackScanPartOfAStackAddress`). That takes some
  64 KB of a cage's addresses and no memory. Of an object's address it may lead
  to a neighbour, and keep that until a collection that does not meet the word;
- as an address in the Go structure of an object or a record;
- as an atom, in either half, in a major collection.

On a system of 32 bits a reference is an address, and so is each word looked
up, and, since `ptrAt` adds to the first chunk's address, a distance from
there, which is what the compiler keeps of a reference it reads twice. A
value's halves are two words, which the compiler may lay anywhere, or keep one
of, and the one with the reference tells by itself. The addresses of Go's code
and data are small there, and lie, read as such distances, in the chunks behind
the first: a word of the stack that is one of them keeps one object, with all it
leads to, for as long as its frame is there. So does any other number of some MB. A
number on the stack can thus keep a graph that is no longer used: too much stays, never
too little. That is one object a word at the most. Numbers do so on 32 bits alone; on
64 bits what is left of an object's address may, for a neighbour.

A value that is held only as something made of it -- an index, a length, a
slice of bytes in Go's memory -- is none of these. The audit finds that and not
the scan: such code holds the value itself too, or a handle, or copies.

- **When.** While a frame runs, or a call is made from Go whose frame is not
  there yet (`Heap.InFrame`, `callSafepoint`): the standard library's code that
  calls a built-in with no script running has references in variables too
  (`TestCallFromGoKeepsVariables`). While an entry of the host's lies within
  another, with a frame or without: the engine's code that waits for the host's
  may have some (`TestEntryWithinAnotherFindsWhatWaits`). And between `BeginUse` and `EndUse`, whatever
  collects there (`TestUseKeepsVariables`). A job loop at rest has nothing there.
- **A minor collection** looks for young objects alone. The part of the stack
  that is, word for word, what the last collection read has only old ones,
  and is compared and not looked up. A place where no object was is looked at
  again, since one may be allocated there.
- **A deep stack.** The first collection on it reads all of it. The next minor
  one waits until the script has allocated enough that reading stacks stays
  about a twentieth of its work, 32 MB at most (`goStack.floor`); not with a
  [memory limit](#the-memory-limit).
- **Not its own frames.** The words are read from the frame that asked for the
  collection up (`goStack.enter`): the frames of a collection hold no
  reference for another, and what is not yet written of them, some kilobytes,
  has what earlier calls left.
- **Not what is no frame's.** Go leaves four words above a goroutine's
  outermost frame, on arm64 five, and writes none of them, so that they have
  what the last one on that memory left (`stackSpare`).
- **What earlier calls left.** A frame has slots its function does not write,
  and a call laid where a deeper one was has that one's words there. The
  safepoint a collection was asked for at, or the next where script asked for
  it itself, clears the stack below its own frame, 64 KB at most
  (`Heap.ClearStack`), so that a word of the kind keeps what it refers to for
  one collection and not for as long as a loop makes the same call.
- **At the memory limit.** What stopped a script there is collected with no
  frame running, before the next call (`Runtime.forgetStop`), and so without
  the stack.
- **One goroutine.** The stack read is that of the goroutine that collects. An
  entry from another one while a frame or an entry waits -- a host function that hands the
  runtime to a goroutine and waits, `iter.Pull` -- raises `noGC` until it is
  back, unless the calls that wait are
  [known to hold nothing](#calls-that-hold-nothing), since Go may move the waiting
  one's stack or make it smaller (`Runtime.enterGoroutine`, `TestStackScanOneGoroutine`).
- **Chance.** An object may outlive its last use for as long as a frame is
  there with a word that looks like it: a number or an address that would be
  one of a reference's forms, also inside the object, or what an earlier call
  left in a slot the frame's function does not write -- a variable of a branch
  not taken, or the home of a register argument, which a callee writes only
  where it spills it (that of `regCall`'s arguments in `regCallSlow`'s frame is
  one). Such a word keeps one object and all that the object reaches: **no
  number of bytes bounds it**, and it lasts until the frame returns or writes
  the slot. `ClearStack` clears the stack below a safepoint after each
  collection, so that the calls a script's loop makes keep nothing so from the
  second collection on (`TestClearStack`, `TestSweepLetsEndedStatesGo`). The
  frames above the safepoint it does not reach. Those that run the script itself
  have a few such slots, the homes of `nativeLoop`'s and `regCallMiss`'s
  arguments among them, with what Go's allocator or the heap's left there,
  often an address where a payload came to lie later: in some 7 of 100 runs one
  of 301 dropped objects stayed so while the script waited in a loop, another
  each time (`TestWaitingFramesKeepNothing`). The others are those of a built-in that waits for its callback, of an operator that
  waits for a conversion or a getter, and of a host function that a script has called. In 28 of 420 combinations
  of what a script did before and what it then waited in, one or two of the
  hundreds of objects it had dropped stayed for as long as one of these waited.
  Clearing 2 KB of stack before each built-in that is given a function left 6
  of the 28, and cost 60 to 110 cycles a call, a third more for `f.apply`; so
  it is not done. A `WeakRef` may then still answer, and a finalization
  callback come later; neither comes too early. A test of what is let go of
  collects on a goroutine of its own (`collectApart`), whose stack has none of
  these words, and fails for what is still alive.

#### Where the host's stack begins

The frames above the host's outermost call are the host's and whatever called it. No
reference lies there that nothing else has: what the public API gives a host has a
root. But a program may make one call of the engine's and be in it for all of its run,
so that a word there which looks like a reference, a number or what a function before
it left, keeps what it leads to for as long. Such words kept hundreds of megabytes of
a benchmark's dropped trees in some of its runs. So the
outermost entry says where the stack ends for the collections within it
(`Heap.HostEnters`, [gostack_end.go](../internal/heap/gostack_end.go)), and they read
nothing further out.

- **Whose.** An entry of the public API's (`EnterGuard`) alone, made while nobody has
  the runtime: no entry, no use (`BeginUse`), no frame and no call from Go whose frame
  is not there yet. Those are the entries before which a collection would not read the
  stack at all. The others, `EnterEntry`'s among them, have the stack read to its end:
  the debugger's, those of a WebAssembly stack on a goroutine of its own. An entry
  within the outermost changes nothing: a host function that a script has called may
  have a reference from the engine alone, and its frames are below the end. Code of the
  engine's that called the host under a frame and with no entry would lose what it has;
  the test packages' check finds it (`HeapsShut`,
  `TestHostUnderAFrameNobodyEntered`), and elsewhere such an entry has no end.
- **What the host has.** That no function outside packages `vm` and `heap` has a
  reference in a variable over an entry, but one the script's list or a root has too,
  is asked of the source (`rootcheck -above`, `TestNothingHeldAboveAnEntry`).
- **Where.** At the caller of the function that has the guard, whichever that is and
  whatever was inlined into it: each frame has a word with the address of the same word
  of its caller's (amd64's `BP`, arm64's `R29`), and the first such word above the guard
  ends the guard's frame. The arguments that came in registers have their homes above
  that, in the caller's frame, so that as many words are read there as any method of the
  public API has of arguments and results (`ArgumentHomes`, which `TestArgumentHomes`
  counts from the signatures). Where the words do not lead there, and on the
  architectures that have none (`EndsStack`), the stack is read to its end.
- **How it is kept.** As a number of words from the stack's outermost, which stays as
  it is where Go moves the stack or makes it smaller (`TestHostEndWhereTheStackMoves`),
  with the goroutine it is of: a collection on another reads all of that one's stack.
  It is dropped as the entry ends, by a panic or the goroutine's exit too, though a use
  begun within goes on. What the last collection read is not taken as read by one with
  another end (`TestHostEndMovesOut`).
- **Two runtimes** whose scripts call each other through the host on one goroutine each
  have an end of their own (`TestTwoRuntimesOnOneStack`).
- **What is left.** A word within the end may still look like a reference by chance:
  half of an address of Go's, a pointer that a frame of the engine's has, may equal one.
  It keeps the object there, and what that leads to, until its frame goes, which under a
  host's one long call may be the end of the run. In 8 of 960 runs of the benchmark that
  builds and drops trees such words held more than 100 MB. They were in frames of
  several functions, and the address, where it was looked up, was of Go's heap, a stack
  there among it, or of its collector's own memory. No rule passes over a word that is an
  address as a whole: a reference beside a number of 32 bits may look the same.

#### The forms the compiler makes

What Go's compiler keeps of a reference was read out of the compiler: a copy
of it that reports, after register allocation, each value made of a `Ref`, a
`Value` or an atom that is spilled, passed on the stack or stored there. It
compiled the engine for amd64, arm64 and 386, plain and with the JIT, with Go
1.25.14, 1.26.0, 1.27.4 and the development tree of December 2026. What it
named, and what might have been:

| Form | Is it made | What meets it |
|---|---|---|
| A value or a reference as it is | Always | Either half of a word |
| Two of 32 bits in one word, a reference and a length or another reference | Yes: batches (`refOf` beside a count), structures of two references | Either half |
| A reference beside a half nobody wrote | Yes: a variable of 32 bits in a slot of 64 | Either half, whatever the other says; `localeCompare`'s was once read as an address and its string freed |
| The tag alone, the reference shifted out or masked | Yes | Nothing has to: code that needs the reference again has kept the value, since nothing gives it back |
| A reference as a place, times 8, with or without a field's offset or an index | Yes, on 64-bit systems | A place in the heap |
| An address, base plus place, plus offset, plus index times 8, only the sum kept | Yes, most of all in loops | An address in the heap |
| A pointer at an object's end | Yes: a loop's, a slice's of no length | The word less one too |
| A pointer past its end, or before its beginning | Not kept over a call: Go code reaches objects by `ptrAt` and `unsafe.Slice` of their own length | `rootcheck`'s list of references made by arithmetic is what may lead away from a beginning; `checkptr` runs hold the pointers to it |
| A distance from the first chunk's address | Yes, on 386: `ptrAt`'s subtraction, once for the reads on both sides of a call. arm and mips take the same generic rules and so the same subtraction. On 64-bit systems the sum is with the cage's base, and the distance is the place | The word plus that address, on 32-bit systems and WebAssembly |
| One moved out of its branch, before the loop | Yes, Go 1.27: the address is of the same object, or of offset plus nil | An address; nil plus an offset names nothing, and only Go's own collector minds it (`hoistcheck`) |
| Vector registers of a copy | In them only between two instructions: a copy of 16 or 32 bytes calls nothing | Its source and its result are words in memory |
| In a register as the collection starts | No: [below](#no-register-keeps-a-value-over-a-call) | The caller's frame |
| An atom shifted with flags, or less a base | Yes, to look a shape's edge or a key up | Nothing has to: no function that holds one reaches a collection |
| A number that a hash, a comparison or the index into a cache (an atom's low bits) made | Yes | Nothing: none is made back into a reference |

No form is left that the rule does not meet, so that there is no check of the
built program. A new version of Go is judged by what it does:
`TestStackScanForms` holds a string in each form over a collection, and
`TestStackScanRandom` values in forms and beside words chosen by chance, over
minor and major collections under poison. CI runs them with each version of Go
it has, on amd64, arm64 and 386, and without optimizations too, where every
variable is in memory.

#### What is relied on of Go

No version of Go is listed. The first heap of a process checks the thing itself
(`goStackError` in [gostack_check.go](../internal/heap/gostack_check.go)),
once, on goroutines of its own. That takes 51 microseconds on an AMD
Threadripper PRO 9985WX, and 37 in a 386 build there (`BenchmarkGoStackCheck`).
It looks for:

| Relied on | Where Go has it | What notices a change |
|---|---|---|
| The assembler can name the goroutine's record: `g`, or `(TLS)` on 386 and amd64 | `cmd/internal/obj`, each architecture's register or `TLS` | The build fails, or the bounds are not found. |
| The record has the stack's two bounds side by side, low and high, among its first 32 words | `runtime.g.stack`, `runtime.stack`; `struct G` of `runtime/cgo/libcgo.h` has the same two words first, and the prologues of `cmd/internal/obj` load the guard after them | `findBounds` looks for them and takes the pair that has a local variable between and the goroutine's first call at its end. |
| Go writes both as it moves a stack | `copystack` in `runtime/stack.go` | `checkGoStack` grows a stack by 500 calls, finds the first call at the new end, and each call's word between. |
| Frames lie one below the other in one piece, under four words that are no frame's | `newproc1` in `runtime/proc.go`: `totalSize := uintptr(4*goarch.PtrSize + sys.MinFrameSize)` | The same check; `TestStackScanSpare` for the four words. |
| No register keeps a value over a call, so that what a function still needs is in its frame | [Below](#no-register-keeps-a-value-over-a-call) | `keepOverCall` has 32 whole numbers and 32 floats live over a call, more than any architecture has registers, and looks for each on the stack. |
| On amd64 and arm64 each frame has a word with the address of its caller's, the innermost in a register | `cmd/internal/obj/x86/obj6.go`, `cmd/internal/obj/arm64/obj7.go`; `src/cmd/compile/abi-internal.md`, "frame pointer" | `wordsAbove` takes only words that lead further out and come past the guard, and otherwise has the stack read to its end; `TestHostEnds` fails then. A frame with no such word is passed over, and more is read. |
| A stack is moved, or made smaller, only where its goroutine calls a function, and not where it is stopped between two instructions | `newstack` and `isShrinkStackSafe` in `runtime/stack.go` | Nothing looks for it. The words of the stack are copied by a function that calls none (`copyStack`), and no address of one is kept after that. |

`TestGoStack` fails where the check does, and says which of these it was. A
workflow of its own ([next-go.yml](../.github/workflows/next-go.yml)) runs it,
and the tests of the collector, with Go's development tree every week.

#### No register keeps a value over a call

If a register were the callee's to preserve, a value could be in no frame while
a collection reads them. None is:

- `src/cmd/compile/abi-internal.md`, for the architectures that pass arguments
  in registers (amd64, arm64, loong64, ppc64, riscv64, s390x): "There are no
  callee-save registers, so a call may overwrite any register that doesn't have
  a fixed meaning, including argument registers."
- `src/cmd/compile/internal/ssa/regalloc.go`, for all: "Function call clobbers
  all the registers but SP and SB." It is made so by the operation tables: in
  each `_gen/*Ops.go` the calls (`CALLstatic`, `CALLclosure`, `CALLinter`) have
  `clobbers: callerSave`, and `callerSave` is every register the allocator uses.
  On 386 (`386Ops.go`) that is `gp.union(fp)`, with `AX CX DX BX BP SI DI` and
  `X0` to `X7`; on arm (`ARMOps.go`) `gp.union(fp).union(buildReg("g"))`, with
  `R0` to `R9`, `R12`, `R14` and `F0` to `F15`. These two pass arguments on the
  stack, in the caller's frame, which is read too.
- Assembly has to follow the same rule. The engine's own has no reference in a
  register that no frame, map or context has, where it calls Go back:
  - the interpreter's handlers (`nativeCallH`): their registers are the value
    stack, and what they have beside it is written to the context first;
  - JIT code (`callGo`, and the stubs `jitGoDirect`, `jitAppendGo`,
    `jitAddGo`, `jitCallBuiltinGo`): a site writes its live registers to its
    frame, which is read [by its map](#maps-of-native-frames). `callGoClobber`
    fills every register after a call in a test build, so that code which
    trusted one would be wrong at once;
  - those that no collection is reached from (`rootcheck -why`): `jitBigLeaf`,
    the stubs of the math functions, `jitRegExpRefillGo`,
    `jitStrRefillGo`, `jitCharCodeGo`, and the barrier's (`jitRememberObjGo`,
    `jitElemBarrierGo`, `nativeStoreRefGo`, `nativeRememberObjGo`,
    `nativeElemBarrierGo`), which save what they take on the stack; and
    `jitLeafGo`, which calls a built-in that is a leaf: none of those comes to
    a collection (`watchLeaf`);
  - none changes the goroutine's stack pointer or runs on another stack, so
    that the frames above it are where the scan looks.
  Go's own that calls back (`reflect.call`, `runtime.morestack`) keeps the
  arguments in its frame.
- A goroutine stopped between two instructions (`runtime.asyncPreempt`) does
  not collect the engine's heap. Its own collections begin in a call it makes.

#### Where the stack cannot be read

Where the check finds that one of these does not hold, no stack is read:
`Heap.ScansStack` is false for the whole process. Scripts run right, and
slower.

- **No JIT** (`initJIT`): its raw words on the [value stack](#the-value-stack)
  could not be told from references (`TestNoJITWithoutTheScan`).
- **No collection where a function that may hold a reference waits.** When one
  is due, `Runtime.mayCollect` lists the calls under way (`runtime.Callers`),
  down to the host's entry. Each function of the engine among them must be on a
  list of those that keep nothing over a call that the frames, the value stack
  or a handle do not have too (`holdsNothing` in
  [heap_noscan.go](../internal/vm/heap_noscan.go)): the interpreter's loop, its
  calls and constructors, the same of typed code (an asm.js module's), async
  functions, jobs and modules. A function that
  nobody has read is not on it, so that a new one is safe from the start: it
  holds collections off until it returns. Built-ins that call back, getters,
  generators, `super()`, spread calls and `eval` do.
- **An entry of the host's inside a running script** holds them off unless the
  calls it was made under are [known to hold nothing](#calls-that-hold-nothing), on
  its goroutine or another.
- **What a memory limit stopped goes later.** `Runtime.ClearStop` is not among the
  functions listed, so that the collection it makes elsewhere before the next call
  ([roots](#roots)) is not made here: what the script filled goes at the next
  safepoint where a collection is due.

What it costs is memory: a program that spends its life in one `forEach`
collects nothing until that returns. A loop, calls, methods and promises
collect as often as ever (`TestCollectsWithoutTheScan`). Runtimes that read the
stack pay nothing for any of this, not even a count.

`QJS_NOSTACKSCAN=1` has a process run so, and the root package's tests are the ones
to run with it: their scripts come in through the public API, so that every function
between an entry and a collection is the engine's or a host's. Package vm's tests are not
run so as a whole. Most call the runtime from a function of their own, which is a function
nobody has read: it holds collections off, and a test that counts collections finds none.
Those that are about these rules make single runtimes so (`testConfig.noStackScan`), in
every run of the package:

| What is asked | Tests |
|---|---|
| a loop, a call, a constructor, an async function and a job collect | `TestCollectsWithoutTheScan` |
| a poll and a heap that is spent collect, and only where they may | `TestPollCollectsWhereACollectionMayBeMade`, `TestHeapSpentEndsTheScript` |
| none is made under a function that is not listed, however deep | `TestUnknownFunctionHoldsCollections` |
| operators, property access, calls, iteration, classes and built-ins lose nothing over the script they run | `TestHandlersHoldWhatTheyRead`, `TestGoCodeHoldsWhatItReads` |
| a text read in place, and what a callback is given, are there after one | `TestViewsUnderCollection`, `TestCollectionAtACallbackHasWhatItIsGiven` |
| a host's function collects, and what waits for it loses nothing | `TestHostCallCollectsWithoutTheScan`, `TestWhatWaitsOpenLosesNothing` |
| an entry inside a running script, on its goroutine or another | `TestEntryWithinAUse`, `TestEntryOfAnotherGoroutineHolds`, `TestEntryAllocatesNothingWithoutTheScan`, `TestStackScanOneGoroutine` |
| a runtime left alone is collected | `TestIdleCollectedOnce` and the tests beside it (`idleTestModes`) |
| a debugger's work waits for the frame | `TestDebuggerWorkWaitsForTheFrame` |
| no JIT | `TestNoJITWithoutTheScan` |

What they leave out: the package's other tests, more than nine of ten, run only where
the stack is read. Seven places ask whether a collection may be made before they make one:
`Runtime.GC`, a poll, a safepoint, a heap that is spent, the end of an entry inside another,
an entry of another goroutine, and the end of an outermost entry. Without the question one
of the tests above fails for each of the first six. The seventh has no test that fails: no
call is under way there, so that the answer is always yes. No job of CI runs in this mode;
the root package's tests are run in it by hand, and those of `stdlib`, `wasm/wasmjs`,
`inspector` and `cmd/qjs`, whose Go code calls into the engine, pass in it too.

A function of a test's own that a script calls and that collects asks first whether a
collection may be made (`collectBelow`), as `Runtime.GC` does:
`TestFunctionsOfTestsAskToCollect` finds one that does not.

### What Go's memory holds

A list a built-in gathers, a structure it fills, a func value's captures and
an exception on its way out are in memory of Go's own, which no collection
reads. What holds a reference there over a call that may run script, or
reaches a safepoint, says so (internal/vm/heldrefs.go): `hold` a structure
that visits its own references (`traceHeld`), `holdValues` a list whose
length is settled, `newHeldList` one that grows, `holdPayload` the state of
an object not made yet, `holdThrown` an exception's value, `heap.PinValue`
one value. A structure that nothing is written into any more is held by
`holdComplete`. What is held is kept until the scope it was held in is
closed; a minor collection reads [what is new in it](#roots). Who holds
something opens a scope and closes it on every way out (`openHeld`,
`closeHeld`), a built-in too: nobody that calls one has a scope for it. A
host package does so by `OpenHeld` and `CloseHeld`. `rootcheck -scopes`
lists each built-in, each function that native code calls and each that a
host does that may come back with something held; a job has a scope, and so
has a function of the host's that a script calls (`hostFunc`). In a heap that
is checked every built-in's function is asked as it comes back, and one that
leaves something is named there (`watchHeld`).

Elsewhere the lists are looked at where a check for an interrupt comes. 65,536
values, atoms or lists are no fault by themselves, but are noted
(internal/vm/heldlong.go), and the outermost entry under way goes back, as it
ends well, to what was held as it began. What the host held before stays; an
entry within another, or within a function of the host's, lets go of nothing;
and a generator or an async function that waits has what it needs in its own
record (`TestLeftHeldIsLetGoOf`, `TestWaitingFunctionsHoldNothing`). What
grows between two checks, or after an entry's last, is not noted: a hold that
has ended by the next one is nobody's loss, and one that is left is found in the
next entry, which goes back to its own beginning and so keeps it. A test
fails on what an entry leaves, however little (`checkEntryExit`), and says with
it what was noted.

A method of `Array.prototype` works on a primitive as on an object that is
made of it, which is in no frame. So that no array's call has a scope for
that, `viewReceiver` makes no object of a primitive but refuses it, before
anything a script can see, and `onPrimitive` has the same method run again
on the object it makes, and holds (`TestArrayMethodsOnPrimitives`).

What the public entries hold over a script's or a host's code:

| Function | calls | in variables | in Go's memory | which is found by |
|---|---|---|---|---|
| the conversions of `Encode`, `Set`, `NewArray`, a call's arguments and a Go function's results (`encodeAt`) | a map key's `String`, an error's `Error` | the object or the array it fills: each element is in its array before the next is made (`NewArrayWith`) | | the stack |
| `SetModule`, `DefineSyntheticModule` | the same, for a later export | | the exports | a handle for each |
| `Call`, `New` | the same, for a later argument | | | a handle for each argument that is converted |
| `Decode` | getters, conversions | the object it reads | the names of the keys | `HoldKeys` |
| `Value.Keys` | a deferred module's body | | the names | `pinKeys` |
| `Serialize` | getters, the codec | what it reads | the objects met, by where they lie; what it transfers; a `Map`'s entries | `hold`, `holdValues`, handles |
| `Deserialize` | the codec's `Revive` | the object it fills | what is made so far | `HoldValues` |
| `Await` | a `then` getter, jobs | the promise | | what the host has of it, until the end (`KeepAlive`) |
| `Get`, `Set`, `Index`, `Len`, `String`, `AppendString`, `Float`, `Equal`, `Error.Stack`, `Promise.Resolve` | a getter, a setter, a trap, a conversion | the receiver, what it is given | | the stack |

`TestEntriesKeepWhatTheyHave` calls each with a script that drops what it can reach and
has both collectors run.

Arguments are kept by who makes the call, on the value stack or the argument
stack, never in a slice made for it.

`internal/cmd/rootcheck` finds what holds a reference and does not say so
([tools.md](tools.md#rootcheck)), in package vm and in the packages around it,
and its tests fail on any. It is Go's code that it reads: of native code's it knows
nothing. What the tool takes for granted is in its rules, each beside its reason: which
types are reached from the roots, and which functions run no script though their code
names one that does. A call of which it does not know what it calls is taken for one of
the host's.
`testdata/held.js` in package vm has a case for each kind of holder, run
with a full collection at every safepoint
(`TestGoCodeHoldsWhatItReads`).

### Calls from other goroutines

`noGC` is a plain field of the runtime. Two goroutines that raise it at once
could lose one of the two, and a collection would then run where none may. So
**an entry that may be called from any goroutine touches neither the count nor
the heap.** It sets an atomic flag, or puts numbers, Go data and public values
on a queue with a lock, which the runtime's goroutine empties. It neither takes
a `vm.Value` out of a public value nor frees a slot. These are the entries:

| Entry | Does |
|---|---|
| [`AsyncWork`](../asyncwork.go)'s `Post`, `Done`, `Complete`, `Ref`, `Unref`, and what they call of [`HostWork`](../internal/vm/hostjobs.go) | queue a function, count work |
| the `done` of an asynchronous module loader | queues the source or the error |
| `Runtime.Context` | reads an atomic |
| the [watcher](../stopwatch.go) that stops a script | writes 0 into the counters of back edges and interrupts, and reads two depths, all without synchronization, on purpose |
| [`HostSharedMemoryGrown`](../internal/vm/host_hooks_shared.go) | stores a shared memory's length, one atomic; it knows no runtime |
| `DebugPost`, `RequestPause`, a debugger target's `Detach` | queue a function, set a flag |
| `Serialized` and its `Copy` ([clone.go](../clone.go)) | hold bytes and tokens, no reference of a heap |
| `Atomics.notify` in another runtime, the timeout of a `waitAsync` | queue the number of the waiter's slot |
| the cleanup that counts Go's cycles ([passed.go](../internal/gopace/passed.go)) | adds to a count, notes [what the heaps have allocated](#what-has-been-allocated-since-a-cycle) by then, by an atomic of each, asks for the cycle that came to be due while that one marked (`cycleEnded`), and has the runtimes that rest [looked through](#values-a-host-has-dropped) on a goroutine, which takes each as a collection of an idle runtime does |
| a compile's worker | reads and writes [its job](#background-compiles) alone |

A `Post` to a closed runtime calls the host's function with `ErrClosed` on the
caller's goroutine; the engine touches no heap there. The goroutine of a
suspended WebAssembly stack counts as the runtime's: one of the two always
waits for the other over a channel (`TestHeapEntriesFromAnyGoroutine`).

### A collection while the host is away

A collection comes as a script allocates or a call ends, so that a runtime nobody
calls would keep what its script let go of last. It is therefore collected on a
timer's goroutine ([idle.go](../internal/vm/idle.go)). But for the memory of dead
large objects that is [given back](#reserving-and-committing) it is the one use of a
heap by another goroutine than its runtime's.

**A word says who has the runtime** (`idleState.use`). The host has it from its
outermost entry to that entry's end, whatever the entry waits for: a function of the
host's, one that is waited for on another goroutine, compiled code, a job. The
collection takes the word only where nobody has it, by a compare and swap, and so
does an entry; each sees by it all that the other wrote. So **an idle collection never
falls into a call.** What relies on that:

- Between two calls all that the host can name has a root, a public value's
  [cell](#public-values) or what holds a module, a realm or a promise for it, and no
  function of the engine is under way whose variables a collection would have to know.
  The stack that is scanned is the collecting goroutine's own, which has nothing.
  A method of a public value's reads what the value names before it has the runtime, and
  may need the value no more: it keeps the root until it has the runtime, or is done
  (`Value.keep`), so that a root Go's collector finds dead is dead for good
  (`TestReadsOfValuesKeepThem`, `TestDroppedValuesBesideACollection`). The standard
  library, the inspector and WebAssembly's bridge read it by `hostaccess.Pinned`, only
  with the runtime in hand, and what they get is a handle's until its scope is closed.
- Compiled code calls Go functions that make no collection and need no map of what the
  code holds. None may come from elsewhere while such a call lasts
  (`TestIdleNotWithinACall`).

**Every call that uses the runtime takes the word**: `EnterEntry` does, and what
only reads it, or writes something a collection reads, is between `BeginUse` and
`EndUse`, which may be nested in entries and contain them. What a host does most, to
read or write a plain property, an element or a length, or to ask for a buffer's
bytes, takes the word for that long alone (`ReadProp`,
[entry_read.go](../internal/vm/entry_read.go)): it runs nothing and makes nothing but
the root of what it finds, and wherever it would, or a collection is due, it lets go and
the method makes its entry, which begins anew. A getter that an outermost read finds is
handed on instead (`ReadGetter`): the read keeps the word, and the method enters with it and
calls the getter (`EnterFound`), or lets go (`LeaveFound`). Nothing comes between the two,
so that what the read found still holds. So what the values given ask for waits
for the host's next call and no longer, though that only reads
(`TestReadsPutOffNoMoreThanOneCall`). An empty object is made so too (`MakeObject`,
[entry_make.go](../internal/vm/entry_make.go)): it lies in room that is there, so that
no collection comes while only a variable of Go's names it, and where there is none the
method enters. What waits for the safepoint at an entry's end has it enter too, for one
that is made within another as for an outermost one. That goes for the public
package's methods, and for what reaches a `vm.Runtime` by `hostaccess`. What no
collection writes, an object's kind, the bytes of a flat string, the words of a
BigInt, is read without it. A new method that does neither is a data race that shows
once in many hours; the tests call every exported one, and use the library, while
the runtime is collected on other goroutines without a pause, for the race detector
to see (`TestEveryMethodBesideACollection`, `TestLibraryBesideACollection`). An
allocation without the word is found at once in the packages around the engine, whose
tests have the heap shut while nobody has the runtime (`vm.HeapsShut`,
`TestAllocationWithoutTheRuntime`), and so is a collection asked for there, a sweeper
registered or the heap's checks set, but where a test has the runtime never collected at
rest (`apitest.Heap`); package vm's own are not covered.

When such a collection is made, and what it leaves, is under [What a heap keeps when
nobody calls it](#what-a-heap-keeps-when-nobody-calls-it).

### Borrowed strings

Go code reads a heap string in one of two ways
([heap_strings.go](../internal/vm/heap_strings.go)):

- **`strBorrowGo(s)`** gives a view without a copy: a Go string over the cage's
  bytes, of `s` flattened first. `strBorrowUnits16` does so for the UTF-16
  units. A view lives inside a critical section: no script, no collection, no
  other goroutine while it does; both panic where `noGC` is 0. A function that
  is given a view keeps it in no cache, receiver, error or callback.
- **`strCopyGo(s)`** gives a string that may go anywhere: to go-intl, whose
  results keep parts of their input, into an error, to the host.

---

## The write barrier

A minor collection must know every old object that may refer to a young one.
The barrier records an old object at its first write after a collection.

| Event | `markColor` | `logged` | In the remembered set |
|---|---|---:|---|
| allocated | young | 1 | no |
| survives a minor collection | live color | 0 | no |
| first write of a reference to an old object | live color | 1 | yes |
| further writes | live color | 1 | as before |
| scanned by the minor collection | live color | 0 | no |
| a major collection starts, the live color flips | the other old color | 0 | no |
| survives it | live color | 0 | no |

There are two barriers. Both are for a store of a reference; a number, a
boolean or `undefined` needs none, but for the layout that comes with it
([Records](#records)): a property that is added, whatever its value, a deletion
and a new prototype log the object. Optimized code leaves the test out where
its block has made the object, or told of it, with nothing since that may
collect (mir's `isTold`; the code of a checked heap traps where that is wrong).

The **object barrier** is for a store into a
fixed slot: a property, a cell, a field. `obj` is the object that owns the
slot, also when the slot is in its `PropStore`:

```asm
TEST byte [obj + 1], LOGGED_BIT   ; bit 2 of gcFlags
JNZ  done                         ; young, or logged already
CALL rememberObj                  ; sets the bit, appends obj; never collects
done:
```

The **element barrier** is for a store into slot `i` of a `ValueArray`, a
`PropStore` or an `EphemeronTable`. It asks for cards first, since in a store
that is logged the card of each new slot must still be marked:

```asm
MOVZX f, byte [store + 1]
TEST f, CARDED_BIT                ; bit 6
JNZ  carded                       ; out of line
TEST f, LOGGED_BIT
JNZ  done
CALL rememberObjStub
done:

carded:
TEST f, COLOR_MASK                ; bits 0..1
JZ   done                         ; young: its first scan covers every slot
MOV  c, dword [store + 8]         ; allocCap
LEA  c, [store + 16 + c*8]        ; the card table behind the slots
MOV  k, i
SHR  k, 6                         ; card number
OR   byte [c + k/8], 1 << (k & 7)
TEST f, LOGGED_BIT
JNZ  done
CALL rememberObjStub
JMP  done
```

Go's `ObjectBarrier` and `ElementBarrier`
([barrier.go](../internal/heap/barrier.go)), the handlers' and the compilers'
follow these listings, and there are no others (`TestHeapElementBarrierCards`).

Beside a heap of Go's, whose barrier is one test of a flag that all stores
share, the interpreter's store of an object takes 0.7 instructions more into a
property (43.9 for 43.2, `prop_write_object`) and 2.3 more into an array's
element (54.5 for 52.2, `array_write_object`), and in each one jump more is
taken, to the test of the owner's bit. Only a store of a reference to the heap
pays that: 37 % of the values stored in properties by Web Tooling, 24 % by the
V8 suite and 11 % by Octane.

1. **No safepoint lies between a store and its barrier.**
2. **The object that holds the slot is logged.** A named or symbol property, a
   new `vals` or `elems`, a prototype or a payload: the object. An indexed
   element, or a range of them: the `ValueArray`.
3. A bulk write to a carded store (`copyWithin`, `splice`, `unshift`, `fill`)
   marks its range of cards; to another it logs the store
   (`StoreElemRange`).
4. **A new store** in place of an old one, a private copy of a shared one too,
   starts young. It is filled, then published into `elems` through the array's
   barrier, and scanned in full when it is first reached. If its allocation
   fails, the array is as before.
5. **The barrier never collects,** so it can run anywhere. The remembered set
   grows as it must.

### Writes into Go payloads

An object's payload and a record are Go's memory, and a store of a `Value` or
a `Ref` into them is a plain store, which tells nobody. A minor collection
calls the `TracePayload` of an old object only if the object is logged, and
the `TraceRecord` of a record only if the record is touched. So:

1. **A write of a reference into a payload is owed the object barrier of the
   object that has it**, `Heap.ObjectBarrier(owner)`; one into a record,
   `Heap.TouchRecord` (`touchRealm`, `touchModule`). A write is a store to a
   field, an element, a map or an `append`, through whatever pointer or slice,
   to anything the tracer reads. The payload keeps its owner where the code
   that writes it does not have the object. Entries of a store on the heap
   that a payload names, a `Map`'s, take the element barrier instead.
2. **Nothing that may collect lies between the write and the barrier**, in
   whichever order they come. A call into script, a safepoint and an entry's
   end may collect; an allocation does not.
3. **It is owed for an atom, a record's number or pointer and a `TracedRef`
   too** ([Records](#records)). **None is owed** for what is no reference (a
   number, `Undefined`), for a `TracedRef` just made, which has a list of its
   own, for a cache's pointer to a layout, which the sweep clears, for a payload that is not
   attached yet (`objSetData` tells of the object itself), for a
   root that every collection visits whole (the runtime's fields, a payload
   that `HoldUntil` or `holdPayload` holds). What several objects share, none
   of them known where it is written, goes on a list that a major collection
   visits (`groupsTold`).
4. **The current realm is a root, and another is not.** So what is written
   through `r.Realm` needs no barrier, and who makes another realm current
   does it by `pushRealm` and `popRealm`, which touch both.
5. A function that writes into a payload it is given may leave the barrier to
   its callers, and each of them is held to it.
6. **A payload is one object's.** One that two had would owe word of both. A
   built-in's await gives its state up to what it awaits next
   (`settleAwaitState`), and what one payload reaches through another is the
   other's to tell of.

**What a larger table replaces** lies dead until the next major collection, and a word
left on the goroutine's stack may still lead to it, so that it must name nothing that a
minor collection frees. Of a young value stored into it just before, it is enough that
the store was told of as the table's own: the minor collection then keeps the value.

| Replaced | Its stores are told of as | What the old one keeps |
|---|---|---|
| a table of properties | the object's | nothing: `ObjReserveProps` leaves it empty (`TestTableThatWasLeftIsEmpty`), and clears the slots inside the object that it moves |
| an array's elements | the store's own (`ElementBarrier`) | its values, which live as long as it does |
| a store that arrays share | none: it is not written | the same |
| a `Map`'s or `Set`'s entries | the store's own | the same |
| a weak table | the table's own | the same, of the pairs whose key lives; those of a dead key are cleared, since a table that was written is looked at |
| a record of a few index keys (`KindRecordWord`) | the record's own (`putRecordVal`) | the same |
| index keys in order, a generator's frame, a string builder's parts, any payload | the object's | nothing the collector comes to: it is on Go's heap, and a collection reads the payload there is |

`internal/cmd/rootcheck -barriers` finds a write that is told of nowhere, too
late or only under a condition of the barrier's own, with the fields taken from the tracers themselves
([tools.md](tools.md#rootcheck)). `TestEveryPayloadWriteTellsABarrier` holds
package vm, plain and with the JIT, `wasm/wasmjs`, `inspector`, `stdlib` and
the root package to no finding. The functions that need no barrier for another
reason are listed with it in `vmBarrierRules`, a list that only shrinks. What
the check does not see is what native code and the generated handlers store;
the look at what is remembered ([Checking the
collector](#checking-the-collector)) is for those, and for a barrier told of
another object. What the JIT keeps of a function `jitYoung` lists, and
`checkJITListed` and `rootcheck -names` check.

---

## Collection

### When a collection starts

| Collection | Is due when |
|---|---|
| minor | 4 MiB have been allocated since the last collection: small and large objects, payloads and records, together; bytes on Go's heap count twice |
| major | at the end of a minor one, when the heap has [grown by enough](#when-a-major-one-is-due) since the last major one; or when the cage's [reserve](#when-memory-runs-out) was opened; or after a [cycle of Go's](#values-a-host-has-dropped) that calls for one; or [two minutes after the last one](#when-a-collection-starts); or when a host asks (`Runtime.GC`) |

- The bytes in use are the sum of `OccupiedLineBytes`, `LargeObjectBytes`,
  `GoExternalBytes` and `RecordBytes`
  ([what these are](#statistics)). *Live bytes* is always something else: the
  bytes of the objects that the last major collection marked. External bytes
  count one for one.
- Bytes on Go's heap count twice for the minor trigger, since a payload that a
  collection lets go of stays until Go's collector has run too, which first
  lets as much again be allocated. A function with data of its own has 120 bytes
  there to 48 here.
- **The minor trigger adapts.** A minor collection in which half or more of
  what was allocated lives has marked it for nothing: it is doubled then, up to
  what the last major one left in use and 8 MiB (`maxAdaptiveMinor`), and goes
  back to 4 MiB once less than a quarter lives. That gives the nodes of a tree
  time to die; beyond 8 MiB it saves next to nothing, and makes the longest
  pause longer by as much as survives (`TestMinorTriggerGrowsToItsBound`). While it is raised, a minor collection that would
  end with a major one is left out, and the major one made at once.
- What records keep besides their own bytes is counted
  apart (`RecordSideBytes`), and as bytes on Go's heap: the syntax
  trees that functions of evaluated code keep until they are first called, and
  the indexes and keys of layouts. No minor collection is due by them, since
  none frees a record.
- **A quiet heap is collected too** (`Heap.Polled`). One that is only called
  now and then, or whose script is a loop that allocates little and does not
  end, may never allocate enough for a major collection, and would keep for good
  what its script let go of. Every 16th turn that ends, or interrupt check of a
  script that runs, looks at the clock; two minutes after the last major
  collection the heap is collected, at the next safepoint, and its idle memory
  given back, as for `Runtime.GC`. Each such collection that frees less than a
  sixteenth has the next wait twice as long, up to 32 minutes; but two minutes are enough
  where a value that the host dropped was found since the last one read the host's
  values (`TestFoundWhileAMarkIsOpen`). A host function
  that runs for minutes is not interrupted, and nothing is collected until it calls
  the runtime or returns
  (`TestStaleStackSlotsAreSwept`, `TestCollectedInATurnThatRunsOn`,
  `TestCollectedWhereQuiet`).
- **An idle heap is collected on another goroutine**
  ([below](#what-a-heap-keeps-when-nobody-calls-it)), eight to sixteen seconds after
  the runtime's last call that allocated anything to speak of.
- Twice is `GOGC=100`'s factor.
- Empty blocks of about one cycle's allocation stay committed over a
  collection, so that a program that allocates steadily does not have the
  system take pages and give them back.

(`TestHeapCollectionTriggers`)

**What that comes to**, in the peak of the Web Tooling Benchmark without the
JIT, marked in steps, five runs of each tool in a process of four CPUs on
linux/amd64, against the engine as it was with its objects on Go's heap. Each
tool alone peaks 10 to 27% lower; only all 18 in turn, in one runtime, peak 2 to
6% higher, by the blocks kept empty for the next round of allocation:

| Peak, resident MB (medians) | Go's objects | This heap |
|---|---:|---:|
| typescript alone, the largest | 516 | 467 |
| jshint alone | 516 | 435 |
| acorn alone | 526 | 434 |
| all 18 in turn | 660 | 673 |

What the last row is made of, each line a median of its own over six runs:

| At the peak, MB | Go's objects | This heap |
|---|---:|---:|
| Go's heap, alive at its last cycle | 292 | 204 |
| allocated there since, or dead | 261 | 112 |
| free there, in spans and in pages | 72 | 81 |
| lines with something alive | | 90 |
| the free parts of the blocks those are in | | 60 |
| blocks kept empty | | 67 |
| large objects | | 13 |
| large memory kept for the next | | 14 |

Most rounds use all but some megabytes of the empty blocks again before the next
major collection. The last ones, where the peak lies, collect for Go's heap and
use hardly any; but to keep no more than the last two rounds took, and to give the
rest back block by block, lowered the peak by 3 MB of 625, less than it differs
from run to run.

### When a major one is due

One rule (`Heap.dueAt`, [gaps.go](../internal/heap/gaps.go)) goes by two sizes: the
heap's own memory, which is its lines and large objects, and what its payloads
and records keep on Go's heap. Both are compared with what the last major
collection left of them. A major collection is due

- **once the heap's own memory has as much garbage in it as that one left in
  use.** As much of what is made is taken to die as died of what the heap had
  grown by before that collection (`keptOf`): it is due at twice the bytes in use
  that one left, where all did, and at three times, the most, where half or less
  did (`TestMajorGoesByWhatDied`). A program that loads keeps most of what it
  makes, and a collection at each doubling marked all of it for little. Where
  [gaps are filled](#allocation) it is due once the heap has grown, past its gaps,
  by as much as is alive;
- **or once both together have grown by twice what it left of them, what is on
  Go's heap counted twice** (`majorGrowth`, `TestMajorGoesByGosHeap`). To Go's
  collector all of that is alive, the part that has died here too, and it lets
  its heap grow by as much again: the two growths multiply. A script whose
  objects have little on Go's heap never comes to this one before the first, and
  one whose data is there nearly always does.

In either case the heap has grown by 4 MiB at the least, the least that Go's heap
grows by between its cycles, and each byte counts once for that, whichever heap
it is on. Counted twice there too, it would be what a minor collection is due at,
and each of a script that makes layouts, or functions of a text, had been a major
one (`TestMajorsAmongMinors`). Where the process is near the limit its host has
set for Go's memory (`GOMEMLIMIT`), a growth by a quarter is enough, if as long has
passed since the last major collection as that one took
(`TestMajorNearTheLimit`).

What the factor buys and costs, over 16 programs that keep 200,000 to a million
objects, each with the JIT and without, on one processor of a Threadripper PRO
9985WX (sums of each program's median of two runs, and of its highest peak):

| `majorGrowth` | 10^9 instructions | peaks, GB | major collections |
|---|---:|---:|---:|
| 1 | 716 | 10.4 | 382 |
| 1.5 | 680 | 11.5 | 278 |
| 2 | 649 | 11.6 | 229 |
| 3 | 643 | 13.2 | 183 |
| the engine on Go's heap | 697 | 22.2 | |

### What a heap keeps when nobody calls it

A heap collects as it allocates. A host that runs one script in each of its
runtimes and then leaves them alone gives them no occasion to: what the scripts
let go of stays, and with it the memory kept for objects to come. 200 runtimes
that had each grown an array to 2,500,000 elements held 12.3 GB so.

**As a turn ends, large garbage goes** (`Heap.TurnEnded`): the large objects the
turn let go of, and the steps by which its arrays grew, are up to as much as
lived before. Where a heap has 8 MB of large objects then, and has allocated as
much of them since its last major collection, or had that one made while a
script ran, with all that the script held, it is collected at the turn's last
safepoint. A host that calls often is not to pay for one that does not call
again: a heap has 4 ms for these collections at first, and a 256th of the time
that goes by, and none is made that is thought to take more than is left, or
than 10 ms. That goes by what the last collections took a byte, those marked in
steps with all their steps (`TestTurnsEndAfterSteps`). Small objects do not count
here: those left have come through minor collections, and are as likely what the
host has loaded as what the turn has let go of (`TestCollectedAsTurnsEnd`,
`TestTurnLeavesNoLargeGarbage`).

Where a collection would take longer, in a large heap or on a slow machine, the
garbage stays as the turn ends. It is bounded all the same: large objects and
buffers count for the heap's growth as all else does, so that the next major
collection is due at three times what lives at the latest
(`TestRefusedGarbageIsBounded`). And it goes once the runtime is left alone, below
(`TestTurnRefusesALongCollection`). Opening a mark in steps at the turn's end
instead would keep the pause short, but free nothing then: its end comes some
turns later, where the heap's growth brings one anyway, or never, where the host
does not call again. So a turn's end opens none.

**All heaps of a process together keep 128 MB for large objects to come**
(`warmOver`). What each keeps goes back by itself only seconds later ([Reserving
and committing](#reserving-and-committing)), and a host may make hundreds of
runtimes in that time. One that adds to it past the bound has those looked at
that have not touched theirs since the last look, which then lose it
(`TestWarmMemoryOfManyHeaps`).

**What can wait reads no weak pointers while Go's collector marks.** Who reads one as
that marking is about to end stands still until it has ended, on a busy machine for 30 to
270 ms, and collections of this heap come when Go marks, as dropped values are found by
it. So neither the look above nor the lists of idle functions are gone through then, nor
the JIT's code of functions that are gone
(`TestWarmMemoryIsLeftWhileGoMarks`, `TestIdleListWaitsForNoMark`). The engine reads weak
pointers through package [weakref](../internal/weakref/weakref.go), which is package `weak`
but in a build with the verifier's tag, where it counts who reads one. What does so in a
host's turns is few and known (`TestVerifyWeakReadsOfTurns`):

| Reads weak pointers | When |
|---|---|
| Spare memory of the process's other heaps (`warmOver`), the lists of idle functions as they fill (`idleNote`, `jitNote`), dropped host values (`SweepDroppedHostRoots`) and the poll for Go's cycles (`PollGoGC`) | not while Go marks |
| Idle functions at the end of the turn after a cycle (`idleLook`), the JIT's code of functions that are gone (`regDropGone`) | not while Go marks, but once a second cycle has ended: near a memory limit Go marks all the time |
| The runtimes that are at rest, dropped ones among them, as a cycle or a turn ends (`lookAtResting`) | not while Go marks, but of each once a whole mark has gone by since it was last read |
| Caches that the turn before let go of (`turnCachesTake`) | once a turn, for some turns after one that asked for them |
| Collections of this heap: tables by function, the JIT's caches, layouts | each; one wait for each cycle of Go's at the most |
| Compiles, installs and invalidations of the JIT; a table that doubles; a layout that a collection had let go of, at its next use | as they come |
| Freezing and aging of syntax trees, the idle timer's looks, snapshots, the verifier's checks | on other goroutines, or in no turn |

**A runtime that is left alone is collected whole**, small garbage and all, on a timer's
goroutine ([idle.go](../internal/vm/idle.go)), while [no call is in
it](#a-collection-while-the-host-is-away). Past a megabyte allocated since memory was
last given back the heap asks to be looked at (`Heap.IdleWanted`), as the call ends, and
a timer is set. It is looked at every eight seconds until it has allocated less than a
megabyte between two looks, no call being in it at the second, and collected then if
what it has allocated is an eighth of what it has in use, too.

A call that allocates next to nothing may let go of much: of an array that an earlier
call made. So the first call after a collection asks for looks as well, half a minute
apart, and the runtime is collected at the fourth in a row before which nobody has
called: two to two and a half minutes after the last call, as Go's collector runs where
it has not for two minutes. After that there is no timer until the next call
(`TestIdleAfterLittle`). A look at a runtime that is called more often finds a flag set
and takes 2 µs; the collection, with 200 MB alive, 70 ms of another goroutine's, in
steps of two. Closing the runtime stops its timer. A look is asked for by number: one
asked for late, by who found what the host had dropped while a call or another look ended,
takes the place of no newer one, and none is set once the runtime is closed
(`lookAfter`, `TestIdleLateLookReplacesNone`).

`CollectIdle` marks [in steps](#marking-in-steps), whether or not scripts' collections
do, of about two milliseconds each; a small heap, whose whole collection is no longer
than a step, it collects at a stroke. A mark that a script had opened it brings to its
end, and makes one more: the first has kept what the script let go of last. Between two steps the collection lets an entry in
that waits (`awaitUse`), and goes on five milliseconds later, or by the script's own
collections if the runtime is busy by then. The last step, which sweeps, is the longest
an entry may wait for: 6.8 ms with 200 MB alive, where the others take 2. A host that
calls often and allocates little makes none of the steps itself (`stepMark.byIdle`). As
many runtimes as a quarter of the CPUs are collected at once.

**In a process that goes on, it is collected sooner.** What a runtime at rest keeps of its
garbage is in the process's peak as soon as the others have allocated as much, which on a
busy machine is long before eight seconds have gone by. So the process has a second
clock, of what it allocates (`gopace.Turns`): a turn is over once both kinds of heap have
allocated what lives on both. A runtime that nobody has used from one turn to the next is
at rest, and is collected as above if it is worth it, or if a cycle of Go's has [passed it
by](#values-a-host-has-dropped) (`settle`, `settlingList`, `TestSettledByTheTurns`). No
cycle moves that clock (`TestTurns`), so that the cycle an idle collection asks for brings
no other about; the collection itself allocates next to nothing. As many are collected at
once as above, a quarter of the CPUs, however many are at rest. The eight seconds stand
beside it, for a process that allocates nothing and so has no turns.

The list has the runtimes by weak pointers, and most of what a host has dropped is on it.
A turn ends as Go's next cycle is due, and with one CPU that marks by the time the list is
looked at. Each read then would keep its runtime for the cycle, with all it has on Go's
heap, and Go sets its next goal by what the cycle finds alive: 300 runtimes dropped one
after another came to some 500 MB so, for some 180. So a runtime that a mark comes before is
looked at once that has ended, in the same turn, and the others are not looked at again
(`settlingList.look`, `TestSettlingWaitForTheMark`, `TestDroppedGoThoughATurnEnds`). Where
Go marks each time, one is looked at in a mark once a whole one has gone by since it was
last, or came to be asked for. That goes by the runtime and not by the list: where a look
came to some between two marks each time, the others would wait for ever
(`TestSettlingWhereGoAlwaysMarks`).

**It gives back what the turn's end keeps**, too. `Runtime.GC` keeps the blocks of a
nursery, for the script that may run next; after an idle collection four heaps of a
process at most keep those, and 64 KB of the value stack, for the first call after the
rest, which else has 150 page faults (`Heap.keepsWarm`). The others keep nothing
(`Heap.GiveFree`). A chunk with nothing alive goes back whole. In the others the free
blocks' pages do, by themselves: the chunk stays committed, the blocks are taken like
any free ones, and `CommittedHeapBytes` leaves them out. So do the pages of the value
stack above its top, which a deep recursion had touched, and those past its first 65,536
slots are committed no longer (`Runtime.giveStack`). Where the system refuses, or a
heap poisons what dies, they stay.

**Go's heap** has garbage of the script's too, a few megabytes a runtime, and Go's
collector comes to it two minutes after its last cycle where nothing allocates. Once an
idle collection has ended and the process has allocated less than a megabyte in the
second after, it is asked for a cycle and to give back what that frees
([`gopace.Idle`](../internal/gopace/gopace.go)): if as much as 4 MB, and a quarter of
what the last one found alive, have been allocated since that, so that many runtimes
idle at once come to one cycle. What is in use of a heap whose host has been given
values counts with it: the host may have dropped them, as the answer to its last call,
and only a cycle tells. Where one does, the runtime is looked at once more, a second
later (`lookAtResting`, `TestIdleAnswerDropped`). Not with `GOGC=off`, and not where
more than 256 MB are to be scanned, a third of a second of CPU: a host's own gigabytes
are left to Go's own time.

**What it sets off** is the host's to run. The callbacks of a `FinalizationRegistry` are
queued, and who waits for the runtime's jobs is woken (`HostJobsReady`). The timer has
the runtime by a weak pointer, so that it keeps none alive, and does nothing for one
that has closed. `Close` has the runtime to itself from its beginning to its end
(`BeginClose`): a step that went on beside it could find a sequence of the host's
dropped once the queue of its jobs is closed, and run the sequence's end itself
(`TestCloseWaitsForACollection`, `TestIdle*` in packages vm, gopace and quickjs, `TestCollectIdle*`).

A panic of the collection's is kept, with its stack, and the heap is not collected any
more. The word says so (`useBroken`), so that the host's next call finds it where it
takes the runtime (`idleBroke`): it leaves the runtime as a panic within a call does, and
panics with the same value on its own goroutine. The runtime's context is cancelled then
and not before, or a loop that waits would end without a word; it is woken instead. A
collection makes no object, so that it does not run out of memory of itself; were it to,
the runtime would be closed, and nothing panic (`TestIdlePanicIsTheHosts`,
`TestIdleOutOfMemory`).

What the two do, alone and together, on a Ryzen Threadripper PRO 9985WX, in megabytes the
process has: 200 runtimes with the standard library, made on eight CPUs with other work
beside them.

| | neither | the turn's end | left alone | both |
|---|--:|--:|--:|--:|
| an array grown to 2,500,000 elements in each, as the last is done | 9,490 | 1,500 | 8,170 | 1,770 |
| ten seconds later | 9,490 | 1,500 | 830 | 740 |
| 20 MB of small garbage and some requests in each, as the last is done | 7,880 | 7,570 | 7,610 | 7,050 |
| ten seconds later | 7,880 | 7,570 | 1,810 | 1,560 |

The first request that a runtime gets after twelve seconds of rest, in milliseconds, the
median and the 99th percentile, and what the process has after five requests to each:

| runtimes | neither | both |
|--:|--:|--:|
| 1 | 1.5, 2.3; 36 MB | 1.6, 3.1; 32 MB |
| 10 | 1.0, 2.0; 405 MB | 1.5, 3.3; 94 MB |
| 100 | 1.0, 5.8; 3,240 MB | 1.5, 2.9; 690 MB |

A host that makes a small call each millisecond with 100 or 200 MB alive has the same
times with either: a median of 2 to 3 us, and 0.3 to 0.5 ms for the longest call.

### Marking

The heap has a **live color**, `oldA` or `oldB`. A minor collection gives the
young objects it reaches the live color. A major one clears the line maps of
all blocks, swaps the two colors, and marks from the roots; so every old object
is unmarked at once. A walk over the headers to clear them would be impossible:
a dead object may begin in a line that has been used again and end in one that
a live neighbor keeps, with arbitrary bytes where a header would be sought
(`TestHeapMajorColorReset`).

**An object is alive if its color is the live one or immortal** -- and, for
what asks it of a `Ref` that may be dead after a major collection, if the line
it begins on is marked too (`isLiveMajor`): an object dead for two major
collections on a line a neighbor keeps has the live color again. What sweeps a
weak table asks the `isLive` it is given and never the header.

```text
visit(ref):
    if ref == 0: return
    hdr = header(ref)                           // of vals and elems: the store's
    if hdr.markColor is live or immortal: return
    hdr.markColor = liveColor
    hdr.logged = 0
    if not hdr.largeObj: markLines(ref, allocSize(ref))
    if hdr.kind == EphemeronTable: ephemerons.push(ref)
    else if hdr.kind is no leaf: worklist.push(ref)
        // leaves: FlatASCIIString, HeapBigInt, RawArray

visitValue(v):                                  // a tagged word
    if v is a heap reference: visit(its Ref)
    else if v is a RecordNumber: mark that record

scan(ref): visit every strong reference of the object, its stores
           and its payload's among them

scanRemembered(owner):
    if owner.kind == EphemeronTable: ephemerons.push(owner)
    else if owner.carded: visit the slots of its dirty cards, below initLen
    else: scan(owner)
```

`visit` stops at every live object, remembered ones too, so no cycle or shared
part is scanned twice. A remembered object is scanned once, by
`scanRemembered`, not by `visit` (`TestHeapRememberedCycle`). The dirty cards
are the one shortcut, for a carded store alone, since its cards cover all its
slots. An array whose store has dirty cards, a store without cards, a cell, a
function or a payload's owner is scanned whole
(`TestHeapArrayMixedEdgesAndCards`, `TestHeapSmallAndCardedStores`).

**A large heap's headers are asked for ahead** (`drainAhead`). What marking
waits for there is the header of each object it finds, which is in no cache. So
what is found is put aside, eight references at a time; the headers of a full
batch are asked for together, by the processor's prefetch instruction, and the
batch before it, whose headers have come meanwhile, is marked. The order in
which objects are marked is another, what is marked the same (`TestMarkedAhead`).
At a minor collection an array with neither a payload nor properties
has only its elements to trace. The batch marks the array without putting
it on the worklist if it has no elements or their store is in a block
known to be old. A major collection still visits the layout and store.
Where the headers are in the caches after all, as where many objects refer to a
few, that only costs. So a heap with 8 MB in use or more is marked in stretches
of 1,024 objects, each of which is timed, and goes the way on which an object
took less; the other is tried after 8 stretches, and ever later, up to 128,
while it is slower (`drainSome`, `TestAheadByTime`). Minor collections, whose
objects are young and may be in the caches, and major ones, in steps or not,
decide apart (`TestAheadChosen`). A smaller heap, and one whose checks are on, is
marked one by one.

### A minor collection

1. **Strong marking.** Clear stale slots ([S1](#the-value-stack)). `visit` the
   [roots](#roots). `scanRemembered` each object of the remembered set. Drain
   the worklist: pop, `scan`. Then do the same for what may be no reference: the
   words of the value stack (`visitLoose`), those a map says are live too, and
   the goroutine's stack. Most of them name what is marked by now, and need no
   search for where the objects of their block begin.
2. **Ephemerons.** For each [table](#weak-references) on the list, `visit` the
   value of every entry whose key is alive; of an old carded table, the entries
   of its dirty cards.
3. **Repeat** draining and step 2, and where that finds something once more, let
   the pairs [wait for their keys](#weak-references), so that chains over several
   maps hold in any order (`TestHeapEphemeronFixedPoint`).
4. **Weak references.** The [verifier](#checking-the-collector) runs here,
   before anything is cleared. Then clear dead targets and entries, queue the
   `FinalizationRegistry` callbacks that are due, and sweep the touched
   records, the listed caches and code, and the runtime's *swept* tables.
   A minor collection has nothing to do for an old object, and the runtime's
   tables name thousands. It tells one by its block and does not read it: a
   young object is in a block that was taken to allocate in since the last
   collection, or is a large one (`inOldBlock`, `TestInOldBlock`).
5. **Release and sweep.** Go through the payloads of young objects: a dead
   one's slot is given up, and its bytes taken off the charge. Free the dead of
   `youngLOS`, move the others to `oldLOS`. Empty the remembered set, clear the
   cards scanned, and set `logged = 0` on its objects: only now, after step 3,
   so that the next write logs them again (`TestHeapRememberedRearm`). Sweep by
   line the blocks used since the last collection, and return empty chunks to
   the pool.

### A major collection

The same marking, from the roots alone, with these differences:

- It clears all line maps, the remembered set and its cards, and flips the
  live color, before it marks. There is no remembered set to scan.
- It visits [records](#records) by their numbers, not by the touched list, and
  drops those it did not reach.
- After all else is marked, the shapes that [caches know](#caches), and the
  code of functions that the JIT's learning names, are visited where their
  prototype or realm lives (`TraceLast`).
- Weak processing covers every weak entry. Dead dynamic
  [atoms](#shapes-and-atoms) go last, since shapes and templates name them.
- It goes through all payloads and large objects, old ones too
  (`TestHeapExternDirectMajor`), sweeps all blocks and gives back idle chunks.
- It decides whether [gaps are filled](#allocation) until the next one.

Callbacks of a host or of script never run while marking or sweeping.

### Marking in steps

A major collection's marking is made in steps
([steps.go](../internal/heap/steps.go)), each right after a minor collection, so
that the pause is that of the two together and not of the whole heap. Everything
else of a major collection, the sweep among it, is made at once at the end. A small
heap is marked at a stroke all the same (below), and so is every one where
`heap.Config`'s `Steps` is not on: `QJS_GC_STEPS=0` has a process's runtimes do so,
to compare the two, and to tell whether a fault is the steps'.

What it is for is the longest time a script stands still. `internal/cmd/v8bench/pauses`
times each turn of a small request's work beside records that live; on a Ryzen 9
9950X3D2 under Windows with all its 32 CPUs free, medians of processes of 200,000 turns
or more, ten for the last two columns beside 50 and 200 MB and three for the rest:

| Records alive | A turn, middle | Longest, at a stroke | Longest, in steps | Longest, objects on Go's heap |
|---|---:|---:|---:|---:|
| 10 MB | 5 us | 3.7 ms | 3.1 ms | 2.2 ms |
| 50 MB | 5 us | 28.1 ms | 5.9 ms | 2.5 ms |
| 200 MB | 5 us | 147.9 ms | 6.0 ms | 1.3 ms |
| 10 MB, with the JIT | 3 us | 3.9 ms | 3.0 ms | 2.7 ms |
| 50 MB, with the JIT | 3 us | 23.9 ms | 5.9 ms | 2.7 ms |
| 200 MB, with the JIT | 3 us | 121.5 ms | 6.0 ms | 1.0 ms |

The last column is of the engine with its objects on Go's heap, whose collector
marks on other CPUs, which were free here, and took about three times as much of their
time as the script ran (four with the JIT), whose middle turn was 9 to 11 us (7 to 8).
Its longest pause depends on how many CPUs the process has, and the longest in steps does
not. Pinned to one or four, with `GOMAXPROCS` the same, medians of ten processes, without
the JIT and with it:

| Records alive | CPUs | Longest, in steps | Longest, objects on Go's heap |
|---|---:|---:|---:|
| 50 MB | 1 | 5.9, 5.9 ms | 47.5, 46.3 ms |
| 50 MB | 4 | 5.9, 5.9 ms | 10.6, 12.1 ms |
| 200 MB | 1 | 6.0, 6.1 ms | 116.6, 106.5 ms |
| 200 MB | 4 | 6.1, 6.2 ms | 32.2, 29.1 ms |

Of the turns 99.9% take under 0.3 ms either way. It costs some of the time that all
takes: V8's Splay without the JIT, which keeps nearly all it makes, scores 2.7% less in
steps than at a stroke on a Ryzen 5 3600 (6,556 and 6,736), 2.3% less than when objects
were Go's.

**Two colors while a mark is open.** `openMark` leaves the live color as it is:
it now means *old, and not reached yet*. The other color, `alsoLive`, is the
mark's. A step swaps the
two for its duration (`beginStep`), and its lists of work for the collector's
own, so that `visit` and `scan` are the same code in both; `isLive` takes either.
The last step swaps the colors for good. Until then nothing is dead that was
alive when the mark was opened.

**A line has two bits,** in the byte it has had for one: 1 for the minor
collections, by which lines are in use as before, and 2, `lineReached`, set by a
step for an object it reaches. The last step has the reached ones be the marked
ones (`reachedLines`), and the sweep frees the rest. Between two collections
every line's byte is 0 or 1 again, or, with a mark open, up to 3: what reads
one tests it for 0.

**Steps come right after a minor collection only,** when no object is young. So
a step never meets a young object, and every write since the last step is one
the minor collection was told of: the remembered set, the touched records, and
what it found by lists of its own. `handOn` gives them to the mark before the
minor collection forgets them:

- an old object that was written is scanned again if the mark has reached it; if
  it has not, it will be scanned as it is then. Of a large store the dirty cards
  are enough. A payload's list that notes what it was given since the last
  collection ([Roots](#roots)) is not read again. What is new in it the minor
  collection finds, and it alone, and as it scans such an object that the mark has
  reached it notes each reference for the mark, in the same pause. The rest was
  there as the mark came to the object, or was new to an earlier minor collection
  since, which did the same;
- where such an object is not reached but its table of properties is, which only
  a word on the stack leads to, the table is scanned again;
- a touched record that the mark has been at is traced again;
- what the minor collection reached from its own roots (the generators that run,
  cursors, the realms that are current, new traced references) is noted as
  references, records and atoms (`noteRoot`), not as the holders: they are no
  objects of the heap's, and all the mark needs is what they had. What a minor
  collection holds only for want of asking, as every symbol that is a key, is
  not (`VisitPassing`).

Nothing is needed for a reference that is taken away or overwritten. The mark
keeps what it has reached, so that an object that dies meanwhile stays until the
next major collection.

**What survives a minor collection while a mark is open** counts as reached
([promoted.go](../internal/heap/promoted.go)): it gets the mark's color and both
bits of its lines. The minor collection scans it, and looks at all that it
refers to. What is young survives with it, and what is old and not reached yet, by a
reference or by a number (a layout, a realm, a template), is noted and given to the
mark by `handOn`, once, if it is one of the few that much of what is made names
(`stepMark.told`). So everything that counts as reached refers only to what is
reached, or is on the mark's lists, as after a step, and no object is scanned by the
minor collection and by the mark again. In V8's Splay that was a third of all the
mark scanned.

It is so of the kinds whose references `drainPromoted` knows: objects, arrays,
functions, their tables, captured variables, strings and numbers. An object with a
payload, an exotic one, a symbol, an accessor and a table of weak keys name what only
a major collection asks for, atoms for one. They get the color of what is not
reached, and the mark comes to them by their owner, or is given them with what an
owner that counts refers to (`TestPromotedCountsAsReached`). So does a table of
properties whose object is old: it is read with its object.

What survives so and dies before the mark is at its end is kept by it, until the next
major collection. That is next to nothing more than without: the mark kept 22.6%
more than one at a stroke would in Splay, for 22.2, and 12.3% for 12.4 in Web
Tooling's tools.

**What is made while a mark is open** is born young, and is found by the minor
collection, by its holder's barrier or by the last step; so is a record, by whatever is given its number: the
records of code that is evaluated keep its syntax tree, on Go's heap, and die
soon. A traced reference is born marked, and what it names visited, and so is an
atom as its number is given out, past the end of the marks too. An atom that is *found*
by its name needs nothing, since it is on the stack until something told of it
holds it.

| Written | Told by |
|---|---|
| a property, a captured variable, a rope made flat, a string's UTF-16 copy | the object's barrier |
| a layout given to an object, whatever value goes with it | the object's barrier ([why](#the-write-barrier)) |
| a table of properties that is grown or replaced | the object's barrier; the slots of a table are read with its object, whatever color it has |
| an element | the store's barrier or card |
| elements moved inside their array | the same, for the slots written |
| a payload | its object's barrier, or a list that every minor collection reads |
| a record | `touch` |
| a record, atom or traced reference named by any of these | the holder's barrier (`rootcheck -barriers`, `Remembered`) |
| frames, registers, handles, a runtime's fields, the value of a cell that is open | nothing: roots, read in the last step |
| inline caches, feedback, what compiled code names | lists of the runtime's: what was filled since the mark was opened, which the last step visits (below) |
| weak tables, caches of strings | nothing: asked at the end, and what they give out is on the stack |
| an immortal object | never written: its page is read-only |

**What a minor collection passes over**, as it frees none of that kind or none that is
old, it does not tell the mark of either. So it passes over something only where the
write into it tells the mark by itself, or where the last step reads it whole; a
minor collection that visited all, only so that the mark is told, would cost what the
passing over saves. These are all there are:

| Passed over | What tells the mark |
|---|---|
| a realm's modules | the write (`addModule`): the realm is a record, and touched |
| a realm's registries and templates, but the new ones | the minor collection visits the new, where the realm is current; a write into another realm touches it (`keepRegistry`), and so does leaving one (`popRealm`) |
| what is not new in a payload's list | [above](#marking-in-steps): each entry was new to one minor collection |
| handles' atoms and what is not new in the handles, in the slots of the host's values, in held lists, in the runtime's queues and tables; the modules a fetch has met; the keys `JSON.stringify` was asked for; the RegExps the runtime keeps; code that runs, was retired or is held to be given out (`jitState`) | they are roots, and the last step reads all of each. What is taken from one before that and put elsewhere, the holder there is told of |
| the texts of keys, results of `RegExp.prototype.exec` that may be used again (`reuseTable`) | nothing: they are weak, and the last step's sweep asks of each, as no look ahead passes by a realm |
| the layouts that caches name; what compiled code and its feedback name | the lists of what was filled since the mark was opened |
| WebAssembly's objects | the last step walks them again (`WalksFrom`) |

`rootcheck -barriers` knows the first two: a realm's field that not every collection
visits is told of like any other record's, although the realm that is current is a
root. `TestModulesDuringOpenMark` and `TestRegistryOfAnotherRealmsCallback` add to
each while a mark is open that has been through the realm.

**The end.** Once the lists are empty, the roots, the goroutine's stack and the
ephemeron tables are read and followed, in steps again (`stepOn`), until that
gives little: a stale word on the stack may lead to much. A card of an ephemeron
table whose keys are all reached is *settled* (`scanPairs`): their values are
reached, and nothing changes that but a write into the card. No later round reads
it, nor does the end. The last step then
reads all of them once more, WebAssembly's walks and what the caches took too,
follows what is new, pairs that [wait](#weak-references) among it, and goes on as
a major collection does after marking. The caches that name layouts and atoms by
number are swept in it, before a number is given out again.

What the program has made since the last round, and keeps, only the roots lead to: a
tool that was parsing left the last step a tree of 190,000 objects, which it took 8
ms to mark. So the roots are read again, and followed in steps, where the minor
collections since the round before have kept more than a megabyte that does not count
as reached (`TestLastStepFindsLittleNew`).

A few words of the goroutine's stack may lead to much that nothing else has led to:
in Web Tooling's tools to 120,000 objects, 2.6 ms of the last step. So the stack is
read just before it, after the look ahead and in the pause that is to end the mark,
and what it leads to is followed in steps, up to eight times in a mark, so that it
ends (`TestLastStepLeavesTheStacksTreeToSteps`). A stroke has none of the readings
after the first: they are left out of what one is thought to take, by which a small
heap chooses between the two (`TestStrokeIsToldWithoutTheRounds`).

It is the one step that cannot be cut short, and so has a pause to itself: the
pause in which the look ahead (below) ends does not go on with it once it has taken
a millisecond, and the next comes after a sixteenth of the nursery, with little for
its minor collection to do (`TestLastStepHasAPauseToItself`). Nor does the script
make way for the cycle of Go's that may be asked for at its end, but where there is
no other CPU: the cycle's idle workers had it wait for 3 to 6 ms more
(`gopace.letBegin`).

**The look ahead.** Nearly nothing that lives names anything that dies: of the
templates of a bundle's thousands of functions, one to three in a hundred. Yet
the sweep asks each cache of each function, each layout's transitions and all
that the JIT learned. So that is asked before the last step, in parts of a
step's length (`lookAhead`), once the lists are empty and the roots have been
read again: of each record that is reached, whether it names anything that is
not. What does not is *clean*, and stays so, since marks only grow, until
something is written into it. The last step passes by the clean ones and sweeps
the rest.

The question is the sweep itself. `SweepRecordWeak` is given an `isLive` and an
`isRecordLive` that say yes to everything and note where the answer was no
(`recordLook`): what the sweep asks of, the look has asked of, and the two cannot
come apart. It holds a sweep to two rules: it writes nothing where nothing is
dead (`Heap.Looking`, for what it does besides), and it asks also of what it
could tell is dead by itself, a layout whose record is gone, by the number 0,
which no record has (`shape.dead`, `recordGone`). The JIT's code, what each
function learned and its parked pools are looked at each by itself in the same way
(`jitLookPart`), with the number of the major collection as the mark of a clean one.

A look lets go of nothing that a record names (`TestLookAheadSweepsNothing`,
`TestLookAheadLosesNoCacheEntry`). What is not reached by then is not known to be
dead: a layout that a cache names lives for as long as its prototype
(`askCachedShapes`), which is only settled at the end of the mark, and a program that
makes and drops objects of a constructor has none of them at most moments. Swept at
the look, the caches of such a program lost what they had learned at every
collection. Nor may anything pass for swept before the end: what a function learns
after the look has to be swept with what it had learned before
(`TestLastStepSweepsWhatIsLearnedAfterALook`).

The owners of payloads are looked at for the stack's sake: a word of it may point
into a payload of which no reference to the owner is left (`scanOwners`). There may
be tens of thousands, and nearly all are reached by then. The look lists those that
are not (`lookExterns`), and the last step asks no others but the ones that came
since, there and as it lets payloads go (`TestLookAheadAtPayloads`).

The last step does not walk what the JIT has either, some thousands of functions'.
The look lists what it left (`jitLook.left`): code and learning that is not clean,
of a function or a realm that is gone, or that keeps a template which the mark had
not reached (`traceJITKeptTemplates`). The last step goes over that list and over
what was told of since (`TestLastStepPassesByTheJITs`), and asks of all that came under
a key since whether its function and its realm live (`unitMade`). Code parked or put back
after the look has it go over everything (`lookAgain`).

A table of the runtime's is looked at in the same way (`lookPart`): of the
string constants the last step asks those the mark had not reached, and those made
since (`TestLookAheadAtConstants`).

What makes one that is clean unclean again:

| Written | Told by |
|---|---|
| a reference, a layout, an atom | `touch`, as ever: the record is traced again too |
| a layout's transition, the layouts of a spread, the one a site of empty arrays keeps | `NamesLayout`, where the layout named is not reached |
| the function a template was last run by, its code, its key | `NamesWeakly` |
| a property site's cache, a call's, a construction's | the lists a minor collection goes by (`youngCaches`), on which, while a mark is open, a cache is put whatever it was filled with; each minor collection hands them on (`filledCaches`) |
| what the JIT learned, its code as it is installed or put back, its pools | `jitYoung`'s lists, handed on alike |

What is on the lists the last step visits as the template would have
(`TraceFilled`), and sweeps (`SweepFilled`). Whose a listed site is, is not known,
so that a layout that a dead function's cache was given may live until the next
major collection. A layout's tables are counted at the look (`Counted`), with
what they grow by until the last step left to the next count.

A heap that knows its objects asks the clean ones once more in the last step, and
panics, with the record's name, where one names what is dead: a write of a kind
above that told of nothing. What the JIT has it asks all of once the last step has
swept (`checkJITSwept`).

That shows such a write only where what it names dies in the same mark, which is
seldom. So a heap that poisons also notes, at the look, what each clean record names,
and asks in the last step for what is new (`checkNames`). A name that is new is to be
one that a list of the last step's has (`namesTold`), whether it is dead or alive. The
panic says what is named and, of a template, by which of its caches (`namedWhere`). Two
are let pass: what `NamesLayout` said is no news, and a layout that the mark had
reached by the end of the look. Neither can die in that mark.
`TestLookAheadToldOfStores` makes stores of each kind between the look and the last
step, by Go's handlers, the native ones and the code of either tier, and has each found
where the lists are taken away. What the JIT learned apart from the caches is not asked
for in this way: of it only `checkJITSwept` tells, once the name is dead.

**Pace** ([steppace.go](../internal/heap/steppace.go)). What a mark in steps
costs is not its steps but what dies behind it: the longer it is open, the more
of what it has reached is let go of, and stays. So an open mark has an
*allowance*: an eighth of what the last major collection left in use, 16 MiB at
the least, may be allocated until it is at its end. Each step makes the part of
the work left that was allocated, since the step before, of the allowance left. A
program that allocates fast has long steps, one at rest short ones. A step takes,
with the minor collection before it, 3 ms at most in a heap with up to 20 MiB, and up to
6 ms in one with 100 MiB and more: of what the last major collection left in use or,
if that is more, of what is thought to be alive as the mark is opened, which is what that
one found alive and half of what the heap has grown by since. So 50 MB that live, in a
heap that is marked at 150, have steps of up to 5.9 ms. Once the allowance is
overrun a step may also be as long as the minor collection before it, in any heap:
on a slow machine that alone may take most of the 3 ms, and the mark would stay open
until the heap has grown by its bound. The
first step is made in the pause that opens the mark, where there is time left, and may
take all of that (`TestFirstStepInTheOpeningPause`).

So a mark ends by its steps on a slow CPU too. It takes about four times as many
there, and what grows with the slowness is the pause of the last. With the clock that
the heap goes by scaled, as if all it does took so many times as long, the last step
of a mark in a heap of 19.4 MB took 0.3 ms as it is, 6.5 ms at 10 times and 21 ms at
50 times, in a call that did nothing but make objects (linux/amd64, a Ryzen
Threadripper PRO 9985WX, four of its CPUs; the middle one of 5, 10 and 5 marks), and
the heap came to 25, 40 and 41 MB at the most. With the marking alone 50 times as
dear, and the minor collections as they are, it came to the bound at which the rest is
done at once (`afterMinor`): half more than was in use as the mark was opened, or 32 MB
more where that is more.

All of this goes by [spanclock](../internal/spanclock/spanclock.go), and so does
every short span of which a cost is learned, here, in `gopace` and in the JIT: on
Windows Go's own clock may stand still for as long as 15 ms, so that a step would
not know that its time is up, and a collection would be thought to take nothing
(`TestCostsByACoarseClock`, `TestShortSpansGoByNow`). What is
asked often and goes in long steps, as the age of the JIT's code at each poll of a
loop, stays with Go's clock (`spanclock.Coarse`): the other is a call of the system
on Windows.

- A host that allocates nothing has steps too, each once four times as long has passed
  as the one before took (`stepDue`). Whether it has is asked several times a turn, and
  of the clock once. But a host's read ends no turn, and a call of a short function one in
  some thousand. So while a mark is open every sixteenth of the host's calls, whatever it
  is, looks at the clock for that too (`TestCallsEndsLookAtTheClock`): the mark ends though
  the host only reads, and with it what each read entered for
  (`TestMarkEndsThoughTheHostOnlyReads`). Not so a mark that was opened while the runtime
  was at rest (`CollectIdle`): its steps are made by the looks at the runtime at rest
  alone, so that it stays open for as long as the host reads without a pause of some
  milliseconds between two reads.
- Every byte allocated counts, also what the next minor collection frees. What
  makes the heap grow would say too little: a program may drop much of its old
  data and make as much anew, in a heap that stays as large.
- How much is alive is an estimate, the last major collection's figure and half
  of what the heap has grown by since. Once more than that is marked, it is taken
  to be a quarter more than is marked, for as long as so much is in use.
- The nursery is a quarter as large while a mark is open: four times the steps
  for what is allocated, each with a shorter minor collection before it. Once the
  allowance is overrun it is half of that: more steps, and none longer. With W of
  marking left and minor collections of m, at most `allow + W/(cap - m) *
  (MinorTrigger/8 + the largest single allocation)` is allocated beside a mark
  (`stepPace.behind`); and the heap grows by half of what it had in use, or 32 MB,
  before the rest is done at once (`TestOutrunMarkIsBounded`).
- A round of the roots is the last where marking what it found took under 1 ms.
  Reading them does not count: a large program's take longer than that however
  little is new, and the last step reads them once more anyway
  (`TestRoundsGoByWhatTheyFind`).
- The mark is opened where a major collection is due, and not before: one for the
  sake of Go's next cycle too, though the cycle may begin while it is open.
  Opened when the cycle was half of the way off, not a quarter, there were more
  of both.
- What came to be old while the mark was open is taken for what died behind it,
  as far as an eighth of the heap, and does not put the next one off. More is
  where the mark found much dead: as large a part as of what had come before it
  (`diedBehind`, `TestDiedBehind`), but for a quarter of the heap, which may count as
  alive, since each mark costs all that lives. A mark that the program outruns, as
  on a slow machine, leaves up to a third of what is in use so. All taken for alive,
  that had put off each mark until as much again had come, and use grew by twice what
  lived with every one. With the quarter a collection counts twice what is alive at
  the most, and the heap comes to nine times (`TestOutrunMarksSettle`).
- Between two turns, where nothing need be allocated, a step is made once four
  times as long has passed as the last took. A mark that Go's cycles ask for
  (`AfterGoCycle`) has a step as long as may be after each of them, whatever the
  clock says, or as long as the minor collection before it if that is longer
  (`stepPace.afterCycle`), and is ended at once where what is alive on Go's heap has grown by
  half since it was opened, or 32 MiB if that is more. Only a cycle that has ended
  since then can say so, and against all objects there were at the opening, or what a
  cycle since has found, if less: one under way at the opening finds alive what was
  made before it (`TestStepsGoOnWhereGoHeapHadGrownBefore`).

A small heap is marked at a stroke all the same (`stepsWorth`). A mark in steps
costs more than one at a stroke: the smaller nursery, rounds of the roots, a look
ahead, and what dies behind it. It is made where a stroke would take more than 3 ms,
the minor collection before it included. How long a stroke takes goes by what
the last major collections of this heap took a byte, marking and the rest, times
what is in use now: a heap of many templates and layouts takes several times as
long as one of large arrays. After a mark in steps a stroke has to take a quarter
less, so that a heap about as large as that does not go back and forth. Before
its first major collection a heap is large with 6 MiB in use (`TestStepsWorth`,
`TestStepsOfLargeHeapsOnly`).

Where the heap has grown by half, or 32 MiB if that is more, the rest is marked
at once. `Runtime.GC`, a heap whose reserve is open and one near its memory limit
do not wait for steps: an open mark is finished, and they mark at a stroke.
Who asks for a major collection because a table is full (`RequestMark`) is
content with the end of the mark that is open.

### Weak references

- **`WeakMap` and `WeakSet`** keep their entries in an `EphemeronTable`, a
  store of keys and values the map's payload names
  ([weakmap.go](../internal/vm/weakmap.go)). Marking does not scan it; it puts
  it on a list. An old table that was not written since the last collection has
  no young key or value and is not looked at. `map.set` uses the element
  barrier, so an old map and an old key with a young value are found
  (`TestHeapWeakMapOldKeyYoungValue`). A key holds nothing of the maps it is
  in, so the values die with the map (`TestHeapWeakMapDropped`). A dead entry
  becomes a deleted one, so that the probes of the others still pass.
- **Pairs wait for their keys** ([waiting.go](../internal/heap/waiting.go)). A
  value may lead to the key of another pair, and that one's value to a third. So
  once all else is marked the tables are gone over, and again after what that
  found is marked. Two passes do for nearly every program: the second finds
  nothing, and a pair whose key is dead costs a look in each. If it does find
  something, every pair whose key is not marked is put in a list by its key, and
  whatever is marked from then on is looked up there, which has the value visited.
  So a collection looks at each pair a few times, in whichever order the pairs
  lie, in one table or in many (`TestWeakPairsLookedAt`, `TestWeakPairsNotWaiting`).
  That holds for a minor collection, one under an open mark, a major one and the
  last step of a mark in steps alike; between two steps nothing waits.
  - The lookups end when no pair waits any more, and, where more objects are found
    at once than there are pairs, after as many: the rest is marked as ever, and
    the key of each pair is asked for after it (`drainWaiting`). So a late value
    that leads to many objects costs no more for the pairs.
  - A key must pass the worklist after it is marked, or be found marked as its
    table is gone over. What marks something without putting it on the list, as
    `drainWorklistFast` does an array with nothing in it, is not used while pairs
    wait. A heap that is checked asks each pair, at the end of every collection,
    for a key that is marked and a value that is not (`pairsDone`,
    `TestKeyMarkedPastTheList`; `TestWeakMapKeyKinds` has a key of each kind).
  - The pause is one: the pairs that wait are followed in the collection that comes
    to them, or in the last step of a mark, and take time by their number.
  - The list is on Go's heap: 16 bytes a pair that waits and 8 to 16 for the table
    of its keys, and as much again while a list grows. That is beside the script's
    memory limit, which counts none of the collector's lists; `CollectorListBytes`
    has it. It is let go of at the end of the collection, but for a thousand pairs.
- **`FinalizationRegistry`:** callback, async context and the held values are
  strong, so a held value that reaches its target keeps it. When a target
  dies, the callback is queued and runs between jobs, outside the collection;
  until it has run, registry, callback, context and held value stay
  (`TestHeapFinalizationStrongHolding`).
- **`WeakRef`** targets, unregistered symbols among them, are cleared when
  dead, but not in the turn that made or read them (`keptAlive`).
- **Their lists** (`weakRefs`, `finalizers`, `objFinalizers`) a minor collection looks
  through from where the last one ended, and of the registries' cells at those made since
  (`registered`): it frees what is young, and all that the last collection left is old.
  A major one looks at all. A registration whose callback has run stays in its registry
  until half of them have (`finalizationData.prune`), so that a program which registers and
  loses objects all the time does not have the list read for each one
  (`TestWeakListsOverCollections`).
- **Weak tables in Go** ([swept](#references-outside-the-heap)) lose their dead
  entries at every collection, minor ones too, or a `Ref` would name whatever
  fills the hole.

### Maps and sets

A payload that is scanned whole costs a minor collection its full size for one
write: a cache of a million entries that gains one for each request would have
16 MB read each time. So the entries of a `Map` or `Set` are a `ValueArray`
that its payload names, written with the element barrier. The hash index is
Go's and has no reference. Entries hash by `Ref` or by content, which no
collection changes (`TestHeapLargeMapOneInsert`).

Scanned whole are a generator's registers, a mapped arguments object and what a
bound function was given, each no longer than one frame or one call's arguments.
Other lists of a payload [note what they were given since the last
collection](#roots).

### When a call ends abnormally

A Go panic, or `runtime.Goexit`, can unwind script that is running. A runtime
to which that happened runs no more script, whoever recovers, and a panic keeps
its own value.

- **How it is noticed.** Each exported function of package vm that may run
  script defers `hostLeave` ([unwound.go](../internal/vm/unwound.go)), which
  finds the depth of frames changed. Each [entry](#go-code-and-the-collector)
  from outside has a flag of its own that it clears as the last thing before
  it returns normally: a deferred exit that finds it set ends an abnormal
  call, though no frame was left. `Value.String()` of a rope, say, allocates
  and runs no script. `recover` alone would not tell, for it returns nil for
  `Goexit`; a panic it stopped goes on with its value.
- **What is recorded.** The first panic, with its stack (`Runtime.unwound`).
  The public runtime is closed at once: a later call gives `ErrClosed`, and
  the call that ran the script `ErrInternal`, naming the panic.
- **The return from a Go function into script asks for the record,** so that
  a host function that recovered the panic of a call of its own does not
  return into frames that are gone.
- **The frames stay as they were left.** An entry puts back only what it
  raised: `noGC`, the marks of the two handle stacks and the values held.
  Frames, stack, native levels and the heap are let go of at the host's
  `Close()` (`releaseLeft`), which also runs the `OnClose` hooks; a `Close()`
  inside the call waits for the outermost entry to end.

For the heap:

- **No collection runs after the abnormal end.** The frames left name native
  levels that are gone, so what is alive can no longer be told: the record
  ends the heap's collections (`heap.EndCollections`), whoever asks for one.
  Until the nearest entry notices, only the engine's own deferred functions
  run. There `noGC` and the marks may be too high, which keeps too much and
  never too little, so no critical section needs a `defer`.
- **A `recover` in the engine that lets the runtime go on puts them back.**
  There are five, all around the compiler
  ([jit_crash.go](../internal/vm/jit_crash.go),
  [jit_bg.go](../internal/vm/jit_bg.go)). Each reads `noGC` and both marks
  at its start and restores them.
- **An allocation the heap has no memory for at all** ends its call the same
  way, by a panic of `ErrMemoryLimit`. It is the script's fault and not the
  program's: the entry returns it as its error.
- **A panic in the collector or the allocator breaks the heap.**
  `internal/heap` sets `busy` when it begins to change its structures and
  clears it at the end, without a `defer`. A close that finds it set skips the
  [snapshot of public values](#closing-a-runtime) and unmaps. Those keep their
  kind and identity, which their Go side has; `String()` of a string or a large
  BigInt gives `""`, and two of them are equal only if they are the same value.

(`TestRecoveredPanicUnderScript`, `TestUnwoundUnderEveryCall`,
`TestHeapPanicBelowScript`, `TestHeapBridgeAbnormalUnwind`,
`TestImportPanicClosesTheRuntime`, `TestHeapBrokenHeapClose`)

---

## Public values

```go
type Value struct {
    v    vm.Value       // when root is nil: a number, a boolean, null, undefined
    root *heap.RootCell // an object, string, symbol or BigInt of the heap
    rt   *vm.Runtime
}
```

A primitive costs no Go allocation. A heap value has a `RootCell`, which names
a slot of the heap's `hostRoots` ([handles.go](../internal/heap/handles.go)). The slots
lie in chunks of 1,024. A chunk with none in use is let go of once the slots have been
looked through, for what the host has dropped keeps its slots until Go's collector has
told so: a table that only grew had come to a million slots with a few hundred values
alive, was alive itself, and had Go let its heap grow by as much again
(`TestEmptyChunksAreLetGoOf`). The first chunk begins with 16.

- **The slot** has the value and a generation. The heap holds no strong pointer to the
  cell, only a `weak.Pointer`, its own or its [group's](#values-a-host-has-dropped),
  so Go can find that the host dropped it.
- **The cell** has the slot, the generation and its group. It has no cleanup: to
  register one costs as much as the weak pointer, several times all else of giving a
  value, and tells nothing that the pointer does not.
- **Freeing a slot,** by `Release()` or once its cell is found dead, by who has the
  runtime, happens only if the slot's generation is the cell's. Then the generation
  goes up before the slot is given again, so a second `Release()` through a copy does
  nothing. A chunk made in the place of one let go of begins with the highest
  generation that one had. A slot whose generation is at its largest is not used again
  (`TestHeapRootSlotGeneration`).
- **`Release()`** frees the slot, and marks the cell: every
  copy of the value now answers that it is released and does not touch the
  slot. The cell names its group no more, so that a copy holds none of the others.
- A `vm.Value` taken out is on the goroutine's stack or pinned before
  `runtime.KeepAlive` of the cell. So a callback may release a value its caller
  still works with.

**Cycles through a host.** A Go closure given to `NewFunction` that captures a
public value which reaches its own function is a cycle neither collector can
see through. It lives until `Release()` or `Close()`. The documentation says
so. The engine's own callbacks and payloads never use a `RootCell`; they are
[traced](#payloads), and so is what [WebAssembly](#webassembly) holds
(`TestHeapHostRootCycle`).

### Scopes

A `Scope` has values that the host lets go of together
([scopes.go](../internal/heap/scopes.go)). Nothing is made for each of them: no cell, no
slot and no weak pointer, so that Go's collector has nothing to find out.

- **The cell** is one for all the values of a scope, and lies in the `Scope` itself. Its
  end marks it as released, and by that all the values and their copies have ended: each
  method asks the cell first, as it does of a value that was released. No place is used
  again under a cell that is alive, and no value names a place, so there is no
  generation to compare.
- **The values** lie in blocks of seven, 64 bytes each, which a scope has in a list
  and gives back to a free list as it ends. The blocks are in chunks of 128, in memory
  where Go's collector finds no pointer. They are not on the handle stack, which a
  call cuts back to where it was as it ends: a value read within a call from a scope
  that was there before it stays (`TestScopeWithinACall`).
- **The heap knows blocks and not scopes.** A major collection visits the blocks in use,
  a minor one those alone that were given something since the last (`grown`): with
  100,000 scopes open it visits none of theirs (`TestScopesAreSeenOnce`). A chunk of
  which no block is in use is given back at a major collection, where most blocks are free
  (`TestScopesTakeLittle`). The memory limit counts the blocks.
- **What a scope is lent.** An ordinary value that `Scope.Value` is given has a cell of
  its own already. The scope names that cell, for the first such value, and keeps it by a
  Go pointer, so that neither its beginning nor its end takes the runtime. A `Release` of
  the value meanwhile marks the cell, and its slot is let go of as the last scope that it
  was lent to ends (`lent`, which counts to 255). A second value gets a place in a block, as
  does one that so many scopes have already (`TestManyScopesOfOneValue`).
- **A scope that is forgotten,** open and with nothing of the host's naming it, leaves its
  blocks and what they name, until the runtime is closed: nothing looks for it. Of a
  value it was lent it leaves nothing, unless the host has called that one's `Release`:
  then that one's slot stays as well.

`Value.Keep` gives a scope's value a cell and a slot of its own. What is got from a scope's
value is the scope's, and where the scope has ended during the call nothing is kept for it
(`TestScopeEndsWithinACall`).

### Values a host has dropped

A slot is freed when Go finds its cell unreachable, and that takes a Go
collection. With the objects gone from Go's heap little causes one: with cells
alone the first comes after some 19,000. A host that evaluates in a loop and
drops each result would keep them all. So the engine looks after it:

1. **It asks Go to collect.** Go's own goal is by what its last cycle found alive, and
   that has for alive all that was dropped after the cycle began to mark, or beside a value
   that is kept: the two added up to several times what such a host keeps. So a cycle is
   asked for here as well, once the values that all hosts of the process have been given
   since the last began to mark, and what was allocated with them, come to the **distance**
   (`valuesDistance`), and are 4,096 at least. It is the largest of three: what lives on
   Go's heap and the engine's, by `GOGC`, as Go's goal has it, but for what the values cost
   that are not known to be kept; twice what those cost that are; and 16 MB. With
   `GOGC=off` it is 16 MB. A value is known to be kept once a whole mark of Go's has found
   it alive by a weak pointer of its own: of a [group](#values-a-host-has-dropped) found
   alive one is kept, and which is not known, so that none of it counts, neither for what it
   costs nor for what it has on the engine's heap (`TestKnownIsKept`). Where the kept are
   replaced within a few cycles, most are never known to be
   (`TestValuesAskForACycle`, `TestKeptValuesPutOffTheNext`,
   `TestValuesOfAMarkCountForTheNext`, `TestDistanceGoesByTheHeap`).

   Where values are large, only half of what the engine's heap keeps counts in that
   (`counted`): from 1 KB on, by what the youngest led to on the average at the last major
   collection, all up to 256 bytes, and by a straight line in between
   (`TestLargeValuesHaveCyclesSooner`). Up to four distances of dropped values lie there
   before the last is found, and with large ones that is nearly all such a process has in
   memory. A cycle's cost goes by how many values there are. With small ones it is most of
   what giving a value takes; a large one has to be made as well, which takes several times
   as long. `GOGC` holds as for the rest: the distance goes up and down with it, half or
   not, and with `GOGC=off` is 16 MB, whatever the values are. A host that keeps 2,000
   arrays of 8 KB, 16 MB, one in eight of what it is given, comes to 210 to 270 MB with one
   CPU and to 170 to 190 with four, in 4.7 and 3.9 us a value, where v0.50.1 came to 80 and
   90 MB in 4.9 and 2.4 us (AMD Ryzen Threadripper PRO 9985WX).

   The cycle runs on a goroutine of its own, one at a time in the process, and what it
   found is freed at the next safepoint. Where the cycles before have found half of the
   values dropped that there are, the heap is collected as the next is asked for, so
   that this one frees what those had on Go's heap, and not the one after it. A heap
   large enough to mark in steps has a mark opened there, or the one that is open goes
   on: the cycle does not wait for its end, and what those had on Go's heap goes with
   the one after it there (`TestDroppedGoBeforeTheNextCycle`).

   Both are the process's (`gopace.Values`), since the values of all its runtimes lie on
   the one heap of Go's: many runtimes that are given values by turns have a cycle as often
   as one that is given them all, and what each has dropped puts off nobody's
   (`TestManyHostsAskTogether`). A runtime tells of its part once in 32 KB, and after each
   look through its slots: what it was given, what its values take, and what it has alive by
   itself, which so counts in the distance though its host is given nothing any more. What
   it was given before a mark and tells of after it counts for the next cycle, which comes
   sooner by less than 32 KB a runtime, and nothing is left out
   (`TestValuesCountFromTheLastMark`). What was allocated counts for no more than 256 KB a
   value (`TestValueGivenLateCountsForItself`). Of several that come to the distance at once
   one asks (`TestHostsThatComeAtOnceAskOnce`, `TestOneAsksForAll`), and a runtime that is
   closed, or dropped, takes its part off (`TestValuesOfClosedHeapsAreTakenOff`).

   So the values there are at the most are those that are kept and what three distances
   bring: what was given before the last mark began, which that finds dropped or, in a group
   with one that is kept, the next; and what is given meanwhile. Where groups are halved,
   what was dropped beside a kept one stays for up to four cycles more, some of it gone with
   each, and has no weak pointer of its own meanwhile, which weighs more than it does. At
   16 MB and 58 bytes each
   that is some 290,000 values a distance. The distance grows with what is kept, as Go's goal
   does: one runtime that is known to have 800,000 values kept, of 136 bytes each, may be
   given 218 MB of them until the next cycle, 3.7 million where few of those are kept.

   40 runtimes of 20,000 kept values each, of which a new one in 32 takes the place of
   the oldest, so come to some 430 MB with 4 CPUs, and to some 400 MB with one, and stay
   there: over three times as many reads, 576 million, it was 439 MB. A read takes some
   400 ns there, and 630 ns with one CPU. Of the memory 109 MB is what 800,000 values
   cost that are kept, a cell and a weak pointer each; twice as much may be given until
   the next cycle is due; and the slots, 24 bytes each, are as many as there were values
   at the most, some 3.7 million, 89 MB: those of a table's chunk go back once none of
   it is in use. In v0.50.1, where a value was a pointer, such a process had 43 MB, and
   a read took 25 ns with 4 CPUs.

   What counts is the value: its cell, its slot and its share of the weak pointers
   (`TestValuesWeighTheirWeakPointers`), 58 bytes where none is kept and up to 156. It
   counts however it comes to the host, for there is one door: each `Value` that names
   something in the heap is made by `wrapValue`, which gives it a root
   (`Runtime.NewHostRoot`). That is what the calls give that run code (`Eval`, `RunProgram`,
   `Call`, `New`, `Await`, modules), those that read (`Get`, `Index`, `Global`) and those
   that make (`Encode`, `NewObject`, `NewBytes`, `NewPromise`, which has three); the `Value`s
   that `Decode` fills in; each argument that the host's own functions are given; a thrown
   value's error; and the reason and the promise of
   a rejection (`TestEveryWayAValueComesIsCounted`). A number, a boolean, `null`,
   `undefined` and what `Decode` makes of Go's own types have no root and count for nothing.
   A host that only reads allocates nothing here, and asks by its values alone
   (`TestReadingAsksForCycles`).

   As much memory outside Go's heap released and not given back yet asks for a cycle too. A
   WebAssembly memory is such memory: it is unmapped only when Go finds it unreachable.
   The slots are seldom looked through while Go marks: a weak pointer read then
   keeps its cell for that cycle, and a host that called `Runtime.GC` within
   each of Go's marks would keep all it dropped
   (`TestDroppedGoThoughCollectedInEachMark`). But a host may come by in marks alone,
   beside a goroutine that allocates all the time. So there may be a look in a mark, but
   not before the whole mark of another cycle has gone by since the last look, wherever
   that one was (`Looks`): what a look in a mark has kept is found dead by that cycle, and
   who looks between marks looks in none (`TestDroppedGoThoughLookedForInMarksAlone`,
   `TestLookBetweenMarksKeepsOffTheNext`). That a cycle has gone by is told by one small
   object of the process's, whose cleanup counts it and lets go of the next (`gopace.Passed`).
   Go calls the cleanup when it comes to, and another cycle may mark by then, which finds
   the next object alive: whoever is told of each cycle (`gopace.EachCycle`) is told of
   that one's end too, for which a timer looks while it marks and no longer
   (`TestDroppedGoThoughCyclesMeet`).
   No count that was there does: Go's own (`MemStats.NumGC`) stops the world to be read,
   and those of the cycles that heaps have asked for (`gopace.Begun`, `gopace.Ended`)
   leave out all others.
   A dropped value may be found alive a cycle later still: the last copy of a list stays in
   registers, which Go's collector reads as pointers where it stops a goroutine.

   To register a weak pointer costs several times what giving a value does otherwise, and
   most values are dropped soon. So the cells of up to 32 values given one after another,
   with no more than 256 KB allocated between the first and the last, are a **group**
   ([groups.go](../internal/heap/groups.go)): each cell names the next, the last the
   first, and the one weak pointer names the first, also while the ring is being filled.
   Dead, it has none that is kept, and all the group's slots are freed. Alive after a whole
   mark of Go's it is broken up: each of its cells has a weak pointer of its own from then
   on, and names no other. So one value that is kept holds those given beside it for a few
   of Go's cycles, and none for good (`TestGroupsHoldNothingForGood`). A value let go of by
   hand leaves the ring, so that a copy of it holds no other, but for the first, which the
   weak pointer names (`TestReleaseLeavesTheGroup`, `TestReleasedOfAGroupHoldNothing`).
   A value of more than 256 KB has no
   neighbours (`TestLargeValuesHaveNoNeighbours`). The groups are broken up in parts, one
   as each value is given, four at a safepoint, those an earlier look has left first: more
   are broken up than are made (`TestGroupsAreBrokenUpAsTheHostGoesOn`,
   `TestOlderGroupsAreBrokenUpToo`). `Runtime.GC` breaks up all that have been found alive
   (`HostCollects`), and so a host that does not go on comes to the values beside those it
   keeps. It looks though Go marks again, if the host has had Go run a cycle since the last
   time, and takes what was there at that time for marked as a whole
   (`TestHostCollectsThoughGoMarks`). No value goes by that: one is let go of only where Go
   has cleared the weak pointer to its cell or its group (`TestHostCollectsNothingItHas`).
   The groups of values that are kept do not form again, so that a cycle of Go's takes
   about 1 ms more for 100,000 of them with one CPU, and 0.3 ms with four; the call only
   brings that forward, for every host that goes on comes to it. Where the collection has
   to wait for a safepoint it leaves the groups to that. All there are go before a
   limit's error is told (`TestDroppedBesideKeptGoAtTheLimit`), and as the runtime is
   closed. What was broken out of a group counts as given just then: what it holds is
   not known to be kept (`TestBrokenUpIsNotKnownToBeKept`).

   A host that keeps one value in 32 has one kept in nearly each group of 32, each of which
   costs a weak pointer for each of its cells, and would have it in one of eight groups of
   4. So how many cells a group has at the most, from 4 to 32, is what costs the host the
   fewest weak pointers ([groupfit.go](../internal/heap/groupfit.go)): what other sizes
   would have come to is told by the first answer after a mark of each group and of each
   cell broken out of one. 64 groups decide, and half of what they said is forgotten each
   time, so that a host may change its ways (`TestGroupsFitTheHost`,
   `TestGroupsGoSmallAndLarge`, `TestFewGroupsTellNothing`). A runtime begins with 4, 8 and
   16, since most of a host with many runtimes are given next to nothing.

   A host that keeps one small value in five for a few cycles has one kept in every group
   of any size, and would pay a weak pointer for each value. Its groups are **halved**
   instead: one that is found alive becomes two, with one more weak pointer, and each half
   that the next cycle finds alive two again, down to cells in no group. What is dropped
   early so goes with few weak pointers made for it, and what is kept for a few cycles is
   let go of before it has one of its own. Which of both is done is a runtime's own choice,
   made anew at each look ([groupway.go](../internal/heap/groupway.go)), by counts of the
   last few looks and not by what kind of host it may be:

   - *Cost against cost.* Halves save at the most the weak pointers that were made for each
     value while groups were broken up whole, at 80 bytes. What they hold for longer is the
     values beside one that is kept, each at its cell and what was allocated for it. Groups
     are halved where the first is no less than the second, and no longer once the second is
     more than twice the first; between once and twice a host keeps the way it has
     (`TestHalvesStayUntilTwiceTheWeight`). A host that reads objects it has, or makes very
     small ones, comes to halves, and one that is given arrays of ten elements does not.
   - *How long a value is kept.* One that is kept for good comes to a weak pointer of its own
     either way, and to five more on the way there. So groups are halved only where, of the
     values that were found kept, an eighth or less still is eight looks later, and no longer
     once it is three quarters.
   - *How many lie in a group.* Where more than half of the groups have all that is kept of
     them in one half, few values are, and groups of a fitting size cost less.

   A runtime begins with groups broken up whole, and changes after ten looks at the
   earliest; each change back that comes within 64 looks doubles that, so that a host
   between both ways does not go to and fro (`TestGroupWay`, `TestGroupWayOfAHost`). One
   that comes to keep other values, or to be given larger ones, has the way that fits it
   after some three to twelve looks; until then it costs what the other way does.

   What a host sees of this is when a dropped value goes that was given beside one it keeps.
   Broken up whole, the cycle after the one that found the group alive tells of it: two of
   Go's cycles. In halves each cycle tells of half of those that are left, and the last go
   with the sixth. That holds where Go's own cycles and those asked for here are all there
   is. A host that collects by itself waits no longer than it does otherwise: one
   `runtime.GC` frees each value whose whole group it has dropped, and `Runtime.GC` takes all
   halves apart as it does groups, so that both, three times in a row, free all that was
   dropped (`TestHostCollectsHalves`). So does a limit's error (`TestBreakGroupsTakesHalves`),
   and the runtime's end visits the errors in halves as it does those in groups, and lets go
   of all (`TestCloseTakesHalves`). A value that a [scope](#scopes) was lent stays until that
   ends, though the host has released it and its group is halved
   (`TestHalvesOfWhatAScopeHas`). Halves are broken up beside the groups, one of each at a
   time, so that those there are do not wait for a host that brings new ones all the time
   (`TestOlderHalvesAreBrokenUpToo`).

   Of a half that is found alive one value is kept, and nothing says which. So it counts with
   one cell in what puts off the next cycle, and what its values name not at all before each
   is alone (`TestHalfIsNotKnownToBeKept`, `TestHalvesCountOneKeptEach`). The halving itself counts as no value given
   (`TestHalvedGroupsCountForNoValue`). A value's share of the weak pointers
   is of those that were made: while its group is in two or four that is next to nothing,
   and it comes to one for each value once as many become single in a cycle as are given
   (`TestHalvesWeighWhatTheyCost`). Where groups are broken up while the host is given
   nothing, they count at once all the same (`TestWeaksMadeWithNoValueGivenCount`).

   A host that keeps one value in so many by turns has one in every group, and in every half
   down to as many cells. Until the kept ones are let go of they so hold all that was given
   beside them, each cycle's values for up to five cycles, where cells of their own would hold
   them for one. That is what halves cost: a host that keeps one in six of what it reads, the
   last 200,000, has 1.47 million values at its peak and 0.73 million with groups broken up
   whole, some 42 MB more, and 12 MB less of weak pointers. That row and the one in eight are
   the dearest there are, a third and somewhat over two fifths more at the peak, for less
   than half of the time. Cycles that come sooner do not
   help, for it goes by how long a value is kept, and neither do smaller groups to begin with.

   CPU time a value and the highest peak, the median of three runs of 12 to 64 million
   values (AMD Ryzen Threadripper PRO 9985WX, one CPU). The first seven rows come to halves:

   | the host keeps | broken up whole | as it chooses |
   | --- | --- | --- |
   | one read in 2, the last 200,000 | 455 ns, 88 MB | 123 ns, 90 MB |
   | one in 5, the last 100,000 | 812, 104 | 155, 90 |
   | one in 5, the last 400,000 | 1,015, 217 | 317, 258 |
   | one in 6, the last 200,000 | 939, 117 | 401, 154 |
   | one in 8, the last 100,000 | 739, 80 | 238, 115 |
   | one in 5, the last 20,000, in each of 40 runtimes | 2,070, 461 | 499, 494 |
   | one object made in 5, the last 100,000 | 1,033, 108 | 302, 115 |
   | one read in 12, the last 50,000 | 474, 73 | 488, 72 |
   | one in 32, the last 20,000 | 281, 69 | 272, 69 |
   | none | 65, 26 | 66, 25 |
   | one array of 10 elements in 5, the last 20,000 | 798, 64 | 808, 63 |

   The row of one in 12 is at the edge of the choice, and its figures are of runs that stayed
   with groups broken up whole. In two runs of 30 the host came to halves, with 200 to 215 ns
   and 96 MB.

   A host that goes from the first kind to another that keeps one in 32 has some 30 MB more
   than it would once, for some ten looks, and then no more.

   The cells in no group are in a list of their own, which a look goes through, and so costs
   by how many those are and not by how many slots there are (`TestLookBegunAnew`).

   What it costs a host that keeps some of the values it is given, and what its process
   comes to: CPU time a value and the highest peak of five to seven runs (AMD Ryzen
   Threadripper PRO 9985WX, 6 to 12 million values as fast as it can). "Before" is this heap
   with Go's cycles left to Go's own goal. In v0.50.1 objects were Go's own, and a value no
   more than a pointer.

   | the host | 1 CPU: v0.50.1 | before | now | 4 CPUs: v0.50.1 | before | now |
   | --- | --- | --- | --- | --- | --- | --- |
   | reads objects, keeps none | 16 ns, 10 MB | 107, 39 | 99, 32 | 17, 9 | 116, 22 | 103, 22 |
   | keeps one in 32, the last 100,000 | 16, 12 | 159, 786 | 361, 80 | 16, 12 | 156, 734 | 295, 61 |
   | one in 4 | 19, 12 | 120, 165 | 436, 84 | 20, 11 | 110, 131 | 547, 70 |
   | makes objects, keeps one in 32 | 28, 62 | 166, 1,137 | 426, 88 | 31, 26 | 318, 599 | 351, 87 |
   | one in 16 | 27, 35 | 178, 861 | 487, 90 | 30, 27 | 250, 419 | 452, 92 |
   | makes values of mixed sizes | 160, 108 | 430, 2,910 | 859, 255 | 206, 44 | 1,057, 166 | 723, 89 |
   | keeps them in a list of its own nodes | 45, 110 | 173, 479 | 233, 124 | 60, 109 | 198, 284 | 232, 180 |

   These are the dearest of the shapes looked at: a value kept among others that are not has
   its group broken up, and Go has more cycles, which mark all that the host keeps.
2. **It looks at each cycle of Go's,** whoever asked for it, as the host comes
   in again (`PollGoGC`). The slots are looked through, and what they alone
   held is garbage as any other. Whether that is collected at once goes by the
   heap (`AfterGoCycle`):
   - *A small one is,* of 4 MiB in use or less, after a cycle **that the host has Go
     run**: a host that calls `runtime.GC` finds realms, a `WeakRef`'s target and
     iterators gone (`TestRealmsPerRequestAreCollected`,
     `TestFinalizationRegistryIsCalled`). Go counts the cycles it was made to run, and
     the pace those of them that were asked for here, which it takes off
     (`gopace.HostCycles`, `TestHostCycles`, `TestHostCyclesBesideOurs`). Where one of
     Go's own ends just before, one asked for here is taken for the host's: a heap is
     collected once too often. A host that calls `runtime.GC` in the moment between the
     asking and the marking gets the cycle asked for here, and Go counts one. So the heap
     that asked goes by its cycle as by the host's (`Heap.Asked`), its call being the one
     that has just returned; what the host had dropped of another runtime then goes with
     the next cycle, or as that one is left alone. After any other cycle, Go's own or
     one asked for here, it is collected once it has made as much as it had in use, which
     pays for the mark. A process of many runtimes has cycles all the time, for what each
     of them does. One that has made less is **passed by**, and is collected once its
     runtime is [left alone](#what-a-heap-keeps-when-nobody-calls-it)
     (`TestGoCyclePaysForItself`). The realms the host has dropped since the last major
     collection do not count, at the bytes each was made of: they cost a collection next
     to nothing (`TestDroppedRealmsAreCollected`).
   - *A larger one is* once dropped realms are half of it, or where what Go's
     cycle found live **beyond what this heap counts there**, and this heap's use,
     have together come to twice what they were at the last major collection, and to
     16 MiB (`goGrown`). For dead records keep programs' code and syntax
     trees on Go's heap, which this heap counts in part or not at all
     (`TestGoGrowthMakesAMajorCollection`). What it does count is no news: its
     [own rule](#when-a-major-one-is-due) goes by that, and a program that only
     grows, whose promises have their payloads there, was marked at each doubling
     by both (`TestGoGrownIsWhatIsNotCounted`). The process's other runtimes and
     its host count in it too, whose growth has a runtime collect once for each
     doubling.
   - *Else not.* That a cycle has run is no reason by itself: how often they do
     is by what the host allocates, and a major collection for each would mark
     the whole heap on the script's thread
     (`TestGoCyclesMakeNoMajorCollection`). A host that wants what it dropped
     gone from a large heap at once calls `Runtime.GC` after `runtime.GC`, and both three
     times in a row. Once is enough for a value whose group was broken up before. Of
     others, which were given beside one that is kept, the first time has Go find the
     group alive, the second finds that it was given before a whole mark and breaks it up,
     and the third finds the value (`TestHostCollectsADroppedGraph`).

   A host need not come in for a turn: it may make buffers or realms and run no
   script, or a script may call it without end. So a cycle is looked for each time the
   host is given a value too (`newHostRoot`, `Heap.Giving`), whoever's call that is
   in, but for a small one that joins others in their group. Only slots are let go of
   there, dead ones, which the value given may take; the collection, if one is due by
   the same rules, is made at the next safepoint, which is that call's end at the latest
   (`TestHostWithoutTurnsIsAsked`). It is due there only where the
   cycle told of a value the host dropped, and an eighth of what is known to be the
   script's own has been allocated since the last: a host that keeps its values or
   releases them, and leaves garbage of its own on Go's heap, would else have the
   script's heap marked at each cycle of that. Until that much has been, it is asked
   again at each value given (`TestGivingAsksAgain`), and the next turn hears of the
   cycle all the same (`TestHostThatDropsNothingIsNotCollected`).

   A script that runs on, and gives the host nothing, looks as well, at its
   safepoints: at some thousand slots each (`LookDropped`), until it has been through
   all of them once for the cycle.

   A host may do nothing but read, which comes to no safepoint. It is looked through as an
   idle runtime is; and where it is within a read whenever that comes by, by its next read
   (`Heap.LookSoon`, `TestHostThatOnlyReadsIsDrained`, `TestHostThatIsAlwaysReadingIsDrained`).

   A runtime that rests is looked through by the goroutine of the count above, one
   for all that rest, and is collected a second later if any of its values was dropped
   (`lookAtResting`, `TestRestingRuntimesAreLookedThrough`, `TestIdleAnswerDropped`).

   Making a realm for the host brings no collection about (`Heap.EndBuilt`).
   What a realm is made of, 200 KB, lives until the host drops it, so that a
   collection before would free nothing of it. It is made old as it is finished
   (`tenure`), as a minor collection would leave it, and counts as in use at the
   last major one while the host holds it. That costs one walk over its 940
   objects, whose lines are marked by the stretch: two of three are built-in
   functions, which have their payload looked at and nothing else, and share one
   layout until they are given a property
   (`TestBuiltinFunctionsShareALayout`).
3. **The weak pointers are read; no cleanup is waited for.** `runtime.GC()`
   returns with the weak pointers cleared and only some cleanups run. They are
   seldom read while Go marks, but always
   by who has just waited for a cycle of Go's: the next one may be marking
   by then, and has what the last one found dead for dead too
   (`SweepDroppedSinceCycle`).
4. **Before a script is stopped** for its [memory limit](#the-memory-limit), or
   for [want of room](#when-memory-runs-out), Go collects once more, and again once all
   groups are broken up, since the host may have dropped values since
   (`TestDroppedGoAtTheLimitThoughGoMarks`).

### What goes by Go's collector

**What has died on Go's heap waits: for as much to be allocated as lives, or for the
process to stand still.** The engine tells Go's collector of the memory there that its
scripts' garbage kept, and has a cycle run for it. That cycle does not come at once. It
comes when the process has allocated, on Go's heap and the engine heaps together, as much
as lives on both (at `GOGC=100`; half of it at 50), or a second after it has stopped
allocating. What a host may notice of it:

- *Memory that a script let go of is still in the process's figures for a while.* It is
  bounded: by the allocation of as much again as lives, as is Go's own garbage.
- *A process that then does nothing gives it back a second or two later,* if it is
  4 MB and a quarter of what lives on Go's heap, not at the next call
  (`TestStillProcessLetsGoOfTheDead`).
- *A host that wants it gone calls `runtime.GC` and then `Runtime.GC`,* three times in a row
  ([above](#values-a-host-has-dropped)). After a cycle
  that the host has Go run a small heap is collected, as it was
  ([above](#values-a-host-has-dropped), with the one moment that is not so).
- *Finalizers and cleanups of the host's own* on what a script held come with that cycle:
  in a process that does nothing more, up to a second later than they did.
- *Near `GOMEMLIMIT`* no garbage is left for later: the rule at the end of this section
  is as it was.

It had come as soon as Go's heap was past the goal reckoned without the dead, which
each of many runtimes that let go of a little by turns brought about anew: a cycle marks
all that lives, however little has died.

Go paces its collector by what is allocated on its own heap, which a script no
longer drives. Some things go by its cycles all the same, and package
`gopace`, the process's, tells each what it needs (`TestPacer`,
`TestDroppedIsCollected`, `TestGrownHeapsAskForACycle`,
`TestASTsGoWithTheEnginesCycles`):

- **What ages by them.** A compile's functions not called let go of their
  syntax trees after two cycles. Evaluated code's go as soon as a major collection
  begins to mark (`dropEvalTrees`): a cycle of Go's that runs beside a mark in steps
  would else find those of the dead alive (`TestEvaluatedTreesAreCounted`). The cycles are the memory's as a whole: one
  is over when Go's runs, or when both kinds of heap together have
  allocated what is live on both (by `GOGC`). Nothing is collected for it.
- **Go's goal for what has died since.** Go starts its next cycle at a goal set
  by what the last one found live, a load's trees among it. Once they are let
  go of, the goal is reckoned anew without them, and a cycle is asked for once
  as much has been allocated there since the last as that goal is above what is left and
  the engine heaps have in use; or, for a script that allocates nothing on Go's heap, once
  both kinds of heap have allocated what lives on both. The dead do not count as allocated
  (`TestPacer`), nor does what a heap had allocated before the last cycle
  ([below](#what-has-been-allocated-since-a-cycle)). It runs on a goroutine of its own, one at a time in the
  process. The bytes are reckoned low, so that the goal is never under Go's
  own rule for what really lives. In a process that stands still, which is looked at a
  second after it was told of 4 MB or more, and again each second in which it allocated a
  megabyte, the cycle comes by that look (`standsStill`). While a cycle marks, whoever's
  it is, none is asked for, since it would be shared with who else asks: it is as that one
  has ended (`cycleEnded`, `TestDueWhileGoMarks`).
  What a collection after one of Go's cycles lets go of (`AfterGoCycle`) is
  told so too: a realm the host has dropped was alive to that cycle, for the
  engine heap held it until it had seen the host's hold dead, and goes with the
  next (`TestDroppedAfterGoCycleFreed`).
- **What a major collection freed there** (`Heap.tellFreed`). What the dead
  objects of an engine heap keep on Go's is alive to Go's collector, which lets
  its heap grow to twice of that: the two growths multiply. When a major
  collection is due goes by both heaps' growth
  ([above](#when-a-major-one-is-due)), and as it ends the pace is told how many
  bytes it has let go of on Go's heap, so that the next cycle comes for those as
  for a load's trees, whichever heap they are of (`TestFreedIsTold`,
  `TestGoIsToldWhatDied`, `TestGoCyclesForWhatDied`). With `GOGC=off` no cycle is
  asked for.

  It is for the process of many runtimes, of which each frees a little on the heap they
  share. That what died waits for as much to be allocated, that a small heap is not
  collected at each cycle, and that a runtime at rest is collected by turns, each gives up
  something of the others: without the three, every cycle came at once and had every small
  heap collected. That kept the peak lowest where all are at work, and took the most
  instructions. The medians of ten runs each on a Ryzen 9 9950X3D2, the peaks the
  highest of the ten:

  | 10^9 instructions, peak | 1 processor: each at once | as it is | 6 processors: each at once | as it is |
  |---|---:|---:|---:|---:|
  | eight runtimes, each lets go of a little by turns | 41.5, 60 MB | 31.6, 123 MB | 44.2, 64 MB | 30.5, 132 MB |
  | each has let go of much and rests, one goes on | 23.4, 221 MB | 24.6, 149 MB | 24.2, 227 MB | 23.4, 131 MB |
  | the host drops values that one gave it | 3.5, 31 MB | 3.3, 40 MB | 2.9, 33 MB | 4.1, 47 MB |
  | the same with eight | 3.9, 124 MB | 3.7, 162 MB | 4.1, 130 MB | 3.8, 184 MB |

  At six processors the third row's instructions are from 3.1 to 4.8 from run to run, at
  1.05 to 1.43 thousand million cycles: threads that look for work.
- **Runtimes dropped without `Close`.** One has a few hundred KB on Go's heap,
  however much its own holds, so that Go's goal may be hundreds of them away.
  What the engine heaps have come to hold since Go's last cycle -- blocks that
  have been used, large objects, and WebAssembly memories that a script
  holds -- counts as allocated since, and what they held then as live, beside
  Go's own figures; once that is a growth of `GOGC` percent, a cycle is asked
  for. A small runtime uses 0.3 MB of its first chunk, and takes more of what the
  process may run out of before: all of the chunk on Windows, which sets memory
  aside as it is committed, and its addresses on 32-bit. That is what counts there
  (`Heap.tellHeld`, `TestDroppedSmallRuntimes`); for a memory limit what is used
  does everywhere. A heap counts only where a cycle might free it: not the one that is
  growing, nor another that has grown in a host's call that is not over. One
  that is kept counts for its growth once
  (`TestDroppedRuntimesOfALargeHost`). What a heap finds alive once a cycle has
  begun, by values its host was given, counts for the next one, which is asked for as
  that one ends if it is due by then (`TestFoundWhileACycleRuns`); near a memory limit,
  where one is due at each look, not before as long has passed as it took
  (`TestCyclesRestNearTheLimit`). On one CPU the goroutine whose heap
  grows makes way for the cycle as it asks, by waiting for the goroutine it is
  on to say that it runs, so that it goes on next and not behind all others
  that want the CPU. Whoever looks first once a cycle is over asks for each heap
  whether its runtime was found dropped, by a weak pointer, and has its memory
  given back (`NewHeapOf`): the cycle's sweep lets others run after each span,
  and the cleanups come after it, which with all CPUs taken is ten milliseconds
  of others at a time. That is on a goroutine of its own, or on one CPU on the
  one that looks, for a millisecond and one part of 16 MB more at the most; the
  next look goes on with the rest.
- **Values dropped, whatever hangs on them.** A host's value is a handle of a
  few words to Go. So each major collection tells the pace what it found alive
  (`Found`), and what was not at Go's last cycle counts as grown too, in the
  heap that is in use as well, once its host has been given a value since. After
  a cycle that freed at least half of the slots there were at the last major
  collection, the heap is collected if that had found alive twice what is known
  to be the script's own or kept, and 4 MiB more (`droppedFreed`). That
  collection says what is known from then on, so that a heap that is large by
  itself has one of these for each time it doubles, and one half of which is
  dropped, turn by turn, none. By the heap's own goal alone each collection
  found the values alive that Go had not found dead, and went by them for the
  next: a host that dropped arrays of 8 MB came to gigabytes
  (`TestDroppedValuesDoNotPileUp`). A cycle says
  nothing of the values that the host was given after it began, and they are alive
  to the collection that follows it whether the host has them or not. So each value has
  a number, by the order they were given in, and a major collection marks from those the
  cycle can tell of first, with all that a script reaches, and from the youngest last:
  what these alone lead to is not known to be kept, large or small, and what they
  share with the script or an older value is (`markYoung`, `TestDroppedInACycleIsNotKept`,
  `TestYoungValuesAreNotKept`). A value that is given again, or whose slot is, is young
  again (`TestSlotUsedAgainIsYoung`). Of a cycle that nobody asked for it is known when it
  was seen, not when it began: what was given since the one before was seen counts as
  young then, which is at most what two cycles have between them
  (`TestYoungByACycleOfGosOwn`). Where the collection
  [marks in steps](#marking-in-steps) the youngest are a round of their own, once all
  else is marked, and what they lead to is marked in steps as well; a mark that is ended
  at once reads them there (`TestHurriedMarkKeepsTheYoung`). The host goes on until the
  mark ends, and another cycle may run meanwhile. What the mark had reached before is
  alive at its end, though that cycle found it dropped. So what is known goes by the last
  cycle that has told, and where the host was found to have dropped older values while the
  mark was open, a part of what the older ones led to is not known to be kept (`noteLook`,
  `TestDroppedWhileAMarkIsOpenIsNotKept`). Which of them led to what a mark does not say,
  so each is taken to have as much as any other, and the dropped ones at least what they
  have by themselves, their elements and properties with it (`droppedOlder`,
  `TestFewDroppedInAMarkAreFew`). Were nothing known to be kept, a host that keeps its last
  thousands of values, and so drops some in each mark, would have a major collection for
  each of Go's cycles. So it is too where a mark opens between the end of Go's cycle and the
  turn's, and has been at values that the cycle found dropped: the slots are looked through
  before a mark is opened, not as it opens.

  What one dropped value of very many leads to, a graph of any size, may so be taken for
  kept, and stays until the next major collection:
  - *While the host goes on,* until the heap has come to its own goal, about twice what
    lives. Of a host that kept 10,000 answers, one of which led to 50 MB, those were gone
    in 340 ms at the most, and its process came to 230 MB with one CPU and 500 with four.
  - *Where memory is short, at once,* or as soon as if none of it were known to be kept:
    near the limit for Go's memory and after a cycle the host has Go run (`takeNone`,
    `TestDroppedGraphWhereMemoryIsShort`). Against a runtime's limit it does not count; but
    the process has it, and so it goes as the script's memory is measured, if what is in
    use could pass the limit before that is measured again
    (`TestDroppedGraphDoesNotMeetTheLimit`).
  - *Where the host makes nothing more,* but reads, its runtime counts as
    [left alone](#what-a-heap-keeps-when-nobody-calls-it), which goes by what is allocated,
    and is collected half a minute at the most after one of Go's cycles has found the value
    dropped. Of those there is one for each 100,000 reads or so, and one every two minutes.
    A script that runs on and allocates little has the heap collected as for its own
    garbage (`Polled`), and two minutes after the last time at the latest once the value
    is found dropped (`TestDroppedGraphGoesWithNothingMade`).

  A host with a runtime for each CPU, which keeps the last 10,000 answers of each, one of
  them leading to 50 MB (AMD Ryzen Threadripper PRO 9985WX, three processes each): from the
  request that drops that one to the graph's end (least to most of the runs), and the
  highest that the process came to:

  | | 1 CPU: ms | requests | MB | 4 CPUs: ms | requests | MB |
  | --- | --- | --- | --- | --- | --- | --- |
  | v0.50.1 | 111-183 | 9,900-20,000 | 314 | 172-238 | 15,800-26,600 | 1,017 |
  | nothing of older values taken for kept | 34-115 | 2,300-10,000 | 132 | 40-76 | 2,400-6,400 | 402 |
  | as it is | 29-315 | 1,200-34,400 | 227 | 37-338 | 2,700-34,200 | 501 |

  So that Go is told in time, a major collection is due as well once what the host may
  have dropped has come to what a cycle is due at, `GOGC` percent of what is alive here
  and on Go's heap (`noteGoal`, `lookDue`), which is asked at each large object. The pace
  asks for the cycle at three quarters of that, since more is dropped until it is over,
  and goes by what the collection finds alive. That is less than what the collection was
  due at, by what it frees itself. It is therefore not due at three quarters as well: it
  would find less than these, have no cycle asked for, and another would be due an eighth
  of the goal later. Of the collections of a host that keeps 10,000 arrays of 80 KB, one
  in five of what it is given, 102 of 183 had no cycle asked for so, and 47 of 99 have
  none where they are due at the whole goal (`TestLookHasACycleAsked`); each of them reads
  every element of every array. That it comes a quarter of the goal later shows in the
  highest memory with four CPUs: where one in 32 is kept it is 1,226 to 1,445 MB against
  1,139 to 1,162, and where nothing is kept of arrays of 8 MB 102 to 117 against 87 to 101
  (87 to 102 while each runtime had cycles for its own values alone). With one CPU those
  come to 58 to 66 MB either way, and arrays of 1 MB of which none is kept to 23 to 26.
  With `GOMEMLIMIT=300MiB` the host of 80 KB arrays, with 2,000 of them kept, comes to 311
  and 312 MB against 307 to 339, since near the limit the cycle is due by another rule.
  Where ten arrays of 8 MB are kept, one in four, a cycle follows each such collection
  more often, which costs one CPU 6 % more and takes 196 MB in place of 211.
  A cycle runs on a goroutine of its own,
  comes late where other work has the CPUs, and takes long where much is alive
  on Go's heap. A host that has come to the goal by then, and to 64 MB, waits
  for it: 10 ms at a time, as it calls in or at a large allocation, and again
  after a thirty-second of the goal more (`waitDue`, `TestCatchUp`,
  `TestDroppedValuesBesideALargeGoHeap`).
- **A host that runs no script** has no turns, and waits as its call ends
  (`CatchUpCalled`): by the same rule, for as long, at the end of the outermost call
  alone, where a collection could be made as well. It is held to more there, since the
  host does not expect a wait of a call that sets a property. One that allocated nothing
  has none; one cycle is waited for once, however many calls end while it runs; where two
  waits in a row went by without the cycle's end, as others have the CPU, every eighth
  cycle alone is waited for until one ends in time (`tryAgain`), which gives the host its
  time back and has it come to somewhat more memory; and a host of which Go has found no
  value dropped does not wait, as it may keep all it is given (`TestCatchUpAsACallEnds`, `TestHostWithoutTurnsWaits`). `WithGCYield(false)`
  turns every one of these waits off (`Config.NoWaits`).
- **A cycle that is late for the values themselves**, with one CPU (`noteLate`, `giveWay`).
  Go's collector has a quarter of it there, and begins when the host's turn on it is over,
  10 ms after it was asked: a host is given 100,000 values by then, all of which that cycle
  takes for alive. What it then finds dead is used again once it is swept, by a goroutine
  that lets the host run after each span, for a turn each time. So where the cycle is under
  way yet, and what may have been dropped comes to a quarter more than the distance, and to
  24 MB, the host sleeps as its outermost call ends until it has marked, or swept if it had
  marked before, for 10 ms at the most and no longer than the call's context lasts
  (`TestLateCycleIsGivenTheCPU`, `TestLateByHowMuch`, `TestNoWaitOutlastsTheContext`).
  What all hosts may have dropped counts for that, but one that was given less than 32 KB of
  values itself since the last cycle waits for none (`TestHostGivenFewDoesNotWait`). A
  call waits once, for this or as above, and the next for this only once a cycle is late
  again, so that of 24 MB of values one call waits. Where a collection is due as that call
  ends, what the mark has found dropped goes before it, though Go tells of a cycle some
  time after it has marked: that collection would mark it all, and another be due once it
  is let go of (`TestWaitedForMarkIsLookedAt`). A host never waits within a script's run,
  nor where there are more CPUs, with `GOGC=off`, with `WithGCYield(false)` or in a bubble
  of `synctest`'s, where the clock stands (`TestNoCycleIsLate`).

  What the host waits for is the cycle's mark, which has the CPU meanwhile and would have
  had it later: no time is lost but for the switch. How much of its time that is goes by
  how much Go has to mark, which is by what the host keeps. One that makes or reads values
  as fast as it can waited for 9 to 11 % of its time where it kept one in 32, the last
  20,000 or 100,000 of them, and for 18 to 21 % where it kept one in 4, the last 100,000.
  The longest wait took 20 ms, as the host is given the CPU back when another goroutine's
  turn on it is over, and 31 beside another process that wanted the CPU as well. Where it
  kept none it waited for next to nothing. That is for
  millions of values a second: a host waits once in 24 MB of them at the most, some 200,000
  values, so that one which makes a call now and then waits once in so many, if at all.
- **Buffers dropped** count with the large objects in all this, though they lie on Go's
  heap: Go frees one two cycles after the host has dropped it, the first of which finds
  it alive by its object, and sets the goal of the second by that. So a goal takes
  nothing on Go's heap for alive that may be such a buffer (`Goal`), and the host waits
  for them as well, from 256 MB on: Go's own pace is for them, and where its cycles get a
  CPU a host comes to less (`TestCatchUpWithBuffers`). As they lie on the one heap of
  Go's, what the hosts of all the process's heaps may have dropped of them counts
  together (`MayBeDropped`, `TestCatchUpOfManyHeaps`). They count as the last collection
  left them: a script that makes many small ones, most of them garbage of its own, is not
  collected for that, nor waits. Go's collector by itself has nobody wait whose cycle
  does not get a CPU: a host that dropped 400 arrays of 4 MB in 50 ms had all of them on
  Go's heap, as it has where the engine's objects are Go's.

  What it costs a host that drops 400 arrays of 4 MB, 1.6 GB in all, in ms of wall time
  and of CPU, the middle of 12 runs on 8 CPUs of a machine in use and of 15 runs beside
  three busy threads on 3 CPUs; and the most that is in use, of 100 runs beside those
  threads. "On Go's heap" is the engine with all its objects there, before there was this one.

  | | 8 CPUs: before | now | on Go's heap | 3 busy CPUs: before | now | on Go's heap | in use: before | now |
  |---|---|---|---|---|---|---|---|---|
  | one runtime | 238/193 | 198/206 | 335/228 | 191/168 | 251/200 | 410/278 | 1,148 MB | 512 MB |
  | ten arrays held | 164/204 | 175/202 | 248/187 | 189/170 | 256/224 | 222/187 | 1,128 MB | 528 MB |
  | eight runtimes | 234/214 | 169/235 | 213/239 | 195/179 | 252/207 | 49/48 | 889 MB | 621 MB |

  So a host pays nothing that can be measured where Go's cycles get their CPUs, and some
  30 to 35% where they do not, in two to four waits. That is the price of the memory: on
  Go's heap eight runtimes are done in 49 ms there because nearly all of the 1.6 GB is
  kept, four cycles having run.
- **Where the heaps lie on Go's** ([above](#reserving-and-committing)), Go's
  collector is paced by them as by the rest, and is told nothing of them. On
  WebAssembly a script waits for a cycle it asked for: no other goroutine runs
  while it does, and the cycle would mark until its end.

What a runtime allocates asks for no cycle of Go's, however much it is; what is
garbage in its heap brings one forward that was near; and with `GOGC=off` nothing does but a
limit. A host of many small scripts pays nothing: trees of less than the 4 MB
Go's heap grows to in any case are not asked for, and each byte dropped is
counted once.

**`GOMEMLIMIT`** has a rule of its own, since Go's does not see the engine
heaps; it holds with `GOGC=off`, as Go's does. While Go's memory, what the
engine heaps hold and the JIT's machine code (`gopace.Beside`: 0.8 MB for a
runtime that has compiled one function, which neither of the two counts) come
within a sixteenth of the limit, a cycle is asked for each time a sixteenth of
the limit has been allocated on Go's heap or has come to be held by heaps that
may have been dropped. The engine heaps go by it too: near the limit a major
collection is due once a heap has grown by a quarter, not once it has doubled,
and leaves no free blocks committed (`Heap.nearLimit`). A heap looks again once it
has allocated 4 MB, and one that was near as it last looked as each of its
collections begins too, and before its free blocks are given back (`lookAgain`):
one at rest, or that allocates little, would else collect at a stroke, and keep no
free memory, long after the memory has gone (`TestNearLimitWhileItIs`,
`TestNearLimitByItsOwn`). Either kind comes for
the limit's sake only once as long has passed since the last as that one took,
as Go gives its own collector half the time at most: a host may live near its
limit (`TestRuntimeNearTheGoLimit`). Nor is a cycle of Go's asked for while the
last that was asked for is under way, its sweep included
(`TestCyclesRestNearTheLimit`). One comes before all that where as much has come
to be as was alive after the last, the distance of an ordinary one at `GOGC=100`
(`TestAsMuchAgainDoesNotRest`); a heap's major collection, where the heap has
doubled. The clock alone let dropped runtimes far past the limit on a machine
whose CPUs were taken, where a cycle is long because it waits. What is alive may
pass the limit, as it may Go's.

Past the limit a script waits for the cycle. Where the CPUs are taken a cycle that was
asked for in time ends late all the same, since each of the collector's goroutines waits
for one as the scripts' do, and by then the process has made as much again. So a heap that
takes memory while the process is over the limit and such a cycle is under way has its
script sleep at the next safepoint, or the host's call as it ends where it comes to none:
until the cycle is over, or the process within the limit, and for 10 ms at the most
(`Heap.MakeWay`, `TestOverTheLimitMakesWay`). Each block taken asks anew, so that the
script runs between two waits. It holds no lock of the engine's meanwhile, and has its
runtime, as it has while it runs: a look at a runtime at rest finds it in use and passes
on, and the end of its context, or what the host gave to `AbortOn`, ends the wait, as it
ends a script (`TestOverTheLimitWaitsNoLongerThanTheRun`). A host's lock that a host's
function holds as it calls a script is held for so much longer.

Where the last cycle left the process over the limit what is alive may be, and there is
nothing to wait for. Nobody waits then before an eighth of the limit more has come to be
than there was at the least since that cycle (`gopace`'s `past`, `TestPastTheLimit`): it
is twice the sixteenth that the next is asked for at, so that it is come to only if that
one is late. Within the limit, or without one, nothing is asked of a script and nothing
waits (`TestNobodyMakesWay`): the heap reads a flag each time it takes a block.

---

#### What has been allocated since a cycle

Two of the rules above ask how much the engine heaps have allocated since a cycle: since
Go's last, for a little that has died, and since the last of the memory as a whole. Each
heap tells what it has allocated, ever, where it counts that, as a piece of its memory is
used up and for a large object (`gopace.Heap.Made`): a store to an atomic, none of it in an
allocation's fast path or in native code. Who looks at the figures, of whichever heap, adds
what each heap has come by to one sum of the process, which only grows, and a closed heap's
last is added as it leaves. What has been allocated since a cycle is the sum less what it
was as that cycle was over. So it does not matter which heap is the first to see that a cycle
is over, nor by what (`TestMadeBeforeACycle`, `TestCyclesAskedOfManyHeaps`). A heap that
added what it had allocated only as it looked itself, each 4 MB, had that count as allocated
since a cycle that another look, or its own collection, had seen before, and where little
lives 4 MB are what the next cycle is asked for.

The sum is noted for a cycle that is over by the cleanup that counts Go's cycles, and by the
goroutine that ran it if the engine asked for it (`noteCycle`); a look that comes before
either takes what the sum is then. What the heaps allocate between the cycle's end and that
moment counts as allocated before it, and puts the next cycle off by as much at the most: by
what the process allocates until the first look, or until the cleanup has run, which with all
CPUs taken is ten milliseconds or so, whichever is first, and not by what each heap may
allocate until it looks itself, 4 MB for each (`TestMadeAmidACycle`). Not in the sum is what
a heap has allocated of the piece it allocates from, 32 KB at the most for each heap.

What has been allocated on Go's own heap since a cycle is counted the same way, by what Go
has allocated there, ever, less what that was as the cycle was over. What there is on the
heap beyond what the cycle found alive is no measure of it: Go sweeps by and by, on one
processor for milliseconds, and until it has, all that died is among what there is. A look
in that while took the dead for allocated since, and had another cycle run at once, which
found what the last one had (`TestDeadNotSweptYet`).

Go's figure is `/gc/heap/allocs:bytes`. Go reckons what there is from it, less what has been
freed, so both come from one reading of the same sums and are late by the same: an object is
counted once the span that a processor's cache has it from is full, or as a cycle ends and the
caches are emptied. Not counted yet are the objects of one span for each processor and kind of
size at the most. No more is read for it than before.

#### Nothing is made as a cycle ends

Over its memory limit Go begins a cycle with the next piece of memory that is taken, whoever
takes it. So what is made on Go's heap as each cycle ends begins the next: a process whose
own memory is more than its limit, or near it, would run thousands of cycles a second for as
long as it is there, though nobody works in it, and with them every look and sweep that
follows a cycle. So whoever is told of each cycle makes nothing there where it finds nothing
to do. `gopace.Passed` lets go of one object that was made before for each cycle it waits
for, and makes 64 of them when it has no more (`endings`): that begins one cycle at the most,
whose end finds them made. What a heap keeps warm or for the next runtime is looked at by the
same count (`gopace.EachCycle`, `TestWarmLookMakesNothing`). The counts that a finalizer keeps
(the sweep's `gcEpoch`, the JIT's, its workspaces', the aging of syntax trees) set it on the
object it was called with. At rest the cycles come to an end, as in a program without an
engine (`TestRestOverTheLimit`); what the runtimes' clocks still have to do, each four times
at the most after its last call, may begin some.

All of this but those four counts goes by cleanups, which Go does not run on its one
goroutine for finalizers: where a finalizer of the host's never returns, what the
host drops is given back all the same (`TestFinalizerThatBlocks`).

## Shapes, atoms, caches and compiled code

### Shapes and atoms

- **A shape** is a [record](#records). Its prototype and its parent are
  strong; a parent holds its transitions weakly, and the list of a prototype's
  users is weak. Filling the for-in keys of a shape that only old objects have
  touches the shape, which no object's `logged` bit would show
  (`TestHeapShapeSideYoung`). A major collection marks the shapes that live
  objects, live caches and live code name, and drops the others: each goes out
  of its parent's count of those that something remembers and out of the tree's, and
  then out of its parent's transitions. Until a collection finds it dead a transition
  leads to it, and an object that takes it has it live on: a mark that is open is told
  by the object's barrier. Once it is dead who follows a transition passes it by
  (`shape.moreAt`), so that they need not all be taken out at once (`letGoSome`). Of
  very many, where few live, they are: a shape most of whose transitions lead to dead
  ones has them made anew of those that live (`keepLiving`). Where more than 8,192
  live, the last step of a mark leaves them to the minor collections after it, 8,192
  each. Go's pace is told of their bytes when the last has gone: a cycle asked for
  before would mark them (`HeldStill`, [lateback.go](../internal/heap/lateback.go),
  `TestGoIsToldOnceNothingNamesIt`). A runtime that is left alone before that is
  collected at the first look (`TestIdleTakesDeadLayouts`). The first
  transition out of a shape is a field that native code reads (`shape.next`),
  and is cleared as the parent is swept (`dropDeadNext`): the next one to be
  asked for is moved there (`takeAgain`). The keys of a shape, and their index, are
  shared with the first shape grown from it, which has one more. An object that
  left such a shape by a delete may read its index still, after the shape has gone,
  so that the next shape grown from the parent takes copies (`shapeLent`,
  `TestShapeDropLendsTheParent`).
- **A layout is kept for other objects only if objects share it.** Most layouts are
  shared: objects made alike have one, and an addition gives an object another. A layout
  can also be one object's own (`shape.unique`), as a prototype's is. What keeps a
  layout, or its number, for objects made later -- a site, a pool, the realm for its
  RegExps -- asks `sharedLayout` first, and where that gives none keeps nothing: each
  object then asks for its own (`rootFor`), and objects that would be made many at once
  are made one at a time. The layout that a realm's arrays start from is shared:
  `initRealm` makes it, one a realm, counted as the others are and gone with its
  realm. `rootcheck -layouts`
  ([tools](tools.md#rootcheck)) finds a place that keeps a layout and does not ask.
  Where it takes a field's word for it, and where native code writes the field, a heap
  that [checks itself](#checking-the-collector) asks each of its layouts (`askShared`).
- **An atom** is a number for a property key. Its text is a Go string, and the
  names the built-ins have are shared by all runtimes and never die. The
  symbols of a runtime's atoms are roots of a minor collection; a major one
  sweeps the dead atoms (`TestHeapWeakAtomReuse`). A
  name's atom is found by an open-addressed index of 8 bytes a slot, the
  name's hash and its place in the table (`nameIndex`): a name is hashed once
  where it is looked up in the shared names, in the runtime's own, and made, and
  not again as the index grows or a sweep takes the dead ones out.
- **What keeps a dynamic atom,** for a major collection:
  1. live shapes' keys, live constant tables, live caches, live symbols;
  2. `VisitAtom`, for key lists that a suspended iterator, a `for-in` cursor or
     a proxy trap keeps;
  3. a word of the goroutine's stack that is its number, and `PinAtom` for Go
     code that holds atoms in a list while script may run, as JSON's does,
     where a getter can delete the property (`TestHeapTempAtomRoot`).

### Background compiles

Stopping the runtime's goroutine does not stop a compiler's worker, which goes
on writing its job. So the collector reads nothing a worker writes, and a
worker reads no object: it works on an immutable copy (`jitRegSnapshot`).

When a job is handed over, the runtime's goroutine puts every reference its
snapshot names into the job's list, which never changes after: objects, and the
shapes, templates and realms as `RecordNumber`s (`jitRegJob.list`). The
collector visits that list until the code is installed or dropped, so no number
in a guard is given to another record meanwhile. A worker compares references
and puts them into code, no more (`TestHeapCompileJobRoots`).

### Compiled code

An address in code -- a constant of its instructions, a word of its
descriptions of exits and calls -- is no reference to either collector, Go's or
the engine heap's; an object's `Ref` in it is none either. So the code's entry
holds, strongly, every object and record that the code or a description of it
names: were one collected, its number could be another's, which the code's next
comparison would take for it ([what code
holds](../internal/jit/README.md#the-code-cache-budgets-and-memory)). That is
also what an exit makes the frame of an inlined callee from
(`TestHeapInlinedCalleeInExit`).

- **The code itself lives by its template.** A major collection visits the code
  of the templates it reaches, and what a running frame or a native level still
  goes on in, retired code included (`TestHeapRunningCodeGuards`,
  `TestHeapRetiredCodeExit`). Code no live template leads to goes, with what it
  held. So a cycle of code and its callers can be collected.
- **What a function learned** is weak as its caches are.
- **Parked code** holds its objects weakly, and is let go of where one of them
  died.

A constant global's value is strong, held by the shape of the global object.

---

## WebAssembly

`wasm/internal/engine` stays in Go's heap and does not know the VM. A
JavaScript value gets into it in four ways: as an `externref` or `anyref`, as a
thrown value, as a function given as an import, and in the func that refreshes
a memory's buffer.

Were these roots, no cycle through them would end before `Close()`. Almost all
glue code makes one:

```js
const inst = new WebAssembly.Instance(m, {env: {log: p => read(inst.exports.memory, p)}})
```

The import holds the closure, the closure the instance, and the instance the
import. So the collector **traces through WebAssembly's objects**
([heap_trace.go](../wasm/wasmjs/heap_trace.go)).

**A value in WebAssembly is a slot of the heap's
([traced.go](../internal/heap/traced.go)).** `Host` holds a `TracedRef`, the
slot's number and generation, in place of the value; a number needs no slot. A
slot is no root. It is visited when the walk below reaches a `Host` that names
it. A major collection frees the slots it did not visit and raises their
generation. So a reference that WebAssembly left in a dead place of its stack
does no harm, and an edge that the walk forgets is found at the next use of the
slot, as an internal error and not as a wild `Ref`. Slots are freed by major
collections alone, and may name few objects, all of them old; so their number
asks for one, at twice what the last left and 65,536 at least.

**The walk, in a major collection**
([walk.go](../wasm/internal/engine/walk.go)):

| From | To |
|---|---|
| the payload of an `Instance`, an exported function, a `Memory`, `Table`, `Global`, `Exception`, or of the object that stands for a struct or array | its WebAssembly object, and the VM's objects it names itself (the exports object, a memory's present buffer) |
| instance | its functions, tables, globals and element segments |
| function | its instance; of a host function `Function.Held`, the slot of the JavaScript function |
| table, global, struct, array, exception | the references in them, and an exception's thrown value |
| each call that runs or is suspended | its frames' reference slots, arguments, caught exceptions, and the instances of its frames |

Each WebAssembly object is walked once. Its mark is the number of the major
collection, in bytes of its header that native code does not read; instances
and tables have a field. The engine calls a func the bridge gives it, so
`TestEnginesApart` holds.

**A minor collection does not walk.** WebAssembly code writes references
without a barrier of the VM, and needs none. Every slot made since the last
collection is visited as a root, and what an older slot names is old. The
price: what is passed to WebAssembly lives until a major collection.

**The roots are the calls that run or wait** (`Calls`), with the functions
of their frames, and the instances that are being made, whose start function
may run script while nothing has them. A value in a local variable of the
bridge is held like any other of Go's. A *slot* there is not: where the bridge
converts several values, and one's conversion runs script, it holds the
references made so far in a list the walk begins at too (`hold`).

A call that waits on a suspended stack is cancelled once nothing can resume
it, and then ends on its own goroutine. It leaves the list first, so that no
walk reads frames that are being given back.

**The walk is checked** in a heap that overwrites what dies, which the tests
and the stress modes have. Before a major collection frees slots, each slot
that a frame of a running or waiting call names must be among those that stay.
And each reference slot past the frames, which the walk leaves out, is given a
value that says where it was; a frame that reads it, because the walk stopped
short of its end, stops with that.

**What the bridge's Go code captures:**

- The func of an import, a suspending one too, shares `Function.Held` with its
  function: it captures the JavaScript function's slot and not the payload of
  the `WebAssembly.Suspending`, which may be freed long before the last call.
- `OnGrow`, and the `resize` of a memory's buffer, capture the memory alone.
  They find its present buffer in a table of weak entries. A buffer that is
  gone needs no refresh (`TestHeapWasmMemoryDropped`).
- `api`, with its prototypes, is the payload of one object. The bridge's
  built-ins have that object in a capture slot, and each payload above names
  it. So a dropped realm goes with its namespace.
- The two functions that resume a suspended call, and those of a streamed
  compile, have the promises they settle in capture slots.

**The walk is part of a major collection's pause.** Modules from C, C++ or Rust
have only tables, globals and a few imports to walk. A program whose language
uses WebAssembly's own structs and arrays has its whole heap walked each time.
A struct or array type without reference fields is skipped.

**What stays until `Close()`:** a cycle through a Go function of the host that
captured a public value ([above](#public-values)), and a suspended call that
nothing settles while something in its own instance holds the promise it waits
for. A dropped instance goes at the next *major* collection, and its memory is
unmapped at Go's next collection after that, which the engine [asks
for](#values-a-host-has-dropped).

`TestHeapWasmInstanceCycle` counts what is left of cycles through each place
WebAssembly has for a value; `TestHeapWasmRefsTraced` collects in every host
call, with values only a frame has.

---

## Closing a runtime

[`close_test.go`](../close_test.go) pins that public values can be read after
`rt.Close()`.

**When it is unmapped.** `Close()` has every later call answer `ErrClosed`.
Every [entry](#go-code-and-the-collector) that can touch the heap or run script
runs between `EnterEntry()` and a deferred `Exit()`, which count `entryDepth`.
A close inside says so in `Runtime.atEnd` (`dueRelease`), and the last `Exit` gives the heap back before it
returns to the host, exactly once (`TestHeapDeferredCloseAllEntries`): every page then,
and the addresses once Go's collector has [marked
anew](#when-its-addresses-go-back) (`TestEveryWayOutReleasesTheHeap`). This is apart
from the [mapping's owner](#who-keeps-the-mapping), which only holds back the
cleanup of a runtime nobody closed.

**What is kept.** Nothing, of a value. A host has dropped most of what it was given by
the time it closes the runtime, and nothing tells which before Go's next cycle; so the slots
are let go of as a whole, and the table of payloads, and none is looked at. Reading the heap
is refused from then on, and a released value is refused in the same way: a method that has
an error to return gives `ErrClosed`, and the others what cannot be taken for an answer,
`String` `"<closed>"`, `Float` NaN, `Bool` false, `Len` 0. What lies in the value itself is
readable for good:

| Kind | Is still known |
|---|---|
| number, boolean, `undefined`, `null`, a [BigInt in the word](#values-and-references) | all of it |
| string, BigInt of the heap, symbol | its `Kind` |
| object | that it is one; not that it was an array or a function, which is its header's to say |
| the realm of a public `Realm` | nothing |

`StrictEqual` tells what it can without reading: two values of a closed runtime with one
`Ref` are one, as no slot of its heap is given again, and of a released value a copy alone
is it. Two strings made apart are not equal, whatever they were.

**Errors** are kept. A host prints an error it got after its deferred `Close`, so an
`*Error` has its text and its stack for good. As one is made its slot is marked and its
group (`NoteThrown`), and those there are are counted. A close visits these alone, by their
groups' own weak pointers, before the runtime lets go of any of its tables, and gives the
cell the text, a string's, a BigInt's, or an error object's of its own and its chain's data
properties, and what writes the stack when it is asked for (`keepThrown`): no script runs
for them. So does `Release()` of an error's value, and an `*Error` that is asked while the
script runs yet that closed the runtime reads the same. Where no error was given nothing is
done. Of a heap that a panic has broken nothing is read.

(`TestEndedValues`, `TestErrorsStayReadable`, `TestErrorsOfABrokenHeap`,
`TestCloseVisitsErrorsAlone`)

A `[]byte` that `Value.Bytes` gave of one of JavaScript's own buffers is Go's memory and the
host's to keep (`TestBytesAreTheHosts`). Those of a WebAssembly memory lie in address space
that goes back to the system, so the runtime holds the memory from the first `Bytes` of a
`Value` until that `Value` is released or the runtime is closed (`HeldBytes`,
`internal/vm/host_holds.go`). It holds each memory once, with the number of `Value`s that have
asked and were not released; the root cell of each says that it has. One that is dropped and not
released leaves the number as it is, and nothing else of its own: its memory stays until the
runtime is closed, and counts against the memory limit (`TestBytesOfAMemory`,
`TestBytesAreHeldOnce`, `TestHeldBytesCount`). The values of a [scope](#scopes) share their cell,
so which memories they have asked for is noted by that cell (`scopeHolds`), each once, and the
scope's end takes them all back (`TestBytesOfAScope`). `Runtime.Bytes` of the engine holds nothing, and
is for a built-in that is done with the bytes before it returns.

---

## Buffers

A buffer's bytes are never in the cage: `Value.Bytes()`
([extend.go](../extend.go)) gives the host a live Go `[]byte`, which a
collected buffer must not leave dangling.

| Buffer | Bytes | Kept by |
|---|---|---|
| script's | a Go `[]byte` | its payload |
| a host's slice (`ShareMemory`, `ShareMemoryReadOnly`, `NewTypedArray`) | the host's | its payload |
| WebAssembly memory (`HostArrayBuffer`) | the mapping | its payload, with the memory that owns it |
| `SharedArrayBuffer` | a Go `*SharedMemory`, pinned once shared | a payload in each runtime that views it; views that track it read its length atomically |

- **Native code** reads a view's data address and length from the typed array
  itself (`heap.View`). While the buffer or a view of it lives, the slot of its
  payload keeps the Go bytes, and Go does not move them.
- **Everything that changes the bytes' place or length** (`detach`, `resize`,
  `transfer`, a memory's growth) raises `typedEpoch`, by which the views'
  copies are known to be old. Code checks it after any call that could do so.
- **What `Bytes()` promises.** A slice of Go memory stays good whatever happens
  to the buffer. A slice of a WebAssembly memory is good while the host holds
  the `Value`, or during the callback that got it, and does not release it,
  close the runtime, or run script that grows, detaches or drops the buffer. A
  host that keeps bytes longer copies them.
- Each payload records its bytes, updated when they grow or shrink, so that
  they [bring collections on](#when-a-collection-starts).

---

## Statistics

A string of 24 bytes keeps a line of 128, and a minor collection does not look
at old objects again, so no one number is "the memory in use".
`Heap.MemoryStats()` reports categories that do not overlap, updated on slow
paths alone:

| Name | What it counts |
|---|---|
| `LastMajorLiveBytes` | The live bytes: those of the objects the last major collection marked, the only exact count. |
| `OccupiedLineBytes` | Lines marked at the last collection, times their size. |
| `SmallAllocatedSinceGC` | Bytes allocated since, in blocks. |
| `LargeObjectBytes` | Large objects alive. |
| `CommittedHeapBytes` | Memory committed for chunks and large objects; not the resident set, which the system measures. |
| `ReservedAddressBytes` | Addresses reserved. |
| `GoExternalBytes` | Payloads in Go's heap; part of Go's `HeapAlloc` too. |
| `RecordBytes` | What [records](#records) keep in Go's heap: their structures and tables, by their sizes when made. |
| `MinorGCs`, `MajorGCs` | Collections made. |
| `GapMajors` | Major collections after which the blocks are [filled in their gaps](#allocation). |

`CommittedHeapBytes` and Go's `HeapAlloc` do not overlap and can be summed.

A host has a major collection made by `(*quickjs.Runtime).GC()`; no JavaScript
global does it. It frees the slots of what the host has dropped and collects at
once; inside a section with `noGC` above 0 the collection comes at the next
safepoint.

---

## Profiles

Go's heap profile does not see JavaScript objects. The heap samples what is
allocated in it ([profile.go](../internal/heap/profile.go)), the VM says which
stack did ([heap_profile.go](../internal/vm/heap_profile.go)), and a walk over
all that lives makes snapshots
([heap_snapshot.go](../internal/vm/heap_snapshot.go)). What a user sees of it is
in [debugging.md](debugging.md#memory).

**Samples.** The bytes between two samples are drawn from an exponential
distribution of the rate's mean, so that an allocation of `size` bytes is taken
with probability `1 - exp(-size/rate)` and stands for the inverse of that many,
whatever pattern the script allocates in.

- **A fast path has no instruction for it.** While a profile is taken, `limit`
  lies a byte short of the next sample (`profileRoom`), and the allocation that
  reaches it comes to `slowAlloc`, as one does at the end of a hole. This holds
  for Go's, the handlers' and native code's paths alike, since all of them
  compare with `limit`.
- **A payload is an allocation of its own,** of its owner's, as it comes to be
  and as it grows. The paths that make one compare the bytes of payloads with
  what would make a collection due; while a profile is taken that word
  (`payloadsAt`) is 0, so that each goes out of line, where the profiles are.
- **A sample is in use until a collection finds its object dead** (`profileSweep`,
  once the weak references are cleared and before the memory is used again).
- **There may be several,** each with its rate, its countdown and its samples:
  the host's and each DevTools client's.
- The hooks a collection calls ask nothing of the host, of a client or of a
  script, so that it may run on any goroutine.

**Stacks.** An allocation may come anywhere, also where Go has not made the
frames of what runs. `sampleStack` ([heap_stack.go](../internal/vm/heap_stack.go))
makes none: it reads the handlers' records
([calls.md](calls.md)) and the JIT's levels, each function where its caller's
frame or its own header has it, and so a program does the same sampled or not.

- **Where a frame is** says the pc its last call or exit has written. The
  handlers call a few of Go's functions by the native context's words without
  writing it; while something is sampled, those words name functions that write
  it first (`setSampleCalls`).
- **In optimized code** the description of the call being made says the
  instruction, and the callee it is inlined in (`abi.GoCallState`'s `PC` and
  `InlinePC`, `jitCallUnderWay`). The callees between, and the site of a pool
  that has run out, which is called for without a description, are found by the
  code's exits (`jitInlinedPath`). A routine for leaves' calls notes which it
  makes, if `jitState.sampled` says so.
- **A stack is kept by its frames' names and places,** once
  (`heapStacks`), and holds no function: code evaluated again and again has one,
  and dies. Once there are 4,096, a major collection lets go of those that
  nothing in use has, and counts what they allocated together.

**Snapshots.** `heap.Walk` ([walk.go](../internal/heap/walk.go)) visits what one
object, one record or one kind of root refers to with the collector's own
tracer, so that a snapshot has all the collector finds alive
(`TestHeapSnapshotHasAll` compares the counts and the bytes); the VM adds the
names of the edges it knows. The nodes are written in the order they are met,
each with its edges after it, which is the order the format wants, and the text
goes out in parts of a megabyte. A value of a weak table's pair is reached once
its key is, and hangs on both.

**Ids.** An object's address may be another's after a collection, and a client
compares snapshots by id. So an object is given a number when a snapshot or the
timeline first meets it (`heapIDs`), in a table that every collection clears of
the dead, and no number is given twice while a client holds the table
(`HoldHeapIDs`).

**The timeline** is V8's: it looks at all that lives again and again, and what
has no number yet is new since the look before (`HeapTimeline`). Nothing is
noted as it is allocated.

---

## The memory limit

`WithMemoryLimit` limits what is alive, of both heaps, and not what the heap
has taken: garbage is no reason to stop a script. So the runtime measures it,
by a walk from its roots that adds up what each object, string, buffer and Go
structure takes ([memory.go](../internal/vm/memory.go)), less what a new
runtime has. The walk is made when a quarter of the limit has been allocated
since the last one, at a poll, and when a request would go past the limit. It
collects nothing itself: over the limit it asks for a major collection, which
the next safepoint makes.

- **What an object refers to the walk knows by itself**, as the collector does:
  one that it does not know would let a script hold more than its limit.
  `TestMemoryMeterReachesWhatTheCollectorDoes` holds the walk to the
  collector's, over an object of each kind and class that the sources declare.
- **What a Go structure refers to it learns from its type,** once a process: a
  plan of each of the engine's own types says at which offsets there is what
  to visit ([memory_plan.go](../internal/vm/memory_plan.go)), so that a new
  field is visited with nothing said of it. Of a type the walk knows by itself a
  new field fails `TestMemoryMeterFunctions`, and one of a type that has no
  name `TestMeterPlansLeaveNothingOutUnsaid`.
- **It takes little itself:** it goes to the end of what each object leads to
  before the next, so that its lists are as long as the heap is deep and not
  as it is wide, and marks what it has met by a bit for each eight bytes, a
  64th of the heap (`TestMemoryWalkTakesLittle`). It keeps the marks' memory
  for the next walk, but for what the last found no use for.
- **A layout is counted by the objects that have it,** once, with the layouts it
  grew from, their keys and their index. The tree of layouts is not looked into:
  what it holds until it is swept, and lets go of then, is not the script's, and
  the count is the same before a sweep and after
  (`TestMemoryMeterCountsLayoutsByTheirObjects`).
- **Code is counted by its functions,** as long as something can run it: its
  descriptions, tables and register code, frozen or not, the syntax tree of what
  the script evaluated until it is let go of, what the runtime makes to run it,
  and the caches of its sites. A function that was never called counts with the
  code it is in, since that keeps it. Only code compiled for the one runtime
  counts so (`bytecode.Script.Own`); a Program's is the host's, which runtimes
  share, and of that only what the runtime makes for itself does. A text counts
  where the script gave it, and not where the host had it evaluated
  (`HostText`): the host has it anyhow, may give one text to many runtimes, and no
  script can make it grow. A module's counts, though a host's loader gives it,
  since a script can import one file under ever new names; so does what node:vm
  is given and what `qjs`'s `require` reads (`hostaccess.ScriptsText`). The syntax trees of
  functions not called yet do not count in code the host had evaluated: they go
  after some of Go's cycles (`regcomp.ASTAge`), and no script can make them grow.
  `Function.Kept` says what a function takes, and
  `TestFunctionKept` holds it to the function's fields, so that a new table
  fails there until it is counted.
- **An allocation of a size the script chose** is checked before it is made
  (`reserveMemory`, `reserveElems`, `reserveBigInt`), and what a built-in
  gathers is charged as it grows (`heldMeter`), so that one fails before the
  system runs out of memory or a 32-bit process of addresses.
- **Before it finds a script over its limit,** the measure lets go of what the
  engine can do without: what it keeps only to find it again, which is counted
  as long as it is kept -- compiled patterns, a literal's among them, the syntax
  trees of evaluated code that no call has run, and the keys the last `for...in`
  listed (`cachesLetGo`;
  `TestMemoryMeterCountsWhatIsKeptToFindAgain`) --, the registers of the functions
  under way that none of them reads again (`letGoOfDeadRegisters`, by
  `bytecode.RegCode.LiveRegs`; `TestMemoryLimitDeadRegisters`), and what the
  host has dropped, for which Go collects
  (`TestMemoryLimitDroppedHostValues`).
- **What a host still holds counts against the limit**
  (`TestHeapDroppedHostValues`). This is a rule and not a defect: a public
  value is alive, with all that it reaches, until Go finds that the host has
  dropped it.
- **A script is to leave a 32nd of its limit free.** One that has met its limit
  four times in a row with less than that free is stopped with
  `ErrMemoryLimit`, though its request would fit. Else a script that lives just
  under its limit would have its whole heap measured, and Go's collector run
  for what its host had dropped, every few allocations. *Any* measurement that
  finds a 32nd free sets the count back to 0, so that peaks far apart do not
  add up. A script cannot catch the error and try again
  (`TestMemoryLimitWorkBound`).

The documentation of `WithMemoryLimit` states both rules. A runtime without a
limit has the size of its [cage](#when-memory-runs-out).

---

## Checking the collector

Each check is a field of `heap.Checks`
([gc_checks.go](../internal/heap/gc_checks.go)), which a test gives its runtime
(`testConfig`'s `heapChecks`, or `SetChecks` on a heap that stands);
`QJS_GC_STRESS`, `QJS_HEAP_POISON`, `QJS_GC_VERIFY_MINOR` and `QJS_HEAP_VERIFY`
only set the process's defaults, read once. `QJS_GC_IDLE=eager`
has every runtime collected [whenever its host is
away](#a-collection-while-the-host-is-away) for some milliseconds.

1. **Stress** (`QJS_GC_STRESS=major` or `minor`): collect at every safepoint,
   and in a long run at ever fewer, where `noGC` is 0, and have the runtime make as many safepoints as it can:
   each asks for the next one, so that the next back edge, the next call and
   the next native function's start polls. Every call from Go into script is
   then a collection, which is what finds a value a Go local alone holds
   across it. A major collection finds it whatever its age, a minor one finds
   a missing barrier too. The first 500 collections come at each back edge
   and call; each further 500 double how many run between two, so that a long
   program ends. `,every=N` has N run throughout, so that with 1 a collection
   comes at each to the end. What a test claims of one place late in a long run
   it shows by a collection it makes there itself, from a function of the host's,
   and counts.
2. **Poison** (`QJS_HEAP_POISON`, and with stress but for `Leaves`): overwrite with
   `0xDEAD_B00F_DEAD_B00F` each line a collection frees and each object it
   finds dead on a line that stays for a live neighbor. The heap keeps the
   stretches it allocated and the objects still alive (`spanSet`) to know
   where the dead ones lie, which nothing else in it says. Such a heap also
   says, at each allocation past the trigger, that what it asked for has not
   been made (`OnOverdue`), and the runtime panics where a counter was filled
   without a look at the request, or where checks came and none was a safepoint
   for 32 MB (`Runtime.overdue`).
3. **The minor verifier** (`QJS_GC_VERIFY_MINOR`): after a minor collection has
   marked, and before it clears a weak entry or frees anything, trace
   everything from the roots with a visited set of its own, ignoring marks and
   remembered set. Each object found must be among the survivors; the minor
   collection may keep more. That finds a missing barrier or a missing rearm.
   It treats every record as touched, which finds a missing `touch`. Its roots
   are the collector's list, so it cannot find a root nobody listed. Nor does
   it find a lost edge while anything else has the young object, and most
   stores are of a value that a register, a frame or the goroutine's stack
   still has at the next safepoint: at a collection for each safepoint nearly
   every missing barrier is hidden so.
4. **What is remembered** (`Checks`' `Remembered`, which `QJS_GC_VERIFY_MINOR=N`
   sets to N; `internal/heap/remembered.go`): before one of each N minor
   collections, look at every old object, dead or alive, with its payload and
   the slots of its table, at every record that is not touched and at every
   traced reference that is not new. One that holds a young object, and is not
   in the remembered set or has it in a slot whose card is clean, is a fault,
   whatever else has the object; so is an old object whose flag says that it is
   logged, and no list has it. It looks as well for what no minor collection
   needs and a mark in steps does: an old object, or a record not touched, that
   names a layout, another record or an atom that it did not name when the last
   collection ended (`namedAt`, a set for each owner, since naming fewer is no
   fault; an atom that is never freed is no matter, `KeepsAtom`). The panic names the owner, its kind, its
   payload's type and field or its slot, and the value. Passed over are what
   the runtime has every minor collection visit whole (`visitedWhole`: the
   realms that are current, held payloads, generators that run), the `this`
   bindings it lists (`listUnboundThis`), and weak references but an ephemeron
   table's, whose lists `checkCachesListed` and `checkJITListed` check. The
   immortal objects are on pages that cannot be written. The heap lists its
   objects one by one for it, as it does to poison them, and one that does looks
   up each reference a collection visits (`CheckRef`): where no object begins, it
   panics. Without poison that finds a reference to a dead object which a tracer
   passes over once the object is overwritten, because it asks its kind first. With a
   large N there is this check and hardly any look. Stress makes the check too, and
   with `Leaves` (`QJS_HEAP_POISON=0`) overwrites nothing.
   `TestUnrememberedIsFound`, `TestPlantedStoresAreFound` and
   `TestJITPlantedStoresAreFound` take the barrier from a store of each kind,
   `TestLayoutsAreTold` and `TestJITLayoutsAreTold` from each way of giving an
   object a layout,
   and give it to another object (`Heap.MisTell`): a native handler's,
   baseline and optimized code's, Go's, into a payload, into a record, and of
   many elements at once.
   Where the optimizing tier lays no barrier, it is since the value is no
   reference (`heapNoRef`); that the owner is new is no reason, as one taken
   from a pool may have been made before the last collection. In the code of a
   heap under any check the value is asked once more after such a store, which
   traps if it is a reference (`checkPlain`).
5. **What is new** (no switch: every heap that lists its objects, so all that a test
   of package vm makes; `Heap.checkNew`): as a collection begins, look at each object
   made since the last one, dead or alive. One that counts a slot which refers to
   where no object begins, or which has what overwrites the dead, was given its count
   before its slots. A root leads to an object only once a script has it, but a word on
   the goroutine's stack leads to any, and the slots are followed then: the rests that
   wait in a pool of the JIT's had slots so, and a collection came to them only with
   one at each safepoint, marks held open and nothing overwritten
   (`TestNewObjectsAreWhole`).
6. **The heap verifier** (`QJS_HEAP_VERIFY`): after every collection, marks and
   line maps agree; no old object with `logged = 0` refers to a young one; no
   weak table holds a dead `Ref`; every payload's slot in use has a live owner,
   whose header has its address; no two objects have a layout that is
   [one object's own](#shapes-and-atoms), and no field that keeps one for objects made
   later has such a one, which the minor verifier (3) and the second marking of (8) ask
   too (`TestSharedLayoutsAreVerified`); a scan of Go's stack finds where each live
   object of the blocks begins; S1 holds for the value stack. It lists no
   objects as the heap goes, so that a collection does with it what it does with
   no check, as with none of those before: with marks held open (7) it is what
   sees the loop that goes through what a minor collection keeps meanwhile
   (`drainPromoted`). `TestMarkInSteps` runs scripts made for that so. The switch
   is for hunting a fault, and in no job of CI: the short tests under it take
   several times as long, and their scripts meet less of that loop.
7. **Gaps** (`Checks.Gaps`, which `TestStressedPrograms` sets): the blocks are [filled between their
   objects](#allocation) from the first collection on.
8. **Marks held open** (`QJS_GC_STEPS=every=N,objects=K,hold=M`, or `testConfig`'s
   `heapSteps`): a mark in steps is opened at each Nth minor collection, a step
   scans about K objects, and M minor collections at least pass before the last.
   A test that allocates little has a mark opened by its own collections with
   `,nursery=KB` after these, a nursery of so many KB: forcing them
   (`QJS_GC_STRESS`) can take one of the JIT's that goes from code to Go at every
   call past an hour.
   With [poison](#checking-the-collector) two checks go with it. After each step
   every object, table and record that the mark has been at and that is not on
   its list may refer only to what is reached (`checkStep`): a store that no
   barrier told of. The same look is made before the sweep, of what is dead and
   kept too (`checkReached`), and the heap is marked a second time, at a stroke:
   what that reaches the steps must have reached (`checkSteps`); how much more
   they kept is counted. `TestMarkInSteps` runs scripts that write in each way of
   the [table](#marking-in-steps), CI jobs all the VM's short tests, and those
   of the packages around the engine. The interpreter's suite with the newest Go
   and the JIT's on a CPU without AVX have marks made at a stroke
   (`QJS_GC_STEPS=0`), as every small heap's are, and large ones' too where memory
   is short.
9. **Panics:** `strBorrowGo` where `noGC` is 0, `Safepoint` where it is not; an
   entry that ends with more held than it began with, in every test; a leaf that is
   called without a frame and comes to a collection, where the heap checks itself
   (`watchLeaf`).

What no run finds, a check of the code may:

| Check | Finds |
|---|---|
| [rootcheck](tools.md#rootcheck), `TestGoCodeHoldsWhatItReads` | a reference in Go's memory, held over a call that may collect, of which nobody is told |
| `rootcheck -above`, `TestNothingHeldAboveAnEntry` | a reference of the public package's, the library's, the bridge's or the inspector's in a variable alone while an entry of the host's may begin |
| `rootcheck -barriers`, `TestEveryPayloadWriteTellsABarrier` | a write into a payload or a record without its barrier |
| `rootcheck -names`, `TestEveryNameTheJITKeepsIsTold` | a name written into what the JIT keeps with no word of it, and a table of the JIT's that no collection reads |
| `rootcheck -elems`, `TestStorageIsReadAfresh` | a slice or a pointer into elements, properties or entries, used after a call that may run a script or give the object other storage |
| `rootcheck -layouts`, `TestKeptLayoutsAreAskedOf` | a layout kept for objects made later by what did not ask whether objects share it |
| `TestSharedLayoutsAreLookedAt` | a field said to keep only layouts that objects share, of which no heap that checks itself asks |
| `TestNoReferenceInFuncValues` | a func value that outlives its call and captured a reference |
| `TestHeapInventory` | a field of type `uintptr` or `unsafe.Pointer` in package vm, `internal/regexp` or `wasm/wasmjs` that is not in the test's list, with its rule: a type does not show that such a word is an object's address |
| `TestHeapContextFields` | a field of the native context without a kind |
| `TestNoDeadNames` | a name of a dead object left in a structure of the runtime's after a collection |
| `TestBuiltinsRunInOnePlace`, `TestEntriesGuardTheirFrames`, `TestHeapAuditedHostEntries` | a built-in or an entry called past the code that does what a collection relies on |

---

## What is open

**What a host drops faster than Go's cycles come.** Memory that a host has dropped is let
go of by Go's collector and this heap's in turn, and stays as long as that takes. Two cases
have a higher peak than the engine had while its objects lay on Go's heap. Both were
measured on an AMD Ryzen Threadripper PRO 9985WX (128 threads) with other work on it,
beside goroutines that never wait, the two builds run in turn. Every run is listed; the
figures are the process's peak in MB, and the load is the machine's average as a run began.
What waits for a cycle grows with the rate at which the host drops, and a script that does
so as fast as it can does it at the rate the machine gives it: figures of two days do not
compare.

*Buffers at a high rate.* A script calls a host function that makes a buffer of 64 KB, has
its bytes by `Bytes()`, reads and writes one, and drops it, so many times a second. Two
busy goroutines, 5 runs of 4 seconds:

| | a second | on Go's heap | now | load |
|---|---|---|---|---|
| 1 processor | 500 | 21, 21, 21, 21, 20 | 24, 22, 21, 23, 22 | 29 to 35 |
| | 2,000 | 25, 22, 23, 22, 24 | 33, 35, 33, 33, 34 | 29 to 35 |
| | 10,000 | 26, 25, 26, 26, 25 | 102, 92, 98, 107, 102 | 29 to 35 |
| | 2,000, `GOMEMLIMIT=200MiB` | 22, 22, 22, 21, 24 | 37, 32, 34, 32, 34 | 29 to 34 |
| 4 processors | 500 | 20, 19, 19, 20, 20 | 23, 21, 21, 22, 21 | 30 to 34 |
| | 2,000 | 21, 21, 21, 21, 21 | 21, 20, 21, 21, 22 | 29 to 36 |
| | 10,000 | 22, 23, 26, 29, 23 | 25, 26, 26, 32, 24 | 29 to 35 |
| | 2,000, `GOMEMLIMIT=200MiB` | 21, 21, 21, 21, 21 | 22, 21, 23, 20, 22 | 28 to 35 |

The rate was held in all of them, to 1.5%. With four processors the two are nearly
level: what is open is a processor that others take. The cause: the bytes come free only
after three of Go's cycles. The one under way as a buffer is dropped says nothing of it;
the next finds the host's handle dead, but has the bytes alive, for the buffer's object
holds them; that dies in the collection of this heap that follows, and the third frees
them. On Go's heap one cycle finds handle, object and bytes dead at once.

The way: the host's handle holds the bytes, and the engine's object has them weakly while
nothing but the handle keeps it, so that the cycle that finds the handle dead frees them,
one in place of three. First is to be shown why another way lowered nothing: a store of the
bytes of dead buffers, which the next ones were made of, left the peak as it was. As long as
that is not known, the cause above is not known to be the whole of it.

*Trees of a megabyte where busy goroutines outnumber the processors.* A script calls a host
function that is given an array of 8,000 pairs of objects and drops it, as often as it can.
One processor, 5 runs of 2 seconds:

| busy goroutines | on Go's heap | now | trees a second: on Go's heap | now | load |
|---|---|---|---|---|---|
| 2 | 28, 28, 28, 28, 28 | 115, 117, 119, 118, 127 | 435 to 451 | 738 to 828 | 29 to 30 |
| 4 | 27, 28, 28, 27, 27 | 118, 109, 109, 118, 121 | 261 to 275 | 432 to 505 | 29 to 30 |

A cycle of Go's takes as many turns of the scheduler as its marking needs, each behind all
who are busy, some 60 ms in all. The trees dropped meanwhile stay, and the script makes 1.8
times as many here in that time.

---

## What is not built

- **Moving objects** out of sparse blocks. The scan of Go's stack cannot tell a
  reference from a number, so an object it finds could not be moved.
  [Filling the gaps](#allocation) does part of what moving would.
- **Parallel marking,** and a sweep in steps. [Marking in steps](#marking-in-steps)
  is made on the runtime's own goroutine, beside no script.
- **WebAssembly's structs and arrays in this heap.** They would be small
  objects of it, a minor collection would free the young ones, and the
  [walk](#webassembly) and the table of traced references would go. A
  `wasm.Runtime` of its own runs several goroutines ([wasm.md](wasm.md)), for
  which the heap would need a safepoint they all come to.
- **Templates freed by a minor collection.** A template dies in a major
  collection alone, so that code which is new at each run, as `Eval`'s is,
  keeps its dead ones until the next. A trial in which a minor one freed the
  young templates nothing named took half of the peak memory of a small script
  evaluated 50,000 times, and 2% more instructions. Every weak holder of a
  template, the JIT's among them, would have to be swept at minor collections
  too.
