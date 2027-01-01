package heap

import (
	"math/rand"
	"slices"
	"testing"
	"unicode/utf16"
	"unsafe"
)

// TestRopesAreMarked holds that a collection keeps every node and piece of the
// ropes that are held, whichever side of a node the longer part is on, where
// several share a part and where the parts are old, flattened or of both kinds,
// and that a mark in steps does, which stops at any node of one: what they say
// is what they said, once all that a collection frees has been used again.
func TestRopesAreMarked(t *testing.T) {
	t.Parallel()
	for _, mode := range []struct {
		name  string
		steps StepMode
		major int // every so many collections
	}{{"minor", StepMode{}, 0}, {"major", StepMode{}, 1}, {"both", StepMode{}, 5}, {"steps", StepMode{On: true, Every: 2, Objects: 7, Hold: 1, Small: true}, 0}} {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			h, err := New(Config{MinorTrigger: 64 << 10, MajorMinBytes: 1 << 20, Steps: mode.steps, Checks: Checks{VerifyHeap: true}})
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			type rope struct {
				ref  Ref
				text string
			}
			held := make([]rope, 24)
			h.TraceRoots = func(v *Visitor) {
				for _, r := range held {
					if r.ref != RefNull {
						v.VisitRef(r.ref)
					}
				}
			}
			rng := rand.New(rand.NewSource(1))
			flat := func(n int) rope {
				b := make([]byte, n)
				for i := range b {
					b[i] = byte('a' + rng.Intn(26))
				}
				ref, err := h.AllocFlatASCIIString(string(b))
				if err != nil {
					t.Fatal(err)
				}
				return rope{ref, string(b)}
			}
			join := func(a, b rope) rope {
				ref, err := ropeOf(h, a.ref, b.ref)
				if err != nil {
					t.Fatal(err)
				}
				return rope{ref, a.text + b.text}
			}
			for i := range held {
				held[i] = flat(3)
			}
			for turn := range 400 {
				for range 40 {
					at := &held[rng.Intn(len(held))]
					other := held[rng.Intn(len(held))]
					switch k := rng.Intn(8); {
					case len(at.text) > 6000:
						*at = flat(3)
					case k < 3:
						*at = join(*at, flat(1+rng.Intn(9)))
					case k < 6:
						*at = join(flat(1+rng.Intn(9)), *at)
					case k == 6 && len(other.text) < 3000:
						*at = join(*at, other)
					default:
						*at = join(other, *at)
					}
				}
				if mode.major != 0 && turn%mode.major == 0 {
					h.CollectMajor()
				} else {
					h.CollectMinor()
				}
				for range 200 {
					flat(8 + rng.Intn(64)) // over what was freed
				}
				at := &held[rng.Intn(len(held))]
				ref, got, err := h.FlattenAndView(at.ref)
				if err != nil {
					t.Fatal(err)
				}
				if got != at.text {
					t.Fatalf("turn %d: a rope says %.60q, want %.60q", turn, got, at.text)
				}
				if turn%2 == 0 {
					at.ref = ref
				}
			}
			if mode.steps.On && h.Steps().Finished == 0 {
				t.Error("no mark was in steps")
			}
		})
	}
}

// TestRopesAreCounted holds that a collection counts the nodes and pieces of a
// rope that it keeps, by which the next one is due.
func TestRopesAreCounted(t *testing.T) {
	t.Parallel()
	h, err := New(Config{MinorTrigger: 1 << 30, NoStackScan: true})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	rope := RefNull
	h.TraceRoots = func(v *Visitor) {
		if rope != RefNull {
			v.VisitRef(rope)
		}
	}
	h.CollectMajor()
	was := h.MemoryStats()
	const nodes, piece = 1000, StringHdrSize + 8
	for i := range nodes + 1 {
		ref, err := h.AllocFlatASCIIString("abcdef")
		if err == nil && i > 0 {
			ref, err = ropeOf(h, ref, rope)
		}
		if err != nil {
			t.Fatal(err)
		}
		rope = ref
	}
	h.CollectMajor()
	is := h.MemoryStats()
	if n := is.LastMajorLiveCount - was.LastMajorLiveCount; n != 2*nodes+1 {
		t.Errorf("%d objects are counted, want %d", n, 2*nodes+1)
	}
	if n := is.LastMajorLiveBytes - was.LastMajorLiveBytes; n != nodes*(ConsStringSize+piece)+piece {
		t.Errorf("%d bytes are counted, want %d", n, nodes*(ConsStringSize+piece)+piece)
	}
}

// TestFlatRopesAreViewed: a rope that has been written out is looked at as the
// flat string it stands for, which it keeps: the same bytes, not a copy. A rope
// not written out yet, one of other characters and a piece of a string have no
// such view, nor has anything where what is freed is overwritten, whose
// readers copy.
func TestFlatRopesAreViewed(t *testing.T) {
	t.Parallel()
	for _, poison := range []bool{false, true} {
		h, err := New(Config{Checks: Checks{Poison: poison}})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		must := func(ref Ref, err error) Ref {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
			return ref
		}
		const left, right = "the rope's left half, so long that a piece of it is made as a piece, not copied: that is sixty-four bytes, ", "and its right half"
		piece := must(h.AllocFlatASCIIString(left))
		rope := must(ropeOf(h, piece, must(h.AllocFlatASCIIString(right))))
		other := must(ropeOf(h, piece, must(h.AllocFlatUTF8String([]byte("é"), 1, 0))))
		none := func(what string, ref Ref) {
			t.Helper()
			if s, ok := h.StringFlatASCII(ref); ok {
				t.Errorf("poison %v: %s has the view %q, want none", poison, what, s)
			}
		}
		none("a rope not written out", rope)
		flat := must(h.FlattenString(rope))
		must(h.FlattenString(other))
		none("a rope of other characters", other)
		none("a piece", must(h.AllocSliceString(piece, 4, 64, 4, 64, StrFlagASCII)))
		if poison {
			none("a rope written out", rope)
			continue
		}
		of, ok := h.StringFlatASCII(flat)
		if !ok || of != left+right {
			t.Fatalf("the flat string's view is %q, %v", of, ok)
		}
		if s, ok := h.StringFlatASCII(rope); !ok || s != of || unsafe.StringData(s) != unsafe.StringData(of) {
			t.Errorf("the rope's view is %q, %v; of the flat string's bytes: %v", s, ok, unsafe.StringData(s) == unsafe.StringData(of))
		}
	}
}

// TestFlatTextAndItsUnits: a flat string is looked at whatever its characters,
// in one look: one of ASCII without code units, any other with those made of
// it, and a rope written out as the flat string it stands for. An empty string
// is ASCII. A string whose code units have not been made, a rope not written
// out and a piece have no such view, nor has anything where what is freed is
// overwritten.
func TestFlatTextAndItsUnits(t *testing.T) {
	t.Parallel()
	for _, poison := range []bool{false, true} {
		h, err := New(Config{Checks: Checks{Poison: poison}})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		must := func(ref Ref, err error) Ref {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
			return ref
		}
		look := func(what string, ref Ref, want string, units []uint16, has bool) {
			t.Helper()
			text, got, ok := h.StringFlatText(ref)
			if has = has && !poison; !has {
				want, units = "", nil
			}
			if ok != has || text != want || !slices.Equal(got, units) || (got == nil) != (units == nil) {
				t.Errorf("poison %v: %s is seen as %q, %x, %v, want %q, %x, %v", poison, what, text, got, ok, want, units, has)
			}
		}
		const left, right = "the left half of a rope, long enough that a piece of it is made as a piece: ", "é\U0001F600"
		ascii, wide := must(h.AllocFlatASCIIString(left)), must(h.AllocFlatUTF8String([]byte(right), 3, 0))
		units := []uint16{0xe9, 0xd83d, 0xde00}
		look("ASCII", ascii, left, nil, true)
		look("an empty string", must(h.AllocFlatASCIIString("")), "", nil, true)
		look("a string without its units", wide, right, units, false)
		must(h.EnsureUnits16(wide))
		look("a string with its units", wide, right, units, true)
		look("a piece", must(h.AllocSliceString(ascii, 4, 64, 4, 64, StrFlagASCII)), "", nil, false)

		same, other := must(ropeOf(h, ascii, ascii)), must(ropeOf(h, ascii, wide))
		look("a rope", same, "", nil, false)
		must(h.FlattenString(same))
		look("a rope written out", same, left+left, nil, true)
		look("a rope of other characters", other, "", nil, false)
		flat := must(h.FlattenString(other))
		look("that rope written out, without its units", other, "", nil, false)
		must(h.EnsureUnits16(flat))
		look("that rope written out, with its units", other, left+right, append(utf16.Encode([]rune(left)), units...), true)
	}
}
