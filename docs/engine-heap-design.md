# Engine heap design (stage 10)

This is the design for stage 10 of [jit-design.md](jit-design.md): a heap of
the engine's own, in pure Go, with its own collector, for the JavaScript VM
and later (D13) for the WebAssembly engine. It says how things will work. It
is written for the spike and for decision D1, which says whether the heap is
built in full. Today's engine works otherwise.

## Contents

- [Overview](#overview): the idea, a figure, the goals, the words used
- [Values and references](#values-and-references)
- [The cage](#the-cage)
- [Layouts](#layouts)
- [Allocation](#allocation)
- [References outside the heap](#references-outside-the-heap)
- [Roots](#roots)
- [The write barrier](#the-write-barrier)
- [Collection](#collection)
- [Public values](#public-values)
- [Shapes, atoms, caches and compiled
  code](#shapes-atoms-caches-and-compiled-code)
- [Checking the collector](#checking-the-collector)
- [The spike and the decision](#the-spike-and-the-decision)
- [After the decision](#after-the-decision): closing, strings, buffers,
  limits, profiling, WebAssembly
- [Acceptance tests](#acceptance-tests)
- [Appendix: inventory of references outside the
  heap](#appendix-inventory-of-references-outside-the-heap)
- [Findings and their sections](#findings-and-their-sections)

---

## Overview

### The idea

Every JavaScript object is a Go object today. Go's allocator, its write
barrier and its marking set a floor under what an allocation can cost, and a
`Value` needs 16 bytes, because Go must see the pointer in it.

The engine heap takes the objects out of Go's sight. They lie in memory the
engine maps from the operating system. A value is 8 bytes. An allocation is
an addition and a compare. The engine's collector finds what is alive; Go's
collector never looks there.

Two things follow, and most of this document is about them:

1. **Go does not keep an engine object alive.** Whatever refers to one from
   Go, a field, a local, a captured variable, must be known to the engine's
   collector or be gone when it runs.
2. **The heap does not keep a Go object alive.** Whatever Go data an engine
   object needs is kept in a table on the Go side, and the object holds its
   number.

### The figure

```
      Go's heap                                the cage (mapped memory)
+------------------------------+        +-------------------------------------+
| public values                |        | immortal pages, read-only           |
|   RootCell, slot table       |--Ref-->|   "" "a" "b" ... names              |
|                              |        +-------------------------------------+
| records                      |        | blocks of 32 KB, lines of 128 B     |
|   shapes, templates, realms, |--Ref-->|   objects, arrays, functions,       |
|   modules, compiled code     |<--no.--|   cells, element stores, strings    |
|                              |        +-------------------------------------+
| externTable                  |        | large objects, more than 8 KB,      |
|   Go payloads: promise state,|<--no.--|   on pages of their own             |
|   buffers, formatters        |--Ref-->|                                     |
|                              |        +-------------------------------------+
| job queue, compile jobs      |--Ref-->| value stack, argument stack         |
+------------------------------+        +-------------------------------------+

--Ref-->  a reference; the engine's collector must know of it
<--no.--  a number: a record's, or a handle of externTable
```

### A value's life

1. Code asks for 32 bytes. `cursor` moves up by 32; the object is *young*.
2. It is stored in an older object. The [write barrier](#the-write-barrier)
   puts the older one on a list, the *remembered set*.
3. After 4 MiB of allocation a *minor collection* starts at a safepoint. It
   marks from the [roots](#roots) and from the remembered objects, and stops
   at every old object. What it reaches becomes old, where it lies.
4. Lines with nothing marked in them are free for new objects.
5. When the bytes in use have doubled, a *major collection* marks everything
   from the roots, old objects too.

Nothing is ever moved.

### Goals

1. **Remove what Go's memory model costs.** No `mallocgc` on the hot paths of
   allocation; 8-byte values, which also allow int32 fields; an inline
   generational barrier in place of Go's. Once the new way is verified, the
   JIT drops its marking rule: `storeRef`'s calls of Go and the shading
   paths, the doubled code of `byMarking`, `genMakeMarking`,
   `TestJITSameWorkWhileMarking`, and the stores and reloads of `keep` cells
   on every path that has an exact map.
2. **Pure Go.** Memory comes from `mmap` on Unix and `VirtualAlloc` on
   Windows. `internal/heap` has memory files of its own for every target the
   project builds: windows and linux on amd64 and arm64, darwin on arm64,
   freebsd on amd64, linux on 386 and arm. Those of `internal/jit`
   ([memory_unix.go](../internal/jit/memory_unix.go),
   [memory_windows.go](../internal/jit/memory_windows.go)) show the calls,
   but are built only with the JIT's tag, on amd64 and arm64
   (`TestHeapBuildsEverywhere`).
3. **No scan of Go's stacks.** Go moves them and offers no scanner. A
   collection waits for Go code that has not been
   [audited](#go-code-and-the-collector).
4. **The program stops for a collection.** One goroutine runs the JavaScript
   of a `Runtime`, so a pause stops that goroutine alone and grows with one
   runtime's heap. Background compiles go on; they read no object.
5. **Nothing moves.** Moving objects out of sparse blocks waits until the
   collector has passed every check of correctness, retention and
   fragmentation ([Moving objects](#moving-objects)).
6. **Every address width.** amd64 with 48 and 57 bits, arm64 with 48 and 52
   and with tagged pointers, 386 and arm; clean under `-d=checkptr=2` and
   Go 1.27's `hoistcheck` ([AGENTS.md](../AGENTS.md)).
7. **A package of its own,** `internal/heap`. It owns the mapped memory,
   blocks, lines, large objects, marking, sweeping, remembered set and
   `externTable`. `internal/vm` imports it (in `aa_imports.go`, for the
   layout lock) and registers how each kind of object is traced; `wasm` does
   so later. `TestEnginesApart` holds.

### Glossary

| Word | Meaning |
|---|---|
| **cage** | The address range a runtime reserves for its heap. |
| **`Ref`** | A 32-bit reference: the offset from the cage's base, in units of 8 bytes. |
| **block, line** | 32 KB and 128 bytes. Memory is freed by the line. |
| **young, old** | Made since the last collection; survived one. |
| **bytes in use** | What the marked lines, the large objects and the external data take. |
| **live bytes** | The bytes of the objects that the last major collection marked. |
| **minor, major** | A collection that takes old objects for alive; one that marks everything. |
| **live color** | The mark that old objects carry now. It alternates at each major collection. |
| **logged** | Header bit: a write to this object need not be recorded (again). |
| **remembered set** | The old objects written since the last collection. |
| **card** | 64 slots of a large element store, with one bit that says "written". |
| **`ValueArray`** | The object that holds an array's elements. |
| **`PropStore`** | The object that holds properties which outgrew their object. |
| **payload** | Go data that belongs to an object, reached by a handle of `externTable`. |
| **record** | A Go structure the heap names by number: shape, template, realm, module, compiled code. |
| **template** | What the closures made from one function expression share: code, constants, inline caches. |
| **cell** | The home of a captured variable. |
| **safepoint** | A place where a collection may run. |
| **`noGC`** | A count; above zero no collection runs. |
| **value stack** | The registers of all running frames, in one array. |
| **high water** | The highest slot of the value stack used since it was last lowered. |
| **replay** | Running a recording of a program's allocations and stores against the collector alone. |
| **10A, 10B, 10C, D1** | The [spike](#the-spike-and-the-decision)'s milestones and its decision. |

---

## Values and references

### The 8-byte value

A `vm.Value` is a `uint64`. All bits zero are `+0.0`, which keeps Go's zero
`quickjs.Value` the number 0 ([value.go](../value.go)). A slot that must not
read as 0 is therefore written with `Undefined` or `Uninitialized`.

| Bits | Kind | Notes |
|---|---|---|
| `0x0000_0000_0000_0000 .. 0xFFF7_FFFF_FFFF_FFFF` | float64 | `v < 0xFFF8_0000_0000_0000`, one compare. The one NaN is `0x7FF8_0000_0000_0000`. |
| `0xFFF8_0000_0000_0000` | reserved | Never made; a debug build so catches an x86 NaN nobody canonicalized. |
| `0xFFF8_0001_0000_0000` | `Undefined` | |
| `0xFFF8_0002_0000_0000` | `Null` | |
| `0xFFF8_0003_0000_000{0,1}` | `Bool` | false, true |
| `0xFFF8_0004_0000_0000` | `Uninitialized` | a binding not yet initialized |
| `0xFFF8_0005_xxxx_xxxx` | `Int32` | signed, in bits 0..31 |
| `0xFFF8_0006_0000_0000` | `DeletedKey` | a deleted entry of a `Map` or `Set` ([builtins_map.go](../internal/vm/builtins_map.go)) |
| `0xFFF8_0007_xxxx_xxxx` | `RecordNumber` | internal: a [record](#records), such as the template a closure is made from. 3 bits name its table, 29 are its number. Not a heap reference: the collector marks the record. |
| `0xFFF8_0008_0000_0000` | `Hole` | a hole of a dense array ([elemHole](../internal/vm/vm_object.go#L2040)) |
| `0xFFF9_0100_xxxx_xxxx` | `Object` | Every heap reference has `v >> 48 == 0xFFF9`, one check. The low half is the `Ref`. |
| `0xFFF9_0200_xxxx_xxxx` | `String` | of any kind |
| `0xFFF9_0300_xxxx_xxxx` | `Symbol` | |
| `0xFFF9_0400_xxxx_xxxx` | `HeapBigInt` | a BigInt outside the short range |
| `0xFFF9_0500_xxxx_xxxx` | `Accessor` | internal: a getter and a setter |
| `0xFFF9_0600_xxxx_xxxx` | `Cell` | internal: a cell, in a capture slot |
| `0xFFF9_0700_xxxx_xxxx` | free | traps in debug builds |
| `0xFFF9_0800_xxxx_xxxx` | `ElemsRecordSlot` | internal: values under a few index keys, in a `RecordWord` object of an 8 B header, an 8 B bitmask and the values |
| `0xFFF9_0900_xxxx_xxxx` | `WasmRef` | D13: a WebAssembly struct or array |
| `0xFFFA_0000_xxxx_xxxx` | `VirtualWord` | internal: an object that native code left unmade, by its home and its number of fields. Only in the description of an [exit](#maps-of-native-frames) and in the words an exit is given; never in a slot a collection scans. Traps elsewhere in debug builds. Today's pattern, `0xFFF9_0000...` ([abi.go](../internal/jit/abi/abi.go#L105)), would read as a heap reference. |
| `0xFFFC_0000_0000_0000 .. 0xFFFF_FFFF_FFFF_FFFF` | `ShortBigInt` | 50 bits, signed: -2^49 to 2^49 - 1 |

Pointers cannot be kept in the 48 or so bits a NaN leaves: an address may
have 57. Hence offsets.

**Numbers have two forms.** JavaScript's "is a number" accepts a float and an
`Int32` (`v>>32 == 0xFFF8_0005`). `===`, `Object.is`, the hash of a `Map` or
`Set` key and the conversion to a property key treat equal numbers of both
forms alike. `-0` is always a float.

**NaN is made canonical where a float becomes a value:** reads of a
[DataView](../internal/vm/builtins_dataview.go) and a
[TypedArray](../internal/vm/builtins_typedarray.go), WebAssembly results,
values a host encodes, results of native code, and what a deoptimization
rebuilds. A copy from buffer to buffer keeps the bytes
(`TestHeapNaNBoxIngress`).

**A cost to measure.** Today's `Value` holds BigInts of 65 bits, and packs a
bitmask and a pointer for index keys. With 8 bytes, a BigInt outside 50 bits
and a `RecordWord` are allocations of 16 bytes and up.

### References

```go
const refShift = 3 * is64Bit // 3 on 64-bit: 2^32 * 8 B = 32 GiB; 0 on 32-bit
// addr = heapBase + (uint64(ref) << refShift)
```

`Ref(0)` is null. `heapBase` is a full `uintptr` and may lie anywhere; no
value holds upper address bits. Addresses of memory outside the cage, a
buffer's bytes or a host's string, are full `uintptr` fields of their objects
and never go into a value.

What it costs native code:

- **amd64:** base, index and displacement are one operand
  (`MOV rax, [rBase + rIdx*8 + fieldOff]`). The JIT has seven general
  registers to allocate ([amd64.go](../internal/jit/mir/amd64.go#L556)), and
  `heapBase` would take one for good. The spike measures that against loading
  it from `abi.Context` where registers are short.
- **arm64:** an `ADD` with a shift and a load, with the base in a register of
  its own.
- **The interpreter's handlers** keep the base in `R14`, and in `R15` on
  arm64, which no handler uses
  ([register-interpreter.md](register-interpreter.md#L805)).

### How Go code reaches the heap

Go code never turns a computed integer into an `unsafe.Pointer` (`go vet`'s
`unsafeptr`), and never does arithmetic on a `uintptr` into Go's heap.

- **64-bit:** by index into the cage's `[]byte`, made once from the mapping,
  or by `unsafe.Add(cageBase, off)`.
- **32-bit:** `heapBase` is 0, `refShift` is 0, and a `Ref` is the address.
  The heap is many chunks that do not adjoin. Go reaches each from the first:

  ```go
  unsafe.Add(firstChunk, int(int32(ref-firstChunkAddr)))
  ```

  `checkptr` accepts it: a result outside Go's heap, stacks and data has no
  Go object to stay within. It goes past the letter of the `unsafe` rules,
  which speak of one allocation, so the function says so in a comment and has
  a test (`TestHeap32BitSingleBase`). It costs one addition a field. A search
  in a table at each access would make the Go handler table, the only
  interpreter on 386 and arm, several times slower.
- **A Go payload's bytes** are read from `rt.externTable[handle]`, never from
  the address an object caches for native code.

---

## The cage

### Reserving and committing

Each runtime on a 64-bit system reserves one range of addresses, which costs
no memory until it is used. On 32-bit there is no reservation: chunks of 1 to
2 MB are mapped as they are needed, aligned so that their blocks of 32 KB
waste nothing.

| Runtime | Reserves |
|---|---|
| no limit | 32 GiB, all a `Ref` can reach. A smaller cage would be a limit nobody asked for. |
| made while more than 512 are alive | 16 TiB divided by their number, so that thousands fit 47 bits |
| `WithMemoryLimit(L)` | `min(32 GiB, max(256 MiB, 2*L))` |

32 GiB are the most one runtime's engine heap can have, and the documentation
says so; external buffers lie outside. A wider `Ref` would not fit the 4-byte
fields of the [layouts](#layouts).

- `heapBase` is aligned to 32 KB (64 KB on Windows), so `addr &^ 0x7FFF` is
  the block's header.
- Memory is committed and given back in chunks of 1 to 2 MB, never by the
  block: on Linux that would use up `vm.max_map_count` at about 1 GiB, and
  Windows reserves by 64 KB. An idle chunk is given back with `MADV_DONTNEED`
  on Linux, `MADV_FREE_REUSABLE` and `MADV_FREE_REUSE` on macOS, where
  `MADV_DONTNEED` frees nothing at once, and `MEM_DECOMMIT` on Windows, where
  `MEM_RESET` keeps the commit charge.

### When memory runs out

- **The reservation fails** (a tight `RLIMIT_AS`, strict overcommit): ask for
  half, down to 64 MiB. A cage smaller than asked for is a limit of that
  runtime, and `rt.MemoryStats().ReservedAddressBytes` shows it.
- **Every try fails,** or the runtime's setup fails after it: release all that
  was mapped. [`quickjs.New`](../quickjs.go) and
  [`vm.New`](../internal/vm/init.go) return no error, so they return a
  runtime that holds `initErr`, which wraps `ErrMemoryLimit` or the system's
  error. Each of its methods that returns an error returns that one;
  constructors of values return the zero `Value`, as those of a closed
  runtime do; `Close` does nothing and returns nil. A `TryNew` that returns
  the error may be added (`TestHeapInitReservationFailure`).
- **A running cage is full,** or too broken up for a request, or a 32-bit
  chunk cannot be had: run a major collection and give back empty chunks. If
  that is not enough, look for [values the host has
  dropped](#values-a-host-has-dropped). If that is not enough either, or if
  `noGC` is above 0 and nothing can be collected, return `ErrMemoryLimit`;
  existing objects are unharmed (`TestHeapCageExhaustion`).

### Runtimes stay apart

A `Ref` says nothing about its runtime, and the system may give an unmapped
address to another. So every value from outside is checked for its runtime
(`v.foreign(rt)`, by `runtimeID`) and for that runtime being open
(`v.closed()`), as now. That would hold for a cage shared by runtimes too.

### Immortal pages

`""`, the 256 single-character strings, the strings `typeof` answers, the
names of static atoms, the engine's two process-wide symbols and the empty
object that caches use for "absent" never die. They have their hash filled in,
and their UTF-16 units where they are not ASCII, the color *immortal*,
`logged = 1`, `building = 0`, and lie on read-only pages.

**Every 64-bit cage has its own copy, at the same fixed offset.** A `Ref`
counts from its own cage's base, so one copy for the process could not be
named from two cages. With a copy in each, an immortal's `Ref` is the same
constant everywhere, and comparisons, native code and the generated handlers
need no special case. The process builds the image once. It holds only
offsets, so a new runtime copies it, less than 16 KB, and protects the pages;
nobody writes to them again. D1's footprint of 100 runtimes includes them.
One memory object mapped into every cage would save them and need different
code on three systems, so it is left out.

**On 32-bit one copy serves the process,** since a `Ref` is an address there.
Its `Ref`s are package variables set once at start: a fixed low address
cannot be relied on (`TestHeapImmortalAcrossRuntimes`).

### Who keeps the mapping

An address into the cage does not keep the `*Runtime` alive for Go. If a host
drops its runtime during the last native call or borrowed read, Go could run
the cleanup that unmaps the cage under it; `noGC` does not hold Go's
collector. So:

1. A runtime owns a `*mappingOwner` in Go's heap, with a `mappingSet` that
   lists every mapping of the runtime: the cage, large objects, 32-bit
   chunks. The set does not refer to the runtime.
2. `runtime.AddCleanup` on the owner releases the set. So does closing. Both
   call `mappingSet.releaseAll()`, which takes a mutex and does its work once.
   Closing keeps the owner alive until it has stopped the cleanup.
3. Whatever touches mapped memory, entries to the VM and native code, borrowed
   strings, helpers of the heap, reads of a `RootCell` before unmapping, holds
   the owner and calls `runtime.KeepAlive(owner)` after the last access or the
   native return (`TestHeapMappingOwnerLiveness`).

---

## Layouts

### Blocks, lines and large objects

- **Blocks** are 32 KB, aligned to 32 KB. After the header with its line map
  at most 32,512 bytes are left for objects, 32,256 with a header of 512
  bytes: `maxBlockPayload`. A block is free, recyclable (it has holes), full
  or pinned.
- **Lines** are 128 bytes, 256 in a block. The block's header has one byte for
  each, so that marking is a plain store. An object marks every line that its
  allocated size touches, first to last. The Immix paper marks only the first
  line of a small object, skips one line at each hole, and marks lines when it
  scans an object rather than when it marks it, which is cheaper and wastes
  lines. The retention gate asks for no waste, so exact marking it is; 10A
  measures it against the paper's way, and 128 bytes against 256.
- **An overflow block** takes objects of 256 bytes to 8 KB that do not fit the
  present hole, so that they do not use up small holes.
- **Large objects,** more than `maxImmixObjSize` = 8,192 bytes, have pages of
  their own and are listed in `youngLOS` or `oldLOS`, so that one which dies
  young goes at a minor collection. On 64-bit they lie in the cage and have
  ordinary `Ref`s; on 32-bit each is a mapping. They have the header bit
  `largeObj`, by which allocation, marking and accounting know them, and no
  line map. Their bytes count as `LargeObjectBytes`, never as lines.

### The object header

The first word of every object:

```
bits  0..7   kind      0..63: an object, and its class (object, array, function, Map, ...)
                       64 on: ValueArray, PropStore, EphemeronTable, RawArray, Cell,
                       FuncExtra, RecordWord, HeapBigInt, Accessor, Symbol,
                       FlatASCIIString, FlatUTF8String, ConsString, ThinString,
                       ExternString, SliceString, BuilderString, PrefixString,
                       WasmStruct, WasmArray, ...
bits  8..15  gcFlags   bits 0..1  markColor: 00 young, 01 oldA, 10 oldB, 11 immortal
                       bit 2      logged
                       bit 3      pinned
                       bit 4      hasExtern: it owns a handle of externTable
                       bit 5      largeObj
                       bit 6      carded: a card table follows the slots; fixed when made
                       bit 7      shared: a copy-on-write ValueArray
bits 16..31  by kind: object flags, a cell's state, string flags and rope count
bits 32..63  by kind: shape number, a cell's slot, a string's hash, a Wasm type,
             the literal site of a shared ValueArray
```

No object holds a Go pointer, and each Go type laid over one has a
`_ [0]func()` field where it is needed to keep the compiler from making an
equality function (`internal/vm/layouteq.txt`).

### Element stores

A `ValueArray` holds an array's elements:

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

This is the only computation of the size. Allocation, the choice of space,
line marking and accounting use it. It is done in 64 bits and checked against
`maxValueArrayCap` and the address width before it is narrowed. 1,021 slots
take 8,192 bytes and lie in a block; 1,022 take 8,200 and are a large object
(`TestHeapValueArrayBoundsAndCards`).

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
([reg_sharedlit.go](../internal/vm/reg_sharedlit.go#L80-L123),
[vm_object.go](../internal/vm/vm_object.go#L2185-L2199)). It has `shared`
set, and each array that uses it has the flag `objSharedElems`.

1. Its slots and its `initLen` never change.
2. Any write, push, pop, splice or truncation, in Go or native code, first
   gives the array a store of its own (`ownElems`), a shorter one for a
   truncation.
3. While that is allocated, the array and the shared store are rooted. The new
   store is filled, then published through the barrier, then the flag is
   cleared. If the allocation fails, the array keeps the shared store as it
   was.
4. The count of copies, which the sharing policy reads, lives in Go, in the
   literal site whose number the store's header has. A store can outlive its
   site, so a site's number is never given again. No Go pointer lies before
   the slots, as one does today (`TestHeapSharedStoreDetachOnTruncate`).

### Objects, arrays, functions and cells

Offsets are in bytes. The class is the `kind` byte, so a class test compares
one byte, as now. Object flags are today's
[`objFlags`](../internal/vm/vm_object.go#L146), without those that describe
the room of a Go allocation, but `objHasExt` stays. Every class but the
ordinary object's has one of the longer headers. An ordinary object has one
when it is made for internal slots, as `Intl`'s formatters and a host's
objects are, and then it has the flag `objHasExt`, which never changes. So the
class and that flag give the length of the header, to the collector and to
everyone else (`TestHeapOrdinaryWithPayload`).

```
Object (16 B header)
  +0   kind      u8    the class, 0..63
  +1   gcFlags   u8
  +2   objFlags  u16
  +4   shapeID   u32   0: none yet
  +8   vals      u32   Ref of the first property slot, inline or in a PropStore
  +12  inlineCap u8    property slots in this allocation
  +13  valn      u8    slots in use, while they are inline; 255: see the PropStore
  +14            u16   zero
  +16  slots     [inlineCap]Value

Array (32 B header)
  +0..15               as above
  +16  elems     u32   Ref of element 0, in a ValueArray; 0: none
  +20  length    u32   dense elements; the store's initLen, repeated here
  +24  arrayLen  u32   the length property, once the array is sparse
  +28  densifyAt u32
  +32  slots     [inlineCap]Value

Exotic object: Map, Date, RegExp, Promise, generator, arguments, ...; also an
ordinary object with internal slots, marked objHasExt (32 B header)
  +0..23               as an array's
  +24  extern    u32   externTable handle of its payload; 0: none
  +28            u32   zero
  +32  slots     [inlineCap]Value

Function (48 B header)
  +0..23               as an array's; elems is 0
  +24  template  u32   template number; 0 for a built-in
  +28  extern    u32   externTable handle of a built-in's Go side; 0 for others
  +32  ctorRoot  u32   shape number objects it constructs start from; 0: none yet
  +36  funcFlags u32   constructor kind, arrow, bound, pending prototype,
                       made properties, iterNext, elemOp, mathOp, callOp
  +40  extra     u32   Ref of a FuncExtra; 0: none
  +44  realm     u32   realm number
  +48  captures        see below, padded to 8
  ...  slots     [inlineCap]Value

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
without a search: `vals` that equals the object's own first slot (behind the
captures, in a function) is inline, any other is a store that starts 16 bytes
before it. `elems` works the same way and is always in a `ValueArray`. These
two fields and a cell's `slot` are the only references in the heap that do
not name the start of an object.

**A `PropStore` belongs to one object.** It is marked, but only its owner's
scan reads it, its first `initLen` slots. So a write to a named property logs
the object, whose header the code has at hand, wherever the slot lies. An
object with more than 512 outgrown properties keeps them in a carded
`ValueArray` instead. Its writes go through the slow path, those of the global
object through operations of their own, and both use the
[element barrier](#the-write-barrier).

**Functions.** A script function's captures are the `Ref`s of cells, 4 bytes
each. The `this` of a derived constructor is a cell that holds `Uninitialized`
until `super()` returns. An arrow has one word before its captures: the `this`
it captured, or, tagged `Cell`, the cell of a derived constructor's, which its
code reads through and checks. A built-in's captures are tagged words too, a
`Value` or a `Cell`, as many as its Go side says (`TestHeapCaptureWords`).
Captures never change once the function is published. A variable captured by
value has a closed cell of its own, folded into the function's allocation.
`FuncExtra` has what few functions need: home object, parent class, field
initializer, captured `new.target`, `with` and `eval` scopes, and a bound
function's target, `this` and arguments. Name and length come from the
template or the Go side until they become properties.

**Cells.**

- An open cell names a slot of the [value stack](#the-value-stack), which lies
  in the cage. The collector does not follow an open cell to its variable: the
  slot is a root by itself, in every kind of [frame](#the-value-stack). The
  frame's list of its open cells is strong.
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

**Sizes.** `{x, y}` takes 32 bytes; today it is 64. An empty array takes 32,
its elements 16 and 8 each; a function without captures 48; one captured
variable 4 in the function and 16 for its cell.

What handlers and native code read, and where it will be:

| Today | Then |
|---|---|
| `Object.class`, `flags` | `kind` at +0, `objFlags` at +2 |
| `Object.shape`, a pointer compared with a cache's | `shapeID` at +4, compared as 4 bytes |
| `shape.proto`, `keys`, `index`, `n`, `unique`, `loose` | the same fields of the Go structure, through `shapeTable[shapeID]` |
| `Object.valp`, `valn`, `valc` | `vals` at +8, `valn` at +13, `inlineCap` at +12 |
| `arrayExt.elems`, `arrayLen` | `elems` at +16, `length` at +20, `arrayLen` at +24 |
| `objectExt.data` of a typed array, `Map`, generator | `extern` at +24, then the payload's Go structure |
| `funcData.closure`, `closure.fn`, `closureCode` | `template` at +24, then `templateTable` |
| `closure.upvalues[i]`, `upvalue.slot` | the capture's `Ref` at +48+4*i, in an arrow at +56+4*i, then the cell's `slot` at +4. The compiler knows which it compiles and adds 2 to an arrow's index, so handlers and native code have one form. |
| `closure.realm`, `funcData.realm` | `realm` at +44, compared with the running realm's number |
| `funcData.arrow`, `bound`, `elemOp`, `callOp`, `iterNext` | bits of `funcFlags` at +36 |
| `funcExtra.lexThis`, `lexThisRef` | the word before an arrow's captures |
| `thisBinding.value`, `init` | a cell; `Uninitialized` means not bound |

`shapeTable` and `templateTable` are Go slices of pointers. Their addresses
are in the native context, which is updated when one grows. A hot path that
has compared a shape number needs neither. `TestHeapLayoutOffsets` holds every
offset to the constants the emitters use.

### Strings

A string keeps the encoding it has: ASCII, or canonical WTF-8 with UTF-16
units made when they are asked for. Most strings of the benchmark suites are
ASCII (the recorder counts them), which is the same bytes in every encoding;
Go and go-intl take UTF-8, so nothing is converted at their border and a large
Go string can be used as it is; and the regexp matchers and
`string_units.go` work on these forms already.

All kinds share 16 bytes:

```
+0   kind      u8
+1   gcFlags   u8
+2   strFlags  u8    ascii, endsHigh, startsLow, building, isAtom, tailed, prefix
+3   ropes     u8    how many ropes in a row; nearPoint, keptCut
+4   hash      u32   0: not computed
+8   length    u32   UTF-16 units, at most 2^29 - 24
+12  byteLen   u32   bytes of WTF-8; right for ropes too
```

| Kind | After the 16 bytes | Total |
|---|---|---|
| `FlatASCIIString` | the bytes | 24 up to 8 bytes, 32 up to 16; today 64 |
| `FlatUTF8String` | +16 `units16` `Ref`, 0 until built; +24 the bytes, on 8 for the word scanner | 24 and the bytes |
| `ConsString`, a rope | +16 `left`, +20 `right` `Ref` | 24 |
| `ThinString`, a rope made flat | +16 `Ref` of the flat string; `right` is 0 | 24 |
| `ExternString`, bytes in Go's heap | +16 `dataPtr`, for native code; +24 `externTable` handle, 0 for a static string; +28 `units16` | 32 |

- The units are a `RawArray` of `uint16` in the heap, which the collector marks
  and does not scan. The string that names it is scanned. Storing `units16`
  runs the object barrier, since an old string gets young units
  (`TestHeapUnitsKept`).
- Flattening a rope turns it in place into a `ThinString`, through the
  barrier.
- **Half pairs join.** When the left part ends with a high surrogate and the
  right one starts with a low one, the two of 3 bytes become one code point of
  4: `byteLen = left + right - 2`, while `length` is the plain sum. The
  concatenation joins them, as [string.go](../internal/vm/string.go#L257-L265)
  does, so every leaf stays canonical (`TestHeapRopeSurrogateBoundary`).

These are the spike's kinds. Every other string stays a Go string behind an
`ExternString` until [after the decision](#the-other-strings).

---

## Allocation

`cursor` and `limit` are in `abi.Context`, with `cursor <= limit` always.
Sizes are rounded up to 8 before.

```go
func allocDynamic(size uintptr) uintptr {
    if size > maxImmixObjSize { // 8,192
        return allocLOS(size) // sets largeObj; never uses a hole
    }
    return allocImmix(size)
}

func allocImmix(size uintptr) uintptr {
    if size > limit-cursor { // cannot overflow, as an addition could
        return slowAlloc(size)
    }
    ptr := cursor
    cursor += size
    return ptr
}
```

- The size decides the space before anything asks whether it fits: 12 KB never
  go into a hole of 20 (`TestHeapLOSRoutingAndMarking`).
- `slowAlloc` owns `cursor` and `limit` whenever it runs; the fast path does
  not write them after it. It finds the next hole, which need not adjoin,
  takes an exact fit, a free block or the overflow block, and honors a `limit`
  lowered for a memory limit or for sampling.
- A due collection runs in `slowAlloc` if `noGC` is 0, else at the first
  safepoint where it is.

**Folding.** The JIT may make several objects in one bump. Each must be at
most `maxImmixObjSize` and their sum, computed with a check, at most
`maxBlockPayload`; else the group is split. All are ordinary objects in lines,
also when their sum is above 8 KB. Where no hole is long enough, the code
makes smaller groups or single objects, and roots those it has initialized
before anything that may collect. Each object is charged by itself. No
safepoint lies between the bump and the last initialization. Folding is off
while allocations are sampled (`TestHeapFoldedBlockBound`).

**Memory is not clean.** A hole holds what its last owners left.

1. Bytes a script or a host can see, as an inline buffer's, are zeroed before
   the object is published.
2. Every field the collector reads is set to a valid `Value` or `Ref` before
   the object is published or a safepoint is reached. All-zero bits are the
   number 0, so a slot gets `Undefined`, `Uninitialized` or `Hole`, or lies
   past the count of slots in use (`valn`, `initLen`), which the collector
   does not pass. A card table starts at zero.
3. This holds for a plain bump, a folded group, the overflow block, the
   handlers and native code alike (`TestHeapRecycledInit`).

---

## References outside the heap

Shapes, closure templates and their caches, realms, compiled code, the job
queue and much of the state of exotic objects stay in Go. This section says
how the collector finds the references in them. Each Go structure has exactly
one of nine rules, and the
[inventory](#appendix-inventory-of-references-outside-the-heap) says which.

| Rule | Meaning |
|---|---|
| **heap** | It becomes an object of the heap, with the barrier of its kind. |
| **payload** | Go data behind an object's `externTable` handle ([below](#payloads)). |
| **record** | A Go structure the heap names by number ([below](#records)). |
| **root** | Scanned at every collection. Of a list that only grows between two collections, a minor one scans the part added since the last (*new part*). |
| **swept** | Weak. After marking, an entry that names a dead object, shape or record is removed. |
| **cleared** | Emptied at every collection, minor ones included. |
| **job** | The references of a [background compile](#background-compiles), listed when it is handed over. |
| **scoped** | Lives within one Go call: in a `HandleScope`, or in a [critical section](#go-code-and-the-collector). |
| **handle** | A [public value](#public-values) or `vm.Root`: a slot of `rt.hostRoots`. |

**What a minor collection may skip.** A collection makes every survivor old.
So whatever it scanned holds only old references when it ends, until somebody
writes there. A minor collection therefore skips every holder that was not
written since the last collection. The remembered set rests on this fact, and
so do the *touched* records and the *new parts* here.

### Payloads

Each runtime has a Go slice `externTable []any` with a free list. An entry
keeps its Go data alive, but Go cannot read a `Ref` in it, such as the
callbacks a pending promise holds in
[`promiseData.reactions`](../internal/vm/promise.go). The engine's collector
must. There are five kinds:

| Kind of payload | Rule |
|---|---|
| Go data without references: a buffer's bytes, a Go string, a compiled RegExp, a formatter, a func value that captured none | Kept while its object lives. |
| Go data with references or atoms: reactions, a suspended generator, an iterator's state, a list of keys | Has `TracePayload(v Visitor)`, which calls `VisitValue`, `VisitRef`, `VisitAtom` and `VisitRecord`. It runs when its object is scanned. **Whoever writes a reference into it, also by appending to a slice, logs the object: `rt.rememberOwner(owner)`.** |
| Weak or mixed: `WeakRef`, `WeakSet`, `WeakMap`, `FinalizationRegistry` | The strong fields are traced and logged as above: a registry's callback, async context, and every registration's held value. The weak ones wait for [weak processing](#weak-references): targets, tokens, keys. |
| Values a host holds by itself: public values, `HostPromise` | Slots of `rt.hostRoots`, not payloads of an object. |
| Values that WebAssembly holds | Slots of `rt.tracedRefs`, which are visited only through the [objects and calls](#webassembly-before-d13) that lead to them. |

[memory.go's walk](../internal/vm/memory.go#L394) over a runtime cannot serve
as the tracer: it does not visit func values, inline caches or compiled code.

### Records

A record has a number, an entry in a table of the runtime (`shapeTable`,
`templateTable`, `realmTable`, `moduleTable`, `codeTable`), a `touched` flag
and a mark for the major collection.

1. Go code that writes a reference into a record, strong or weak, calls
   `touch(record)`. That puts it on the runtime's list of touched records,
   once. A new record starts on the list. **No safepoint lies between the touch
   and the write,** as with a barrier. A record that is filled in several steps
   is touched at each (`TestHeapTouchAndWrite`).
2. A minor collection visits the strong references of the touched records as
   roots, sweeps their weak entries after marking, and empties the list. It
   looks at no other record.
3. A major collection visits a record when something reaches its number: an
   object its shape; a function its template, its realm and the shape its
   `ctorRoot` names; a record the records it names, as a shape its parent and
   a template its compiled code and the templates among its constants; and the
   roots listed below. After marking it sweeps the weak entries of the records
   it reached. One it did not reach leaves its table: its references are
   zeroed, `dead` is set, and only then may its number be given again. The Go
   structure may live on for a while, since a Go pointer or weak pointer can
   still name it; such code tests `dead`.
4. Storing a record's number in an object needs no barrier: only a major
   collection drops records, and it visits every live object.
5. The running realm is visited at every collection, minor ones too, and
   needs no `touch`: native code writes its fields. One function changes
   `rt.Realm`, for a call, a return, an exception and a host's entry alike. It
   touches the realm it leaves, so what native code wrote there is seen after
   (`TestHeapRealmSwitch`). Native code never changes the realm.
6. **A number held over a safepoint is a root.** A cache that names a shape does
   not keep it, so code that takes a number from one and then allocates could
   store the number of another shape. Go code pins it: `HandleScope.PinRecord`
   pushes it as a `RecordNumber` value. The allocation functions pin the shape
   they are given, also when a handler calls the slow path. A
   [map](#maps-of-native-frames) names the registers and slots of native code
   that hold one, and the list of a [compile job](#background-compiles) has
   them. Go code that holds a pointer to a record's structure pins it too, or
   tests `dead` (`TestHeapNumberOverAllocation`).

**The records that are roots:**

- the runtime's own realm, the running one, and those a call of Go will return
  to. A Go function that changes the realm puts the one before on the stack
  `rt.realms`, not in a local;
- the realms, templates and code of running frames and native levels. The code
  of a level is found from where the level goes on, which is the continuation
  in its frame record or its context, and never through the template: that may
  have newer code by now, or none. A level counts until its exit has been
  [applied](#maps-of-native-frames);
- the realms of queued jobs;
- a record that something outside package vm holds, as a public
  `quickjs.Realm` does: it has a slot of `rt.hostRoots` with the
  `RecordNumber`, released like a [public value's](#public-values).

Any other realm lives only while something reaches a function of it, or a
payload that names it. So a
dropped ShadowRealm goes, and so does compiled code that names its own caller
(`TestHeapHeldRealm`, `TestHeapConstructorRoot`, `TestHeapDroppedRealm`,
`TestHeapCodeCycleDropped`, `TestHeapRecordReuse`).

**Other numbers.** An atom held over a safepoint is [pinned](#shapes-and-atoms).
A handle of `externTable` is not: whoever uses one holds its object. Until an
object has the handle, the code that made the handle frees it if it fails.

### Caches

**Inline caches are swept, not emptied.** An entry is weak in all it names:
shapes, holders, a callee, a `this`. A collection comes every few MiB of
allocation, and emptying would send every site through its slow path many
times a second. Sweeping costs a minor collection only the templates whose
caches were filled since the last one. A table of more than 64 entries keeps a
bitmap of those written, and a minor collection sweeps them alone.

Without the sweep a site would compare a dead callee's `Ref` with that of a
new function in the same hole, and run the wrong code
(`TestHeapCallCacheReuse`).

**A memo that compares raw addresses is cleared:** `joinRecent` and
`pairRecent` ([concatmemo.go](../internal/vm/concatmemo.go#L50)) remember
strings nobody roots, and a new string in an old one's place would match.

### Func values

The collector cannot see what a func value captured. So **no func value that
lives on after the call that made it may capture a `Value`, a `Ref`, or a Go
structure whose rule is *heap*, *payload* or *swept*.** What it needs is kept
where the collector looks:

- **A built-in's function object holds its captured values** in
  [capture slots](#objects-arrays-functions-and-cells).
  `newNativeFuncWith(name, length, fn, captures...)` makes one. `fn` has the
  signature `func(rt *Runtime, self vm.Handle, this Value, args []Value)` and
  reads a capture with `self.Capture(i)`. State that two functions share, as a
  promise's resolving functions do, is one heap object both capture
  (`TestHeapResolverKeepsPromise`).
- **A job is a struct** with a kind, a realm, an async context and up to four
  values. [`job`](../internal/vm/promise.go#L435) has this form for awaits
  today; its field `run func()` goes (`TestHeapThenableJob`).
- **An await inside a built-in** takes a state object with two methods, not two
  funcs. The state is the payload of the two functions the await makes.
- **What belongs to the realm is read from the realm** the function runs in:
  prototypes and constructors above all.
- **A function given to another goroutine** captures a number. For
  `Atomics.waitAsync` it is a slot of a table in the runtime, which holds the
  promise and is a root (`TestHeapWaitAsync`).
- **Host code** and the inspector capture `quickjs.Value`s or `vm.Root`s.
- **The WebAssembly bridge** keeps its values where the [walk over
  WebAssembly's objects](#webassembly-before-d13) finds them.
- **Go code that can outlive an object captures no payload of it** whose
  references are traced: they are freed with the object, and the code would
  read a dead `Ref`.

`TestNoReferenceInFuncValues` holds this. It type-checks all packages and fails
for a func literal or method value that escapes and captures a type that can
hold a reference. The compiler says which escape. It is asked with inlining off
(`-gcflags='-m -l'`), and then says it of each literal at the literal's own
place. With inlining on, a literal made by a function that is inlined is
reported where that function is called, or not at all; the one in
`Promise.prototype.finally` is such a case. A literal the compiler says nothing
about fails the test. A captured func value needs no rule of its own: it escapes
with what captures it, and is examined itself.

---

## Roots

The roots are:

- the [value stack](#the-value-stack) and the records of running frames;
- the stack of `HandleScope`s and `rt.hostRoots`;
- the runtime's fields whose rule is *root*, the job queue among them;
- the [records that are roots](#records);
- the save slots of a RegExp or string routine that is running;
- the references of [compile jobs](#background-compiles) under way;
- the targets of `WeakRef`s kept alive for this turn (`keptAlive`,
  [weak.go](../internal/vm/weak.go));
- for a minor collection, the strong references of
  [touched records](#records), the running realm, and the remembered set.

No other realm, template or compiled code is a root. WebAssembly's calls that
are running or suspended are roots as well; its tables, globals and instances
are [traced](#webassembly-before-d13).

### The value stack

The value stack, and `argStack` for arguments kept apart, are regions of the
cage. They are reserved at their largest size when the runtime is made, and
never swept, so an open cell can name a slot by `Ref`. On 32-bit they are
mappings of their own.

A call that returns clears nothing ([calls.md](calls.md#L207)), a frame finds
its temporaries as the last user left them, and the interpreter does not clear
bindings that are written before they are read
([register-interpreter.md](register-interpreter.md#L444)). So a frame's window
can show references of a frame that is gone. Go tolerates that, since a stale
slot keeps its object. A collector that frees the object and meets the slot
again later would mark whatever lies there now. Two invariants exclude it:

> **S1.** When a collection ends, no slot below the high water, no frame
> record and no native context holds a reference or a record number that was not
> a root of that collection.
>
> **S2.** No raw word that decodes as a heap reference or a record number is ever
> written to the value stack.

By S1, a stale slot was written after the last collection or named a root of
it; either way its object has not been freed. By S2, a number that native code
spilled cannot pass for a reference in the frame that gets its slot next.

**S1: what a collection does, minor or major, before it marks:**

| Place | What happens |
|---|---|
| From the stack's top to the high water | Cleared, first of all. The top is past all that is in use: the running frame, and what native code has put behind it for a call of Go. A caller's registers above the top are dead: it writes them again before it reads them. |
| Window of an interpreter or baseline frame | Every slot is a root, unwritten ones too. A stale one keeps its object a while longer, as today. |
| Frame of an optimized level | By its [map](#maps-of-native-frames): references are visited, live scalars left, dead slots cleared. A slot that an open cell of the frame may name is a reference in every map. |
| Registers saved behind an optimized frame, for a call of Go | By the map of that call: references are visited, the rest left. |
| Operands written behind them, for Go or a callee | Every slot up to the top is a root; they are `Value`s. |
| Header words and keep cells of an optimized frame | By the map as well. |
| Native contexts | By a table that gives each field a kind ([below](#maps-of-native-frames)); fields not in use are cleared. |
| Frame records | The closure is visited; the other words are addresses. |
| `Runtime.frames`, native states and contexts of levels that ended | Cleared past the depth in use. |
| `argStack` | Visited up to its top, cleared from there to the highest it has reached. |

Then the high water is set to the stack's top or to the highest end of any
running frame's window, **whichever is higher**. Neither alone is enough:

- *The top,* because what an optimized frame has put behind itself for a call
  lies past the end of its window. Those slots were roots of this collection and
  are cleared by none, so they must stay below the mark.
- *The windows,* because a caller's registers can reach past its callee's
  frame, and the caller writes them again without raising the mark
  ([calls.md](calls.md#L73)).

Code that writes a tagged word at or past the mark raises it first: the entry of
a frame past the frame, a call past the operands it writes behind its own
frame. Native code keeps a copy of the mark in its context (`HighSeen`,
[abi.go](../internal/jit/abi/abi.go#L890-L895)) so as not to ask each time. The
copy may be too low but never too high, so a collection that sets the mark
also sets every context's copy to 0
(`TestHeapStackHighWater`, `TestHeapStaleStackSlot`,
`TestHeapOpenCellInNativeFrame`).

**The other marks follow one rule:** what lies between the depth in use and the
mark is cleared, and only then does the mark come down, to the depth in use and
no lower. They are the highest depth reached of `argStack`, of `Runtime.frames`,
of each native context's states, of the two stacks of `HandleScope`s and of
`rt.realms`, and the room past the length of each running frame's list of open
cells.

**S2: how raw words are stored** in a spill slot, a register's home or a raw
register of typed code:

| Word | Stored as |
|---|---|
| float64 | with NaN canonical. Only a load from a `Float64Array`, a `DataView` or WebAssembly memory can give another NaN; if the value may be spilled, code canonicalizes there, once. |
| int32, bool | zero-extended |
| int64, uint64, of a BigInt out of its box | two slots, half each, zero-extended |
| `Ref`, record number | zero-extended |
| address | as it is: below 2^57 it reads as a float |
| a register saved for a call of Go | two slots, half each, zero-extended, whatever it holds |

The last row is for the routine that all of a compile's slow paths share. It
saves the registers the code uses [behind the
frame](../internal/jit/README.md#L4698-L4714) and does not know what they hold;
the map of the call does. Today it takes one slot a register. Halves cost it one
more store each, on slow paths alone, and leave nothing behind that a later
frame could take for a reference (`TestHeapSavedRegisters`).

(`TestHeapRawWordsNeverDecode`)

**What it costs a program that calls much.** A collection clears the slots
reached since the last one: a hundred frames of twenty slots are 16 KB, less
than a microsecond; 1 MB takes some 30 (*estimates*). A deep recursion that
allocates pays more, since each collection scans the whole live stack, though
the lower frames have not run: 8 MB each time at 50,000 frames of twenty
slots. The spike accepts and measures that (`deep_alloc`, a micro-benchmark).
The remedy, if one is needed, is a mark in the frame record that tells which
frames ran since the last collection; it waits until after D1.

**The frame record** stays 32 bytes, so with 8-byte values it takes four
registers instead of two
([`RFrameRecRegs`](../internal/bytecode/reg.go#L988),
[calls.md](calls.md#L35)). Register code reserves four below every call
window, so window numbers move, and all generated handlers with them.

| Register | Word | For the collector |
|---|---|---|
| 0 | continuation, a code address | reads as a float |
| 1 | the caller's function, a tagged `Value` | reference |
| 2 | address of the caller's call instruction | reads as a float |
| 3 | address of the caller's window | reads as a float |

### Maps of native frames

Optimized code describes its frame at each safepoint: a compact bitmap, made
by the liveness pass `ssa` has, says of each register and each spill slot
(`abi.ExitFrame.SpillBase`) that it holds a **reference** (a tagged `Value`, a
raw `Ref` or a [record number](#records)), a **live scalar**, or is **dead**.
For a call of Go it describes the saved registers as well, since a reference may
then be in a register alone.

- **Interior addresses.** Code that computes `base = elements(arr);
  p = base + i*8` and uses `p` after a call may have dropped the last use of
  the store before it. The rule is: the store's `Ref` is in the map across the
  safepoint, or the address is computed again after it from a rooted owner
  (`TestHeapDerivedPointerSafepoint`).
- **Every frame is seen:** suspended native callers, baseline and interpreter
  frames, the state of inlined functions that a deoptimization would rebuild,
  and folded groups, which no safepoint may split.
- **Constants are in no map.** A state that an exit rebuilds also names
  references the code has as constants, such as the closure of an inlined
  function. The [code's record](#compiled-code) keeps them.
- **After script has run,** whether or not a collection did, code loads
  backing addresses again (`elems`, and a buffer's `data` by `typedEpoch`),
  since script may have grown, detached or moved the store.
- **Open cells.** The state for a deoptimization leaves out a register that a
  closure captured, since its cell has the value. On the run's own frame that
  cell is open on the [frame's slot](../internal/jit/README.md#L3911-L3920).
  So a slot that a cell may be open on is a reference in every map of the
  frame.
- **The native context** also carries values between native code and Go. It is
  two structures: `abi.Context`, with operands (`GoArgs`, `Args`) and an exit's
  registers and records, and [`abi.InWords`](../internal/jit/abi/abi.go#L1048),
  which the context reaches through `In`, with header words kept apart (`Kept`),
  the arguments of the root level (`RootArgs`) and the registers that a few
  routines save (`InSave`, `InSaveF`). A table beside each declaration gives
  every field a kind: a `Value`, a word some map describes, an address or a
  scalar. A field without a kind fails a test (`TestHeapContextFields`).
- **Applying an exit** is a [critical section](#go-code-and-the-collector).
  The frames are half written, and objects that escape analysis left unmade
  are now made; the room for them is reserved first. A description says of
  each word whether it is a slot's number, an address, a constant or an unmade
  object. Today a small number is a slot and any other an address
  ([abi.go](../internal/jit/abi/abi.go#L83-L89)), which a `Ref` breaks: it may
  be as small as a slot's number. The test is also in native code, which asks
  it of the words of a `Record` as it runs, with the end of the code's slots
  as the bound ([core.go](../internal/jit/mir/core.go#L7888), `sourceAddr` for
  [amd64](../internal/jit/mir/amd64.go#L13704) and
  [arm64](../internal/jit/mir/arm64.go#L4291)). There a `Record` says it in
  its flags, as `RecordVirtual` does today
  ([abi.go](../internal/jit/abi/abi.go#L161-L169)), and the test goes
  (`TestHeapExitMakesObjects`).
- **Step by step.** A path without a verified map keeps its `keep` cells.

### Go code and the collector

A Go function that has a `Value` in a local variable is safe only while no
collection runs, or if the value is rooted. Three Go types keep the cases
apart at compile time:

| Type | Where | Kept alive by |
|---|---|---|
| `vm.Value` | frames, heap fields, critical sections | tracing, or `noGC > 0` |
| `vm.Handle`, `vm.AtomHandle` | rooted Go code | a `HandleScope`: a stack of values and one of atoms, both restored to their marks at its end |
| `quickjs.Value`, `vm.Root` | hosts, `*vm.Thrown`, `*vm.HostPromise`, the inspector's object table | a slot of `rt.hostRoots` ([public values](#public-values)) |

`rt.noGC` counts the frames that forbid a collection. Each piece of Go code is
in one of four modes. The first is what every function is in until it has been
audited:

| Mode | `noGC` | May call script | When a collection may run | Allocation |
|---|---|---|---|---|
| **Unaudited frame** | above 0 | yes | Not before the frame returns, nor in anything it calls. | The heap grows. The [memory limit](#the-memory-limit) is judged when the frame has returned; [three things](#the-memory-limit) give `ErrMemoryLimit` at once. |
| **Rooted shell** | 0 | yes | At each allocation, and in what it calls. | As usual. Every live value is in a `HandleScope` across calls and allocations. |
| **Critical section** | above 0 | no | Before it and after it. | Reserves what it needs before (`reserveBlocks`, `reserveBytes`), or returns `ErrNeedGC` without having changed anything. Its caller then ends the section, with all borrows and interior pointers, collects, and tries again; if still over the limit, `ErrMemoryLimit` (`TestHeapNoGCAtMemoryLimit`). |
| **Rooted loop** | 0 | at declared places | At each allocation, and at each `rt.safepoint()`. | Inputs, accumulators and temporaries are rooted, and it calls `rt.safepoint()` after a bounded amount of work, also when it allocates nothing. |

1. Every way into Go code of the engine that runs **on the runtime's
   goroutine** raises `noGC` by one for the time of the call. From script: a
   handler's exit, a Go handler of the table, a slow path called from native
   code, a built-in, a job. From outside, the *entries*: each exported method
   of the root package, and each function of package vm that the root package,
   the WebAssembly bridge or the inspector calls, if it can touch the heap or
   run script. Such code holds unrooted values too: `CallWithThis` encodes its
   arguments into a Go slice ([value.go](../value.go#L311-L318)), `Set` runs a
   setter with values in locals, and the conversions of Go maps, slices and
   iterators ([marshal.go](../marshal.go#L80), [seq.go](../seq.go#L71)) hold
   half-built objects (`TestHeapHostEntryLocals`).
2. An entry on the **audited list** does not. The list is a flag in the table
   the entry is called through: the handlers' exit table, the JIT's table of
   Go calls, the built-in's registration. An entry from outside says it to the
   guard it opens with. The polls and the slow path of allocation are on the
   list from the start. The list has a third kind, *any goroutine*
   ([below](#calls-from-other-goroutines)).
3. No function lowers the count for another's frame. An audited function
   below an unaudited one cannot collect, and `rt.call` never drops the count.
4. A host function counts as audited: it holds public values, which are roots.
   The engine's wrapper that calls it is audited code, and roots the result
   while it encodes it. So the handlers of a server run with `noGC` at 0.
5. `ErrNeedGC` belongs to critical sections. If an unaudited frame lies below
   one, the section still ends, and its second try grows the heap, as an
   allocation of that frame would.
6. `safepoint()` with `noGC` above 0 is a fault, and panics in a debug build.

A built-in that can call script, by `toString`, a getter, a `Proxy` trap or a
callback, is converted to a rooted shell, which coerces its arguments, around
a critical section, which works on the results.

**What deferring costs.** `items.forEach(main)` with an unaudited `forEach`
runs all of `main` without a collection. By a static call graph of package vm,
333 of the 502 built-ins registered with a Go function can reach
`Runtime.call`, and so can the slow paths behind a property read or an
addition. They cannot all be audited before 10B, and need not be. 10B audits
first: `Eval`, `Call`, `RunProgram`, `RunJobs` and the wrapper of host
functions, since under them whole programs run; the slow paths of property
access, calls, construction and coercion; the job loop; and each built-in that
calls script in the four benchmarks, which the [recorder](#the-steps) lists.
The rest follow by measurement: `rt.MemoryStats()` has the bytes allocated
while a collection was due and deferred, by the built-in that deferred it
(`TestHeapUnauditedReentry`). All of them must be audited before a runtime with
a memory limit [uses the new heap](#the-memory-limit).

A static call graph proves that no critical section reaches script. It cannot
prove that all roots are there; [stress and poisoning](#checking-the-collector)
look for that.

### Calls from other goroutines

`noGC` is a plain field of the runtime. Two goroutines that raise it at once
could lose one of the two, and a collection would then run in an unaudited
frame. So **an entry that may be called from any goroutine touches neither the
count nor the heap.** It sets an atomic flag, or puts numbers, Go data and
public values on a queue with a lock, which the runtime's goroutine empties.
It neither takes a `vm.Value` out of a public value nor frees a slot. It is on
the audited list as *any goroutine*. One that is wrongly left off is found by
the race detector, since `noGC` is a plain field. These are the entries today:

| Entry | Does |
|---|---|
| [`AsyncWork`](../asyncwork.go#L51-L94)'s `Post`, `Done`, `Complete`, `Ref`, `Unref`, and what they call of [`HostWork`](../internal/vm/hostjobs.go#L237-L280); `PostFromElsewhere`, `HostJobsReady` | queue a function, count work |
| the `done` of an asynchronous [module loader](../quickjs.go#L1137) | queues the source or the error |
| [`Runtime.Context`](../quickjs.go#L687-L697) | reads an atomic |
| the [watcher](../stopwatch.go#L36-L91) that stops a script | writes 0 into the counters of back edges and interrupts, and reads two depths, all without synchronization, on purpose |
| [`HostSharedMemoryGrown`](../internal/vm/host_hooks_shared.go#L48-L50) | stores a shared memory's length, one atomic; it knows no runtime |
| `DebugPost`, [`RequestPause`](../internal/vm/debug.go#L365), a debugger target's `Detach` | queue a function, set a flag |
| `Serialized` and its `Copy` ([clone.go](../clone.go#L18-L27)) | hold bytes and tokens, no reference of a heap |
| `Atomics.notify` in another runtime, the timeout of a `waitAsync` ([sharedmem.go](../internal/vm/sharedmem.go#L329)) | queue the number of the waiter's slot |
| the cleanup of a `RootCell`, those of [weak.go](../internal/vm/weak.go) | queue the slot's number and generation |
| a compile's worker | reads and writes [its job](#background-compiles) alone |

A `Post` to a closed runtime calls the host's function with `ErrClosed` on the
caller's goroutine; the engine touches no heap there. The goroutine of a
suspended WebAssembly stack ([jspi.go](../wasm/wasmjs/jspi.go#L111)) counts as
the runtime's: one of the two always waits for the other over a channel
(`TestHeapEntriesFromAnyGoroutine`). The watcher is switched off in builds
with the race detector, so a second run of the test, without it, stops scripts
by a context.

`vm.Runtime.Close` says today that it may be called from any goroutine
([runtime.go](../internal/vm/runtime.go#L1479-L1481)). It loses that promise,
since it will close the heap. Its only caller outside tests, the public
`Close`, is for the runtime's own goroutine already.

### Borrowed strings

Go code reads a heap string in one of two ways:

- **`s.BorrowGo()`** gives a view without a copy: for an `ExternString`, or a
  slice of one, the Go string itself; for any other, flattened first, a
  string over the cage's bytes. `s.BorrowUnits16()` does so for the UTF-16
  units. A view lives inside a critical section: no script, no collection, no
  mutation, no other goroutine while it does. Debug builds check that `noGC` is
  above 0, and the borrower keeps the [mapping's
  owner](#who-keeps-the-mapping). A result that is only a number proves
  nothing; every function given a view is audited for keeping it in a cache, a
  receiver, an error or a callback. One that is not audited gets a copy.
- **`s.CopyGo()`** gives a string that may go anywhere. It copies only what
  lies in the heap; an `ExternString`, a slice of one or a static string gives
  its Go string.

**A callee that calls back needs a poll of its own.** The regexp matchers call
[`checkInterruptNow`](../internal/vm/runtime.go#L1662) during a match, which
can run script, through work a debugger posted, and collect at the memory
limit. During a borrow they get `borrowPoll`, which reads the stop flag and the
context and nothing else, as
[`bigInterrupt`](../internal/vm/biglong.go#L36) leaves out the debugger. The
rest waits for the first poll after the borrow. The places are
[builtins_regexp.go](../internal/vm/builtins_regexp.go#L586) (586, 723, 790),
[jit_regexpglue.go](../internal/vm/jit_regexpglue.go#L832) (478, 832, 932,
1027) and
[jit_regexpreplaceleaf.go](../internal/vm/jit_regexpreplaceleaf.go#L85)
(`TestHeapMatcherPoll`). In the spike the matchers get copies (`CopyGo`)
instead, and keep today's poll.

---

## The write barrier

A minor collection must know every old object that may refer to a young one.
The barrier records an old object at its first write after a collection.

| Event | `markColor` | `logged` | In the remembered set |
|---|---|---:|---|
| allocated | young | 1 | no |
| survives a minor collection | live color | 0 | no |
| first write of a reference to an old object | live color | 1 | yes, or the set has overflowed |
| further writes | live color | 1 | as before |
| scanned by the minor collection | live color | 0 | no |
| a major collection starts, the live color flips | the other old color | 0 | no |
| survives it | live color | 0 | no |

There are two barriers. The **object barrier** is for a store into a fixed
slot: a property, a cell, a field. `obj` is the object that owns the slot, also
when the slot is in its `PropStore`:

```asm
TEST byte [obj + 1], LOGGED_BIT   ; bit 2 of gcFlags
JNZ  done                         ; young, or logged already
CALL rememberObjStub              ; sets the bit, appends obj; never collects
done:
```

The **element barrier** is for a store into slot `i` of a `ValueArray` or an
`EphemeronTable`. It asks for cards first, since in a store that is logged the
card of each new slot must still be marked:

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

The emitters and Go's `rt.storeSlot` and `rt.storeElem` follow these listings,
and there are no others (`TestHeapElementBarrierCards`).

1. **No safepoint lies between a store and its barrier.**
2. **The object that holds the slot is logged.** A named or symbol property, a
   new `vals` or `elems`, a prototype or a payload: the object. An indexed
   element, or a range of them: the `ValueArray`.
3. A bulk write to a carded store (`copyWithin`, `splice`, `unshift`, `fill`)
   marks its range of cards; to another it logs the store.
4. **A new store** in place of an old one, a private copy of a shared one too,
   starts young. It is filled while the old one is rooted, then published into
   `elems` through the array's barrier, and scanned in full when it is first
   reached. If its allocation fails, the array is as before.
5. **A full remembered set loses nothing.** Neither the stub nor Go's
   `rememberOwner` ever collects, so both can run anywhere. When one cannot
   append, it sets `rt.remSetOverflow` before it
   returns. While that is set, every minor collection asked for, by a trigger
   or by stress, is a major one, counted in `RemSetOverflowMajors`. Only the
   end of a complete major collection clears it (`TestHeapRemSetOverflow`).

A store of up to 512 slots pays one test more than a fixed slot. A larger old
one pays a load, a shift and a read-modify-write each time, which D1 measures.

---

## Collection

### When a collection starts

| Collection | Starts when |
|---|---|
| minor | 4 MiB have been allocated since the last collection: small and large objects, and external bytes charged, together |
| major | at the end of a minor one, when the bytes in use have reached twice what the last major one left, and at least 16 MiB; or before `ErrMemoryLimit`; or when the remembered set overflowed |

- The bytes in use are the sum of `OccupiedLineBytes`, `LargeObjectBytes`,
  `GoExternalBytes` and `NonGoExternalBytes` ([what these are](#statistics)).
  *Live bytes* is always something else: the bytes of the objects that the
  last major collection marked. External bytes count one for one, so a program
  that makes only 1 MiB `ArrayBuffer`s has a collection every four of them.
- Twice is `GOGC=100`'s factor, so that memory is compared on equal terms with
  today's engine.
- `slowAlloc` and a rise of the external charge set `gcDue`; the collection
  runs at the next place where it may.
- Every figure of D1 is reported with the minor trigger at 1, 4 and 16 MiB. A
  small one makes Splay keep nodes that die soon, a large one hides cost in
  the resident set, and one number alone could be tuned to either answer.

(`TestHeapCollectionTriggers`)

### Marking

The heap has a **live color**, `oldA` or `oldB`. An object is alive, for
ordinary objects, weak entries, large objects, handles and allocation samples
alike, when

```text
isLive(hdr) = hdr.markColor == liveColor || hdr.markColor == immortal
```

A minor collection gives the young objects it reaches the live color. A major
one clears the line maps of all blocks, swaps the two colors, and marks from
the roots; so every old object is unmarked at once. A walk over the headers to
clear them would be impossible: a dead object may begin in a line that has
been used again and end in one that a live neighbor keeps, with arbitrary
bytes where a header would be sought (`TestHeapMajorColorReset`). A bitmap
beside the block, 512 bytes for each, would also do. It would save the write
to the header and cost its own cache traffic and clearing.

```text
visit(ref):
    if ref == 0: return
    hdr = header(ref)                           // of vals and elems: the store's
    if isLive(hdr): return                      // old, remembered or not, or immortal
    hdr.markColor = liveColor
    hdr.logged = 0
    if not hdr.largeObj: markLines(ref, allocSize(ref))
    if hdr.kind == EphemeronTable: ephemerons.push(ref)
    else if hdr.kind is no leaf: worklist.push(ref)
        // leaves: FlatASCIIString, HeapBigInt, RawArray;
        // and PropStore, which its owner scans

visitValue(v):                                  // a tagged word
    if v is a heap reference: visit(its Ref)
    else if v is a RecordNumber: mark that record

scan(ref): visit every strong reference of the object, its PropStore's slots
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

### A minor collection

0. If the remembered set overflowed, run a major collection instead.
1. **Strong marking.** Clear stale slots ([S1](#the-value-stack)). `visit` the
   [roots](#roots). `scanRemembered` each object of the remembered set. Drain
   the worklist: pop, `scan`.
2. **Ephemerons.** For each [table](#weak-references) on the list, `visit` the
   value of every entry whose key is alive; of an old carded table, the entries
   of its dirty cards.
3. **Repeat** draining and step 2 until nothing new is marked, so that chains
   over several maps hold in any order (`TestHeapEphemeronFixedPoint`).
4. **Weak references.** The debug verifier runs here, before anything is
   cleared. Then clear dead targets, keys and tokens, queue the
   `FinalizationRegistry` callbacks that are due, and sweep the weak entries of
   touched records and of the runtime's *swept* fields.
5. **Release and sweep.** Go through `youngExterns`: a dead object's handle is
   set to nil once, recycled, and its bytes taken off the charge; a live one
   moves to `oldExterns`. Free the dead of `youngLOS`, move the others to
   `oldLOS`. Empty the remembered set, clear the cards scanned, and set
   `logged = 0` on its objects: only now, after step 3, so that the next write
   logs them again (`TestHeapRememberedRearm`). Sweep by line the blocks used
   since the last collection, and return empty chunks to the pool.

### A major collection

The same marking, from the roots alone, with these differences:

- It clears all line maps, the remembered set and all cards, and flips the
  live color, before it marks. There is no remembered set to scan.
- It visits [records](#records) by their numbers, not by the touched list, and
  drops those it did not reach.
- Weak processing covers every weak entry. Dead dynamic
  [atoms](#shapes-and-atoms) go last, since shapes and templates name them.
- It handles `youngExterns` and `oldExterns`, `youngLOS` and `oldLOS`: what
  lives is in the old lists afterwards and the young ones are empty. Each dead
  handle is released once, and the charge lowered, before the owner's memory is
  used again (`TestHeapExternDirectMajor`).
- It sweeps all blocks and gives back idle chunks.
- Only at its end is `remSetOverflow` cleared.

Callbacks of a host or of script never run while marking or sweeping.

### Weak references

- **`WeakMap` and `WeakSet`** keep their entries in an `EphemeronTable`, a
  store of keys and values the map's payload names. Marking does not scan it;
  it puts it on a list. An old table that was not written since the last
  collection has no young key or value and is not looked at. `map.set` uses the
  element barrier, so an old map and an old key with a young value are found
  (`TestHeapWeakMapOldKeyYoungValue`). A key holds nothing of the maps it is
  in, so the values die with the map (`TestHeapWeakMapDropped`).
- **`FinalizationRegistry`:** callback, async context and the held values are
  strong, so a held value that reaches its target keeps it. When a target
  dies, the callback is queued and runs later, outside the collection; until
  it has run, registry, callback, context and held value stay. Cancelling
  works as [weak.go](../internal/vm/weak.go) has it
  (`TestHeapFinalizationStrongHolding`).
- **`WeakRef`** targets, unregistered symbols among them, are cleared when
  dead, but not in the turn that made or read them (`keptAlive`).
- **Weak tables in Go** ([swept](#references-outside-the-heap): caches,
  `protoInfo.users`, string memos) lose their dead entries at every
  collection, minor ones too, or a `Ref` would name whatever fills the hole.

### Maps and sets

A payload that is scanned whole costs a minor collection its full size for one
write: a cache of a million entries that gains one for each request would have
16 MB read each time. So the entries of a `Map` or `Set` are a `ValueArray`
that its payload names, written with the element barrier. The hash index is a
`RawArray` without references. Entries hash by `Ref` or by content, which no
collection changes (`TestHeapLargeMapOneInsert`).

Scanned whole are a generator's registers, a promise's reactions, an
iterator's state and a mapped arguments object. Each is as long as one frame,
or one list the program walks itself.

### When a call ends abnormally

A Go panic, or `runtime.Goexit`, can unwind script that is running. A runtime to
which that happened runs no more script, whoever recovers, and a panic keeps its
own value.

- **How it is noticed.** Each entry from outside sets a flag of its own when it
  starts and clears it as the last thing before it returns normally. If its
  deferred exit finds the flag set, the call ended abnormally. It does not ask
  `recover`, which returns nil for `Goexit` and would stop the panic.
- **Which entries.** The [entries](#go-code-and-the-collector) that raise
  `noGC`: every public method that can touch the heap or run script, and the
  functions of package vm that the bridge and the inspector call. "Can run
  script" alone would be too few: `Value.String()` of a rope allocates and may
  collect. Without the bridge's, a panic with an `error` in a host function
  under a WebAssembly import would pass unseen, since the WebAssembly engine
  [recovers it](../wasm/internal/engine/exec.go#L306) and makes it an error
  that the script outside can catch.
- **What the entry does.** It closes the runtime, restores the depths it found
  (frames, stack top, native levels, handle stacks, `rt.realms`, `noGC`), and
  lets the panic go on.
- **Only the outermost entry releases memory.** Around a nested one lie frames
  and native code of the cage, and the host function that called it may recover
  and return into them.
- **The return from a Go function into script asks whether the runtime is
  closed,** and if so ends the script with `ErrClosed`. The depths are right
  again by then, so comparing them would show nothing.

For the heap:

- **No collection runs after the abnormal end.** `safepoint()` returns at once
  in a closed runtime. Until the nearest entry notices, only the engine's own
  deferred functions run. There `noGC` and the marks of the two handle stacks
  may be too high, which keeps too much and never too little, so no critical
  section needs a `defer`.
- **A `recover` in the engine that lets the runtime go on puts them back.**
  There are five, all around the compiler
  ([jit_crash.go](../internal/vm/jit_crash.go#L60),
  [jit_bg.go](../internal/vm/jit_bg.go#L428)). Each reads `noGC` and both marks
  at its start and restores them.
- **A panic in the collector or the allocator breaks the heap.**
  `internal/heap` sets `busy` when it begins to change its structures and
  clears it at the end, without a `defer`. A close that finds it set skips the
  [snapshot of public values](#closing-a-runtime) and unmaps. Those keep their
  kind and identity, which their Go side has; `String()` of a string or a large
  BigInt gives `""`, and two of them are equal only if they are the same value.

(`TestHeapPanicBelowScript`, `TestHeapPanicBelowWasm`,
`TestHeapBrokenHeapClose`)

---

## Public values

```go
type Value struct {
    prim vm.Value     // when root is nil: a number, a boolean, null, undefined
    root *vm.RootCell // an object, string, symbol or BigInt of the heap
    rt   *vm.Runtime
}
```

A primitive costs no Go allocation. A heap value has a `RootCell`, which names
a slot of `rt.hostRoots`.

- **The slot** has the value and a generation. The runtime holds no strong
  pointer to the cell, only a `weak.Pointer` in `rt.hostRootWeak`, so Go can
  find that the host dropped it.
- **The cell** has the slot, the generation and the handle of its cleanup. The
  cleanup (`runtime.AddCleanup`) has a small queue as its target, not the
  runtime, which it would keep alive.
- **Freeing a slot,** by `Release()` or when the queue is drained on the
  runtime's goroutine, happens only if the slot's generation is the cell's.
  Then the generation goes up before the slot is given again, so a late cleanup
  or a second `Release()` through a copy does nothing. A slot whose generation
  is at its largest is not used again (`TestHeapRootSlotGeneration`).
- **`Release()`** stops the cleanup, frees the slot, and marks the cell: every
  copy of the value now answers that it is released and does not touch the
  slot.
- **Unwrapping.** Go code that takes the `vm.Value` out puts it in a
  `HandleScope`, or uses it in a critical section, before it calls
  `runtime.KeepAlive(v.root)`. So a callback may release a value its caller
  still works with.

**Cycles through a host.** A Go closure given to `NewFunction` that captures a
public value which reaches its own function is a cycle neither collector can
see through. It lives until `Release()` or `Close()`. The documentation says
so. The engine's own callbacks and payloads never use a `RootCell`; they are
[traced](#payloads), and so is what [WebAssembly](#webassembly-before-d13)
holds (`TestHeapHostRootCycle`).

### Values a host has dropped

A slot is freed when Go finds its cell unreachable, and that takes a Go
collection. With the objects gone from Go's heap little causes one: with cells
alone the first comes after some 19,000. A host that evaluates in a loop and
drops each result would meet its memory limit with nothing in use. So the
engine asks for Go collections itself:

1. **Before giving up.** With `noGC` at 0, a major collection was run because
   the runtime met its limit, or its cage was full; it has left less than 1/32
   of the limit (or cage) free, or no room for the request; and slots are in
   use, or released payloads own memory that is not given back yet. Call
   `runtime.GC()`, free every slot whose weak pointer reads nil, and run a
   major collection again. `ErrMemoryLimit` is returned only straight after
   that, never on the word of an earlier Go collection: the host may have
   dropped values since. (With `noGC` above 0 none of this can run, and the
   [memory limit](#the-memory-limit) says what gives the error then.)
2. **Before it comes to that.** A major collection finds 4,096 slots or more
   made since the last Go collection, or that objects reached from slots alone
   hold more than half the live bytes; and the runtime has allocated an eighth
   of its limit, or 16 MiB without one, since it last asked. It starts a Go
   collection on a goroutine of its own, one at a time in the process, and
   frees what that found at the next safepoint. It does so too when major
   collections have released payloads whose memory outside Go's heap comes to
   that much and is not given back yet: a WebAssembly memory is unmapped only
   when Go finds it unreachable. This bounds a runtime without a limit too.
3. **The weak pointers are read; cleanups are not waited for.** `runtime.GC()`
   returns with the weak pointers cleared and only some cleanups run.
4. **The work at the limit is bounded.** The next collection at the limit
   comes when the memory this one left free is used up. If that is little, a
   script that lives just below its limit would collect at every allocation.
   So a collection at the limit, with what rule 1 adds, is *fruitless* if it
   leaves less than 1/32 of the limit free, and the fourth fruitless one in a
   row returns `ErrMemoryLimit`, though the request would fit. *Any* major
   collection that leaves 1/32 free, whatever it was run for, sets the count
   back to 0, so that peaks far apart do not add up. So there are at most four
   fruitless ones for each 1/32 of the limit that is allocated: 128 of Go's
   collections for each limit's worth, and 256 of the engine's own major ones,
   since rule 1 runs a second. The price is that a runtime can hold 31/32 of
   its limit for long, and no more. After an error the count stays, so each
   further try costs one. A script cannot catch the error and try again. The
   count is kept only under a limit; a runtime without one has no such 1/32,
   and on 32-bit not even a cage (`TestHeapLimitWorkBound`).

What a host still holds counts against `WithMemoryLimit`. Today's documentation
says it does not ([quickjs.go](../quickjs.go#L384-L395)), so the text there
changes (`TestHeapDroppedHostValues`).

**Arguments of a callback.** A handle costs five to six Go allocations; today
an object crosses to a host without any. So the arguments of one callback share
one Go block: `this` and up to seven arguments are its cells, with one cleanup
and one weak pointer, and their slots go when none of the cells is reachable.
The block cannot be freed when the callback returns, since a host may keep an
argument. D1 measures a callback with no, one and three objects
(`TestHeapCallbackArgumentBlock`).

---

## Shapes, atoms, caches and compiled code

### Shapes and atoms

- **A shape** is a [record](#records). Its prototype and its parent are
  strong; a parent holds its transitions weakly, and `protoInfo.users` is
  weak. Filling the for-in keys of a shape that only old objects have touches
  the shape, which no object's `logged` bit would show
  (`TestHeapShapeSideYoung`). A major collection marks the shapes that live
  objects and live compiled code name, and drops the others
  (`shape_drop_test.go`, `realm_collect_test.go`).
- **An atom** is a number for a property key. Static atoms never die. The
  strings and symbols of atoms made since the last collection are roots of a
  minor one; a major one sweeps the dead (`TestHeapWeakAtomReuse`). In the
  spike an atom's text is a Go string, as now.
- **What keeps a dynamic atom,** for a major collection:
  1. live shapes' keys, live constant tables, live caches, live symbols;
  2. `HandleScope.PinAtom` and `PinAtoms`, for Go code that holds atoms in
     locals while script may run: JSON's `writeKeys`
     ([builtins_json_elements.go](../internal/vm/builtins_json_elements.go#L142-L184)),
     where a getter can delete the property, and a [proxy's
     `ownKeys`](../internal/vm/builtins_proxy.go#L273-L300), whose keys are in
     no shape;
  3. `VisitAtom`, for key lists that a suspended iterator, a `for-in` cursor, a
     JSON key list or a proxy trap keeps. Such code may instead hold the string
     or symbol itself, rooted, and intern it again.

  Only when all three are marked are dead atoms swept
  (`TestHeapTempAtomRoot`).

### Inline caches and memos

- Inline caches and call caches (`propCache`, `regCallCache` and what hangs off
  them) are part of their template's record and [swept](#caches) with it. The
  slow path that fills one touches the template;
  [`regCallsHold`](../internal/vm/reg_caches.go#L136) keeps such a list for
  call caches today.
- `sharedCache`, `deepAdds`, `hasCache`, `megaOwn`, the megamorphic cache native
  code reads (`abi.MegaCache`), the string memos and the
  runtime's other *swept* tables lose their dead entries at every collection.
  So none keeps a dropped realm, and `turnCaches` with its Go weak pointer
  goes.

### Background compiles

Stopping the runtime's goroutine does not stop a compiler's worker, which goes
on writing its job. So the collector reads nothing a worker writes, and a
worker reads no object: it works on an immutable copy (`jitRegSnapshot`).

- When a job is handed over, the runtime's goroutine puts every reference its
  snapshot names into the job's list `refs []Value`, which never changes
  after: objects, and the shapes, templates and realms as `RecordNumber`s. The
  collector visits that list until the code is installed or dropped, so no
  number in a guard is given to another record meanwhile. A worker compares
  references and puts them into code, no more.
- Answers of a snapshot that are bare addresses today
  ([jit_snap.go](../internal/vm/jit_snap.go#L21)) become `Ref`s of that list.
- At the install a debug build checks that every reference in the code is on
  the list (`TestHeapCompileJobRoots`).

### Compiled code

Installed code is a [record](#records), reached from its template. It names
references and record numbers as constants, each strong or weak.

- **Strong** is every one that the code *or a description* uses as a value: it
  is loaded, called, stored, passed or returned, or it is named by a frame or
  an object that Go can rebuild. The descriptions are those of its exits, its
  calls of Go and its frames. So these are strong although the code itself
  only compares them, or does not name them at all:
  - the closure and the function of an inlined call, from which an exit makes
    the callee's frame ([`ExitInline`](../internal/jit/abi/abi.go#L2003-L2016),
    [`InlineState`](../internal/jit/ssa/ssa.go#L1301), `GoCallState.Inline`);
  - the function object of a leaf's call (`GoCallState.Leaf`), a constant
    operand (`GoCallArg`), a constant among an exit's words;
  - the shape and the prototype of an object that escape analysis left unmade;
  - each function, closure and capture in the table of a typed call
    (`TableEntry`).

  (`TestHeapInlinedCalleeInExit`)
- **Weak** is one that is used in a comparison alone. When it dies, the code is
  invalidated, since its number may come back. Today's sets of functions a call
  site has seen (`JITInSeen`) are such, and are swept like a cache.
- **While a frame runs the code, or waits in it for a call, all are strong.**
  A call of Go without a frame of its own goes on in its caller's code without
  asking whether that is still valid
  ([README.md](../internal/jit/README.md#L7247-L7253)). Were a collection in
  such a call to drop a shape the code only compares, the code's next
  comparison could meet its number on another shape. So a collection visits
  the weak ones of the code of every frame and native level under way as well,
  each code once; a minor collection only those of code whose record is
  touched, since what the others name is old. Code that was invalidated or
  replaced meanwhile is held in the same way, by the [levels](#records) that
  still go on in it or have left it by an exit not yet applied
  (`TestHeapRunningCodeGuards`, `TestHeapRetiredCodeExit`).

A constant global's `globalCell.value` is strong, and
its `same` is compared only while the cell is valid.

### WebAssembly before D13

`wasm/internal/engine` stays in Go's heap and does not know the VM. A JavaScript
value gets into it in four ways: as an `externref` or `anyref` (`Host.V`), as a
thrown value (`Exception.Host`), as a function given as an import, and in the
func that refreshes a memory's buffer (`Memory.OnGrow`). The
[appendix](#values-of-the-vm-in-the-webassembly-engine) lists the fields.

Were these `vm.Root`s, no cycle through them would end before `Close()`.
Almost all glue code makes one:

```js
const inst = new WebAssembly.Instance(m, {env: {log: p => read(inst.exports.memory, p)}})
```

The import holds the closure, the closure the instance, and the instance the
import. A host that makes many instances would keep the whole memory of each,
where Go collects them today. So the collector **traces through WebAssembly's
objects.**

**A value in WebAssembly is a slot of `rt.tracedRefs`.** `Host` holds a
`vm.TracedRef`, the slot's number and generation, in place of the value; a
number needs no slot. A slot is no root. It is visited when the walk below
reaches a `Host` that names it. A major collection frees the slots it did not
visit and raises their generation. So a reference that WebAssembly left in a
dead place of its stack does no harm, and an edge that the walk forgets is
found at the next use of the slot, as an internal error and not as a wild
`Ref`.

**The walk, in a major collection.** It is the one that measures WebAssembly's
objects for the memory limit today
([footprint.go](../wasm/internal/engine/footprint.go#L44-L163)), with a visitor
for `Host`s:

| From | To |
|---|---|
| the payload of an `Instance`, an exported function, a `Memory`, `Table`, `Global`, `Exception`, or of the object that stands for a struct or array | its WebAssembly object, and the VM's objects it names itself (the exports object, a memory's present buffer) |
| instance | its functions, tables, globals and element segments |
| function | its instance; of a host function `Function.Held`, a new field with the slot of the JavaScript function |
| table, global, struct, array, exception | the references in them, and an exception's thrown value |
| each call that runs or is suspended | its frames' reference slots, arguments, caught exceptions ([`visitFrames`](../wasm/internal/engine/budget.go#L426-L446)), and the instances of its frames |

Each WebAssembly object is walked once. Its mark is the number of the major
collection, in bytes of its header that are free now
([ref.go](../wasm/internal/engine/ref.go#L32-L36)); instances, tables and
globals get a field. The engine calls a func the bridge gives it, so
`TestEnginesApart` holds.

**A minor collection does not walk.** WebAssembly code writes references
without a barrier of the VM, and needs none. Every slot made since the last
collection is visited as a root (the *new part* of the list), and what an
older slot names is old. The price: what is passed to WebAssembly lives until
a major collection.

**Roots are the calls alone.** The list of running calls exists today for
runtimes with a memory limit
([budget.go](../wasm/internal/engine/budget.go#L363-L387)); every bridge now
keeps it. A value in a local variable of the bridge is held like any other, in
a `HandleScope`. But no scope holds a *slot*. So the bridge converts all
arguments of a call, or all results of an import, to `Value`s first, which may
run script. Then it makes their slots and hands them to WebAssembly with no
safepoint in between; the way out is the same.

**What the bridge's Go code captures:**

- The func of an import, a suspending one too, shares `Function.Held` with its
  function: it captures the JavaScript function's slot and not the payload of
  the `WebAssembly.Suspending`, which may be freed long before the last call
  (`TestHeapWasmSuspendingFunction`).
- `OnGrow`, and the `resize` of a memory's buffer, capture the memory alone.
  They find its present buffer, and whether it is resizable, in a
  `vm.WeakTable`, a table of weak entries that package vm sweeps with its own.
  A buffer that is gone needs no refresh (`TestHeapWasmMemoryDropped`).
  `wrapperCache` must not keep its wrappers and is such a table too.
- `api`, with its prototypes, is the payload of one object. The bridge's
  built-ins have that object in a capture slot, and each payload above names
  it. So a dropped realm goes with its namespace. `esmInstances` is traced
  with `api`; it keeps its instances as long as the realm lives, as today.
- The two functions that resume a suspended call, and those of a streamed
  compile, have the promises they settle in capture slots, not in a
  `HostPromise`.

**What it costs.**

- *Crossing:* one Go object for each reference, as today, and a slot of 16
  bytes. A `vm.Root` would take five or six Go objects and a cleanup.
- *A call into WebAssembly:* one entry in the list of calls.
- *Major pauses:* the walk is part of them. Modules from C, C++ or Rust have
  only tables, globals and a few imports to walk. A program whose language
  uses WebAssembly's own structs and arrays has its whole heap walked each
  time, some 20 to 100 ms for 100 MB (*estimate, not verified*), where Go
  marks beside the program today. A struct or array type without reference
  fields is skipped.
- *Work:* the walk, the header mark and `Function.Held` in the engine; in the
  bridge, the 52 func values that the appendix counts, each looked at.

**What stays until `Close()`:**

- A suspended call is a root. If nobody settles the promise it waits for, and
  something in its own instance holds that promise, neither goes. So it is
  today, since its goroutine's stack is a root for Go. If nothing else holds
  the promise, the call ends, as today.
- A cycle through a Go function of the host that captured a public value
  ([above](#public-values)).

An instance that is dropped goes at the next *major* collection, and its
memory is unmapped at Go's next collection after that, which the engine [asks
for](#values-a-host-has-dropped).

**The gate.** No build with `quickjs_wasm` is released on the new heap before
these pass: `TestHeapWasmInstanceCycle`, which holds the level of memory over
1,000 dropped instances; `TestHeapWasmRefsTraced`, which collects in every
host call with both of the WebAssembly engine's tiers; and a measurement of
major pauses with 10, 50 and 200 MB of WebAssembly structs.

---

## Checking the collector

These are built from the first day. Each switch is a field of the
configuration a test gives `newTestRuntime(t, cfg)`; `QJS_GC_STRESS`,
`QJS_GC_VERIFY_MINOR` and `QJS_HEAP_VERIFY` only set the process's defaults,
read once.

1. **Stress and poison** (`QJS_GC_STRESS`): collect at every safepoint where
   `noGC` is 0, and overwrite freed lines with `0xDEAD...`.
2. **The minor verifier** (`QJS_GC_VERIFY_MINOR`): after a minor collection has
   marked, and before it clears a weak entry or frees anything, trace
   everything from the roots with a visited set of its own, ignoring marks and
   remembered set. Each object found must be among the survivors; the minor
   collection may keep more. That finds a missing barrier or a missing rearm.
   It treats every record as touched, which finds a missing `touch`. Its roots
   are the collector's list, so it cannot find a root nobody listed.
3. **The heap verifier** (`QJS_HEAP_VERIFY`): after every collection, marks and
   line maps agree; no old object with `logged = 0` refers to a young one; no
   old weak table holds a dead `Ref`; every handle in use is live; no slice of
   a slice; S1 holds for every slot under the high water. Then it walks the Go
   structures of the
   [inventory](#appendix-inventory-of-references-outside-the-heap) by
   reflection: no `Ref` in them names a free line. That finds the root nobody
   listed.
4. **Assertions of debug builds:** `noGC` above 0 in `BorrowGo` and
   `BorrowUnits16`, 0 in `safepoint()`.
5. **Static tests:** no type laid out in `internal/heap` has a Go pointer (a
   pointer, string, slice, map, func, interface or `unsafe.Pointer`); no
   critical section reaches script, by a call graph; `TestHeapInventory`; and
   `TestNoReferenceInFuncValues`.

---

## The spike and the decision

### The steps

There is a cheap first gate, and two costly milestones after it. Each step runs
its [acceptance tests](#acceptance-tests) as it lands, apart from timing.

1. **Recorder.** On today's engine, record what the four benchmarks do to
   memory: each allocation with its kind and size; each store of a reference
   into anything that this design makes an object, a payload or a record, so
   also into captured variables, `Map` tables, promise reactions and shapes;
   the roots at each safepoint; and the built-ins entered from native code. At
   intervals it also records what `main`'s walk of the runtime finds alive. In
   a run of its own the replay makes a full collection at each of these points
   and must find the same, by number and by today's sizes: a store that was
   missed would free live objects and flatter every figure.
2. **10A, the collector alone:** blocks, lines, large objects,
   [marking](#marking), [element stores](#element-stores),
   [both barriers](#the-write-barrier) with overflow and cards,
   `externTable`, payload tracing, [triggers](#when-a-collection-starts) and
   both verifiers.
3. **The first gate:** replay the recordings against 10A.
4. **10B, the interpreter:** 8-byte values, the [layouts](#layouts), the
   [value stack](#the-value-stack), [records, sweeps, captures and
   jobs](#references-outside-the-heap), [immortal pages](#immortal-pages),
   [execution modes](#go-code-and-the-collector), [dropped host
   values](#values-a-host-has-dropped), the spike's [kinds of
   string](#strings), shared stores. Of the parts described under [After the
   decision](#after-the-decision) it has three: a [memory
   limit](#the-memory-limit) judged from the charge, without sampling; the
   count of entries, with the close [after an abnormal
   end](#when-a-call-ends-abnormally) at the outermost one; and `CopyGo`, by
   which the RegExp matchers get their subjects. Everything else stays in Go
   behind handles.
5. **10C, the JIT:** selected paths with [maps](#maps-of-native-frames), the
   others falling back or keeping their `keep` cells, and folding.
6. **D1,** on the numbers. The report names every fallback in use and
   `RemSetOverflowMajors`.

| Milestone | Question |
|---|---|
| 10A | Does a collector that moves nothing keep what is alive and free the rest? What do pauses, retention and fragmentation come to for the allocations of real programs? |
| 10B | What do offsets, handles and barriers cost the interpreter? |
| 10C | How much of the expected gain is left with the JIT? |
| D1 | Go on, change, or stop? |

Until the decision the spike closes a runtime only from outside or after an
abnormal end, not from inside its script. It runs no WebAssembly, and on 32-bit
has the [single base](#how-go-code-reaches-the-heap) alone.

**Not checked yet.** What this design says about native code was compared with
the amd64 emitters. The arm64 emitters, of the interpreter's handlers, the JIT
and the RegExp and string routines, were read only at the places linked here.
Before 10C they are read for the same questions: which registers and saved
words hold a reference across a call, who raises the high water, and which
addresses they keep.

**Why 10B has flat strings and ropes.** Splay builds a string for every leaf
and EarleyBoyer many more. With every string behind a handle, each would be an
engine object, a table entry and a Go string: more work than today and more
than in the end, and a bad figure would not say whether the heap or the
scaffold is slow. Slices, builders and prefixes stay Go strings behind
`ExternString`; D1 reports how many of each kind the benchmarks made.

**Time** (*estimates, not verified*). Recorder, 10A and first
gate: four to six weeks. 10B changes the width of `Value` in some 240,000
lines of package vm and 33,000 of the handlers' generator: three to four
months. 10C: six to eight weeks. D1's measurements: two. Six to eight months
in all, most of which the first gate can save. That is the way to the
decision, not to a release: [after the decision](#after-the-decision) come the
parts listed there and the audit of the remaining built-ins, for which there
is no estimate.

### Gates and thresholds

These are proposals. The maintainer fixes them before anything is measured. They
come from the projections in
[jit-design.md](jit-design.md#L7859) for the engine heap: +7, +10 or +17% of
the composite over stage 9 with cores to spare, about +30% at `GOMAXPROCS=1`,
and an interpreter 10 to 15% faster on code that allocates much. "Four" is the
geometric mean of Splay, EarleyBoyer, RayTrace and Havlak. Allocation weighs on
these most, so they must gain at least what the composite is projected to.

**The first gate** asks what D1 will ask, with the replay in place of the
engine. For each benchmark,

```text
projected time = main's time - main's memory work + the replay's memory work
```

"Memory work" is the CPU time of allocation, barriers and collection, on `main`
from its profile. The time depends on how large a share that is: at 44% of the
time, halving it gives +28%, at 26% only +15%. So the gate judges the projected
time and not the memory work alone. The projection leaves out what the replay
cannot show, the cost of handles and offsets and the gain of smaller values.

| Measure | Go on | Stop |
|---|---|---|
| Projected speed, four, against `main` at `GOMAXPROCS=1` | +30% or more | less than +15% |
| Occupied line bytes over live bytes in lines, right after a major collection | 1.25 or less | more than 1.5 |
| Committed bytes at the peak, against `main`'s largest `HeapInuse` for the same program, less what is no recorded object | no more | more than 1.25 times |
| Longest minor pause | 2 ms or less | more than 10 ms |

**Each row of both tables is judged with the minor trigger at 4 MiB.** The
figures at 1 and 16 MiB are reported beside it, and decide nothing.

From `main`'s `HeapInuse` is taken what the replay does not have and what
stays in Go: syntax trees, bytecode, shapes, compiled code's data. Both
figures come from a run without the recorder, whose own memory lies in Go's
heap: what the heap holds after a full collection, less the objects of the
recorded kinds that `main`'s walk finds then. Where the heap is small, this
part would decide the row alone.

Committed bytes are held against `main` and not against live bytes, because
the [trigger](#when-a-collection-starts) alone allows two and a half times
these: the next major collection comes at twice the bytes in use after the
last, which may be 1.25 times the live ones, and up to 4 MiB later. `main`'s
heap also grows to twice what its collector marked.

**D1.**

| Measure | Go | Stop |
|---|---|---|
| Four with the JIT, `GOMAXPROCS=1` | +30% or more | less than +15% |
| Four with the JIT, 12 threads | +10% or more | less than +5% |
| Four without the JIT, 12 threads | +10% or more | slower than `main` |
| The rest of the V8 suite without the JIT, geometric mean | no more than 2% slower | more than 5% slower |
| Peak resident set, each of the four | no more than `main`'s | more than 1.25 times |
| `TestJITRetention` | passes unchanged | fails |
| Bytes allocated while a collection was deferred, share of all | 5% or less | — |

Between the columns the maintainer decides with the causes at hand. A stop in
one row stops the whole. Major pauses have no threshold, because nothing
projects them: the collector stops the program for a time that grows with the
live heap, where Go marks beside it. D1 reports them at 10, 50 and 200 MB live.

**The replay stands in for a second collector.**

- *What would a copying nursery gain?* The replay also runs with empty blocks
  for every minor cycle, so that no hole is searched for or filled. That is a
  copying nursery's speed of allocation. Such a nursery would pay for the bytes
  of the survivors, which the replay counts, at the rate of a memory copy
  measured on the same machine. Both bound its advantage.
- *Is fragmentation bad?* Occupied and committed bytes against live bytes over
  time,
  and the sizes of holes, with lines of 128 and 256 bytes, and against `main`'s
  Go heap for the same recording: `HeapInuse` over live bytes.

A recording replayed twice gives the same collections, live bytes and lines
(`TestHeapReplayDeterministic`).

### What D1 measures

As [optimizing.md](optimizing.md) says (fresh processes, controlled
placements), against `main`, each figure with the three minor triggers:

| Area | Evidence |
|---|---|
| Speed | Splay, EarleyBoyer, RayTrace and Havlak with the JIT, at 12 threads and at `GOMAXPROCS=1`. |
| Interpreter | Code that allocates much, with native handlers and with `QJS_NONATIVE=1`, to tell the costs of handles and offsets. |
| Collection | Minor and major pauses, bytes traced, objects and cards scanned. |
| Retention | `TestJITRetention`, `LastMajorLiveBytes`, `OccupiedLineBytes`, `LargeObjectBytes`, Go's `HeapAlloc`, `NonGoExternalBytes`, peak resident set. |
| Fragmentation | Sizes of holes, slack inside lines, committed over live, lines of 128 and 256 bytes, exact marking and the paper's, `main`'s `HeapInuse` over live. |
| Costs this design names | `deep_alloc`; a large old `Map` with one insertion for each collection; stores into a large old array; callbacks with 0, 1 and 3 objects; bytes allocated while deferred, by built-in. |
| Allocation and JIT | Allocations a second, Go allocations, handles made, code size, compile time, spills with `heapBase` pinned and reloaded on amd64, offsets against raw 48-bit pointers, size of maps, `keep` cells left. |
| Embedding | First use, repeated `Close()`, 100 runtimes, little address space (`RLIMIT_AS`), failing 32-bit chunks, memory given back on Windows and macOS, the Go handler table on 386, micro-benchmarks of `ShortBigInt` and `RecordWord`. |

---

## After the decision

The spike does not need what follows, but for the three parts that
[10B](#the-steps) names. It is designed now so that nothing in the spike rules
it out.

### Closing a runtime

[`close_test.go`](../close_test.go) pins that public values can be read after
`rt.Close()`.

**When it is unmapped.** `Close()` sets `rt.closed` at once; script and hosts
see `ErrClosed` from then on. Every [entry](#go-code-and-the-collector) that
can touch the heap or run script (`Eval`, `Call`, `New`, `Get`, `Set`,
`Index`, `Len`, `Keys`, `String`, `Float`, `Equal`, `Encode`, `Decode`,
`RunJobs`, `Bytes`, and getters, setters, proxy traps, nested host callbacks,
and what the WebAssembly bridge and the inspector call of package vm) runs
between `enterHost()` and a deferred `exitHost()`, which count
`rt.entryDepth`. A close inside sets `rt.closePending`, and the last
`exitHost`, once errors are wrapped and handle scopes ended, unmaps before it
returns to the host, exactly once (`TestHeapDeferredCloseAllEntries`). This is
apart from the [mapping's owner](#who-keeps-the-mapping), which only holds
back the cleanup of a runtime nobody closed.

**What is kept.** Just before unmapping, the occupied slots are walked through
their weak pointers, and each live `RootCell` is given:

| Kind | Kept |
|---|---|
| object, array, function | its kind and its identity `(runtimeID, ref)`, so that `Kind`, `IsObject`, `IsArray`, `IsFunction` and `StrictEqual` answer, across runtimes too |
| symbol | its identity, that of `Symbol.for`'s registry included |
| string | its text as a Go string; two equal ones made apart are still equal |
| BigInt of the heap | sign and words; two equal ones are still equal, and `String` works |
| number | nothing: it is in `prim`; `-0 === +0`, `NaN !== NaN` |
| thrown error | message and rendered stack, made in `wrapThrown` or here |
| the realm of a public `Realm` | nothing: its methods answer `ErrClosed` |

(`TestHeapClosePrimitiveEquality`)

### The other strings

**`SliceString`** (32 B): +16 `dataPtr`, +24 `parent` `Ref`, +28 the offset in
units. The parent is flat or external, never a slice. One is made only when it
has at least 64 bytes *and* its parent at most a small multiple of its bytes (4
to 8, to be measured on RegExp captures and long-lived keys); else the bytes
are copied, or a short slice would keep a parent of 100 MB
(`TestHeapSliceRetentionRatio`). A cut inside a code point of 4 bytes leaves a
half pair of 3, which the parent does not have, so that slice is a
`FlatUTF8String` of its own.

**`BuilderString` and `PrefixString`** keep today's appends and prepends in
place ([strappend.go](../internal/vm/strappend.go)), with buffers in the heap.

**Native code** reaches the bytes in at most two instructions: at `obj + 16` for
flat ASCII, `obj + 24` for flat UTF-8, and `*(obj + 16)` for a slice or an
external string. Other kinds are flattened by the slow path. The pools of string
blocks go: `jitStr16` to `jitStr128`
([jit_stringroutines.go](../internal/vm/jit_stringroutines.go)), `jitRxStrPool`
and `rxArrBlock` ([jit_regexpglue.go](../internal/vm/jit_regexpglue.go)).

**Atoms.** Static names are immortal; a dynamic atom's text becomes a flat
string with `isAtom` and its hash, in an open-addressed table. A lookup by a
string probes by hash and compares bytes, with no Go string made. What keeps an
atom is [as in the spike](#shapes-and-atoms).

**At each border,** by [borrow or copy](#borrowed-strings):

| Border | Way | Cost |
|---|---|---|
| host, `Eval`, `Encode` → JS | up to 256 B: copied into a flat string, after one scan; more, and canonical: an `ExternString` | short: a scan and a copy. 10 MB of JSON: no copy |
| JS → `Value.String()`, `Error.Error()` | `CopyGo`; good after a collection and after `Close` | one copy, none for an `ExternString` |
| JS → go-intl, audited (`Collator.Compare`, `ParseRelativeTimeUnit`) | `BorrowGo` in a critical section | none |
| JS → go-intl, all others (`ParseLocale`, `Canonicalize`, `ParseExactDecimal`, `ParseDecimal`, `Segmenter`, `ListFormat`, its errors) | `CopyGo`, since results such as `intl.Locale` and `intl.Decimal` keep parts of the input | one copy of a short text, none for an `ExternString` |
| go-intl → JS | as from a host; an append-style API could later write into the heap | short: one copy |
| JS → `internal/regexp`, matching | `BorrowGo`, or `BorrowUnits16`; audited, returns only offsets. Native matchers read `dataPtr` and the length | none |
| JS → `internal/regexp`, compiling | `CopyGo` of source and flags, which the program keeps | rare |
| `internal/regexp` → JS | short: flat; long, within the ratio: slices of the flat subject | the pools go |

### ArrayBuffers

There are four kinds of backing store
([buffers.go](../buffers.go),
[builtins_typedarray.go](../internal/vm/builtins_typedarray.go),
[sharedmem.go](../internal/vm/sharedmem.go),
[host_hooks.go](../internal/vm/host_hooks.go)), and one promise that decides
where they lie: `Value.Bytes()` ([extend.go](../extend.go)) gives the host a
live Go `[]byte`. Were that a view of the cage, a collected buffer would leave
the host a dangling slice.

| Buffer | Bytes | Kept by |
|---|---|---|
| script, up to 128 B, neither shared nor resizable | inline in the object, zeroed when made | the heap; no handle |
| script, larger or resizable | a Go `[]byte` | its handle |
| a host's slice (`ShareMemory`, `ShareMemoryReadOnly`, `NewTypedArray`) | the host's | its handle; the read-only flag is in the object |
| WebAssembly memory (`HostArrayBuffer`) | the mapping | its handle, on the `hostBuffer` with its `owner` |
| `SharedArrayBuffer` | a Go `*SharedMemory`, pinned once shared | one handle in each runtime that views it; views that track it read its length atomically |

- **Native code** reads `data uintptr`, `length` and `typedEpoch` from the
  object; `data` is 0 when the length is 0. While the buffer or a view of it
  lives, the handle keeps the Go bytes, and Go does not move them. Go code reads
  the slice from `externTable`.
- **Everything that changes the bytes' place** (`detach`, `resize`, `transfer`,
  `HostSetArrayBufferBytes`, an unshared `SharedMemory`'s `grow` and `pin`
  ([sharedmem.go](../internal/vm/sharedmem.go))) refreshes `data` and raises
  `rt.typedEpoch`. Code checks the epoch after any call that could do so.
- **A small buffer is promoted once,** when `Bytes()`, `LeaseBytes()`,
  `transfer`, `detach` or `resize` first asks: the bytes are copied to a Go
  slice, a handle is made, `hasExtern` set, the object listed in `oldExterns` or
  `youngExterns` by its color, `data` refreshed and the epoch raised. The length
  is the same afterwards, so only the epoch tells native code
  (`TestHeapInlineBufferPromotion`).
- **What `Bytes()` promises.** A slice of Go memory stays good whatever happens
  to the buffer. A slice of a mapping with an owner, WebAssembly memory
  ([memory.go](../wasm/internal/engine/memory.go#L35-L46)), is good while the
  host holds the `Value`, or during the callback that got it, and does not
  release it, close the runtime, or run script that grows, detaches or drops the
  buffer. A host that keeps bytes longer copies them, as
  [extend.go](../extend.go#L271-L284) says already.
- **`LeaseBytes() (BytesLease, bool)`** is for a host that needs the view
  longer, across script, Go collections or a close. Each call takes one
  `Hold()` on the owner
  ([memory.go](../wasm/internal/engine/memory.go#L87-L113)) and makes a
  `leaseState` with the bytes, a flag and `Drop`. Copies of the lease share
  it: the first `Release()` drops the hold, later ones do nothing, and
  `Bytes()` is nil from then on in every copy. Two leases are independent. The
  zero lease is safe. A host finishes with a slice before it releases the
  lease. A lease keeps the memory mapped; it does not promise a current view
  after `memory.grow` or a detach (`TestHeapOwnerBackedBufferLease`).
- **Charge.** Each handle records its bytes, updated when they grow or shrink. A
  store with several wrappers (`HostSized`, `SharedMemory`) counts once for each
  runtime.

### Statistics

A string of 24 bytes keeps a line of 128, and a minor collection does not look
at old objects again, so no one number is "the memory in use".
`rt.MemoryStats()` reports categories that do not overlap. They are updated on
slow paths alone.

| Name | What it counts |
|---|---|
| `LastMajorLiveBytes` | The live bytes: those of the objects the last major collection marked, the only exact count. |
| `OccupiedLineBytes` | Lines marked at the last collection, times their size. |
| `SmallAllocatedSinceGC` | Bytes bumped since, in blocks: no large objects, and not the unused end of the present block. |
| `LargeObjectBytes` | Large objects alive. |
| `CommittedHeapBytes` | Memory committed for chunks and large objects; not the resident set, which the system measures. |
| `ReservedAddressBytes` | Addresses reserved. |
| `GoExternalBytes` | Buffers and strings in Go's heap; part of Go's `HeapAlloc` too. |
| `NonGoExternalBytes` | External memory outside Go's heap. |
| `ChargeableGoStateBytes` | The runtime's Go structures that [memory.go](../internal/vm/memory.go) charges today and that are still in Go: closures' and functions' data, RegExp programs, `Map` tables, shapes, payloads. The bytecode of a shared `Program` is not charged ([memory.go](../internal/vm/memory.go#L674-L679), `TestHeapSharedProgramCharge`). |
| `CollectorMetaBytes` | Remembered set, card tables, record tables, `externTable`, root tables. |
| `BytesByKind` | By kind, at the last major collection. |
| `MinorGCs`, `MajorGCs`, `RemSetOverflowMajors`, `TotalPauseNs` | Collections and pauses. |
| Deferred bytes, by built-in | Allocated while a collection was [due and deferred](#go-code-and-the-collector). |

Benchmarks and `TestJITRetention` report every category, and sum only
`CommittedHeapBytes`, Go's `HeapAlloc` and `NonGoExternalBytes`, which do not
overlap. The peak resident set is measured apart.

### The memory limit

`WithMemoryLimit` stops walking the runtime
([memory.go](../internal/vm/memory.go#L394-L448)). It charges

```
charged = OccupiedLineBytes + SmallAllocatedSinceGC + LargeObjectBytes +
          GoExternalBytes + NonGoExternalBytes + ChargeableGoStateBytes - baseline
```

where `baseline` is what a new runtime has, so that built-ins do not use up the
script's limit (`TestHeapMemoryLimitExactCharge`).

- **One routine sets `limit`.** `reconcileLimit()` combines the block's end, the
  memory left and the next sample. It takes off what was consumed since the last
  time, handles a sample that is due first, computes in 64 bits, and stops at
  0:

  ```text
  available = blockEnd - cursor
  if limited:  available = min(available, remainingBudget)
  if sampling: available = min(available, bytesUntilSample - 1)
  limit = cursor + available
  ```

  The `- 1` makes a sample that falls on the last byte of an allocation take the
  slow path. It runs after each refill and collection, each change of the
  charge outside the blocks, and when sampling goes on or off. An allocation
  that is refused uses up no sample (`TestHeapCombinedAllocBounds`).
- **When `charged + need` is over the limit,** in `slowAlloc`, for a large
  object or for an external charge: with `noGC` at 0, run a major collection
  and check again before granting the request, then do what [dropped host
  values](#values-a-host-has-dropped) ask, and only then return
  `ErrMemoryLimit`.
- **With `noGC` above 0 the limit is not judged,** since the charge then
  counts garbage that nobody may collect. A critical section ends with
  `ErrNeedGC`. An unaudited frame gets its memory while the cage has room; the
  limit is judged at the first safepoint with `noGC` at 0, right after the
  frame has returned. Meanwhile three things give `ErrMemoryLimit` at once:
  - one request larger than the whole limit;
  - a full cage, which is twice the limit or 256 MiB (on 32-bit, chunks up to
    that sum);
  - more than the size of the cage in what lies outside it: `GoExternalBytes +
    NonGoExternalBytes + ChargeableGoStateBytes`. Without this,
    `[0].forEach(() => { for (;;) new ArrayBuffer(1 << 20) })` would take all
    of the machine's memory: a buffer leaves some hundred bytes in the cage,
    and the frame never returns (`TestHeapUnauditedReentry`).
- **Checks before large requests stay** (`reserveMemory`, `reserveElems`,
  `reserveBigInt`, `heldMeter`), so that one fails before the system runs out of
  memory or a 32-bit process of addresses.

**When `WithMemoryLimit` is switched over.** Under an unaudited built-in that
calls script, garbage has no bound but the cage:

```js
rows.map(r => JSON.stringify(work(r)).length)   // 100 KB of garbage a row
```

With a limit of 64 MiB the cage is full after some 2,500 rows, though less than
1 MiB is alive. Today the program runs, since the limit judges what is alive. So
**a runtime with a limit uses the new heap only when every built-in, slow path
and entry that can call script is audited.** A test holds that by the
call graph: none of them is left off the audited list
(`TestHeapAuditedBeforeLimit`).

*Until then* today's engine and today's limit stay in what is released: the
walk over the runtime ([memory.go](../internal/vm/memory.go#L394)) judges what
is alive. An engine has one width of `Value`, so the two cannot be mixed in
one build, and the new heap is not released before the audit is done. The
charge judges only in the spike, by the rules above. There a program like the
one shown can be stopped wrongly; it is known, and D1's row on deferred bytes
shows how much is left.

### Profiling and the inspector

Go's heap profile no longer sees JavaScript objects. The allocator does better.

- **Sampling** at random distances (Poisson), 512 KB on average for `pprof` or
  32 KB for DevTools, works through `limit`, so the fast path has no
  instruction more. Large objects and external bytes count towards the next
  sample. When one is due, the JavaScript frames are walked (`slowAlloc` has
  the metadata of inlined ones, as `abi.Context.ExitInlines`), and the stack,
  kind, constructor or shape, bytes and `Ref` are recorded; then the next
  distance is drawn. After each marking, samples of dead objects leave the "in
  use" figures.
- **`rt.WriteHeapProfile(w)`** writes `pprof`'s format, with `alloc_objects`,
  `alloc_space`, `inuse_objects` and `inuse_space` by JavaScript function and
  line, on the runtime's goroutine or at a safepoint. `quickjs.runtimes` and
  `quickjs.handles` may be registered as profiles of the process.
- **`rt.WriteHeapSnapshot`** and the inspector's
  [protocol](../inspector/protocol.go):

| Method | Does |
|---|---|
| `Runtime.getHeapUsage` | `usedSize`: lines, bump, large and external bytes; `totalSize`: committed and external bytes |
| `HeapProfiler.collectGarbage` | a major collection at the next safepoint |
| `HeapProfiler.startSampling`, `stopSampling`, `getSamplingProfile` | sampling as above, its result as `SamplingHeapProfile` |
| `HeapProfiler.takeHeapSnapshot` | at a safepoint, walks the heap, with the Go callers that hold each slot of `hostRoots`, and streams `addHeapSnapshotChunk` and `reportHeapSnapshotProgress` |
| `HeapProfiler.getObjectByHeapObjectId`, `getHeapObjectId` | from a snapshot's number to a remote object; the `Ref` does not change, and the inspector's table holds `vm.Root`s |

This needs work handed to the runtime's goroutine by `DebugPost` and
`DebugDrain`, and an inspector that does not turn the JIT off as
`WithDebugger()` does ([jit.go](../internal/vm/jit.go)).

### The mapping directory of 32-bit systems

`mappingDir`, sorted by address, keeps the original `[]byte` of every chunk,
large object and the immortal pages. It serves unmapping and the debug
verifier, which checks each `Ref` it meets; [ordinary
access](#how-go-code-reaches-the-heap) does not use it. A check:

1. refuses `Ref` 0, finds the entry, and refuses an address below its base
   *before* it subtracts, in unsigned 64 bits;
2. for an empty range asks `off <= len` and forms no element pointer;
3. for any other asks `off < len` and `extent <= len - off`, which cannot wrap
   as a sum could, and only then converts `off` to `int` and indexes the slice.

An entry leaves the directory before its memory is unmapped
(`TestHeap32BitMappingDir`).

### Moving objects

Moving objects out of sparse blocks waits until the collector has passed every
check of correctness, retention (`TestJITRetention`, live bytes, occupied lines,
Go's heap, peak resident set) and fragmentation without it.

### WebAssembly on the same heap (D13)

A store attached to a JavaScript runtime through `wasmjs` uses that runtime's
heap. That takes the place of the [walk](#webassembly-before-d13) and of
`rt.tracedRefs`: WebAssembly's structs are then small objects of the heap, and
a minor collection frees the young ones. Suspended stacks are then exact
roots, which is safe because the bridge and JavaScript take turns (`toJS`,
`toWasm`), and cycles through both engines can be collected. A `wasm.Runtime`
of its own runs several goroutines ([wasm.md](wasm.md)); for it D13 adds a
safepoint they all come to, or a barrier for each store, on top of
`internal/heap`.

---

## Acceptance tests

Each checks an exact result. "Step" says from which step of the
[spike](#the-steps) on it runs; *later* is after the decision.

| Test | What it shows | Step |
|---|---|---|
| `TestHeapBuildsEverywhere` | `internal/heap` builds and allocates on every target of CI, without the JIT's tag. | 10A |
| `TestHeap32BitSingleBase` | On 386 at `checkptr=2`, reads and writes in 300 chunks above and below the first, with Go collections between. | 10A |
| `TestHeap32BitMappingDir` | The debug check takes first and last valid offsets, high addresses and an empty range at the end; it refuses null, gaps, released chunks, one byte too many and a sum that wraps (`off=16, extent=0xfffffff8`). `TestLengthsPastAnInt32` passes with it. | later |
| `TestHeapCageExhaustion` | A full cage or a refused chunk gives `ErrMemoryLimit` and leaves existing objects intact. | 10A |
| `TestHeapDefaultReservation` | An unlimited runtime reserves 32 GiB, the 600th less, one refused address space half as much. | 10A |
| `TestHeapInitReservationFailure` | With a reservation refused at each size, and a setup that fails after one: no mapping leaks, `initErr` on the first operation, `Close` is safe. | 10B |
| `TestHeapMappingOwnerLiveness` | A runtime dropped during its last native call or borrowed read is not unmapped until that ends; an explicit close unmaps once; an abandoned runtime is unmapped in the end. | 10B |
| `TestHeapImmortalAcrossRuntimes` | Two runtimes on two goroutines compare, concatenate and collect with `""` and one-character strings; the pages stay read-only. | 10B |
| `TestHeapNaNBoxIngress` | Every bit pattern of a reserved tag that enters from a `DataView`, a typed array, WebAssembly or a host is a NaN. | 10B |
| `TestHeapLayoutOffsets` | Every offset of the layouts is the constant the emitters use. | 10B |
| `TestHeapValueArrayBoundsAndCards` | Stores of 65,535, 65,536 and 65,537 slots keep their last child through both collections; 1,021 slots lie in a block, 1,022 are a large object. | 10A |
| `TestHeapTruncatedStoreExtentAndLiveRange` | A long store cut to one element frees the removed children; objects put into holes nearby survive when it grows again, in place or in a new store. | 10A |
| `TestHeapSharedStoreDetachOnTruncate` | Of two arrays that share a literal's store, one is truncated: the other, and a fresh literal, still have the tail after both collections; the cut one grows with holes; an unshared one frees what it dropped. | 10B |
| `TestHeapOrdinaryWithPayload` | An `Intl.NumberFormat` and a host's object, ordinary by class, keep payload and properties across collections. | 10B |
| `TestHeapCaptureWords` | A template constant marks its record. An arrow made before `super()` in a derived constructor reads `this` through its cell after collections, and a captured variable beside it; so do two built-ins that share a cell. | 10B |
| `TestHeapUnitsKept` | A string that is not ASCII, matched before and after a collection, old or young when its units are made, reads the same units. | 10B |
| `TestHeapClosedCell` | A cell promoted while open and closed over a young object, at each place that closes cells, keeps it. | 10B |
| `TestHeapGeneratorCells` | A closure and a suspended generator share a variable across collections and resumptions. | 10B |
| `TestHeapRopeSurrogateBoundary` | A high and a low surrogate joined take 4 bytes and 2 units. | 10B |
| `TestHeapLOSRoutingAndMarking` | Objects of 8,192 and 8,200 bytes choose their space alike in an empty and in a nearly full block, alone and folded; each is charged once; a large one writes no line map, keeps its small child, and is freed once. | 10A |
| `TestHeapFoldedBlockBound` | Folded groups of four times 8,192 bytes, of exactly `maxBlockPayload`, of 8 more, of two times 6 KB, and in a broken-up block: all are made, as ordinary objects, each charged once. | 10C |
| `TestHeapRecycledInit` | A small buffer in a used hole reads zero, poisoned or not; an object there survives a collection at the first safepoint after it. | 10A |
| `TestHeapExternOwnerTrace` | A callback only a pending promise's reactions hold runs once after a collection. | 10B |
| `TestHeapExternDirectMajor` | The handle of an object that dies young is released once by a direct major collection, and its charge goes. | 10A |
| `TestHeapInventory` | Every type, variable and escaping func value that can hold a reference has a rule, and every field of type `uintptr`, `uint64` or `unsafe.Pointer` in packages vm, `jit`, `regexp` and `wasmjs` has an entry in the list by name. | 10B |
| `TestHeapRecordReuse` | A dropped shape's number, given to another, hits no cache and no compiled code filled before. | 10B |
| `TestHeapTouchAndWrite` | A record filled in steps, with a collection between any two, keeps each young reference. | 10B |
| `TestHeapRealmSwitch` | A calls B, a collection runs in B, back in A a native match writes `legacyRegExp`, A calls B, a minor collection runs: `RegExp.input` in A is right. | 10B |
| `TestHeapNumberOverAllocation` | With no object of a literal's shape alive, a major collection runs inside the literal's allocation, by handler, Go and native code: the object has its own shape and values. | 10B |
| `TestHeapHeldRealm` | A realm only a public `quickjs.Realm` holds, and the runtime's own while another runs for long, still work after major collections; the first goes when it is released. | 10B |
| `TestHeapConstructorRoot` | After all instances of a constructor are dropped and collected, a new one has the right layout. | 10B |
| `TestHeapDroppedRealm` | A major collection frees a dropped ShadowRealm's global object. | 10B |
| `TestHeapCodeCycleDropped` | Code that names its own caller's function is freed with it. | 10C |
| `TestHeapCallCacheReuse` | A site that calls a new function each turn, in the hole of the last, with a minor collection between, runs each one's own code. | 10B |
| `TestHeapShapeSideYoung` | For-in keys filled on a shape only old objects have survive a minor collection. | 10B |
| `TestNoReferenceInFuncValues` | No escaping func value captures a type that can hold a reference; a literal made in an inlined function is found. | 10B |
| `TestHeapFinallyCallback` | `pending.finally(cb)` with a collection before `pending` settles runs `cb` once, and the constructor is right. | 10B |
| `TestHeapResolverKeepsPromise` | `new Promise(r => resolve = r).then(cb)` with `resolve` the only root: `cb` runs once after collections. | 10B |
| `TestHeapThenableJob` | A thenable, its `then` and the promise survive when only a queued job holds them. | 10B |
| `TestHeapWaitAsync` | `Atomics.waitAsync`, notified from another goroutine after a collection, resolves its promise. | 10B |
| `TestHeapStaleStackSlot` | `g` leaves the only reference to X in a slot; after a collection Y takes X's lines; `h` covers the slot unwritten; after another one Y is intact. | 10B |
| `TestHeapOpenCellInNativeFrame` | Code entered at a loop, with a captured variable assigned in it, keeps that variable's object across a collection and after the function ends. | 10C |
| `TestHeapSavedRegisters` | Registers of every kind, with each tag's pattern as a 64-bit integer, are right after a call of Go that collects, by each of the routines that save them; a later interpreter frame over the slots is collected without a visit. | 10C |
| `TestHeapContextFields` | Every field of the native context's two structures has a kind, and after a collection none holds a reference that was no root. | 10C |
| `TestHeapExitMakesObjects` | An exit that makes three unmade objects just below the trigger collects before or after, never between; an unmade object's word and a `Ref` below 64 Ki in the exit's description are read as what they are. | 10C |
| `TestHeapInlinedCalleeInExit` | Code inlines K, read from `o.f`; the inlined body sets `o.f = null`, a call in it collects, and the code leaves by an exit: K's frame is made and K runs to its end. | 10C |
| `TestHeapRunningCodeGuards` | A loop compares with a shape only its code names; a call of Go without a frame collects, and the shape's number would be free for another layout: an object of that layout is not taken for the first. | 10C |
| `TestHeapRetiredCodeExit` | Code with K inlined waits for a native callee, which breaks a dependency and drops K; the exit it returns to reserves room for unmade objects and collects: K's frame is made and runs to its end. The same when the template has newer code by then. | 10C |
| `TestHeapTypedCodeUsers` | Typed code whose closures died, their places taken by others, is not compiled again for these. | 10C |
| `TestHeapRawWordsNeverDecode` | Optimized and typed code spills every tag's pattern as float64 and int64; an interpreter frame over these slots is collected without a visit. | 10C |
| `TestHeapStackHighWater` | A caller's registers past its callee's frame, written after a collection in the callee, are cleared by the next that finds them dead. In native code (10C): X, an operand behind the frame of one call of Go, is dropped after a collection in it; a call with fewer operands collects; an interpreter window covers the slot unwritten; the third collection does not visit it. | 10B |
| `TestHeapDerivedPointerSafepoint` | A store through an interior address after a collection reaches the right object. | 10C |
| `TestHeapUnauditedReentry` | An unaudited built-in calls script that allocates past the trigger: no collection until it returns, its locals intact, the deferred bytes counted. Past the limit with garbage alone it goes on; with live data the error comes when it has returned, and at once with a full cage or with buffers of more than the cage's size, from a loop that never returns. | 10B |
| `TestHeapEntriesFromAnyGoroutine` | While script runs in unaudited built-ins, other goroutines call every entry marked *any goroutine*, under the race detector: `noGC` is 0 at the end, and no such entry reads the heap. | 10B |
| `TestHeapHostEntryLocals` | `Call` with a map and a large slice, `Set` through a setter, and a Go iterator of pairs, each past the trigger, give the script intact values. | 10B |
| `TestHeapNoGCAtMemoryLimit` | At the limit with nothing to free, a critical section ends and `ErrMemoryLimit` comes back. | 10B |
| `TestHeapMatcherPoll` | A long match with a debugger and a memory limit runs no script and no collection until it ends, and stops when its context is cancelled. | later |
| `TestHeapRememberedRearm` | The second young child stored in an old object survives the second minor collection. | 10A |
| `TestHeapDirtyMultipleCards` | Two writes to different cards of an old store in one cycle keep both children. | 10A |
| `TestHeapElementBarrierCards` | The same where the second write finds the store logged, through Go, the handlers of both architectures and the JIT. | 10A |
| `TestHeapArrayMixedEdgesAndCards` | On an old array of 1,024 elements an indexed, a named and a symbol property written in one cycle, in any order and with a new store, all survive, with one scan of each owner. | 10A |
| `TestHeapSmallAndCardedStores` | In stores of 1, 511, 512 and 513 slots a child in the last slot survives, by a single and by a range write, twice over, with one scan. | 10A |
| `TestHeapRemSetOverflow` | With room for one entry, writes to two old objects keep both children; the next collection is a major one and counted, waits for the end of a critical section, and the cycle after is normal; for native and Go barriers. | 10A |
| `TestHeapCollectionTriggers` | Allocation, large objects and external bytes each start a minor collection at the trigger, and growth a major one. | 10A |
| `TestHeapMajorColorReset` | With header-like bytes in the stale end of a line, two major collections in a row, each dropping another root, count and free exactly. | 10A |
| `TestHeapRememberedCycle` | A self-loop, two remembered objects that name each other and a shared child: one scan of each owner; replaced children too. | 10A |
| `TestHeapWeakMapOldKeyYoungValue` | An old map and an old key keep a young value `{answer: 42}`. | 10B |
| `TestHeapEphemeronFixedPoint` | `m1.set(a, b); m2.set(b, {answer: 42})` gives 42 in either order of the maps. | 10B |
| `TestHeapWeakMapDropped` | A key that outlives a `WeakMap` does not keep its values. | 10B |
| `TestHeapFinalizationStrongHolding` | A young held value of an old registry that reaches the target keeps it, and nothing is queued; an independent one is delivered once when the target dies. | 10B |
| `TestHeapLargeMapOneInsert` | After one insertion into an old `Map` of a million entries a minor collection reads one card, by count. | 10B |
| `TestHeapPanicBelowScript` | A host function panics below script with `noGC` raised: no collection and no script after it, one unmap at the outermost exit. The same when the panic leaves a nested entry whose host recovers it and returns into script; when it comes from the collector inside `Value.String()`; and for `runtime.Goexit`. | 10B |
| `TestHeapWasmMemoryDropped` | A `WebAssembly.Memory` that script drops, with and without a resizable buffer taken from it, is collected with its mapping before the runtime closes; one whose buffer alone is kept detaches it when it grows. | later |
| `TestHeapWasmInstanceCycle` | 1,000 instances, one after another, each with 1 MiB of memory and an import whose closure uses the instance, each dropped: mapped memory never passes 64 MiB, and in the end no instance is left. The same for a `Global`, a `Table`, a struct and a caught exception that lead back to themselves. The runtime stays open. | later |
| `TestHeapWasmRefsTraced` | An object that only a frame's slot, a table, a global, an element segment, a struct, an array or an exception of WebAssembly holds survives a major collection in every host call, with interpreter and native code, and during a suspended call. | later |
| `TestHeapWasmSuspendingFunction` | An instance is all that script keeps; the `WebAssembly.Suspending` given as its import is collected; the import still calls its function. | later |
| `TestHeapPanicBelowWasm` | A host function under a WebAssembly import panics with an `error`, which the WebAssembly engine recovers: the runtime is closed and the script outside does not go on. | later |
| `TestHeapBrokenHeapClose` | After a panic in the collector, `Close` unmaps without a snapshot and public values answer without a fault. | 10B |
| `TestHeapRootSlotGeneration` | A released twice through copies, its slot given to B, A's late cleanup delivered: B keeps identity and properties through a major collection. | 10B |
| `TestHeapHostRootCycle` | After `Release()` or `Close()` the slot and the Go closure of a host's cycle are collected. | 10B |
| `TestHeapDroppedHostValues` | `Eval` a thousand times under a limit of 64 MB, each 1 MiB result dropped, succeeds, also when a Go collection ran just before the drop, and with 60 of 64 MiB live; without a limit the heap stays bounded. | 10B |
| `TestHeapLimitWorkBound` | A script that holds 99% of its limit and allocates is stopped after at most four forced collections; one that holds 90% goes on, with at most four for each 1/32 allocated; one that peaks at 98% ten times, with a major collection at 10% between, goes on. | 10B |
| `TestHeapCallbackArgumentBlock` | An argument a host keeps after the callback stays valid; when it is dropped, every slot of the block goes. | 10B |
| `TestHeapWeakAtomReuse` | A dynamic key made, dropped, collected, and made again among others of its size has its exact text, differs from a colliding one, and leaves another object's key alone. | 10B |
| `TestHeapTempAtomRoot` | `JSON.stringify` of a proxy with a key found nowhere else, or of an object whose getter deletes its property, gives the exact key and value across a major collection in the trap. | 10B |
| `TestHeapCompileJobRoots` | Collections during background compiles, under the race detector: every reference in installed code was on its job's list. | 10C |
| `TestHeapReplayDeterministic` | One recording replayed twice gives the same collections, live bytes and lines. | 10A |
| `TestHeapDeferredCloseAllEntries` | A getter that closes the runtime, reached by `Get`, `Set` or a nested callback without an `Eval`: `ErrClosed`, one unmap before the outermost return, values kept outside still read, a second `Close` does nothing. | later |
| `TestHeapClosePrimitiveEquality` | Equal strings and large BigInts made apart are equal and convert after `Close`; so do copies, and identities across runtimes. | later |
| `TestHeapSliceRetentionRatio` | A tiny substring that survives lets its large parent go. | later |
| `TestHeapInlineBufferPromotion` | After a callback calls `Value.Bytes()`, its slice sees the next native write. | later |
| `TestHeapOwnerBackedBufferLease` | Two leases on WebAssembly memory, one copied and both copies released: one hold is left and its writes are seen; the other released twice: no hold, one cleanup. The same after `Close`. | later |
| `TestHeapSharedProgramCharge` | A `Program` shared by two runtimes with limits is not charged; each one's closures are. | later |
| `TestHeapMemoryLimitExactCharge` | With 1.5 MiB left, a large object of 1 MiB takes 1 and starts no collection; using up the rest inside a block does. | later |
| `TestHeapAuditedBeforeLimit` | By the call graph, no built-in, slow path or entry that can call script is off the audited list. | later |
| `TestHeapCombinedAllocBounds` | With limit and sampling on in either order, equal distances, a sample on the last byte and a charge from outside: the sample is at the exact place and the limit holds. | later |

---

## Appendix: inventory of references outside the heap

The tables come from a program that type-checks the module and lists every
struct field, named type, package variable and func value whose type can
reach a `Value`, `*Object`, `*String`, `*Symbol`, `*BigInt` or `*closure`,
directly or through another listed type. It ran for windows/amd64 (plain, and
with the JIT and WebAssembly), linux/amd64 and linux/386, and with the JIT for
linux/arm64 and darwin/arm64. The list of the full windows/amd64 build contains
all the others; one array is an entry shorter on 386. Test files are not in it.
`TestHeapInventory` runs the program and fails when a type, a variable or an
escaping func value has no rule.

A type does not show that a `uintptr` or a `uint64` holds an object's address,
and the JIT keeps most of its addresses in such fields. So the tables of
addresses outside package vm were made by hand, and the test holds them by
name: it keeps a list, `structure.field: rule`, of every field of type
`uintptr`, `uint64` or `unsafe.Pointer`, and of arrays, slices and maps of
these, in `internal/vm`, `internal/jit` with the packages below it,
`internal/regexp` and `wasm/wasmjs`: some 1,100 today. A field that is not in
the list fails the test, and so does an entry whose field is gone. *None: a
code address, a stack address, a size* or *a bit set* is an allowed rule, but
somebody has to write it. The list is read when it changes; no test can say
that a rule in it is true. The debug walk over the Go structures ([heap
verifier](#checking-the-collector)) uses it to know which words to check.

The [rules](#references-outside-the-heap) are explained above. *Immortal*
means that the value becomes a constant `Ref`, *gone* that the structure is
not needed any more, *none* that it holds no reference of the heap, *none:
names of records* that it holds Go pointers to the structures of
[records](#records) and tests `dead` before it uses one. "10B" says what the
interpreter's milestone needs: *yes*, converted then; *behind handles*, kept
in Go and traced through a handle; *10C*, with the JIT; *no*, not run by the
spike.

### Objects, functions, cells and strings

| Structures | What they hold | Rule | Who records a write | 10B |
|---|---|---|---|---|
| `Object`, `arrayObject`, `arrayExtObject`, `extObject`, `literalObject`, `literalObject1`, `literalObject2`, `wideLiteral`, `largeLiteralObject`, `recordBlock`, `arrayExt`, `extElems`, `objectExt`, `valsHeader` ([vm_object.go](../internal/vm/vm_object.go#L247)); `dateObject` ([builtins_date.go](../internal/vm/builtins_date.go#L71)) | property values, elements, the shape | heap | the barrier | yes |
| `Value` ([value.go](../internal/vm/value.go#L82)) | a tagged word | the 8-byte value itself: the rule of whatever holds it | — | yes |
| `ordElems`, `ordElemsFirst` ([ordelems.go](../internal/vm/ordelems.go#L73)); `accessor` ([vm_object.go](../internal/vm/vm_object.go#L88)) | values under index keys; a getter and a setter | heap (`RecordWord`, `Accessor`) | the barrier | yes |
| `closure`, `jitTemplate`, `upvalue`, `thisBinding` ([runtime.go](../internal/vm/runtime.go#L964)); `jitCellRoom` ([jit_ssa.go](../internal/vm/jit_ssa.go#L3463)); `funcObject`, `funcData`, `funcClass`, `funcExtra`, `funcRare`, `boundExtra`, `scriptFuncObject`, `scriptFuncObject1`, `scriptFuncObject2`, `scriptFuncObject3`, `scriptFuncObject4`, `scriptFuncObject5`, `scriptFuncObject9`, `scriptFuncObject13`, `scriptFuncObject17`, `arrowFuncObject`, `arrowFuncObject1`, `arrowFuncObject2` ([vm_object.go](../internal/vm/vm_object.go#L1138)); `scriptFuncObject1v`, `scriptFuncObject2v`, `arrowFuncObject1v`, `arrowFuncObject2v`, `arrowFuncObject3v` ([byvalue.go](../internal/vm/byvalue.go#L17)) | captures, `this`, the class fields, bound arguments | heap (function, `FuncExtra`, `Cell`) | the barrier | yes |
| `String` ([string.go](../internal/vm/string.go#L30)) | rope children, cached units | heap (string kinds) | the barrier, on flattening | yes: flat, rope and external strings |
| `strTail`, `strTailBuf`, `strPrefix` ([strappend.go](../internal/vm/strappend.go#L62)); `jitBuilderTail` ([jit_builder.go](../internal/vm/jit_builder.go#L36)) | a string and its growing buffer | heap (`BuilderString`, `PrefixString`) | the barrier | behind `ExternString` |
| `Symbol` ([string.go](../internal/vm/string.go#L1611)) | its values in weak maps, its atom | heap | none: nothing in it changes after it is made | yes |
| `matchBlock` ([regexpresult.go](../internal/vm/regexpresult.go#L29)); `matchResultObject`, `matchResult1Object`, `matchResult2Object`, `matchResult3Object`, `matchResult4Object`, `matchResultNObject` ([vm_object.go](../internal/vm/vm_object.go#L1025)); `rxArrBlock`, `rxStrSlot`, `jitRxStrBlock` ([jit_regexpglue.go](../internal/vm/jit_regexpglue.go#L92)); `jitNumberBlock` ([jit_ssa.go](../internal/vm/jit_ssa.go#L5734)); `jitStr16`, `jitStr32`, `jitStr48`, `jitStr64`, `jitStr80`, `jitStr128` ([jit_stringroutines.go](../internal/vm/jit_stringroutines.go#L43)) | an array or a string made with its parts in one Go allocation | heap: a folded reservation of ordinary objects | as each object | the string blocks go; match results stay behind handles |

### State of an exotic object: payloads

| Structures | What they hold | Rule | Who records a write | 10B |
|---|---|---|---|---|
| `argumentsObject`, `argumentsObject0`, `forInObject`, `iterObject` ([iterate.go](../internal/vm/iterate.go#L1152)); `errorObject` ([vm_object.go](../internal/vm/vm_object.go#L918)); `generatorObject`, `generatorVals`, `generatorLoop`, `generatorLoopVals`, `asyncObject`, `asyncVals` ([generator.go](../internal/vm/generator.go#L272)); `helperObject` ([builtins_iterhelper.go](../internal/vm/builtins_iterhelper.go#L127)); `promiseObject` ([promise.go](../internal/vm/promise.go#L162)); `regexpObject` ([builtins_regexp.go](../internal/vm/builtins_regexp.go#L220)); `usingScope` ([reg_using.go](../internal/vm/reg_using.go#L15)) | an object and its state in one Go allocation | the object becomes heap, the state stays a payload | the two rows below | behind handles |
| `promiseData`, `reaction`, `promiseCapability`, `resolvingPair` ([promise.go](../internal/vm/promise.go#L24)) | a result, the reactions, the resolving functions | payload; `resolvingPair` becomes one heap `Cell` both functions capture: the promise, or undefined once settled | `rememberOwner(promise)` | yes |
| `generator`, `genSaved`, `genRare`, `asyncRequest` ([generator.go](../internal/vm/generator.go#L46)) | the register file of a suspended frame, its cells, its queue | payload | a suspension logs the generator; a running generator's registers are on the value stack | yes |
| `jsMap`, `mapEntry`, `mapIterData` ([builtins_map.go](../internal/vm/builtins_map.go#L53)) | the entries | payload; the entries are a carded `ValueArray` it names | the element barrier | yes |
| `weakMapRefs`, `weakMapFirst`, `weakMapMore`, `weakMapEntry`, `weakMapDeath`, `weakKey`, `weakKeys` ([weakmap.go](../internal/vm/weakmap.go#L118)) | a key's values in weak maps | gone: entries live in the map's own `EphemeronTable` | the element barrier, on the table | yes |
| `weakRefData`, `finalizationData`, `finalizationCell` ([builtins_weak.go](../internal/vm/builtins_weak.go#L13)); `weakTarget`, `pendingCleanup` ([weak.go](../internal/vm/weak.go#L38)) | targets, tokens, held values, the callback | payload, targets and tokens weak | `rememberOwner(registry)` | behind handles |
| `proxyData` ([builtins_proxy.go](../internal/vm/builtins_proxy.go#L16)); `dataViewData` ([builtins_dataview.go](../internal/vm/builtins_dataview.go#L21)); `typedArrayData` ([builtins_typedarray.go](../internal/vm/builtins_typedarray.go#L133)); `stringIterData` ([builtins_string.go](../internal/vm/builtins_string.go#L922)); `arrayIterData` ([builtins.go](../internal/vm/builtins.go#L2275)); `arrayLike` ([arraylike.go](../internal/vm/arraylike.go#L29)); `iterState`, `forInState`, `argumentsData` ([iterate.go](../internal/vm/iterate.go#L26)); `iterHelperData`, `wrapData`, `concatItem` ([builtins_iterhelper.go](../internal/vm/builtins_iterhelper.go#L41)); `zipState`, `zipIter` ([builtins_iterzip.go](../internal/vm/builtins_iterzip.go#L33)); `regExpStringIterData`, `subject` ([regexp_abstract.go](../internal/vm/regexp_abstract.go#L1363)); `segmentsData`, `segmentIterData` ([intlsegment.go](../internal/vm/intlsegment.go#L20)) | a target, a buffer, a string, an iterator's position | payload | `rememberOwner(object)` | behind handles |
| `regexpData`, `regexpAnnex`, `groupsLayout` ([builtins_regexp.go](../internal/vm/builtins_regexp.go#L23)) | the last match's source, the layout of its groups | payload | `rememberOwner(regexp)` | behind handles |
| `dateTimeFormat` ([intldatetime.go](../internal/vm/intldatetime.go#L21)); `numberOptions` ([intlnumber.go](../internal/vm/intlnumber.go#L11)); `pluralOptions`, `collatorOptions` ([intlmisc.go](../internal/vm/intlmisc.go#L176)) | the bound `format` or `compare` function | payload | `rememberOwner(formatter)` | behind handles |
| `disposableStackData`, `disposeCapability`, `disposableResource` ([builtins_dispose.go](../internal/vm/builtins_dispose.go#L31)); `disposeWalk` ([reg_using.go](../internal/vm/reg_using.go#L26)) | resources and their methods, a completion | payload; of a running `using` scope, a root through its frame | `rememberOwner(stack)` | behind handles |
| `errorDetails` ([runtime.go](../internal/vm/runtime.go#L1136)); `stackTrace`, `stackFrame` ([stacktrace.go](../internal/vm/stacktrace.go#L65)); `callSite` ([callsite.go](../internal/vm/callsite.go#L11)) | the frames an error was made in: callees and `this` values | payload | `rememberOwner(error)` | behind handles |
| `privateMethods`, `privateMethod` ([private.go](../internal/vm/private.go#L59)); `shadowRealmData` ([shadowrealm.go](../internal/vm/shadowrealm.go#L19)) | methods; the realm | payload | `rememberOwner(object)` | behind handles |
| `fromAsyncState` ([builtins_fromasync.go](../internal/vm/builtins_fromasync.go#L16)) | `Array.fromAsync` between two awaits | payload of its continuation functions | `rememberOwner(function)` | behind handles |
| `hostBuffer` ([host_hooks.go](../internal/vm/host_hooks.go#L22)); `sharedHost` ([host_hooks_shared.go](../internal/vm/host_hooks_shared.go#L29)); `hostIter` ([host.go](../internal/vm/host.go#L278)) | Go data of a host | payload; opaque, holds public values only | none | behind handles |

### Shapes and their sides

| Structures | What they hold | Rule | Who records a write | 10B |
|---|---|---|---|---|
| `shape` ([vm_shape.go](../internal/vm/vm_shape.go#L57)) | the prototype, the parent, the transitions | record; the prototype and the parent strong, the transitions swept | the functions that make a shape or a transition | yes |
| `shapeSide`, `protoInfo`, `protoCell`, `forInKeys` ([vm_shape.go](../internal/vm/vm_shape.go#L261)); `jsonLayout` ([builtins_json_elements.go](../internal/vm/builtins_json_elements.go#L216)); `spreadLayouts` ([spreadshape.go](../internal/vm/spreadshape.go#L51)); `elemsWatch`, `insideDeps` ([jit_deps.go](../internal/vm/jit_deps.go#L199)) | for-in keys, the prototype's users, layouts made from this one | part of the shape's record: `forIn`, `recNames`, `roots`, `elems` strong; `info.users`, `info.up`, `spread`, `json` swept | the functions that fill a side | yes |
| `programTable`, `programSites` ([rerun.go](../internal/vm/rerun.go#L54)); `literalRoots`, `siteHeld`, `siteSampleOf` ([literalkeys.go](../internal/vm/literalkeys.go#L83)) | the first shapes of literals | part of the record of `Object.prototype`'s shape, swept | the site that learns | yes |
| `shapeTree` ([vm_shape.go](../internal/vm/vm_shape.go#L485)); `shapeEdgeKey`, `sweepWalk`, `item` ([shapebudget.go](../internal/vm/shapebudget.go#L110)) | the table of shapes; `keyed`, the object a keyed store is adding to | the table is weak; `keyed` cleared | the maker of a shape | yes |
| `globalCells`, `globalCell` ([jit_globalcells.go](../internal/vm/jit_globalcells.go#L43)) | the value of a constant global | part of the global object's shape's record; `value` strong | Go, which alone writes a constant global | yes |

### Templates and inline caches

| Structures | What they hold | Rule | Who records a write | 10B |
|---|---|---|---|---|
| `closureCode` ([runtime.go](../internal/vm/runtime.go#L863)); `templateSites` ([freshcode.go](../internal/vm/freshcode.go#L34)) | constants, the environment object, tagged-template objects | record: `consts`, `env`, `objects` strong | the maker of the template | yes |
| `propCache`, `propPoly`, `megaSite`, `megaEntry`, `deepAdd` ([vm_shape.go](../internal/vm/vm_shape.go#L1709)); `propSeen` ([jit_ssa.go](../internal/vm/jit_ssa.go#L1321)); `initCache` ([native_init.go](../internal/vm/native_init.go#L40)); `regCallCache` ([reg_call.go](../internal/vm/reg_call.go#L586)); `regCallSeen`, `regCallKeep` ([reg_caches.go](../internal/vm/reg_caches.go#L110)) | shapes, prototypes, holders, callees, a `this` | swept: an entry goes when anything it names is dead | the slow path that fills an entry | yes |
| `arrayRoom` ([arrayroom.go](../internal/vm/arrayroom.go#L43)) | a sample array, for the room of the next | swept | the slow path | yes |
| `regCode` ([reg_run.go](../internal/vm/reg_run.go#L28)); `regLeafOp` ([reg_call.go](../internal/vm/reg_call.go#L1011)); `fwdArg` ([native_init.go](../internal/vm/native_init.go#L85)) | constants of a body answered without a frame | part of the template's record, strong | the maker of the code | yes |
| `regTypedCode` ([reg_typed.go](../internal/vm/reg_typed.go#L383)); `asmHeap` ([reg_typed_ops.go](../internal/vm/reg_typed_ops.go#L947)) | the asm.js heap's view and the linked closure | swept; the closure owns the heap | the link | behind handles |

### Realms and modules

| Structures | What they hold | Rule | Who records a write | 10B |
|---|---|---|---|---|
| `Realm`, `intrinsics` ([runtime.go](../internal/vm/runtime.go#L470)); `namedIntrinsic` ([realm.go](../internal/vm/realm.go#L42)); `builtinProp` ([builtins_regexp.go](../internal/vm/builtins_regexp.go#L1274)); `jitRealmFields` ([jit.go](../internal/vm/jit.go#L782)); `legacyRegExpStatics` ([builtins_regexp_legacy.go](../internal/vm/builtins_regexp_legacy.go#L19)) | see the table of fields below | record | `touch(realm)` in Go; the running realm is scanned at every collection, so native code records nothing | yes |
| `realmTables`, `turnCaches`, `turnKeep` ([realm_caches.go](../internal/vm/realm_caches.go#L56)); `sharedEntry`, `sharedCache`, `megaOwn`, `deepAdds` ([vm_shape.go](../internal/vm/vm_shape.go#L2144)); `hasEntry`, `hasCache` ([reg_in.go](../internal/vm/reg_in.go#L46)); `primEntry`, `primAbsentEntry` ([vm_property.go](../internal/vm/vm_property.go#L313)); `instanceOfEntry` ([instanceof.go](../internal/vm/instanceof.go#L25)); `forInChain` ([forincursor.go](../internal/vm/forincursor.go#L94)); `genIterationCache` ([iterate.go](../internal/vm/iterate.go#L865)); `keyOrderAtoms` ([keyorder.go](../internal/vm/keyorder.go#L300)); `megaTables` ([jit_ssa.go](../internal/vm/jit_ssa.go#L835)); `jsonHints` ([builtins_json_parse.go](../internal/vm/builtins_json_parse.go#L113)) | shapes, prototypes, holders | swept | the slow path that fills an entry | yes |
| `Module` ([module.go](../internal/vm/module.go#L42)); `deferredModule` ([deferred.go](../internal/vm/deferred.go#L31)); `exportBinding`, `exportRequest` ([moduleresolve.go](../internal/vm/moduleresolve.go#L54)); `HostModule` ([host_hooks_modules.go](../internal/vm/host_hooks_modules.go#L19)); `NativeExport` ([host.go](../internal/vm/host.go#L17)) | the environment, the namespaces, the promise of an evaluation, an error | record: strong, reached from its realm, its importers, a namespace object | the module functions | yes |
| `fetchCall`, `fetchResult`, `graphFetch`, `moduleFetch`, `resultQueue` ([modulefetch.go](../internal/vm/modulefetch.go#L61)) | the modules of a graph being loaded | root while the fetch runs | scanned whole | no |

### Execution

| Structures | What they hold | Rule | Who records a write | 10B |
|---|---|---|---|---|
| `Runtime`, `runtimeTail`, `wellKnownSymbols` ([runtime.go](../internal/vm/runtime.go#L24)); `jitFields` ([jit.go](../internal/vm/jit.go#L80)); `atomTable`, `atomEntry`, `atomBase` ([atom.go](../internal/vm/atom.go#L129)); `weakMapRegistry` ([weakmap.go](../internal/vm/weakmap.go#L526)) | see the table of fields below | per field | per field | yes |
| `frame` ([runtime.go](../internal/vm/runtime.go#L1003)); `regState` ([reg_run.go](../internal/vm/reg_run.go#L203)); `nativeCtx`, `nativeTypedCtx` ([native_ctx.go](../internal/vm/native_ctx.go#L23)); `typedRun` ([reg_typed.go](../internal/vm/reg_typed.go#L85)); `regExtra` ([reg_tail.go](../internal/vm/reg_tail.go#L518)); `tailCall` ([vm_call_run.go](../internal/vm/vm_call_run.go#L23)); `regHeld` ([reg_call.go](../internal/vm/reg_call.go#L1085)); `regCallback` ([callback.go](../internal/vm/callback.go#L21)); `resumeResult`, `suspendSignal` ([generator.go](../internal/vm/generator.go#L359)) | the closure, `this`, arguments, open cells of a running frame | root up to the running depth, cleared past it | scanned whole | yes |
| `job` ([promise.go](../internal/vm/promise.go#L434)) | what a microtask runs and its values | root: the part of the queue added since the last collection | the queue's own mark | yes |
| `hostJob`, `hostQueue`, `HostWork` ([hostjobs.go](../internal/vm/hostjobs.go#L21)) | a Go function a host posted, its async context | root: the context; the function holds public values only | the queue's own mark | yes |
| `Thrown`, `thrownFrame` ([runtime.go](../internal/vm/runtime.go#L1119)) | the thrown value | inside the engine scoped; what reaches a host holds a `vm.Root` | the thrower | yes |
| `cleanupQueue` ([weak.go](../internal/vm/weak.go#L103)) | registries with cleanups due | root until delivered | the collector | behind handles |
| `jitCallFeed`, `jitCallTarget`, `jitFeedEntry` ([jit_callfeed.go](../internal/vm/jit_callfeed.go#L86)) | callees a call site has met | swept | the counting call path | 10C |

### Values of one Go call

| Structures | What they hold | Rule | Who records a write | 10B |
|---|---|---|---|---|
| `Property`, `ownProp` ([vm_object.go](../internal/vm/vm_object.go#L101)); `arrayOut` ([arrayspecies.go](../internal/vm/arrayspecies.go#L35)); `jsonEncoder`, `jsonReviver` ([builtins_json.go](../internal/vm/builtins_json.go#L178)); `jsonParser`, `jsonRecord`, `jsonState` ([builtins_json_parse.go](../internal/vm/builtins_json_parse.go#L19)); `jsonIndexed` ([ordelems.go](../internal/vm/ordelems.go#L841)); `setRecord`, `keysCursor` ([builtins_setops.go](../internal/vm/builtins_setops.go#L20)); `propDesc` ([define.go](../internal/vm/define.go#L17)); `keyAtom`, `propertyName`, `numberStringEntry` ([convert.go](../internal/vm/convert.go#L355)); `typedSource` ([builtins_typedarray_iter.go](../internal/vm/builtins_typedarray_iter.go#L21)); `sorter` ([sort.go](../internal/vm/sort.go#L29)); `captureReplacement` ([regexpreplace.go](../internal/vm/regexpreplace.go#L719)); `dictKeys` ([forincursor.go](../internal/vm/forincursor.go#L139)); `field` ([builtins_date.go](../internal/vm/builtins_date.go#L239)) | the operands of a built-in between two calls of script | scoped; what a runtime keeps of them for the next call is cleared | the scope | as each built-in is audited |
| `caseMemo` ([casetables.go](../internal/vm/casetables.go#L68)); `concatMemo`, `joinRecent` ([concatmemo.go](../internal/vm/concatmemo.go#L35)); `pairMemo`, `pairRecent` ([concatpair.go](../internal/vm/concatpair.go#L38)) | strings made before | swept; the address pairs of `joinRecent` and `pairRecent` cleared | the memo | yes |
| `regexpSpare` ([builtins_regexp.go](../internal/vm/builtins_regexp.go#L118)); `regexpLeaf` ([regexpleaf.go](../internal/vm/regexpleaf.go#L116)); `replaceDead` ([regexpdead.go](../internal/vm/regexpdead.go#L74)); `execReuseCall`, `execReuseEntry`, `execReuseTable` ([regexpreuse.go](../internal/vm/regexpreuse.go#L93)) | match results a call may write again | cleared | none needed | behind handles |
| `serializer`, `deserializer`, `Serialized`, `snode`, `Codec` ([serialize.go](../internal/vm/serialize.go#L173)) | the graph of a structured clone; a `*BigInt` in the result | scoped; the result copies a BigInt's words | the scope | behind handles |
| `bigFreeList` ([bigint.go](../internal/vm/bigint.go#L136)); `memoryMeter` ([memory.go](../internal/vm/memory.go#L40)) | spare BigInts; the walk of the memory limit | gone | — | yes |
| `heldMeter` ([memory.go](../internal/vm/memory.go#L215)); `testConfig` ([init.go](../internal/vm/init.go#L64)) | the runtime, for what a builder has reserved; the switches of a test | none | — | yes |
| `temporalKind` ([temporal.go](../internal/vm/temporal.go#L41)) | a prototype of the realm | scoped, while the realm is made; later calls read the realm | the realm | behind handles |
| `breakpoint`, `debugState`, `DebugPause`, `DebugFrame`, `DebugBinding`, `DebugScope` ([debug.go](../internal/vm/debug.go#L95)); `debugInbox`, `DebugInternal`, `DebugProperty` ([debug_remote.go](../internal/vm/debug_remote.go#L19)); `HostFrame` ([host_hooks.go](../internal/vm/host_hooks.go#L149)) | the frames and values of a paused runtime | scoped to the pause; the inspector keeps `vm.Root`s | the scope | no: the spike runs without a debugger |
| `gcYieldState`, `gcYieldAutoState` ([writebarrier.go](../internal/vm/writebarrier.go#L47)); `sourceMaps` ([sourcemap.go](../internal/vm/sourcemap.go#L30)); `ApartHeap` ([shapeapart.go](../internal/vm/shapeapart.go#L166)); `nativeTable` ([native_ctx.go](../internal/vm/native_ctx.go#L421)) | functions of a host or a test, code addresses | none | — | yes |

### Code of the JIT

| Structures | What they hold | Rule | Who records a write | 10B |
|---|---|---|---|---|
| `jitRegEntry` ([jit_native.go](../internal/vm/jit_native.go#L36)); `jitEntry`, `jitCodeFields`, `jitKey`, `jitLink`, `jitHintSlot`, `jitVictim` ([jit.go](../internal/vm/jit.go#L1212)); `jitLowering`, `jitRetired` ([jit_ssa.go](../internal/vm/jit_ssa.go#L5815)); `jitLowered` ([jit_elem.go](../internal/vm/jit_elem.go#L415)); `jitSiteDeopt` ([jit_tier.go](../internal/vm/jit_tier.go#L1847)); `jitLazyPatch` ([jit_walkscan.go](../internal/vm/jit_walkscan.go#L250)); `jitDeps`, `jitDepCode` ([jit_deps.go](../internal/vm/jit_deps.go#L40)) | compiled code: the objects, cells and shapes it names | record: the constants in its code strong, what it only compares swept with the code invalidated | the install | 10C |
| `jitLearned` ([jit_osr.go](../internal/vm/jit_osr.go#L16)); `jitLiteral`, `jitPolySite`, `jitDeepRead`, `jitDeepAdd`, `jitDeepSeen`, `jitMissed`, `jitInline`, `jitTarget`, `jitPoolSource`, `jitHeld`, `jitHeldEntry` ([jit_ssa.go](../internal/vm/jit_ssa.go#L1628)); `jitAccessorCase` ([jit_accessor.go](../internal/vm/jit_accessor.go#L17)); `jitGenStep`, `jitGenMake` ([jit_genstep.go](../internal/vm/jit_genstep.go#L41)); `jitStepResult` ([jit_native.go](../internal/vm/jit_native.go#L5053)); `jitViaLeaf`, `jitCmpCache` ([jit_gostub.go](../internal/vm/jit_gostub.go#L1127)); `jitWeakObj`, `jitWeakClosure`, `jitPruneMark`, `jitByCodeKey` ([jit_weak.go](../internal/vm/jit_weak.go#L131)); `jitVirtualRoot` ([jit_virtual.go](../internal/vm/jit_virtual.go#L80)); `jitCopyEntry`, `jitArrayIter` ([jit_goops.go](../internal/vm/jit_goops.go#L343)) | what sites have met | part of the code's record, swept | the learning slow paths | 10C |
| `jitParked`, `jitParkCand`, `jitParkCands`, `jitParkOp`, `jitParkSlot`, `jitParkSliceHeader` ([jit_idle.go](../internal/vm/jit_idle.go#L207)) | code put aside | part of the code's record, swept | the parking | 10C |
| `blUse` ([jit_baseline.go](../internal/vm/jit_baseline.go#L817)); `blQueued`, `blInput`, `blBuilt`, `blBatch`, `blJob` ([jit_baseline_tc.go](../internal/vm/jit_baseline_tc.go#L1151)) | templates whose baseline code is made | swept: a dropped template's number goes with its entry; those of a job under way are on its list | the tier, in Go | 10C |
| `blTypedUse` ([jit_baseline.go](../internal/vm/jit_baseline.go#L708)) | typed code, its templates and the closures it was made for | swept: a dead closure or template is removed | the tier, in Go | 10C |
| `jitRegLevel`, `jitNestedCall`, `jitTopAnswer`, `jitUnwind` ([jit_call.go](../internal/vm/jit_call.go#L2667)); `jitBridgeLevel`, `jitBridgeEntry`, `jitCtxStub` ([jit_bridge.go](../internal/vm/jit_bridge.go#L1039)); `jitViewLevel`, `jitViewRun` ([jit_levelviews.go](../internal/vm/jit_levelviews.go#L60)); `jitDrive`, `jitRegRun`, `jitStretch`, `jitRegGoMark`, `made`, `RegNativeResult` ([jit_native.go](../internal/vm/jit_native.go#L2755)); `jitWalked` ([jit_walk.go](../internal/vm/jit_walk.go#L82)); `jitChainLevel` ([jit_walkchain.go](../internal/vm/jit_walkchain.go#L30)); `jitRegTop`, `jitScan`, `jitScanLevel` ([jit_walkscan.go](../internal/vm/jit_walkscan.go#L26)); `jitLazyAt`, `jitLazyLevels`, `jitLazyNative` ([jit_lazyframes.go](../internal/vm/jit_lazyframes.go#L234)); `jitInLeft` ([jit_deps.go](../internal/vm/jit_deps.go#L535)); `jitInCompare` ([jit_native_in.go](../internal/vm/jit_native_in.go#L858)); `jitCmpResume` ([jit_gostub.go](../internal/vm/jit_gostub.go#L854)); `jitGoPending`, `jitPropOp` ([jit_ssa.go](../internal/vm/jit_ssa.go#L3091)); `jitRegWrite` ([jit_tier.go](../internal/vm/jit_tier.go#L2188)); `RegLowerResult`, `regRunner` ([jit_runner.go](../internal/vm/jit_runner.go#L329)) | levels of native code being walked, answers in transit | root while the level runs, cleared after | scanned whole | 10C |
| `jitRegExpScratch`, `jitRegExpRealm`, `jitRxStrPool`, `jitRxPiece` ([jit_regexpglue.go](../internal/vm/jit_regexpglue.go#L141)); `jitStringScratch` ([jit_stringroutines.go](../internal/vm/jit_stringroutines.go#L78)) | save slots of the native string and RegExp routines | root while a routine runs, cleared after; the pools are gone | scanned whole | 10C |
| `jitState` ([jit.go](../internal/vm/jit.go#L1550)) | see the table of fields below | per field | per field | 10C |
| `JITCrash` ([jit_crash.go](../internal/vm/jit_crash.go#L27)); `JITTierEvent`, `jitTierSite` ([jit_report.go](../internal/vm/jit_report.go#L155)); `jitWorkerPool` ([jit_background.go](../internal/vm/jit_background.go#L126)); `jitTestConfig` ([jit.go](../internal/vm/jit.go#L174)); `jitLeafForm` ([jit_leafgo.go](../internal/vm/jit_leafgo.go#L86)) | reports, queues, test switches | none, `jitTierSite` scoped | — | 10C |

### Private data of a compile

| Structures | What they hold | Rule | Who records a write | 10B |
|---|---|---|---|---|
| `jitRegJob` ([jit_bg.go](../internal/vm/jit_bg.go#L39)); `jitRegShaped` ([jit_native.go](../internal/vm/jit_native.go#L1131)); `jitRegRoot` ([jit_bgroot.go](../internal/vm/jit_bgroot.go#L31)); `jitRegSnapshot` ([jit_snap.go](../internal/vm/jit_snap.go#L20)); `jitSnapshot`, `jitSnapRoot`, `jitSnapLists`, `jitSnapUse`, `jitSnapCallee`, `jitSnapEntry`, `jitSnapRows`, `jitSnapSpan`, `jitSnapTable` ([jit_snapshot.go](../internal/vm/jit_snapshot.go#L28)); `jitSnapData` ([jit_snapderive.go](../internal/vm/jit_snapderive.go#L41)); `jitFeedback`, `jitForwardFrame`, `jitShared` ([jit_ssa.go](../internal/vm/jit_ssa.go#L2100)); `jitRegFeedback` ([jit_feedback.go](../internal/vm/jit_feedback.go#L32)); `jitCalleePair`, `jitCompileScratch` ([jit_scratch.go](../internal/vm/jit_scratch.go#L16)) | a job, its snapshot, its feedback | job | fixed at the hand-over | 10C |
| `jitCallsData`, `jitCallConstruct`, `jitCallCtx`, `jitCallLive`, `jitCallProtos`, `jitCallRealm`, `jitGenMakeFact`, `jitRealmCallees` ([jit_snapcalls.go](../internal/vm/jit_snapcalls.go#L32)); `jitCellsData` ([jit_snapcells.go](../internal/vm/jit_snapcells.go#L22)); `jitConstData`, `jitConstSrc` ([jit_snapconst.go](../internal/vm/jit_snapconst.go#L142)); `jitClosureCopy`, `jitCopied`, `jitCopiedPoly` ([jit_snapderive.go](../internal/vm/jit_snapderive.go#L104)); `jitClosureData`, `jitClosureLit` ([jit_snapglobal.go](../internal/vm/jit_snapglobal.go#L190)); `jitInlineLive`, `jitInlinePre`, `jitLateCallee` ([jit_snapinline.go](../internal/vm/jit_snapinline.go#L93)); `jitKeyedGather`, `jitKeyedSrc`, `jitKeyedStoreData` ([jit_snapkeyedstore.go](../internal/vm/jit_snapkeyedstore.go#L52)); `jitLeafCreate`, `jitLeafData`, `jitLeafSrc` ([jit_snapleaf.go](../internal/vm/jit_snapleaf.go#L189)); `jitNativeData` ([jit_snapnative.go](../internal/vm/jit_snapnative.go#L33)); `jitPropCellAdd`, `jitPropCopied`, `jitPropData`, `jitPropDataSrc`, `jitPropLive` ([jit_snapprop.go](../internal/vm/jit_snapprop.go#L234)) | the snapshot's parts | job | fixed at the hand-over | 10C |
| `jitCallCopy`, `jitCallSiteFact`, `jitLearnedPrepared`, `jitTargetConstruct`, `jitTargetFacts`, `jitTargetGen`, `jitTargetGenMake`, `jitTargetKey`, `jitTargetReg`, `jitTargetSuper`, `jitTargetsData` ([jit_snaptargets.go](../internal/vm/jit_snaptargets.go#L625)); `jitForwardAsk`, `jitInlineData`, `jitInlineSnap`, `jitKeptTarget`, `jitLoopFact`, `jitWalkCandidate`, `jitWalkData`, `jitWalkNode`, `jitWalkQueue` ([jit_snapwalk.go](../internal/vm/jit_snapwalk.go#L1251)); `jitCallee` ([jit_ssa.go](../internal/vm/jit_ssa.go#L4299)); `jitCallFeedView` ([jit_callfeed.go](../internal/vm/jit_callfeed.go#L105)); `jitRegTargets`, `jitLearnedAtCall` ([jit_call.go](../internal/vm/jit_call.go#L326)); `jitRegInlineLevel` ([jit_inline.go](../internal/vm/jit_inline.go#L29)); `jitRpcAsked` ([jit_snapglobal.go](../internal/vm/jit_snapglobal.go#L26)); `jitDefineAsked` ([jit_snapliteral.go](../internal/vm/jit_snapliteral.go#L34)); `jitPropAsked` ([jit_snapprop.go](../internal/vm/jit_snapprop.go#L686)) | the targets of its calls | job | fixed at the hand-over | 10C |
| the 43 `jitSnapAns…` types ([jit_snapshot_gen.go](../internal/vm/jit_snapshot_gen.go#L227)) | answers of the snapshot, some of them bare addresses | job; an address becomes a `Ref` named in the job's list | fixed at the hand-over | 10C |

### Outside package vm

| Structures | What they hold | Rule | Who records a write | 10B |
|---|---|---|---|---|
| `Runtime`, `config` ([quickjs.go](../quickjs.go#L88)); `Value`, `Error`, `SyntaxError` ([value.go](../value.go#L79)); `Promise` ([extend.go](../extend.go#L299)); `AsyncWork` ([asyncwork.go](../asyncwork.go#L37)); `CloneCodec`, `CloneOptions`, `Serialized` ([clone.go](../clone.go#L56)); `Realm`, `realmConfig` ([realm.go](../realm.go#L21)); `crossedError` ([marshal.go](../marshal.go#L295)); `programCode` ([program.go](../program.go#L31)); `seqIter` ([seq.go](../seq.go#L44)) | public values | handle | the slot table | yes |
| `HostPromise` ([host.go](../internal/vm/host.go#L216)) | a promise and its resolving functions, for a host | handle: three `vm.Root`s | the slot table | yes |
| `Options`, `Server`, `session`, `Target` ([inspector/inspector.go](../inspector/inspector.go#L91)); `remote` ([inspector/protocol.go](../inspector/protocol.go#L437)) | `remote` holds the values a client has asked for | handle: `remote.value` becomes a `vm.Root` | the slot table | no |
| `dnsHost`, `DNS`, `dnsError` ([stdlib/dns.go](../stdlib/dns.go#L117)); `timerQueue`, `timerHeap`, `timer`, `Loop` ([stdlib/loop.go](../stdlib/loop.go#L410)); `reply`, `Serve`, `servers` ([stdlib/serve.go](../stdlib/serve.go#L118)); `Workers`, `workerHandle`, `workerHost`, `uncaughtRejection`, `workerContext`, `syncWriter` ([stdlib/worker.go](../stdlib/worker.go#L24)); `runner`, `Run`, `result` ([stdlib/exec.go](../stdlib/exec.go#L93)); `socket`, `wsDial`, `WebSockets`, `wsHost` ([stdlib/websocket.go](../stdlib/websocket.go#L131)); `portMsg`, `portCore`, `messaging`, `portEnd` ([stdlib/messaging.go](../stdlib/messaging.go#L60)); `FS`, `fsHost` ([stdlib/fs.go](../stdlib/fs.go#L27)); `Fetch`, `requestSpec`, `fetchResult`, `bodyReader` ([stdlib/fetch.go](../stdlib/fetch.go#L31)); `fileWriter`, `fileReader` ([stdlib/fsstream.go](../stdlib/fsstream.go#L169)); `Config` ([stdlib/stdlib.go](../stdlib/stdlib.go#L17)); `cryptoHost` ([stdlib/crypto.go](../stdlib/crypto.go#L71)); `compressHost` ([stdlib/compress.go](../stdlib/compress.go#L68)); `Process` ([stdlib/process.go](../stdlib/process.go#L22)) | callbacks and objects, as public values | handle | the slot table | no |
| `completer`, `scannedLines` ([cmd/qjs/prompt.go](../cmd/qjs/prompt.go#L140)); `editor` ([cmd/qjs/lineedit.go](../cmd/qjs/lineedit.go#L30)); `lockedWriter` ([cmd/qjs/main.go](../cmd/qjs/main.go#L319)); `nodeModules` ([cmd/qjs/modules.go](../cmd/qjs/modules.go#L63)); `terminal` ([cmd/qjs/terminal.go](../cmd/qjs/terminal.go#L13)) | callbacks and objects, as public values | handle | the slot table | yes, for the benchmark runner |
| `suspendingData`, `stackContext`, `jspiState`, `suspension`, `stackHandle`, `stackMsg`, `jspiStack` ([wasm/wasmjs/jspi.go](../wasm/wasmjs/jspi.go#L216)); `thrower`, `api` ([wasm/wasmjs/wasmjs.go](../wasm/wasmjs/wasmjs.go#L277)); `wrapperCache`, `wrapperEntry` ([wasm/wasmjs/cache.go](../wasm/wasmjs/cache.go#L20)); `runtimeContext`, `funcSlot` ([wasm/wasmjs/function.go](../wasm/wasmjs/function.go#L183)); `importValue`, `instanceData` ([wasm/wasmjs/instance.go](../wasm/wasmjs/instance.go#L90)); `memoryData` ([wasm/wasmjs/memory.go](../wasm/wasmjs/memory.go#L16)); `config` ([wasm/wasmjs/options.go](../wasm/wasmjs/options.go#L32)); `jsMeter` ([wasm/wasmjs/memlimit.go](../wasm/wasmjs/memlimit.go#L33)) | `api` and the data of instances, memories and suspended stacks hold raw values | payload, [traced](#webassembly-before-d13): `instanceData`, `memoryData`, `suspendingData`, `funcSlot`, `api`. In capture slots: what `jspiStack.result` has. Scoped: `importValue`, `suspension`, `stackMsg`, `thrower`. `wrapperEntry` is swept | the slot table | no |

### Addresses outside package vm

| Structures | What they hold | Rule | Who records a write | 10B |
|---|---|---|---|---|
| `Context`, `InWords`, `HeaderKept`, `GoArg`, `Record` ([jit/abi/abi.go](../internal/jit/abi/abi.go#L518)) | what native code keeps in memory: `this`, arguments, results, receivers, addresses of the level; in `InWords` the registers kept by `linkIn` and `linkTail` (`InSave`, `InSaveF`), the words of the calling level (`InLevel`), the root level's arguments (`RootArgs`) and its header (`Kept`) | a table of fields gives each a kind, and the map says which are live; roots while live | cleared when dead | 10C |
| `Slot` ([jit/abi/abi.go](../internal/jit/abi/abi.go#L2037)) | a `Value` in two words | gone: a value is one word | — | 10C |
| `ObjectPool` ([jit/abi/abi.go](../internal/jit/abi/abi.go#L2194)) | objects made ahead for one site | gone: native code allocates itself, and with it every field in package vm that names a pool | — | 10C |
| `HintTable`, `MegaEntry`, `MegaLink` ([jit/abi/abi.go](../internal/jit/abi/abi.go#L374)) | shapes, holders and chains of lookups | swept; they hold the numbers of shapes and the `Ref`s of holders | the caches | 10C |
| `GoCallState`, `GoCallArg`, `CallState` ([jit/abi/abi.go](../internal/jit/abi/abi.go#L1247)); `SSACode` ([jit/ssacode.go](../internal/jit/ssacode.go#L22)); `Code` ([jit/mir/core.go](../internal/jit/mir/core.go#L1550)) | compiled code and its call sites: closures, leaves, constants, cells, objects and shapes among the bindings (`Cells`, `Inside`, `Callees`) | part of the code's record, [strong or weak](#compiled-code) | the installation of the code, which touches it | 10C |
| `TableEntry` ([jit/abi/abi.go](../internal/jit/abi/abi.go#L3187)) | the function, closure and captures of each entry of a typed function table, through which native code calls ([jit_typed.go](../internal/vm/jit_typed.go#L312-L335)) | part of the code's record, strong; `Upvalues` goes, since captures lie in the function | the installation of the code | 10C |
| `ExitInline`, `ExitFrame` ([jit/abi/abi.go](../internal/jit/abi/abi.go#L2012)) | the closures and functions of inlined frames, in `uint64`s; constant words of an exit | part of the code's record, strong: an exit makes frames of them | the installation of the code | 10C |
| `Func`, `InlineState`, `InlineCache`, `SharedElem`, `InlineRefusal`, `Workspace` ([jit/ssa/ssa.go](../internal/jit/ssa/ssa.go#L1405)) | a compile's own graph, with the closures, bindings and addresses it was given, and the memory it reuses | job: each is on the job's list; the memory is cleared after the compile | fixed at the hand-over | 10C |
| `GlobalSite`, `CallSite`, `InlineSite`, `PropertySite`, `PropertyCase`, `PropertyAdd`, `Holder`, `AccessorSite`, `InstanceOfSite`, `ForEachSite`, `MadeCallback`, `LiteralSite`, `ArgumentsSite`, `ClosureSite`, `FrameMadeSite`, `TypedSite`, `GenStep`, `Intrinsic`, `builder` ([jit/ssa/build.go](../internal/jit/ssa/build.go#L3961)) | what the snapshot answers of one instruction: functions, closures, prototypes, shapes, environments, realms; pools, which go | job, as above | fixed at the hand-over | 10C |
| `virtualRoot`, `virtualRootEntry`, `virtual`, `vstate`, `matPoint` ([jit/ssa/escape.go](../internal/jit/ssa/escape.go#L78)); `fact`, `objFact`, `factEntry`, `factCand` ([jit/ssa/facts.go](../internal/jit/ssa/facts.go#L253)) | shapes and prototypes of objects left unmade; shapes known of a value | job, as above | fixed at the hand-over | 10C |
| `core` ([jit/mir/core.go](../internal/jit/mir/core.go#L28)); `Workspace`, `callScratch` ([jit/mir/workspace.go](../internal/jit/mir/workspace.go#L21)); `compiler`, `amd64LinkIn` ([jit/mir/amd64.go](../internal/jit/mir/amd64.go#L53)); `a64Compiler`, `a64LinkIn` ([jit/mir/arm64.go](../internal/jit/mir/arm64.go#L52)) | the same references on their way into the code | job, as above; the memory is cleared after the compile | fixed at the hand-over | 10C |
| `ArrayView`, `PropertyCell`, `ReferenceCell` ([jit/ir/program.go](../internal/jit/ir/program.go#L27)) | what a guard reads of an array or a property | scoped to one call of Go | — | 10C |
| `ExitScratch` ([jit/exit.go](../internal/jit/exit.go#L82)) | the lists a runtime keeps from one exit to the next (`writes`, `rehomes`, the sources and keys of keep cells) | cleared after each exit | — | 10C |
| `exitWrite`, `ExitNotes`, `exitFrame`, `rehomeEntry` ([jit/exit.go](../internal/jit/exit.go#L97)) | the values an exit writes back | scoped to applying the exit, which is a critical section | — | 10C |
| `Function`, `FunctionDebug` ([bytecode/function.go](../internal/bytecode/function.go#L296)); `Record` ([compiler/regcomp/record.go](../internal/compiler/regcomp/record.go#L80)); `NativeFast` ([regexp/native_fast.go](../internal/regexp/native_fast.go#L18)) | package vm's data for a template; code and literals of the program | none: a Go structure or static bytes; package vm's part has a row above | — | 10C |
| `Layout`, `Template`, `Compiler` ([jit/baseline/baseline.go](../internal/jit/baseline/baseline.go#L59)); `HeapCell` ([jit/abi/abi.go](../internal/jit/abi/abi.go#L3176)); `codeRange` ([jit/coderange.go](../internal/jit/coderange.go#L57)); `Arena` ([jit/arena.go](../internal/jit/arena.go#L41)); `Zone` ([jit/zone/zone.go](../internal/jit/zone/zone.go#L27)) | addresses of code, routines, counters and Go tables, the bytes of a typed program's heap, sizes, sets of bits | none | — | no |

### Fields of the large structures

| Field of | Rule | Fields | What they are |
|---|---|---|---|
| `Runtime` | root | `stack`, `argStack`, `tailArgs`, `frames`, `cur`, `regExtras`, `pendingTail`, `treeSuspend`, `treeSig`, `caught`, `typedRuns`, `joining`, `maybeUnhandled`, `keptAlive`, `asyncCtx`, `modfetch`, `cleanups` | the running frames and what a turn has queued; scanned whole, up to the depth in use |
| `Runtime` | root, the new part | `microtasks`, `hostJobs`, `symbolRegistry`, `wellKnown` | lists that only grow between two collections; a minor collection scans what was added |
| `Runtime` | record | `Realm`, `shapes`, `atoms` | the running realm, the shape table, the atom table |
| `Runtime` | swept | `intStrings`, `wordStrings`, `numberStrings`, `keyAtoms`, `keyStrings`, `strConsts`, `caseMemo`, `concats`, `concatMemo`, `ctorsKnown`, `siteSamples`, `arraySamples`, `registries`, `asmHeaps`, `weakMaps` | caches of strings and sites |
| `Runtime` | cleared | `splitBuf`, `json`, `forInLast`, `ofLast`, `dictKeys`, `cbFree`, `regFree`, `regFreeTyped` | spare objects and buffers, for the next call |
| `Runtime` | immortal | `comma`, `charStrings`, `latin1Strings`, `typeofStrs` | become `Ref` constants |
| `Runtime` | gone | `meter`, `bigFree`, `thisCells` | the limit's walk, spare BigInts, spare `this` cells |
| `Runtime` | per field | `typedNative`, `jitFields`, `runtimeTail` | native contexts and the JIT's state, below |
| `Runtime` | none | `stopped`, `ctx`, `onUncaughtException`, `onUnhandledRejection`, `Host`, `moduleLoader`, `onImportMeta`, `evaluator`, `compileModule`, `clock`, `intlData`, `regRestart`, `dateRoom` | functions and data of the host, a code pointer, padding |
| `Realm` | strong | `names`, `scope`, `sandbox`, `global`, `globalThis`, `globalLex`, `intlProtos`, `intlFallback`, `intlNamespace`, `temporalNamespace`, `temporalDurationProto`, `temporalInstantProto`, `temporalPlainDateProto`, `temporalPlainDateTimeProto`, `temporalPlainMonthDayProto`, `temporalPlainTimeProto`, `temporalPlainYearMonthProto`, `temporalZonedDateTimeProto`, `proto`, `stackAccessor`, `stackGetter`, `stackSetter`, `frameless`, `genFuncProto`, `asyncFuncProto`, `asyncGenFuncProto`, `typedArrayCtor`, `typedArrayProtos`, `typedArrayCtors`, `promiseCtor`, `throwTypeErrorFn`, `hasInstanceFn`, `regexpExecFn`, `applyFn`, `callFn`, `reflectConstructFn`, `regexpFlagProps`, `regexpExecProps`, `regexpReplaceProps`, `regexpSplitProps`, `regexpSpeciesProps`, `objectToStringFn`, `arrayValuesFn`, `arrayIterNextFn`, `uint8Proto`, `iteratorCtor`, `helperProto`, `wrapProto`, `evalFn`, `arrayBufferProto`, `sharedArrayBufferCtor`, `abstractModuleSource`, `arrayBufferCtor`, `typedArrayProto`, `genIterFn`, `throwTypeErrorPair`, `genReturnFn`, `regexpTestFn`, `regexpTestProps`, `regexpProtoShape`, `strReplaceFn`, `strSplitFn`, `strMatchFn`, `regexpSymSplitProps`, `regexpSymMatchProps`, `genNextFn`, `powFn`, `atan2Fn`, `hypotFn`, `randomFn`, `leafFns`, `argsLayouts`, `matchLayout`, `iterResultShape`, `callerAccessors`, `strReplaceAllFn`, `arrJoinFn`, `regexpInitShape` | the global object, the intrinsics and the shapes the engine gives its own objects |
| `Realm` | strong | `modules`, `requested`, `finalizing` | the modules; the registries with registrations |
| `Realm` | strong | `legacyRegExp` | the last match's strings; the native RegExp routine writes them, for the running realm alone |
| `Realm` | swept | `arrayIterCell`, `templateCache`, `genIteration`, `shared`, `deep`, `has`, `jsonHints`, `forInChains`, `primAbsent`, `primProps`, `caches` | caches of shapes, prototypes and holders |
| `Realm` | cleared | `regexpSpares`, `usingFree`, `regexpExecDead`, `strReplaceDead` | spare objects a literal or a `using` scope takes again |
| `Realm` | per field | `jitRealmFields` | below |
| `Realm` | gone | `funcSlab` | room for functions, taken a slab at a time |
| `Realm` | none | `agent`, `lazyGlobals` | the runtime; functions that make a global at its first read |
| `jitRealmFields` | strong | `jitCharCodeAt`, `jitFromCharCode`, `jitSubstring`, `jitSlice`, `jitSubstr`, `jitCharAt`, `jitLoops`, `jitTypedLoops`, `jitTypedSpecies`, `jitParseInt`, `jitBigToString`, `jitSearches`, `jitMapNexts`, `strSearchFn` | built-ins the JIT knows, as the intrinsics |
| `jitRealmFields` | cleared | `rx` | the match results native code may write again |
| `jitRealmFields` | none | `jitSelf` | a Go weak pointer to the realm |
| `jitState` | root while used | `regGoCallee`, `regGoEntered`, `entryFromCl`, `calleeOpen`, `calleeFrame`, `regRuns`, `regPending`, `regNestLevels`, `regNestFrames`, `regBridge`, `cmpResume`, `inLeft`, `lazyRecv`, `searchArgs`, `unwinds`, `rx`, `str`, `linkThrow`, `levelErr` | levels of native code and answers on their way |
| `jitState` | job | `hintsTaken`, `regBuilds`, `regJobs`, `regPendingJobs`, `fbScratch`, `keptFound`, `ssaShared` | compiles asked for or under way |
| `jitState` | swept | `copies`, `arrayIter`, `negShapes`, `negOwn` | small caches of shapes and holders |
| `jitState` | cleared | `builders`, `regLazyLevels`, `regLazyFrames`, `drivesFree`, `unwindPool`, `chainScratch`, `parkedPools`, `blVictimBuf` | spare levels, builders and pools |
| `jitState` | none: names of records | `regCache`, `regGoOnFrom`, `regGiveHeld`, `regLearned`, `regLowered`, `lowered`, `victims`, `blCodes`, `blQueue`, `blJobs`, `blPending`, `blTypedCodes`, `regRetired`, `regSelves`, `regCodes`, `regParked`, `regGoMark` | compiled code, by its record |
| `jitState` | immortal | `charStrings`, `typeofCells` | become `Ref` constants |
| `jitState` | none | `rt`, `regGoOn`, `regPaused`, `unwindNC`, `regLeftStart`, `calleeAsked`, `jitInL`, `blAt`, `inNC`, `inFail`, `inGoFast`, `inCmpAt`, `inCmpGo`, `takenFor`, `levelRet` | Go pointers to frames and contexts, code addresses |
| `jitFields` | per field | `jit` | the JIT's state, below |
| `jitFields` | swept | `blDue` | numbers of the templates that are due for baseline code; written by the handlers, emptied when the compile is asked for |

`error` fields count as roots or payload fields where a thrown value can sit
in them: `regState.err` and `pend`, `Module.err`, `disposeWalk.completion`,
`jitGoPending.err`. `Runtime.stopped` holds an interrupt, which has none.

### Values of the VM in the WebAssembly engine

`wasm/internal/engine` does not import package vm. These are the fields in which
it can nevertheless keep something of a runtime alive, found by a search for
fields of interface and func types, and the fields of raw addresses, read to
exclude them. The holders on the bridge's side, `wasm/wasmjs`, are
[above](#outside-package-vm). All stay in Go's heap until D13, and a major
collection of the VM [walks through them](#webassembly-before-d13). A
`wasm.Runtime` without JavaScript holds a host's own Go values there.

| Structure | What it holds | Rule |
|---|---|---|
| `Host` ([ref.go](../wasm/internal/engine/ref.go#L67)) | `V any`: the JavaScript value that an `externref` or `anyref` holds, a string among them ([convert.go](../wasm/wasmjs/convert.go#L253), [jsstring.go](../wasm/wasmjs/jsstring.go#L172)). Every other holder of a reference names such a `Host`. | traced: `V` holds a `vm.TracedRef`, or a number |
| `Exception` ([instance.go](../wasm/internal/engine/instance.go#L69)) | `Host any`: what script threw, on its way through WebAssembly; `Vals` may name `Host`s | traced: a `vm.TracedRef` and the rendered stack; the bridge makes the `*vm.Thrown` of them when the exception leaves WebAssembly |
| `Function` ([instance.go](../wasm/internal/engine/instance.go#L25)) | `Host`, a func value of the bridge, which captured the JavaScript function and the `api` | traced: the value is in the new field `Held`, which the func shares; [func values](#func-values-that-outlive-their-call) has the literals |
| `Memory` ([memory.go](../wasm/internal/engine/memory.go#L47)) | `OnGrow`, a func value of the bridge that today captures the `WebAssembly.Memory` object, whose payload names this memory | none: it captures the memory alone and finds the buffer in a `vm.WeakTable` ([why](#webassembly-before-d13)) |
| `Memory` ([memory.go](../wasm/internal/engine/memory.go#L47)) | `hostView`, `hostGrown`: the `*vm.SharedMemory` of a shared memory, for all runtimes that see it | none: Go data without a reference |
| `Table` ([table.go](../wasm/internal/engine/table.go#L13)) | `Elems` name `Host`s; `OnGrow` has no user in the bridge | none of its own |
| `Ref` ([ref.go](../wasm/internal/engine/ref.go#L11)) | the address of a `Host`, function, exception, struct or array of the WebAssembly engine. Tables, globals, structs, arrays, the reference stacks of running and suspended calls, the arguments and results of host calls (`exec.vals`, `hostResults`), `Exception.Vals` and `api.Value` hold `Ref`s | none: never the address of an object of the VM |
| `Budget` ([budget.go](../wasm/internal/engine/budget.go#L68)) | `outer`, by which the runtime's memory limit is asked; `exec.ctx` and `hostCtx`, through which a host function finds its runtime and stack; `AllocError.Err` | none: Go pointers to the `*vm.Runtime` and the bridge's structures, and an error without a value |
| `exec` ([exec.go](../wasm/internal/engine/exec.go#L44)) | with `nativeCtx`, `jitInstance`, `jitLevel` and `jit.Ctx`: addresses of the WebAssembly engine's own stacks, instances and code | none |
| `gcPool` ([gcpool.go](../wasm/internal/engine/gcpool.go#L27)) | with `gcPoolSet`: structs and arrays of the WebAssembly engine made ahead | none |

The payloads of the bridge's own objects lead there. Their types hold no VM value
by themselves, so the program does not list them:

| Payload | Leads to | Rule |
|---|---|---|
| `instanceData` ([instance.go](../wasm/wasmjs/instance.go#L16)) | the engine's `Instance`; it names the exports object too | payload, traced |
| `funcSlot` ([function.go](../wasm/wasmjs/function.go#L22)) | a `Function`, its instance, and the `api` | payload, traced |
| `tableData` ([table.go](../wasm/wasmjs/table.go#L14)) | a `Table` | payload, traced |
| `globalData` ([global.go](../wasm/wasmjs/global.go#L14)) | a `Global` | payload, traced |
| `exceptionData` ([tag.go](../wasm/wasmjs/tag.go#L21)) | an `Exception`, with its values and what script threw | payload, traced |
| `gcSlot` ([gcobject.go](../wasm/wasmjs/gcobject.go#L18)) | a struct or an array | payload, traced |
| `memoryData` ([memory.go](../wasm/wasmjs/memory.go#L16)) | a `Memory`; it names its present buffer | payload, traced for the buffer; nothing of the VM behind the memory |
| `tagData` ([tag.go](../wasm/wasmjs/tag.go#L16)) | a `Tag`: types alone | payload without references |
| `moduleData` ([module.go](../wasm/wasmjs/module.go#L17)) | a compiled module: bytes, types, code | payload without references |

### Package variables

Four hold objects of every runtime at once:
`emptyString` ([string.go](../internal/vm/string.go#L91)), `hostSlotSymbol`
([host_hooks.go](../internal/vm/host_hooks.go#L197)),
`hostModuleCompilerSymbol`
([host_hooks_modules.go](../internal/vm/host_hooks_modules.go#L87)) and
`absentHolder` ([vm_shape.go](../internal/vm/vm_shape.go#L349)). They become
constants in the [immortal pages](#immortal-pages).
`Undefined`, `Null`, `True`, `False`, `uninitialized`, `deletedKey`,
`elemHole`, `regNaN`, `jitUndefinedCell`, `weakMapDeleted` and `weakMapGone`
are immediate values, and the last two go with the hidden weak-map records.
`sharedAtoms` and `keyOrderCache` hold names as Go strings and no symbol.
`dictShape`, `noShape`, `setterNext`, `nullChain`, `brokenCell`,
`variesCell`, `noRecordNames` and `hasNone` are empty sentinels; the shapes
among them get numbers reserved in every runtime. `broadcasts` in `stdlib`
and `debugServer` in `cmd/qjs` reach public values only.

### Func values that outlive their call

Every place in the engine, the
bridge, the inspector and the public API where one captures a reference.
A line may hold two. The 151 lines in `stdlib` and `cmd/qjs` capture public
values and need no change.

| Group | Places | Becomes | 10B |
|---|---|---|---|
| Promise resolvers and combinators | promise.go [182](../internal/vm/promise.go#L182), [190](../internal/vm/promise.go#L190), [614](../internal/vm/promise.go#L614), [823](../internal/vm/promise.go#L823), [834](../internal/vm/promise.go#L834), [880](../internal/vm/promise.go#L880), [884](../internal/vm/promise.go#L884), [956](../internal/vm/promise.go#L956), [991](../internal/vm/promise.go#L991), [1013](../internal/vm/promise.go#L1013) | capture slots of the function; what a pair or a combinator shares is one heap object | yes |
| Jobs | promise.go [234](../internal/vm/promise.go#L234), [342](../internal/vm/promise.go#L342); builtins_extra.go [1362](../internal/vm/builtins_extra.go#L1362); deferred.go [257](../internal/vm/deferred.go#L257), [312](../internal/vm/deferred.go#L312); module.go [948](../internal/vm/module.go#L948) | a `job` with a kind and values, as an await's has today; the queue is a root | yes |
| Awaits inside a built-in | builtins_fromasync.go [183](../internal/vm/builtins_fromasync.go#L183), [212](../internal/vm/builtins_fromasync.go#L212), [235](../internal/vm/builtins_fromasync.go#L235), [237](../internal/vm/builtins_fromasync.go#L237), [257](../internal/vm/builtins_fromasync.go#L257), [259](../internal/vm/builtins_fromasync.go#L259), [311](../internal/vm/builtins_fromasync.go#L311), [313](../internal/vm/builtins_fromasync.go#L313), [322](../internal/vm/builtins_fromasync.go#L322), [326](../internal/vm/builtins_fromasync.go#L326); deferred.go [270](../internal/vm/deferred.go#L270), [293](../internal/vm/deferred.go#L293), [297](../internal/vm/deferred.go#L297); builtins_dispose.go [170](../internal/vm/builtins_dispose.go#L170), [176](../internal/vm/builtins_dispose.go#L176), [177](../internal/vm/builtins_dispose.go#L177), [196](../internal/vm/builtins_dispose.go#L196), [197](../internal/vm/builtins_dispose.go#L197), [202](../internal/vm/builtins_dispose.go#L202), [203](../internal/vm/builtins_dispose.go#L203), [342](../internal/vm/builtins_dispose.go#L342) | `awaitThen` takes a state object with two methods in place of two funcs; the state is the payload of the two functions | behind handles |
| Functions made at run time | builtins_dispose.go [87](../internal/vm/builtins_dispose.go#L87), [396](../internal/vm/builtins_dispose.go#L396); builtins_map.go [1260](../internal/vm/builtins_map.go#L1260), [1270](../internal/vm/builtins_map.go#L1270); builtins_proxy.go [861](../internal/vm/builtins_proxy.go#L861); iterate.go [1419](../internal/vm/iterate.go#L1419), [1423](../internal/vm/iterate.go#L1423); module.go [492](../internal/vm/module.go#L492), [719](../internal/vm/module.go#L719), [723](../internal/vm/module.go#L723), [974](../internal/vm/module.go#L974), [983](../internal/vm/module.go#L983); namespace.go [89](../internal/vm/namespace.go#L89), [96](../internal/vm/namespace.go#L96); shadowrealm.go [162](../internal/vm/shadowrealm.go#L162), [247](../internal/vm/shadowrealm.go#L247) | capture slots; a `*Module` or a `*Realm` is named by its record's number | behind handles |
| Bound `format` and `compare` | builtins_intl.go [575](../internal/vm/builtins_intl.go#L575), [1010](../internal/vm/builtins_intl.go#L1010); intlmisc.go [53](../internal/vm/intlmisc.go#L53) | capture slot: the formatter object, whose payload has the options | behind handles |
| Constructors and methods that capture a prototype or constructor of their realm | builtins.go [116](../internal/vm/builtins.go#L116); builtins_atomics.go [34](../internal/vm/builtins_atomics.go#L34); builtins_dataview.go [123](../internal/vm/builtins_dataview.go#L123); builtins_dispose.go [283](../internal/vm/builtins_dispose.go#L283), [422](../internal/vm/builtins_dispose.go#L422); builtins_iterhelper.go [281](../internal/vm/builtins_iterhelper.go#L281), [284](../internal/vm/builtins_iterhelper.go#L284); builtins_map.go [782](../internal/vm/builtins_map.go#L782), [876](../internal/vm/builtins_map.go#L876); builtins_proxy.go [820](../internal/vm/builtins_proxy.go#L820), [836](../internal/vm/builtins_proxy.go#L836), [854](../internal/vm/builtins_proxy.go#L854); builtins_regexp_legacy.go [120](../internal/vm/builtins_regexp_legacy.go#L120), [133](../internal/vm/builtins_regexp_legacy.go#L133); builtins_typedarray_s.go [101](../internal/vm/builtins_typedarray_s.go#L101), [261](../internal/vm/builtins_typedarray_s.go#L261), [309](../internal/vm/builtins_typedarray_s.go#L309), [313](../internal/vm/builtins_typedarray_s.go#L313), [319](../internal/vm/builtins_typedarray_s.go#L319), [327](../internal/vm/builtins_typedarray_s.go#L327), [504](../internal/vm/builtins_typedarray_s.go#L504); builtins_weak.go [63](../internal/vm/builtins_weak.go#L63), [101](../internal/vm/builtins_weak.go#L101); host_hooks.go [257](../internal/vm/host_hooks.go#L257); intlsegment.go [95](../internal/vm/intlsegment.go#L95); shadowrealm.go [25](../internal/vm/shadowrealm.go#L25); stacktrace.go [388](../internal/vm/stacktrace.go#L388); temporal.go [71](../internal/vm/temporal.go#L71), [124](../internal/vm/temporal.go#L124) | read the object from the function's realm; one the realm does not name goes in a capture slot | yes |
| Globals made at their first read | builtins_intl.go [47](../internal/vm/builtins_intl.go#L47), [55](../internal/vm/builtins_intl.go#L55), [66](../internal/vm/builtins_intl.go#L66), [71](../internal/vm/builtins_intl.go#L71), [78](../internal/vm/builtins_intl.go#L78) | the accessor pair in capture slots | yes |
| Module fetches | deferred.go [258](../internal/vm/deferred.go#L258), [314](../internal/vm/deferred.go#L314); module.go [845](../internal/vm/module.go#L845), [949](../internal/vm/module.go#L949); modulefetch.go [212](../internal/vm/modulefetch.go#L212), [221](../internal/vm/modulefetch.go#L221), [223](../internal/vm/modulefetch.go#L223), [293](../internal/vm/modulefetch.go#L293), [333](../internal/vm/modulefetch.go#L333), [339](../internal/vm/modulefetch.go#L339), [340](../internal/vm/modulefetch.go#L340); host_hooks_modules.go [139](../internal/vm/host_hooks_modules.go#L139) | fields of the fetch or the module record, which is a root while it runs | no |
| Answers from another goroutine | builtins_atomics.go [389](../internal/vm/builtins_atomics.go#L389), [393](../internal/vm/builtins_atomics.go#L393); sharedmem.go [301](../internal/vm/sharedmem.go#L301); weak.go [196](../internal/vm/weak.go#L196), [199](../internal/vm/weak.go#L199), [201](../internal/vm/weak.go#L201) | a number: the waiter's slot in a table of the runtime that holds the promise, or the registration's; the function captures the number alone | behind handles |
| RegExp leaves, method values of a Go struct | regexpdead.go [210](../internal/vm/regexpdead.go#L210); regexpleaf.go [83](../internal/vm/regexpleaf.go#L83), [88](../internal/vm/regexpleaf.go#L88), [97](../internal/vm/regexpleaf.go#L97), [98](../internal/vm/regexpleaf.go#L98) | the leaf's fields are cleared at each collection | behind handles |
| Within one call of Go | builtins.go [3416](../internal/vm/builtins.go#L3416) | scoped: the comparator and its arguments in the scope of the sort | as `sort` is audited |
| Compiles and native code | jit.go [577](../internal/vm/jit.go#L577); jit_baseline_tc.go [799](../internal/vm/jit_baseline_tc.go#L799), [819](../internal/vm/jit_baseline_tc.go#L819); jit_elem.go [338](../internal/vm/jit_elem.go#L338); jit_leafgo.go [157](../internal/vm/jit_leafgo.go#L157); jit_native.go [1665](../internal/vm/jit_native.go#L1665); jit_regexpdead.go [28](../internal/vm/jit_regexpdead.go#L28); jit_regexpnative.go [32](../internal/vm/jit_regexpnative.go#L32); jit_report.go [320](../internal/vm/jit_report.go#L320), [333](../internal/vm/jit_report.go#L333); jit_ssa.go [7301](../internal/vm/jit_ssa.go#L7301) | hold a Go struct of the tables above, or a job's constants; none keeps a reference of its own | 10C |
| Memory of shared buffers | host_hooks.go [473](../internal/vm/host_hooks.go#L473) | none: a set of addresses the host asks | no |
| WebAssembly bridge | esm.go [104](../wasm/wasmjs/esm.go#L104); function.go [99](../wasm/wasmjs/function.go#L99), [271](../wasm/wasmjs/function.go#L271), [275](../wasm/wasmjs/function.go#L275); instance.go [315](../wasm/wasmjs/instance.go#L315); jspi.go [74](../wasm/wasmjs/jspi.go#L74), [260](../wasm/wasmjs/jspi.go#L260), [298](../wasm/wasmjs/jspi.go#L298), [388](../wasm/wasmjs/jspi.go#L388), [393](../wasm/wasmjs/jspi.go#L393), [396](../wasm/wasmjs/jspi.go#L396), [411](../wasm/wasmjs/jspi.go#L411), [421](../wasm/wasmjs/jspi.go#L421); jsstring.go [178](../wasm/wasmjs/jsstring.go#L178); memory.go [170](../wasm/wasmjs/memory.go#L170), [312](../wasm/wasmjs/memory.go#L312); module.go [273](../wasm/wasmjs/module.go#L273), [274](../wasm/wasmjs/module.go#L274), [275](../wasm/wasmjs/module.go#L275); streaming.go [223](../wasm/wasmjs/streaming.go#L223), [238](../wasm/wasmjs/streaming.go#L238), [250](../wasm/wasmjs/streaming.go#L250), [269](../wasm/wasmjs/streaming.go#L269); wasmjs.go [58](../wasm/wasmjs/wasmjs.go#L58), [178](../wasm/wasmjs/wasmjs.go#L178), [179](../wasm/wasmjs/wasmjs.go#L179), [180](../wasm/wasmjs/wasmjs.go#L180), [182](../wasm/wasmjs/wasmjs.go#L182), [184](../wasm/wasmjs/wasmjs.go#L184), [185](../wasm/wasmjs/wasmjs.go#L185), [186](../wasm/wasmjs/wasmjs.go#L186), [187](../wasm/wasmjs/wasmjs.go#L187), [188](../wasm/wasmjs/wasmjs.go#L188), [189](../wasm/wasmjs/wasmjs.go#L189), [190](../wasm/wasmjs/wasmjs.go#L190), [191](../wasm/wasmjs/wasmjs.go#L191), [192](../wasm/wasmjs/wasmjs.go#L192), [193](../wasm/wasmjs/wasmjs.go#L193), [194](../wasm/wasmjs/wasmjs.go#L194), [195](../wasm/wasmjs/wasmjs.go#L195), [196](../wasm/wasmjs/wasmjs.go#L196), [197](../wasm/wasmjs/wasmjs.go#L197), [199](../wasm/wasmjs/wasmjs.go#L199), [200](../wasm/wasmjs/wasmjs.go#L200), [201](../wasm/wasmjs/wasmjs.go#L201), [202](../wasm/wasmjs/wasmjs.go#L202), [206](../wasm/wasmjs/wasmjs.go#L206), [207](../wasm/wasmjs/wasmjs.go#L207), [209](../wasm/wasmjs/wasmjs.go#L209), [210](../wasm/wasmjs/wasmjs.go#L210), [213](../wasm/wasmjs/wasmjs.go#L213), [214](../wasm/wasmjs/wasmjs.go#L214) | the `api` and every captured value are `vm.Root`s | no |
| Inspector | console.go [50](../inspector/console.go#L50); inspector.go [68](../inspector/inspector.go#L68), [157](../inspector/inspector.go#L157), [179](../inspector/inspector.go#L179), [374](../inspector/inspector.go#L374), [385](../inspector/inspector.go#L385), [403](../inspector/inspector.go#L403); protocol.go [254](../inspector/protocol.go#L254) | hold sessions and targets, whose values are `vm.Root`s | no |
| Public API | asyncwork.go [223](../asyncwork.go#L223), [225](../asyncwork.go#L225); quickjs.go [898](../quickjs.go#L898); realm.go [59](../realm.go#L59); seq.go [127](../seq.go#L127) | capture public values; `quickjs.go`'s saved async context becomes a scoped handle | yes |

183 more func literals capture a reference and do not escape. They follow the
*scoped* rule. This list and the count were made with inlining on; the 69
literals for which the compiler then says nothing at their own place were read
by hand, and asked for again with inlining off.

### What the program cannot see

This was looked for by hand:

- *Addresses kept as `uintptr` or `unsafe.Pointer`:* the structures of other
  packages in the last table of types; and in package vm the fields of
  `nativeCtx`, the save slots of `jitRegExpScratch` and `jitStringScratch`,
  `jitWeakObj.at`, `jitWeakClosure.at`, `jitByCodeKey`, `hasEntry.key`,
  `shapeEdgeKey.from`, `templateCache`, `jitState.calleeAsked` and
  `takenFor`, `jsonState.metOn`, `jitSnapRoot.leaves` and the `r0`/`r1` of
  the `jitSnapAns…` types. An address of a heap object becomes a `Ref` and
  follows the rule of its structure. An address of a Go structure stays.
- *`any`, `error` and func fields of the WebAssembly engine:* the
  [table above](#values-of-the-vm-in-the-webassembly-engine).
- *`any`, `error` and func fields.* The program lists them as opaque. Each
  one's values were read off the code: `objectExt.data` is the payload of the
  tables above; `hostBuffer.owner`, `sharedHost.owner`, `snode.token`,
  `api.qrt`, `jitRetired.keep` and `Runtime.Host` hold no reference.
- *Memory of native contexts,* which only the emitters know. Each field of
  `abi.Context` and `abi.InWords` has a kind in a table beside its declaration
  (`TestHeapContextFields`).
- *Tables without a reference in their type.* `Runtime.stackPools` goes, since
  the stacks lie in the cage. In the bridge, `esmInstances` is keyed by an
  object's `Ref` and [traced with `api`](#webassembly-before-d13), which keeps
  the object. `wrapperCache` must not keep its wrappers: it becomes a
  `vm.WeakTable`, which package vm sweeps with its own.
- *A reference turned into an integer elsewhere,* such as a hash made of an
  address. Objects do not move, so such a hash stays right, but its table
  must be swept.

## Findings and their sections

The reviews of this design gave their findings numbers. This table says where
each is dealt with.

| Finding | About | Section |
|---|---|---|
| H-01 | References inside Go payloads | [Payloads](#payloads) |
| H-02 | Rearming `logged`; every dirty card is marked | [The write barrier](#the-write-barrier), [A minor collection](#a-minor-collection) |
| H-03 | Weak references in a minor collection | [Weak references](#weak-references) |
| H-04 | Exact maps, interior addresses | [Maps of native frames](#maps-of-native-frames) |
| H-05 | Allocation while no collection may run | [Go code and the collector](#go-code-and-the-collector) |
| H-06 | Persistent roots; cycles through a host | [Public values](#public-values) |
| H-07 | Go data and large objects that die young | [A minor collection](#a-minor-collection), [A major collection](#a-major-collection) |
| H-08 | Values after `Close` | [Closing a runtime](#closing-a-runtime) |
| H-09 | Categories that do not overlap | [Statistics](#statistics) |
| H-10 | Reservation, exhaustion, chunks | [The cage](#the-cage) |
| H-11 | The bump path and its slow path | [Allocation](#allocation) |
| H-12 | What the spike needs and what waits | [The steps](#the-steps), [After the decision](#after-the-decision) |
| H-13 | A late cleanup and a reused slot | [Public values](#public-values) |
| H-14 | Strong fields of a `FinalizationRegistry` | [Payloads](#payloads), [Weak references](#weak-references) |
| H-15 | Weak tables and atoms | [Shapes and atoms](#shapes-and-atoms) |
| H-16 | Memory that is used again | [Allocation](#allocation) |
| H-17 | The exact charge of the limit | [The memory limit](#the-memory-limit) |
| H-18 | A runtime that cannot be made | [When memory runs out](#when-memory-runs-out) |
| H-19 | Atoms held while script runs | [Shapes and atoms](#shapes-and-atoms) |
| H-20 | An abandoned runtime unmapped too early | [Who keeps the mapping](#who-keeps-the-mapping) |
| H-21 | `Bytes()` of a mapping with an owner | [ArrayBuffers](#arraybuffers) |
| H-22 | One limit for budget and sampling | [The memory limit](#the-memory-limit) |
| H-23 | Addresses on 32-bit systems | [How Go code reaches the heap](#how-go-code-reaches-the-heap) |
| H-24 | Two old colors | [Marking](#marking) |
| H-25 | An edge and a remembered object are different visits | [Marking](#marking) |
| H-26 | A close inside any entry | [Closing a runtime](#closing-a-runtime) |
| H-27 | Copies of a lease | [ArrayBuffers](#arraybuffers) |
| H-28 | Bounds of the 32-bit check | [The mapping directory](#the-mapping-directory-of-32-bit-systems) |
| H-29 | Large objects apart from blocks | [Blocks, lines and large objects](#blocks-lines-and-large-objects), [Allocation](#allocation) |
| H-30 | Cards do not cover an array's other edges | [Marking](#marking) |
| H-31 | A full remembered set | [The write barrier](#the-write-barrier) |
| H-32 | Cards depend on the capacity | [Element stores](#element-stores) |
| H-33 | Lines by capacity, scanning by length | [Element stores](#element-stores) |
| H-34 | The largest folded group | [Allocation](#allocation) |
| H-35 | Two 32-bit counts; one size | [Element stores](#element-stores) |
| H-36 | Shared stores never change | [Element stores](#element-stores) |
| H-37 | Go structures that hold references; caches; shapes | [References outside the heap](#references-outside-the-heap), [Inventory](#appendix-inventory-of-references-outside-the-heap) |
| H-38 | Stale slots, raw words, the frame record | [The value stack](#the-value-stack) |
| H-39 | What func values capture | [Func values](#func-values) |
| H-40 | An immortal object's `Ref` | [Immortal pages](#immortal-pages) |
| H-41 | Go frames that call script; entries from other goroutines | [Go code and the collector](#go-code-and-the-collector), [Calls from other goroutines](#calls-from-other-goroutines) |
| H-42 | Host values dropped but not yet found | [Values a host has dropped](#values-a-host-has-dropped) |
| H-43 | The barrier of a carded store | [The write barrier](#the-write-barrier) |
| H-44 | Layouts to the byte; cells | [Objects, arrays, functions and cells](#objects-arrays-functions-and-cells) |
| H-45 | Realms and code are not roots | [Records](#records) |
| H-46 | When a collection starts | [When a collection starts](#when-a-collection-starts) |
| H-47 | First gate, thresholds, strings, time | [The spike and the decision](#the-spike-and-the-decision) |
| H-48 | A matcher's poll during a borrow | [Borrowed strings](#borrowed-strings) |
| H-49 | Entries of a `WeakMap` | [Weak references](#weak-references) |
| H-50 | One write to a large `Map` | [Maps and sets](#maps-and-sets) |
| H-51 | Go panics | [When a call ends abnormally](#when-a-call-ends-abnormally) |
| H-52 | The size of the reservation | [Reserving and committing](#reserving-and-committing) |
| H-53 | One base on 32-bit | [How Go code reaches the heap](#how-go-code-reaches-the-heap) |
| H-54 | What a background compile holds | [Background compiles](#background-compiles) |
| H-55 | Targets, registers, line marking, figures without a source | [Goals](#goals), [References](#references), [Blocks, lines and large objects](#blocks-lines-and-large-objects) |
