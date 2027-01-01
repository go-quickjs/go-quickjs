package heap

import (
	"math/rand"
	"testing"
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
