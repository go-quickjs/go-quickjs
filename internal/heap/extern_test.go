package heap

import (
	"strings"
	"testing"
	"unsafe"
)

// TestExternSlots makes more payloads than a chunk of slots holds, gives some
// up and makes others in their place: an object has its slot's address, which
// does not change, and a word that is no slot's, or another owner's, names
// none.
func TestExternSlots(t *testing.T) {
	t.Parallel()
	h, err := New(Config{Checks: Checks{VerifyHeap: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	const n = 3*externChunk + 7
	refs := make([]Ref, n)
	h.TraceRoots = func(v *Visitor) {
		for _, ref := range refs {
			if ref != RefNull {
				v.VisitRef(ref)
			}
		}
	}
	words := make([]uint64, n)
	for i := range refs {
		var ref Ref
		if i%2 == 0 {
			ref, err = h.AllocExotic(KindExotic, 1, 0, ObjFlagHasExt)
		} else {
			ref, err = h.AllocFunction(1, 0, 0)
		}
		if err != nil {
			t.Fatal(err)
		}
		refs[i] = ref
		h.AttachExtern(ref, &refs[i], 8)
		words[i] = h.ExoticHeader(ref).Extern
	}
	check := func(when string) {
		t.Helper()
		for i, ref := range refs {
			if ref == RefNull {
				continue
			}
			if got := h.ObjGetExtern(ref); got != any(&refs[i]) {
				t.Fatalf("%s: object %d has the payload %v", when, i, got)
			}
			if at := h.ExoticHeader(ref).Extern; at != words[i] {
				t.Fatalf("%s: object %d's slot moved from %#x to %#x", when, i, words[i], at)
			}
			if s := h.externs.owned(words[i], ref); s == nil || uint64(uintptr(unsafe.Pointer(s))) != words[i] {
				t.Fatalf("%s: object %d's slot is not found by its address", when, i)
			}
			for _, w := range []uint64{0, 1, words[i] + 8, words[i] - 1, words[i] + 1<<40, ^uint64(0), words[(i+1)%n]} {
				if s := h.externs.owned(w, ref); s != nil {
					t.Fatalf("%s: %#x is taken for object %d's slot", when, w, i)
				}
			}
		}
	}
	check("made")
	h.CollectMajor()
	check("collected")
	// Two of three go: one by a collection, one taken away.
	left := 0
	for i := range refs {
		switch i % 3 {
		case 0:
			refs[i] = RefNull
		case 1:
			h.ObjSetExtern(refs[i], nil, 0)
			if h.ObjGetExtern(refs[i]) != nil || h.ExoticHeader(refs[i]).Extern != 0 || h.Header(refs[i]).HasExtern() {
				t.Fatalf("object %d keeps the payload taken away", i)
			}
			refs[i] = RefNull
		default:
			left++
		}
	}
	h.CollectMajor()
	if got := h.ExternCount(); got != left {
		t.Fatalf("%d payloads are left, not %d", got, left)
	}
	check("some gone")
	// A slot given up names nothing, until another object has it.
	ref, err := h.AllocExotic(KindExotic, 1, 0, ObjFlagHasExt)
	if err != nil {
		t.Fatal(err)
	}
	refs[0] = ref
	for i, w := range words {
		if refs[i] == RefNull && h.externs.owned(w, ref) != nil {
			t.Fatalf("a slot given up is taken for the new object's")
		}
	}
	h.AttachExtern(ref, &refs[0], 8)
	words[0] = h.ExoticHeader(ref).Extern
	if len(h.externs.freeList) != n-left-1 {
		t.Errorf("%d slots are free, not %d: the table grew past those given up", len(h.externs.freeList), n-left-1)
	}
	h.CollectMajor()
	check("made again")
}

// TestVerifyExternSlot has the verifier look at objects whose header names
// the slot of another object, or none of the table's.
func TestVerifyExternSlot(t *testing.T) {
	t.Parallel()
	for name, word := range map[string]func(h *Heap, a, b Ref) uint64{
		"another's":     func(h *Heap, a, b Ref) uint64 { return h.ExoticHeader(b).Extern },
		"inside a slot": func(h *Heap, a, b Ref) uint64 { return h.ExoticHeader(a).Extern + 8 },
		"none":          func(h *Heap, a, b Ref) uint64 { return 0 },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, err := New(Config{})
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			var two [2]Ref
			h.TraceRoots = func(v *Visitor) {
				for _, ref := range two {
					if ref != RefNull {
						v.VisitRef(ref)
					}
				}
			}
			for i := range two {
				if two[i], err = h.AllocExotic(KindExotic, 1, 0, ObjFlagHasExt); err != nil {
					t.Fatal(err)
				}
				h.AttachExtern(two[i], &two[i], 8)
			}
			h.CollectMajor()
			h.VerifyHeap()
			ex := h.ExoticHeader(two[0])
			good := ex.Extern
			ex.Extern = word(h, two[0], two[1])
			defer func() {
				ex.Extern = good
				if r, _ := recover().(string); !strings.Contains(r, "has no payload of its own") {
					t.Errorf("the verifier says %q", r)
				}
			}()
			h.VerifyHeap()
		})
	}
}

// TestAllocWithExtern makes objects with their payloads in one step and in two,
// past what the first chunk of slots and the list of the young have room for,
// among them slots given again: the two heaps are the same after, to the word.
func TestAllocWithExtern(t *testing.T) {
	t.Parallel()
	type payload [7]uint64
	const size = unsafe.Sizeof(payload{})
	var heaps [2]*Heap
	var refs [2][]Ref
	for i := range heaps {
		h, err := New(Config{Checks: Checks{VerifyHeap: true}})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		h.TraceRoots = func(v *Visitor) {
			for _, ref := range refs[i] {
				v.VisitRef(ref)
			}
		}
		heaps[i] = h
	}
	data := make([]payload, 5*externChunk)
	for round := range 3 {
		for i := range data {
			kind, flags := KindExotic, ObjFlagHasExt
			if i%3 == 0 {
				kind = KindObject
			}
			one := heaps[0].AllocWithExtern(kind, 0, flags, &data[i], size, uint64(size))
			two, err := heaps[1].AllocExotic(kind, 0, 0, flags)
			if one == RefNull || err != nil {
				t.Fatal(one, err)
			}
			heaps[1].AttachExtern(two, &data[i], uint64(size))
			a, b := heaps[0].ExoticHeader(one), heaps[1].ExoticHeader(two)
			s, z := slotAt(&a.Extern), slotAt(&b.Extern)
			if x, y := (*[3]uint64)(unsafe.Pointer(a)), (*[3]uint64)(unsafe.Pointer(b)); *x != *y {
				t.Fatalf("round %d: object %d has the header %x, made in two steps %x", round, i, *x, *y)
			}
			if s.Data != any(&data[i]) || s.owner != one || s.bytes != z.bytes || s.handle != z.handle || !s.inUse {
				t.Fatalf("round %d: object %d has the slot %+v, made in two steps %+v", round, i, s, z)
			}
			if i%4 == 0 {
				refs[0], refs[1] = append(refs[0], one), append(refs[1], two)
			}
		}
		x, y := heaps[0], heaps[1]
		if len(x.youngExterns) != len(y.youngExterns) || x.youngExterns[len(data)/2].pages != y.youngExterns[len(data)/2].pages ||
			x.externs.goBytes != y.externs.goBytes || x.externAllocated != y.externAllocated ||
			x.allocSinceMinor != y.allocSinceMinor || x.allocSinceGoGC != y.allocSinceGoGC || x.gcDue != y.gcDue {
			t.Fatalf("round %d: the heaps have counted differently", round)
		}
		for i, h := range heaps {
			if round == 1 {
				h.CollectMajor()
			} else {
				h.CollectMinor()
			}
			if got, want := h.externs.count(), len(refs[i]); got != want {
				t.Fatalf("round %d: heap %d has %d payloads after the collection, not %d", round, i, got, want)
			}
		}
	}
}

// A string's buffer on Go's heap that is made larger as the string grows, at
// its end or at its beginning, counts as allocated by what it has grown, for
// the collection that lets go of it to come.
func TestExternStringGrowthCounts(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		alloc func(h *Heap) (Ref, error)
		grow  func(h *Heap, ref Ref, buf []byte)
	}{
		"appended to": {
			func(h *Heap) (Ref, error) { return h.AllocExternBuilder(make([]byte, 100, 4096), 100, StrFlagASCII) },
			func(h *Heap, ref Ref, buf []byte) { h.ReplaceExternBuilderBuf(ref, buf[:100]) },
		},
		"prepended to": {
			func(h *Heap) (Ref, error) { return h.AllocExternPrefix(make([]byte, 4096), 3996, 100, StrFlagASCII) },
			func(h *Heap, ref Ref, buf []byte) { h.ReplaceExternPrefixBuf(ref, buf, len(buf)-100) },
		},
	} {
		h, err := New(Config{MinorTrigger: 1 << 20})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		asked := 0
		h.OnDue = func(int) { asked++ }
		ref, err := c.alloc(h)
		if err != nil {
			t.Fatal(err)
		}
		was, onGo := h.externAllocated, h.externs.goBytes
		c.grow(h, ref, make([]byte, 64<<10))
		if got := h.externAllocated - was; got != 60<<10 {
			t.Errorf("%s: a buffer of 4 KB made one of 64 counts %d bytes, want %d", name, got, 60<<10)
		}
		if got := h.externs.goBytes - onGo; got != 60<<10 {
			t.Errorf("%s: the heap says it has %d bytes more on Go's, want %d", name, got, 60<<10)
		}
		if asked != 0 {
			t.Errorf("%s: a collection is due after 64 KB", name)
		}
		if c.grow(h, ref, make([]byte, 1<<20)); asked == 0 {
			t.Errorf("%s: no collection is due after 1 MB", name)
		}
	}
}
