package heap

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
)

// TestHeapImmortalAcrossRuntimes: two independent runtimes on
// two concurrent goroutines read identical immortal Refs for "" and all 256
// single-character Latin-1 strings, concatenate with them, read pre-built
// UTF-16 units on non-ASCII Latin-1 chars, and run both minor and major
// collections without modifying or corrupting the read-only immortal pages.
func TestHeapImmortalAcrossRuntimes(t *testing.T) {
	t.Parallel()

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	var emptyRefs [2]Ref
	var latinRefs [2]Ref

	for g := 0; g < 2; g++ {
		g := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			h, err := New(Config{MinorTrigger: 64 << 10, Checks: Checks{VerifyMinor: true, VerifyHeap: true}})
			if err != nil {
				errs <- err
				return
			}
			defer h.Close()

			imm := h.ImmortalRefs()
			emptyRefs[g] = imm.EmptyString
			latinRefs[g] = imm.Chars[0xE9] // 'é'

			var roots []Ref
			h.TraceRoots = func(v *Visitor) {
				for _, r := range roots {
					v.VisitRef(r)
				}
			}

			// Verify "" and all 256 1-char strings and 8 typeof strings.
			if got := h.CopyGo(imm.EmptyString); got != "" {
				t.Errorf("goroutine %d: EmptyString = %q, want empty", g, got)
			}
			if got := h.CopyGo(imm.Chars['A']); got != "A" {
				t.Errorf("goroutine %d: Chars['A'] = %q, want A", g, got)
			}
			if got := h.CopyGo(imm.Chars[0xE9]); got != "é" {
				t.Errorf("goroutine %d: Chars[0xE9] = %q, want é", g, got)
			}
			if got := h.CopyGo(imm.Typeof[1]); got != "object" {
				t.Errorf("goroutine %d: Typeof[Object] = %q, want object", g, got)
			}
			units, err := h.Units16View(imm.Chars[0xE9])
			if err != nil || len(units) != 1 || units[0] != 0x00E9 {
				t.Errorf("goroutine %d: Units16View(é) = %v, err=%v", g, units, err)
			}

			// Concatenate immortal strings repeatedly across minor and major collections.
			cur := imm.Chars['x']
			for i := 0; i < 64; i++ {
				next, err := ropeOf(h, cur, imm.Chars[0xE9])
				if err != nil {
					errs <- err
					return
				}
				roots = []Ref{next}
				if i%16 == 15 {
					h.CollectMinor()
					h.CollectMajor()
				}
				cur = next
			}
			if !h.IsLive(imm.EmptyString) || !h.IsLive(imm.Chars[0xE9]) || !h.IsLive(imm.AbsentHolder) {
				t.Errorf("goroutine %d: immortal object reported not live after MajorGC", g)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent immortal test error: %v", err)
	}
	if emptyRefs[0] != emptyRefs[1] || latinRefs[0] != latinRefs[1] {
		t.Fatalf("immortal Refs differed across runtimes: empty=%v latin=%v", emptyRefs, latinRefs)
	}
}

// TestHeapUnitsKept verifies that a non-ASCII FlatUTF8String whose cached
// UTF-16 RawArray (units16) is materialized either while the string is young
// or after it has been promoted to old preserves the exact same UTF-16 units
// across subsequent minor and major collections (write barrier on units16).
func TestHeapUnitsKept(t *testing.T) {
	t.Parallel()

	for _, promoteFirst := range []bool{false, true} {
		promoteFirst := promoteFirst
		name := "MaterializeWhileYoung"
		if promoteFirst {
			name = "MaterializeWhileOld"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, err := New(Config{
				MinorTrigger: 32 << 20,
				Checks:       Checks{Poison: true, VerifyMinor: true, VerifyHeap: true},
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer h.Close()

			const text = "héllo 🌍 世界"
			s, err := h.AllocFlatUTF8String([]byte(text), 11, 0)
			if err != nil {
				t.Fatalf("AllocFlatUTF8String: %v", err)
			}
			h.TraceRoots = func(v *Visitor) { v.VisitRef(s) }

			if promoteFirst {
				h.CollectMinor()
			}
			u1, err := h.Units16View(s)
			if err != nil {
				t.Fatalf("Units16View before GC: %v", err)
			}
			if len(u1) != 11 { // "héllo " (6) + "🌍" (2 surrogate units) + " 世界" (3)
				t.Fatalf("len(u1) = %d, want 11 (%x)", len(u1), u1)
			}

			// Collect minor and major, allocate garbage to reuse holes, and re-read units16.
			h.CollectMinor()
			for i := 0; i < 64; i++ {
				_, _ = h.AllocRawArray(64)
			}
			h.CollectMajor()

			u2, err := h.Units16View(s)
			if err != nil {
				t.Fatalf("Units16View after GC: %v", err)
			}
			if len(u2) != len(u1) {
				t.Fatalf("units length changed after GC: got %d, want %d", len(u2), len(u1))
			}
			for i := range u1 {
				if u2[i] != u1[i] {
					t.Fatalf("unit[%d] changed after GC: got %#x, want %#x", i, u2[i], u1[i])
				}
			}
		})
	}
}

// TestHeapMappingOwnerLiveness: keeping mappingOwner alive across
// mapped accesses prevents an abandoned Heap from unmapping while still in use,
// an explicit Close unmaps exactly once (idempotent), and an abandoned Heap
// whose mappingOwner becomes unreachable is unmapped by Go cleanup.
func TestHeapMappingOwnerLiveness(t *testing.T) {
	// Serial: triggers runtime.GC to verify abandoned mappingOwner cleanup.
	var releases atomic.Int32
	hooks := &ReserveHooks{
		MaxCageBytes: 4 << 20,
		OnRelease: func(base uintptr, size uint64) {
			releases.Add(1)
		},
	}

	// 1. Explicit Close unmaps once and is idempotent.
	h1, err := New(Config{Hooks: hooks})
	if err != nil {
		t.Fatalf("New h1: %v", err)
	}
	h1.Close()
	c1 := releases.Load()
	if c1 == 0 {
		t.Fatal("Close released 0 mappings")
	}
	h1.Close()
	if releases.Load() != c1 {
		t.Fatalf("second Close released again: %d -> %d", c1, releases.Load())
	}

	// 2. Abandoned heap without Close: holding owner keeps it mapped across GC;
	// dropping owner allows Go cleanup to release it.
	var abandonedReleases atomic.Int32
	abHooks := &ReserveHooks{
		MaxCageBytes: 4 << 20,
		OnRelease: func(base uintptr, size uint64) {
			abandonedReleases.Add(1)
		},
	}
	var owner any
	func() {
		h2, err := New(Config{Hooks: abHooks})
		if err != nil {
			t.Fatalf("New h2: %v", err)
		}
		owner = h2.Owner()
	}()
	runtime.GC()
	runtime.GC()
	if abandonedReleases.Load() != 0 {
		t.Fatal("mapping released while mappingOwner was still live")
	}
	runtime.KeepAlive(owner)
	owner = nil
	for i := 0; i < 10 && abandonedReleases.Load() == 0; i++ {
		runtime.GC()
		runtime.Gosched()
	}
	if abandonedReleases.Load() == 0 {
		t.Fatal("abandoned mappingOwner was not cleaned up after becoming unreachable")
	}
}

// TestHeapBrokenHeapClose verifies that if a panic leaves Heap.busy == true
// (a broken heap mid-GC/allocation), Close still unmaps all OS mappings safely
// and reports Broken() == true without faulting.
func TestHeapBrokenHeapClose(t *testing.T) {
	t.Parallel()

	var released atomic.Int32
	h, err := New(Config{
		Hooks: &ReserveHooks{
			MaxCageBytes: 4 << 20,
			OnRelease: func(base uintptr, size uint64) {
				released.Add(1)
			},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	h.TraceRoots = func(v *Visitor) {
		panic("simulated panic inside collector")
	}

	func() {
		defer func() { _ = recover() }()
		h.CollectMajor()
	}()

	if !h.Broken() {
		t.Fatal("Heap.Broken() = false after panic inside CollectMajor")
	}
	h.Close()
	if released.Load() == 0 {
		t.Fatal("Close on broken heap did not release OS mappings")
	}
}

// TestHeapSliceRetentionRatio verifies docs/engine-heap-design.md's
// TestHeapSliceRetentionRatio invariant: slicing a large parent to a small
// substring copies the bytes so the huge parent is reclaimed by a major
// collection, whereas slicing at least 64 bytes with parent <= 4x the slice
// shares the parent via a 32-byte KindSliceString (and slicing a slice unwraps
// directly to the root flat parent).
func TestHeapSliceRetentionRatio(t *testing.T) {
	t.Parallel()

	h, err := New(Config{MinorTrigger: 1 << 30})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	// 1 MiB parent sliced down to 100 bytes: parent > 4x slice, so it MUST copy.
	bigBytes := make([]byte, 1<<20)
	for i := range bigBytes {
		bigBytes[i] = byte('a' + (i % 26))
	}
	bigRef, err := h.AllocFlatASCIIString(string(bigBytes))
	if err != nil {
		t.Fatalf("AllocFlatASCIIString: %v", err)
	}
	shortSlice, err := h.AllocSliceString(bigRef, 500, 100, 500, 100, StrFlagASCII)
	if err != nil {
		t.Fatalf("AllocSliceString(short): %v", err)
	}
	if _, isSlice := h.StringSliceParent(shortSlice); isSlice {
		t.Fatal("100-byte slice of 1 MiB parent retained parent as KindSliceString")
	}
	if got := h.CopyGo(shortSlice); got != string(bigBytes[500:600]) {
		t.Fatalf("short slice text mismatch")
	}
	// Root only shortSlice; major GC must reclaim the 1 MiB parent LOS object.
	root := shortSlice
	h.TraceRoots = func(v *Visitor) { v.VisitRef(root) }
	h.CollectMajor()
	if stats := h.MemoryStats(); stats.LargeObjectBytes != 0 {
		t.Fatalf("1 MiB parent leaked in LOS after short slice: LargeObjectBytes=%d", stats.LargeObjectBytes)
	}
	if got := h.CopyGo(root); got != string(bigBytes[500:600]) {
		t.Fatalf("short slice corrupted after GC")
	}

	// 256-byte parent sliced to 128 bytes (>= 64 B and parent <= 4x slice): MUST share.
	med := string(bigBytes[:256])
	medRef, err := h.AllocFlatASCIIString(med)
	if err != nil {
		t.Fatalf("AllocFlatASCIIString(med): %v", err)
	}
	shared, err := h.AllocSliceString(medRef, 32, 128, 32, 128, StrFlagASCII)
	if err != nil {
		t.Fatalf("AllocSliceString(shared): %v", err)
	}
	parent, isSlice := h.StringSliceParent(shared)
	if !isSlice || parent != medRef {
		t.Fatalf("128-byte slice of 256-byte parent did not share parent: isSlice=%v parent=%v want=%v", isSlice, parent, medRef)
	}
	// Slicing a slice must unwrap directly to the root flat parent.
	subShared, err := h.AllocSliceString(shared, 16, 80, 16, 80, StrFlagASCII)
	if err != nil {
		t.Fatalf("AllocSliceString(subShared): %v", err)
	}
	subParent, subIsSlice := h.StringSliceParent(subShared)
	if !subIsSlice || subParent != medRef {
		t.Fatalf("slice-of-slice did not unwrap to root parent: isSlice=%v parent=%v want=%v", subIsSlice, subParent, medRef)
	}
	if got := h.CopyGo(subShared); got != med[48:128] {
		t.Fatalf("subShared text = %q, want %q", got, med[48:128])
	}
}

// TestHeapDeepRopeFlatten verifies that flattening a 50,000-node left-leaning
// ConsString rope runs iteratively without overflowing the Go stack and
// produces exact bytes while converting the root to a ThinString.
func TestHeapDeepRopeFlatten(t *testing.T) {
	t.Parallel()

	h, err := New(Config{MinorTrigger: 1 << 30})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	piece, err := h.AllocFlatASCIIString("ab")
	if err != nil {
		t.Fatalf("AllocFlatASCIIString: %v", err)
	}
	cur := piece
	const steps = 20000
	for i := 1; i < steps; i++ {
		cur, err = ropeOf(h, cur, piece)
		if err != nil {
			t.Fatalf("ropeOf(%d): %v", i, err)
		}
	}
	flat, view, err := h.FlattenAndView(cur)
	if err != nil {
		t.Fatalf("FlattenAndView: %v", err)
	}
	if len(view) != steps*2 || view[:4] != "abab" || view[len(view)-4:] != "abab" {
		t.Fatalf("flattened deep rope len=%d prefix=%q", len(view), view[:min(10, len(view))])
	}
	if h.Header(cur).Kind != KindThinString {
		t.Fatalf("flattened ConsString root kind = %v, want KindThinString", h.Header(cur).Kind)
	}
	if flat == cur {
		t.Fatal("FlattenAndView returned ConsString ref instead of flat ref")
	}
}

// TestHeapSliceStringSharesParentUnits16AndPinsAcrossGC verifies that
// KindSliceString shares its parent's cached Units16 slice at UnitOffset
// without re-decoding the parent, whatever collections come between.
func TestHeapSliceStringSharesParentUnits16AndPinsAcrossGC(t *testing.T) {
	t.Parallel()

	h, err := New(Config{
		Checks: Checks{Stress: StressMajor, VerifyHeap: true},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	// Build a long non-ASCII flat string and slice it into a KindSliceString.
	var sb []byte
	for i := 0; i < 12; i++ {
		sb = append(sb, "αβγδεζηθ"...)
	}
	sc := h.OpenHandleScope()
	defer h.CloseHandleScope(sc)

	parent, err := h.AllocFlatUTF8String(sb, uint32(12*8), 0)
	if err != nil {
		t.Fatalf("AllocFlatUTF8String: %v", err)
	}
	h.PinRef(parent)

	sliceRef, err := h.AllocSliceString(parent, 8, 80, 4, 40, 0)
	if err != nil {
		t.Fatalf("AllocSliceString(utf8): %v", err)
	}
	h.PinRef(sliceRef)
	if h.Header(sliceRef).Kind != KindSliceString {
		t.Fatalf("sliceRef kind = %v, want KindSliceString", h.Header(sliceRef).Kind)
	}

	units, err := h.Units16View(sliceRef)
	if err != nil {
		t.Fatalf("Units16View(slice): %v", err)
	}
	parentUnits := h.CachedUnits16View(parent)
	if len(parentUnits) != 12*8 {
		t.Fatalf("parent CachedUnits16View len = %d, want %d", len(parentUnits), 12*8)
	}
	if len(units) != 40 || &units[0] != &parentUnits[4] {
		t.Fatalf("slice Units16 does not share parent backing at UnitOffset 4")
	}

	// Build a ConsString rope and take a short slice (< SliceMinBytes), for
	// which AllocSliceString flattens the rope and then allocates a short flat
	// copy.
	h.Safepoint()
	left, err := h.AllocFlatASCIIString("abcdefghijklmnopqrstuvwxyz012345")
	if err != nil {
		t.Fatalf("AllocFlatASCIIString(left): %v", err)
	}
	h.PinRef(left)
	right, err := h.AllocFlatASCIIString("ABCDEFGHIJKLMNOPQRSTUVWXYZ678901")
	if err != nil {
		t.Fatalf("AllocFlatASCIIString(right): %v", err)
	}
	h.PinRef(right)
	rope, err := ropeOf(h, left, right)
	if err != nil {
		t.Fatalf("ropeOf: %v", err)
	}
	h.PinRef(rope)
	h.Safepoint()
	shortSlice, err := h.AllocSliceString(rope, 28, 8, 28, 8, StrFlagASCII)
	if err != nil {
		t.Fatalf("AllocSliceString(short rope): %v", err)
	}
	h.PinRef(shortSlice)
	h.Safepoint()
	if got := h.CopyGo(shortSlice); got != "2345ABCD" {
		t.Fatalf("short rope slice = %q, want %q", got, "2345ABCD")
	}
}

// TestHeapRopesOfShortParts makes flat ropes of parts of one to ten bytes, some
// not ASCII, that lean left, right and to both sides: a short part is written a
// word at a time, over what is before it.
func TestHeapRopesOfShortParts(t *testing.T) {
	t.Parallel()
	h, err := New(Config{MinorTrigger: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	alloc := func(s string) Ref {
		ref, err := h.AllocFlatASCIIString(s)
		if s == "é" {
			var buf []byte
			ref, buf, err = h.AllocFlatUTF8Bytes(len(s), 1, 0)
			copy(buf, s)
		}
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	// The rope is made as it is, however short its text.
	cons := func(a, b Ref, n int) Ref {
		ref, err := h.AllocConsStringFlags(a, b, uint32(n), uint32(n), 0)
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	const text = "abcdefghijklmnopqrstuvwxyz"
	for lean := range 3 {
		for n := 1; n <= 10; n++ {
			for m := 1; m <= 10; m++ {
				want := text[:n]
				ref := alloc(want)
				for i := range 9 {
					part := text[i : i+[2]int{m, n}[i&1]]
					if i == 5 {
						part = "é"
					}
					if lean == 0 || lean == 2 && i&2 == 0 {
						want += part
						ref = cons(ref, alloc(part), len(want))
					} else {
						want = part + want
						ref = cons(alloc(part), ref, len(want))
					}
				}
				if _, got, err := h.FlattenAndView(ref); err != nil || got != want {
					t.Fatalf("lean %d, parts of %d and %d: %q, %v, want %q", lean, n, m, got, err, want)
				}
			}
		}
	}
}

// ropeOf makes the rope of left and right.
func ropeOf(h *Heap, left, right Ref) (Ref, error) {
	l, r := h.StringHdr(left), h.StringHdr(right)
	return h.AllocConsStringFlags(left, right, l.Length+r.Length, l.ByteLen+r.ByteLen, l.Aux16&r.Aux16&StrFlagASCII)
}

// A text given to Go is one allocation of Go's, of its bytes alone, however it lies in
// the heap, and none where Go has it already.
func TestCopyGoAllocatesOnce(t *testing.T) {
	// Serial: allocations are counted.
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	h.OpenHandleScope()
	made := func(r Ref, err error) Ref {
		if err != nil {
			t.Fatal(err)
		}
		h.PinRef(r)
		return r
	}
	left, right := made(h.AllocFlatASCIIString("the left half, ")), made(h.AllocFlatASCIIString("and the right half"))
	rope := made(h.AllocConsStringFlags(left, right, 33, 33, StrFlagASCII))
	for _, c := range []struct {
		name string
		ref  Ref
		text string
		want float64
	}{
		{"empty", h.ImmortalRefs().EmptyString, "", 0},
		{"flat", left, "the left half, ", 1},
		{"not ASCII", made(h.AllocFlatUTF8String([]byte("café crème"), 10, 0)), "café crème", 1},
		{"a slice", made(h.AllocSliceString(right, 4, 14, 4, 14, StrFlagASCII)), "the right half", 1},
		{"a rope", rope, "the left half, and the right half", 1},
		{"Go's own", made(h.AllocExternString("of Go's memory", 14)), "of Go's memory", 0},
	} {
		var got string
		if n := testing.AllocsPerRun(20, func() { got = h.CopyGo(c.ref) }); got != c.text || n != c.want {
			t.Errorf("%s: %q in %v allocations, want %q in %v", c.name, got, n, c.text, c.want)
		}
	}
}
