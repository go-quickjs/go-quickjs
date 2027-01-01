# Writing VM and JIT code with the engine heap

This guide states the rules every change to `internal/vm`, `internal/heap`,
and the JIT / native code generators (`nativegen`, `baseline`, `mir`,
`regexpgen`, `stringgen`) must follow when working with the StickyImmix
engine heap ([engine-heap-design.md](engine-heap-design.md)).

Go's garbage collector knows nothing of engine-heap values (`Value`,
`Object`, `String`, `Symbol`, `BigInt`, `upvalue`, `heap.Ref`), and the
engine's reads Go's own memory only where it is told to. A missed root or
write barrier is no compile error: it corrupts live memory, and only where a
collection happens to come between.

## Contents

- [1. The golden rule: a call of a function can collect](#1-the-golden-rule-a-call-of-a-function-can-collect)
- [2. What Go code holds](#2-what-go-code-holds)
- [3. Write barriers when mutating engine-heap objects](#3-write-barriers-when-mutating-engine-heap-objects)
- [4. Storing heap references in Go structs](#4-storing-heap-references-in-go-structs)
- [5. Weak references, caches, and 2-color zombies](#5-weak-references-caches-and-2-color-zombies)
- [6. What a compile shares with the runtime](#6-what-a-compile-shares-with-the-runtime)
- [7. Go's memory that the heap keeps](#7-gos-memory-that-the-heap-keeps)
- [8. Slices, views, and raw pointers into the cage](#8-slices-views-and-raw-pointers-into-the-cage)
- [9. Strings (flat, cons, thin, slice, extern)](#9-strings-flat-cons-thin-slice-extern)
- [10. Native handlers, baseline, and JIT code](#10-native-handlers-baseline-and-jit-code)
- [11. Catching bugs early with heap stress and verification](#11-catching-bugs-early-with-heap-stress-and-verification)
- [12. What enforces each rule](#12-what-enforces-each-rule)
- [13. Pre-commit checklist](#13-pre-commit-checklist)

---

## 1. The golden rule: a call of a function can collect

An allocation never collects. It asks for a collection, and the collection
comes at the next *safepoint*: a back edge, a call or a function's start of
the script, a job's end, the end of a host's call. So references in Go's
variables are safe across `newObj`, `newArrObj`, `concat`, `objAppendVal`,
`heap.AllocTracedRef` and the like, and not across what may call a function, the
script's or a built-in: a call that Go makes is a safepoint itself, whatever the
callee does (`callSafepoint`):

- `r.call`, `r.callDirect`, `r.getProp`, `r.setProp`, `r.toString`, `r.toPrimitive`,
  `r.stepIterator` and all else a getter, a `Proxy` trap, a conversion or a
  callback can come from;
- a host function;
- `r.safepointGC` itself.

One collection comes from elsewhere: that of a runtime nobody is in, on [another
goroutine](engine-heap-design.md#a-collection-while-the-host-is-away). So what a
host can call, or a package that `hostaccess` gives the VM to, has the runtime
first: by `EnterEntry` where it may run script, by `BeginUse` and `EndUse` where it
only reads the runtime, or writes something a collection reads, and by `ReadProp` and
its like where it reads one plain value. And what reads a
public value (its field `v`) keeps it until then (`Value.keep`). A package outside
asks for it by `hostaccess.Pinned`, which panics where nobody has the runtime and
keeps what it gives until the scope that is open is closed (section 2).

The tests of the packages around the engine -- `quickjs`, `stdlib`, `wasmjs`, `qjs`,
`inspector`, `conformance`, and those of package vm that are outside the package --
fail on an allocation in a runtime that nobody has (`vm.HeapsShut`, which each sets in
an init): the heap has no room for the bump then, and the allocation that asks for
some panics. So does a collection asked for, and a change of the heap's checks or
sweepers. They say nothing of a read, which `QJS_GC_IDLE=eager` with poison or
fences may find. **Package vm's own tests are not covered**: they run code and allocate
in their runtimes (`newTestRuntime`) without a call of the host's, which no idle
collection comes to unless an entry has ended.

What a collection finds of Go's side
([Go code and the collector](engine-heap-design.md#go-code-and-the-collector)):

| A reference in | is found |
|---|---|
| the value stack, a frame, a handle, a traced field of the runtime, a record, a payload | always |
| a variable or an argument of a Go function | by reading the goroutine's stack (`Heap.ScansStack`); where Go's own record of that is not found, no collection is made while a function that may hold one is under way (`Runtime.mayCollect`) |
| memory of Go's own: a slice, a struct, a map, a func value's captures, an exception on its way out | **never, unless the code says it holds it** |

`go run ./internal/cmd/rootcheck`, with `-tags quickjs_jit` too, finds what
holds a reference of the last kind over a call that may collect and does not
say so; its test fails on any. With `-barriers` it finds each write into a
payload or a record that no barrier is told of (section 3); `-views` and
`-shares` are for section 8 and for what a template's functions share
([tools.md](tools.md#rootcheck)).

---

## 2. What Go code holds

What has a reference in Go's memory over such a call says so
(`internal/vm/heldrefs.go`), and is kept until the scope it said it in is
closed:

```go
sc := r.openHeld()
defer r.closeHeld(sc)
values := r.newHeldList() // a list that grows
for {
	v, done, err := r.stepIterator(it, next)
	if err != nil || done {
		return err
	}
	values.add(v)
}
```

- **`holdValues`** for a list whose length is settled, **`newHeldList`** for
  one that grows, **`hold`** for a structure that visits its own references
  (`traceHeld`), **`holdComplete`** for one that nothing is written into while it
  is held, **`holdPayload`** for the state of an object not made yet,
  **`holdThrown`** for the value of an exception, `r.heap.PinValue` and
  `r.heap.PinAtom` for one value or atom (`r.pinKey` for a property key, which
  may be an index and no atom).
- **A held list is given nothing new but by `add`.** A minor collection reads
  what came since the last one, so that a value stored into a list that is held,
  which is held nowhere else, would be passed over. Moving its values about, as
  a sort does, is no such store in a list whose length is settled. A list that
  grows (`newHeldList`) is not put in another order: a value that came since would
  move to where the last collection has looked. A sort of it holds it anew, with
  `holdValues`, or sorts a copy.
- **Nobody writes into the arguments they are given.** They are the caller's, and may lie
  in a register or in a handle's place that a collection has seen, which is not told of
  another value put there. A built-in that gives an argument a default or converts it
  does so in a variable, or in a list of its own; so does what it gives them to. An append
  to them writes past their end. `rootcheck -args` finds both (`docs/tools.md`).
- **A built-in that holds something opens a scope** and closes it on every way
  out, as anything else does: who calls one has none for it, and most hold
  nothing. Where only a rare way through it holds something, the scope is that
  way's, in a function of its own. `rootcheck -scopes` finds a built-in that may
  come back with something held. A job and a function of the host's that a script
  calls have a scope; an entry of the host's that ends with more held than it
  began with panics in every test. Elsewhere it lets go of it where that is very
  much (`internal/vm/heldlong.go`), which is no way to let go of anything.
- **A host package** (`stdlib`, `wasm/wasmjs`) uses `OpenHeld`, `HoldValue`,
  `HoldValues`, `HoldKeys` and `CloseHeld`.
- **Do not hold without bound in a loop.** Where a turn needs its own
  temporaries alone, open and close a scope in it.
- **Hold where there is no stack to read.** Code that is no built-in's and
  keeps a reference in a variable over a call into script pins it: the stack
  is read while a frame runs, and only where `Heap.ScansStack` says it can be.
- **`EnterNoGC` is no way round this.** It is for short sections that run no
  script and leave an object half made; what runs under it is never
  collected.

---

## 3. Write barriers when mutating engine-heap objects

The collector is generational (StickyImmix), and its major collections may mark
in steps, between which the script runs. So a write into something old is told
for two reasons:

- **A minor collection** scans young objects and the remembered set (`remSet`)
  alone. An old object (its `FlagLogged` clear) that gains a reference to a young
  one without a word has it freed at the very next one.
- **An open mark in steps** ([the design](engine-heap-design.md#marking-in-steps))
  does not go back to what it has been at. What is stored there without a word is
  never reached, *however old it is*: an old object moved from one place to
  another, a layout, an atom, another record.

So a barrier goes by who is written into, not by how old the value is. "What is
stored is old already" is no reason to leave one out; that it is no reference at
all is one. A value taken away needs no word.

### Required barriers by write target

| Target being mutated | Required helper / barrier |
|---|---|
| Object property slot (`inline` or `PropStore`) | `r.storeProp(o, idx, val)` or `r.heap.ObjStoreProp` |
| Object's layout (`Aux32` of its header), whatever value comes with it | `r.objSetShape`, or `r.layoutTold(o, h)` after a store into the header |
| Record given an atom or another record: a layout a key or a root, a template its names or a callee's template (its call feedback, `traceCallFeed`), a module a parent, a realm anything | `r.keyTold(s)`, `r.touchModule(m)`, `r.touchRealm(re)`, `r.heap.TouchRecord` |
| Something that holds a record, or is given one that has no number yet | the holder's barrier where the number is given out, since a mark finds a record by its number alone |
| What several objects share and no owner is known for (a pattern's groups' layouts) | a list the major collection visits (`r.groupsTold`) |
| Object / array backing store replacement (`Vals`, `Elems`) | `r.heap.ObjReserveProps`, `r.heap.ObjSetElems`, `r.heap.ObjEnsureElemsCap` |
| Dense array element write (single) | `r.storeElem(o, idx, val)` or `r.heap.StoreElem(storeRef, idx, val)` |
| Dense array bulk copy (`copy(dst, src)`) | `r.heap.StoreElemRange(storeRef, startIdx, endIdx)` (marks card range for carded stores or calls `ObjectBarrier` for uncarded stores) |
| Upvalue cell write (`CellHeader.Value`) | `r.storeUpval`, `r.closeUpval` |
| `ValueArray` backing a `Map` / `Set` | `r.heap.StoreElem` / `r.heap.StoreElemRange` |
| Go extern struct attached via `objSetData` (`PayloadTracer`) | Call `r.heap.ObjectBarrier(heap.Ref(owner))` after writing any engine-heap ref into the Go struct |
| Go struct shared across multiple JS objects or not owned by a single object | Store as `heap.TracedRef` (`AllocTracedRef` / `ReadTracedRef`) or trace from `traceHeapRoots` |

A barrier is owed too where nothing is stored but a flag by which the tracer
visits what it had passed over: `programSites.ran` turns the template of a kept
program from a weak name into a held one, and `programTemplate` runs `keyTold`
as it sets it. `rootcheck -barriers` does not see that kind, since no reference
is written; only the look of `QJS_GC_VERIFY_MINOR` finds it, and only in a run
that sets the flag.

**What a minor collection leaves out because it frees none of that kind** -- a
record, an atom, what is old -- **is left out only where no mark is open, or where
the write tells the mark by itself.** Such a tracer asks `Visitor.PassesSeen` or
`IsMajor`. What a minor collection visits of the runtime's roots it tells an open mark
of, so that a write there needed no word for as long as each visited all: with the
visit goes the word. A root's own list is read whole by the mark's last step, and needs
none; a record's field, a realm's too, is not, once the mark has been at the record,
and has its writer call the barrier. Each such place stands in
[the design's table](engine-heap-design.md#marking-in-steps); a new one is added there,
with a test that writes into it while a mark is open.

**Nothing that may collect lies between the write and its barrier,** in whichever
order they come. An allocation does not collect; a call of a function does, a
built-in's too.

**A name that keeps nothing alive** -- a cache's, a transition's, what the JIT
learned -- needs no barrier for a minor collection, but while a mark is made in
steps its last step passes by what a look ahead has found to name nothing that
dies ([the design](engine-heap-design.md#marking-in-steps)). Tell of it where it
is written: `cacheTook` for a property site, `regCallsHold` for a call's,
`jitLearned.took` and `jitYoung.entry` for the JIT's, `NamesLayout` or
`NamesWeakly` for a record's own field. The sweep of such a name, a
`SweepRecordWeak` or what it calls, writes nothing where nothing has died, and
asks `isRecordLive` also where it sees for itself that a layout is gone
(`shape.dead`, `recordGone`). `QJS_GC_STEPS=every=1,objects=1000,hold=4` with
`QJS_HEAP_POISON=1` finds one that is not told of, in a cache or a record whether or
not what it names dies, and in what the JIT learned where that dies.

A layout is such a name in a cache. It lives as long as its prototype does
without the cache (`askCachedShape`), but not where it is one object's own
(`shape.unique`): no other object will have it. Whoever visits or keeps the
layouts of a cache asks that one function, and has no condition of its own.

### Common barrier traps

1. **Direct `copy(r.objElems(o), ...)` into an existing array.**
   Safe *only* when `o` and its `ValueArray` were just allocated with no
   intervening allocation (both are guaranteed `ColorYoung | FlagLogged`). For
   any existing array (`spliceDense`, `shiftDense`, `unshiftDense`, `fill`,
   `reverse`, `sort`, `copyWithin`), `o`'s `ValueArray` may be old, and
   `copy(...)` bypasses barriers. Always follow an in-place `copy` with
   `r.heap.StoreElemRange(storeRef, start, count)` (remembering that
   `storeRef = hdr.Elems - heap.Ref(heap.ValueArrayHdrSize>>3)`).
2. **Writing into an extern Go struct without `ObjectBarrier(owner)`.**
   An extern payload (`iterHelperData`, `zipState`, `promiseData`,
   `generator`, etc.) attached to an old JS object is **only** traced during
   minor GC if the owning JS object is in `remSet`. Whenever Go code stores a
   new `Value`, `Object`, `String`, `upvalue`, or slice element into an extern
   payload, it **must** call `r.heap.ObjectBarrier(heap.Ref(owner))` (or hold
   the owner reference on the payload so every mutating method can call it).
3. **Writing a young ref into a shared cache or annex object.**
   If a Go struct (such as `regexpAnnex`) is shared by multiple JS objects and
   can outlive a cache eviction (e.g., `r.regexpCache` resetting at 256
   entries), calling `ObjectBarrier` on just one JS object is not enough —
   other old JS objects sharing the struct remain unlogged. Store the field as
   a `heap.TracedRef` (`AllocTracedRef` / `ReadTracedRef`)
   and visit it in `TracePayload` via `v.VisitTracedRef(...)`: `TracedRef`
   participates in the minor-GC young-ref list automatically and still allows
   major GC to reclaim the value once all referencing owners die.

---

## 4. Storing heap references in Go structs

Every Go struct reachable from `Runtime` or attached as an extern payload that
holds any engine-heap reference (`Value`, `Object`, `String`, `Symbol`,
`BigInt`, `upvalue`, `heap.Ref`, `heap.TracedRef`, `*Realm`, `*shape`,
`*closure`) must account for **both** minor and major GC:

1. **Extern payloads attached via `objSetData` / `AttachExtern`:**
   - Implement `TracePayload(v *heap.Visitor)`, in `internal/vm/heap_trace.go`
     as most are or beside the type.
   - Visit every `Value` (`v.VisitValue(x.HeapValue())`), `Object`
     (`visitObjRef`), `String` (`visitStrRef`), `upvalue` (`v.VisitRef`),
     `TracedRef` (`v.VisitTracedRef`), `Atom` (`v.VisitAtom`), `*Realm` /
     `*shape` / `*Module` record (`v.VisitRecord`), and `*closure`
     (`traceClosure`).
   - Call `r.heap.ObjectBarrier(heap.Ref(owner))` on every mutation after
     construction.
2. **Fields on `Runtime`, `Realm`, `frame`, `jitState`, `jitFeedback`,
   `abi.Context`, `abi.ObjectPool`:**
   - Must be traced in `traceHeapRoots` (`internal/vm/heap_records.go`) or
     `traceJITRoots` (`internal/vm/jit_heap.go`).
   - **Check minor vs. major symmetry.** A root kept in a Go struct that is
     only traced via a `RecordTable` entry will NOT be traced on minor GC
     unless that record was marked dirty since the last GC. If a field can
     receive young refs without dirtying a record, either trace it
     unconditionally in `traceHeapRoots` / `traceJITRoots`, dirty the record on
     write, or use `TracedRef`.
   - **Keep `heap_inventory_test.go` up to date.** `TestHeapInventory`
     reflects over core VM structs to catch untraced heap-ref fields; never
     suppress an entry without ensuring the field is actually traced or
     non-owning.
3. **Never keep an unrooted `heap.Ref` across `Runtime.Close()`.**
   Public handles use `*heap.RootCell` (`NewHostRoot`), which snapshots
   post-close identity/value data before the cage is unmapped.

---

## 5. Weak references, caches, and 2-color zombies

When writing a weak cache, feedback table, parked JIT entry, or weak sweeper:

- **Use `isLive` from the sweeper callback (`RegisterWeakSweeper`), never a
  raw header color check.** Major GC uses 2 alternating mark colors
  (`ColorOldA` / `ColorOldB`), and while a mark in steps is open an old object
  that is alive may have either. An unmarked dead object sitting on a retained
  Immix line (kept alive by a live neighbor on the same 128-byte line) keeps
  its old color from the previous major GC. Two major cycles later, that stale
  color equals the new `liveColor`! `Heap.isLiveMajor` checks **both** the
  color **and** the line mark (`blkHdr.lineMarks[off>>LineShift] != 0`), so
  always ask the sweeper's `isLive(ref)` rather than inspecting `hdr.Color()`.
- **Check every reachable field of a Go-side cached struct during weak
  sweeping.** For example, a `*closure` held weakly in JIT feedback
  (`fb.cl`, `fb.inlined`, `fb.made`, `fb.linked`, `fb.regSeen`,
  `fb.regCallees`) owns `cl.realm`, `cl.closureCode.env`,
  `cl.closureCode.consts`, and, of typed code, `cl.upvalues`: if *any* of those is dead on a
  major GC, the entry must be invalidated or dropped (use `jitClosureDead`).
- **Invalidate caches keyed on recycled IDs.** `Atom` IDs and `shape` record
  IDs are reclaimed and reused across major GCs. Any negative or positive cache
  (such as `keyAtoms`) must validate against the table's monotonic version
  (`r.atoms.version()`) or be swept on major GC.
- **Minor GC must not let weak caches hold dead young refs.** Either trace
  caches strongly on minor GC (only sweeping weakly on major GC) or sweep dead
  young entries in the minor-GC weak pass so no dangling young `Ref` survives.
- **A list a sweep shortens may be read elsewhere.** See the next section before
  writing into it.

---

## 6. What a compile shares with the runtime

A compile in the background reads its function through a snapshot
(`jitSnapshot`), on a goroutine of its own, while the script runs and collects.
The snapshot copies most of what it is asked for, and *shares* the lists that
only grow: a property site's additions, reads and accessors, the learned sites
with their cases, the layouts of iterators' results, the call and leaf lists.
What it has of such a list is its header, so what lies in the list's array is
read by a worker.

- **Append to such a list, or make it anew. Never write into its array**: not to
  move the live entries over the dead ones, not to clear the rest, not to change
  one. A sweep takes `sweptApart`, which leaves a list alone that loses nothing
  and gives one that does an array of its own.
- **That holds for whoever writes**: the sweeps, the look ahead, an exit that
  learns, the flush of code not used. Parking writes in place, and is not done
  while a compile of the function is under way.
- **A new list that a snapshot takes without a copy** goes into `jitSnapShares`
  (`internal/vm/jit_snapheld_test.go`), by which each compile of the package's
  tests ends with a check that the shared lists are as they were, and into
  `TestSweepLeavesWhatASnapshotShares`. The check sees a write only if one falls
  into a compile; the race detector finds more of them, and the test all that a
  sweep of the learned sites makes.
- **A worker reads no object of the heap.** It compares references and puts them
  into code; what it needs of an object is asked at the gather.

---

## 7. Go's memory that the heap keeps

A payload, a record and what they lead to are Go's memory, which dies by a
collection of the engine's heap and is freed by one of Go's after it. So the heap
counts it, and says so when much of it has gone:

- **What a payload takes** is given as it is attached (`objSetData`, by
  `payloadSize`) and kept right as it grows (`payloadResized`); **what a record
  takes** to `RecordGrew` and `RecordFreed`; what a record keeps besides (a
  syntax tree, an index) to `RecordKept` and `RecordLet`. What is not counted
  brings no collection, and a script that makes much of it has it all until one
  comes for another reason.
- **Go's memory let go of elsewhere**, not by a collection of the heap, is told
  by `gopace.Dropped`, so that one cycle of Go's finds it dead.
- **Between two turns of the host's** `Runtime.PollGoGC` looks whether a cycle of
  Go's has run (`Heap.AfterGoCycle`), and collects, or makes a step of a mark that
  is waited for, for what that cycle would free. A new way for a host to run a
  script calls it at a turn's boundary as the others do.
  A value given to the host goes through `NewHostRoot`, which looks for such a cycle
  too, for a host that has no turns, and has the next safepoint collect.

---

## 8. Slices, views, and raw pointers into the cage

- **Never keep a Go slice or `unsafe.Pointer` into the cage across a call
  into script, or across growth.** A slice returned by `r.objElems(o)`,
  `r.objVals(o)`, `r.strFlatView(s)` or `r.heap.CachedUnits16View(s)` points
  directly into the engine-heap cage:
  - A backing store growth (`ObjEnsureElemsCap`, `ObjReserveProps`) replaces
    `Elems`/`Vals` with a new `ValueArray`.
  - Script can detach or replace the store, and a collection free it.
  - Re-fetch `r.objElems(o)` / `r.heap.Ptr(ref)` after either. An address in
    a Go variable keeps its store from the collection, but the store may no
    longer be the object's: it reads as it was, or as undefined, and what is
    written there is lost.
  - `rootcheck -elems` finds a slice of elements, properties or a map's
    entries used after either. Where that is in order, the line of the call
    says why (`// elems: reason`).
  - What is written by the slice is told of after it, with no collection in
    between: by the function, or by its caller where that gave it the slice.
    `rootcheck -stores` finds a write that nobody tells of.
- **Avoid Go 1.27 `unsafe.Add` hoisting hazards.** Never write `unsafe.Add`
  pointer arithmetic inside a loop guarded by a nil check where the compiler
  could hoist `nil + offset` into the loop preheader (`AGENTS.md`,
  `go run ./internal/cmd/hoistcheck`).
- **32-bit portability (`GOARCH=386`).** Never convert a `uint32` or `int64`
  length/offset directly to `int` without bounds checking first.

---

## 9. Strings (flat, cons, thin, slice, extern)

Engine-heap strings have 6 concrete kinds: `KindFlatASCIIString`,
`KindFlatUTF8String`, `KindConsString`, `KindThinString`, `KindSliceString`,
and `KindExternString`.

- **Always unwrap `KindThinString` in a loop** (or use `heap`'s helpers) when
  inspecting string kinds directly.
- **`KindSliceString` shares its parent's backing bytes and `Units16`.**
  - Always apply `ByteOffset` / `UnitOffset` when reading a slice string's
    bytes or UTF-16 code units.
  - `EnsureUnits16` / `Units16View` share the parent's `Units16` store at
    `UnitOffset` rather than re-decoding the parent; native `regexpgen`
    (`strUnits16PtrSub`) follows the same contract.
  - `AllocSliceString` flattens non-flat parents first and must pin `parent`
    across the subsequent copy allocation when copying short substrings.
- **`KindExternString` can be ASCII or UTF-8.** Never assume every flat ASCII
  string is `KindFlatASCIIString` (`hdr + 16`): a `KindExternString`'s bytes are
  Go's, in its payload, and `KindSliceString` points into its `Parent`.
- **Use `r.strGo` / `r.strFlatView` / `r.heap.CopyGo` appropriately.** Do not
  retain a zero-copy `unsafe.String` view over cage memory across a GC or
  beyond the lifetime of the pinned string.

---

## 10. Native handlers, baseline, and JIT code

Assembly and generated code (`nativegen`, `baseline`, `mir`, `regexpgen`,
`stringgen`) bypass Go's type system completely. Follow these extra rules:

- **Check register aliasing on every `emitDerefRef` / `refToPtr` / string
  helper.** Passing one register for two of its operands (for example
  `emitDerefRef(r2, r6, r2)`, the destination and the cage's base), or clobbering
  `src` while reading `Parent`/`ByteOffset` of a `KindSliceString` or
  `KindExternString`, silently corrupts the dereferenced pointer on non-flat
  string paths that simple ASCII tests never hit. Always test native
  string/regexp paths with each
  representation: flat ASCII, a slice of it, extern ASCII, UTF-8, and a cons
  rope.
- **Every native write into a heap object needs the StickyImmix barrier.**
  - Property / upvalue / cell / object-field store: check `heapFlagLogged` on
    the owner; if 0, call `nativeRememberObj` (`callRememberObj`).
  - Store of a layout's number into a header (`offHdrAux32`): the same, whatever
    the value stored with it (`layoutBarrier`, mir's `heapLayoutBarrier`).
    Optimized code leaves the test out where its block has made the object or
    told of it already, with nothing since that may collect (`isTold`).
  - Dense `ValueArray` store: use `elemBarrier` (checks `FlagCarded` vs.
    `FlagLogged` and marks the card or logs the store).
  - Never skip barriers on `ColorYoung` assumptions unless the object was
    bump-allocated in the same uninterrupted native sequence with no
    intervening Go call or allocation.
- **Native bump allocation must respect `h.limit`, `h.cursor`, and header
  initialization.** Always initialize `Kind`, `Flags = ColorYoung | FlagLogged`,
  `Aux16`, `Aux32`, and all Ref fields before any point that can trigger GC or
  exit to Go.
- **Update `r.stackTop` and `SafepointMap` at every call that can reach a
  safepoint.** Every live tagged `Value` or raw `heap.Ref` in a JIT frame
  across a Go call or pool refill must be covered by either the active `ValueStack` range
  `[0, top)`, the frame's `SafepointMap` (`RegMask`, `RawRefMask`,
  `SpillLive`), or `abi.Context` / `jitState` root tracing.
- **Pool refills must pin the partially filled pool.** Any loop filling an
  `abi.ObjectPool` begins with `defer r.jit.filled(r.jit.fill(pool))`
  ([jit_young.go](../internal/vm/jit_young.go)) and updates `pool.Count` after
  each allocation, so that a collection in the middle of it traces the entries
  already placed in `pool.Refs[0:pool.Count]`, and the next one finds the pool
  listed.
- **Marking invariance still applies (`AGENTS.md`).** Native code must perform
  the same work whether Go's collector is marking or not
  (`TestJITSameWorkWhileMarking`).

---

## 11. Catching bugs early with heap stress and verification

The checks of the engine heap (`heap.Checks`) turn a rare fault into one that
comes on every run. The environment sets them for a whole process:

```sh
# 1. Collect at every safepoint, all of the heap, and poison what is dead
QJS_GC_STRESS=major go test -count=1 ./internal/vm -run TestYourFeature

# 1b. The same by minor collections, which find a missing barrier too
QJS_GC_STRESS=minor QJS_HEAP_VERIFY=1 go test -count=1 ./internal/vm -run TestYourFeature

# 2. Look before every minor GC for a young object no barrier told of (catches a missed one whatever else has the object)
QJS_GC_STRESS=minor,every=20 QJS_GC_VERIFY_MINOR=1 go test -count=1 ./internal/vm -run TestYourFeature

# 2b. Hold a mark in steps open, and look after each step for what it was not told of
QJS_GC_STEPS=every=1,objects=300,hold=4 QJS_GC_STRESS=minor go test -count=1 ./internal/vm -run TestYourFeature

# 2c. The same for a test that is too slow with a collection forced at every safepoint
QJS_GC_STEPS=every=1,objects=5000,hold=4,nursery=64 QJS_HEAP_POISON=1 QJS_TEST_CHECKRUNS=1 go test -v -tags quickjs_jit -count=1 ./internal/vm -run TestYourFeature

# 3. Same checks with the JIT enabled (baseline + optimizing + string/regexp routines)
QJS_HEAP_VERIFY=1 QJS_HEAP_POISON=1 go test -tags quickjs_jit -count=1 ./internal/vm -run TestYourFeature

# 4. Run with QJS_NONATIVE=1 to exercise the Go handler table path too
QJS_NONATIVE=1 QJS_HEAP_VERIFY=1 QJS_HEAP_POISON=1 go test -count=1 ./internal/vm -run TestYourFeature
```

What no run shows the checks of the code do:

```sh
go run ./internal/cmd/rootcheck -tags quickjs_jit              # Go's memory with references over a call that may collect
go run ./internal/cmd/rootcheck -barriers -tags quickjs_jit    # writes into payloads and records without a barrier
go run ./internal/cmd/rootcheck -names -tags quickjs_jit       # names given to what the JIT keeps with no word of it
go run ./internal/cmd/rootcheck -views -tags quickjs_jit       # a view of a string kept past its use
go run ./internal/cmd/rootcheck -elems -tags quickjs_jit       # a slice of elements or properties used after what may replace them
go run ./internal/cmd/rootcheck -stores -tags quickjs_jit      # a write by such a slice of which the collector is not told
go run ./internal/cmd/rootcheck -shares -tags quickjs_jit      # writes into what a template's functions share
go test ./internal/cmd/rootcheck                               # all of them, held to no finding
```

### What each flag catches

- **`QJS_GC_STRESS=major`** or **`minor`**, with `,every=N` for one
  collection to N back edges or calls: collects at every back edge, call and
  native function's start the runtime can collect at, past 500 collections of
  its heap at ever fewer unless N is given (`,every=1` for each to the end), so that a value which only a Go local
  holds across a call into script is dead when that call returns. Poison is
  on with it.
- **`QJS_NOSTACKSCAN=1`**: runs every runtime as where the collector cannot
  read the goroutine's stack ([the goroutine's
  stack](engine-heap-design.md#the-goroutines-stack)): no JIT, and no
  collection under a function that `holdsNothing`
  ([heap_noscan.go](../internal/vm/heap_noscan.go)) does not list. With stress,
  it finds one that is listed and holds a reference after all.
  The root package's tests run with it. Package vm's do not as a whole; the
  design lists those that ask for it themselves and what each covers
  ([where the stack cannot be read](engine-heap-design.md#where-the-stack-cannot-be-read)).
- **`QJS_GC_IDLE=eager`**: has every runtime be [collected on another
  goroutine](engine-heap-design.md#a-collection-while-the-host-is-away) each few
  milliseconds that no call of the host's is in it, whatever it allocated. With
  poison it finds, in the packages around the engine, a reference held between
  two calls with no root, and a read of the runtime without `BeginUse`.
- **`QJS_HEAP_POISON=1`**: overwrites every dead object with `0xDEAD_B00F`
  (`kind=15, flags=0xb0`, on a big-endian machine `kind=222`), among live ones
  too, so that what a reference no root held leads to is no object: the read
  panics, in `StringFlatView` and the collector's `visit`, or gives a wrong
  answer at once.
  Of the cursors that a loop or a pattern has released for the next to take, every
  other is overwritten too, and a later read of one panics (`cursorGone`).
- **`QJS_HEAP_VERIFY=1`**: walks every root and live object after every GC to
  verify every `Ref` points to a valid, live, marked object on a marked line,
  whose beginning a scan of the stack finds. The heap keeps no list of its
  objects for it, as for poison and stress, and collects as it does unchecked.
- **`QJS_GC_STEPS=small`**: marks in steps at their own pace, in small heaps too
  (from 2 MiB in use where Go's collector asks), which collect at a stroke
  otherwise.
- **`QJS_GC_STEPS=0`**: marks at a stroke in large heaps too: whether a fault
  is the steps'.
- **`QJS_GC_STEPS=every=N,objects=K,hold=M`**, with stress or poison: marks
  in steps ([the design](engine-heap-design.md#marking-in-steps)), a mark opened
  at each Nth minor collection, K objects a step, over M of them at least. It
  finds a write that no barrier told of though the value is old: a reference
  moved from one object to another, a layout, a record or an atom, or a value
  that is written where only a list of the runtime's says it is. With
  `,nursery=64` a test too slow under stress collects by itself every 64 KB:
  look at the steps it made (`QJS_TEST_CHECKRUNS=1`, with `-v`), for with none it shows
  nothing of marks. A collection that is due brings the next poll about, so that
  counts of polls and ticks differ there (`countErrorf`).
- **`heap.Checks.Gaps`**, which a test sets: has the blocks filled in the gaps between their objects
  from the first collection on, as a heap of few survivors is, so that young
  objects lie on the lines of old ones; best with stress or poison.
- **`QJS_GC_VERIFY_MINOR=N`**: before one of each N minor collections, looks
  at every old object, payload and record for a young object that no
  `ObjectBarrier`, `StoreElem`, `StoreElemRange` or `TouchRecord` told of, and
  for a layout, another record or an atom that it did not have when the last
  collection ended, and panics with the owner, the slot or field, and the value -- even where
  something else keeps the value alive, which hides most missing barriers from
  a check of what died. With `1` the minor collection's marks are also compared
  with all that can be reached. It costs as much as the heap is large each
  time: for long tests, a larger N, with `QJS_GC_STRESS=minor,every=M`. With any
  N a collection panics at a reference to where no object begins, as with
  poison.
- **`QJS_HEAP_POISON=0`**: has stress, and the runtimes of package vm's tests, which
  poison by themselves, leave dead objects as they were (`Checks`' `Leaves`). With
  `QJS_GC_STRESS=minor` that shows a word that names a dead object whose tracer
  asks its kind first, and passes over it once it is overwritten.

A regression test for a heap bug gives its runtime alone the checks
(`Config{test: &testConfig{heapChecks: &heap.Checks{Stress: heap.StressMajor}}}`,
or `r.heap.SetChecks` once what the test is not about has run), or calls
`r.heap.CollectMinor()` or `r.heap.CollectMajor()` where the collection is to
come, and so runs beside other tests.

---

## 12. What enforces each rule

A rule in the last column is on whoever writes and reviews the code: no check
finds a breach of it for certain.

| Rule | Found by |
|---|---|
| Go's memory with references is held (2) | `rootcheck`; `QJS_GC_STRESS=major` with poison |
| a scope is closed on every way out (2) | a panic as an entry ends, in every test |
| a built-in leaves nothing held (2) | `rootcheck -scopes`; `watchHeld`, in a heap that is checked |
| a built-in is called through `callNative` (2) | `TestBuiltinsRunInOnePlace` |
| a barrier for a write into a payload or a record, and nothing that may collect in between (3) | `rootcheck -barriers`, for Go's code |
| a barrier for what is written into a storage by a slice of it (3) | `rootcheck -stores`; `TestBuiltinsTellOfWhatTheyStore` |
| a barrier for a store into an object, a cell or an element, native code's too (3, 10) | `QJS_GC_VERIFY_MINOR`; marks held open; `TestUnrememberedIsFound`, `TestLayoutsAreTold` and `TestJITLayoutsAreTold` hold the look to finding each kind |
| what the JIT keeps is listed as it is given a name (3) | `rootcheck -names`, for Go's code; what native code gives back to a pool is in its `nativePools` |
| a flag that has a tracer visit more is told of (3) | only a run that sets it, with `QJS_GC_VERIFY_MINOR` or marks held open |
| a call of the host's has the runtime (1) | `TestEveryMethodBesideACollection` and `TestLibraryBesideACollection` with the race detector; every exported method is asked for |
| a public value is kept until its reader has the runtime (1) | `TestReadsOfValuesKeepThem`, over the package's source; outside it `hostaccess.Pinned` asks, and `rootcheck -outside` finds the use of `hostaccess.Unwrap`, which does not |
| a weak name is told of while a mark is open (3) | marks held open with poison (the clean records are asked again) |
| a field that hides an address in a `uintptr` (4) | `TestHeapInventory` |
| a weak list or table keeps no dead name (5) | `TestNoDeadNames`, `checkCachesListed`, `checkJITListed` (of a program with 512 functions or more at some minor collections alone, but for a run with `QJS_GC_STRESS`), `QJS_HEAP_VERIFY` |
| a cache keyed on an atom's or a layout's number is swept or asks the version (5) | no check of its own: a stale answer after the number is used again |
| a list a compile shares is not written (6) | the check at each compile's end in the package's tests; the race detector |
| what the heap keeps of Go's is counted (7) | no check: a figure of memory that is off |
| no slice or pointer into the cage over growth or a call (8) | `rootcheck -elems` for elements, properties and a map's entries; `rootcheck -views` for where a string's text goes |
| a sum hoisted past its nil check (8) | `internal/cmd/hoistcheck`, a CI job |
| 32-bit lengths (8) | the 386 builds' tests, where a test is long enough |
| registers do not alias in the string helpers (9, 10) | no check: tests of each representation |
| every reference in a frame is in its map at a safepoint (10) | stress with the JIT; `TestHeapContextFields` for the context |

---

## 13. Pre-commit checklist

Before landing any change in `internal/vm` or the JIT:

1. **Go's memory:** Is every list, structure or exception that has a
   reference over a call into script held, and does `rootcheck` find nothing,
   plain and with `-tags quickjs_jit`, with `-barriers` and `-views` too?
2. **Scopes:** Is every scope that is opened closed on every way out? Does what the
   host can call have the runtime (`EnterEntry`, `BeginUse`)?
3. **Barriers:** Does every write to an existing object, `ValueArray`,
   `PropStore`, `Cell`, or extern Go struct go through a barrier helper
   (`storeProp`, `storeElem`, `storeUpval`, `StoreElemRange`, `ObjectBarrier`,
   `TouchRecord`, `TracedRef`), also where the value is old, and is a layout, a
   record or an atom told of too?
4. **Go structs:** Does every new or modified Go struct holding heap refs
   implement `TracePayload` (or get traced in `traceHeapRoots` /
   `traceJITRoots`)?
5. **Weak caches:** Does every weak sweep use the sweeper's `isLive(ref)`
   (never raw header color), check all transitive heap refs, and write nothing
   where nothing died, nor into a list a compile shares?
6. **Views:** Is any slice/pointer into the cage (`objElems`, `objVals`,
   `strFlatView`) discarded before the next call into script or growth?
7. **Strings:** Do native/JIT string paths handle `KindFlatASCIIString`,
   `KindFlatUTF8String`, `KindSliceString`, `KindExternString`,
   `KindConsString`, and `KindThinString` without register aliasing?
8. **Verification:** Did the targeted tests pass under
   `QJS_GC_STRESS=major`, `QJS_GC_STRESS=minor QJS_HEAP_VERIFY=1`,
   `QJS_GC_VERIFY_MINOR=1` and with marks held open, both plain and with
   `-tags quickjs_jit`, and under the race detector where a compile in the
   background reads what changed?
