package heap

import (
	"math"
	"math/rand/v2"
	"slices"
	"testing"
)

func profileHeap(t *testing.T, cfg Config) *Heap {
	t.Helper()
	h, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	return h
}

func profileTotals(p *Profile) (sum ProfileTotals) {
	for _, t := range p.Totals() {
		sum.AllocObjects += t.AllocObjects
		sum.AllocBytes += t.AllocBytes
		sum.InuseObjects += t.InuseObjects
		sum.InuseBytes += t.InuseBytes
	}
	return sum
}

func mustRaw(t *testing.T, h *Heap, size uint32) Ref {
	t.Helper()
	ref, err := h.AllocRawArray(size)
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

// A profile that takes every allocation has them all, by each way an object is
// made: the bump's end, the overflow block, a large object, a batch, an object
// with its payload.
func TestProfileTakesEach(t *testing.T) {
	t.Parallel()
	h := profileHeap(t, Config{MinorTrigger: 64 << 20})
	n, bytes := 0, uint64(0)
	p := h.StartProfile(ProfileConfig{OnSample: func(ref Ref, size uint64) uint32 {
		n++
		bytes += size
		return 0
	}})
	before := h.TotalAllocatedBytes()
	for i := range 300 {
		mustRaw(t, h, uint32(8*(i%7)))
		mustRaw(t, h, 3000)
	}
	mustRaw(t, h, 100<<10)
	refs, count := make([]uint32, 50), uint64(0)
	if err := h.AllocObjectBatch(5, 2, 0, refs, &count); err != nil {
		t.Fatal(err)
	}
	if want := 300*2 + 1 + 50; n != want {
		t.Errorf("%d samples of %d allocations", n, want)
	}
	if got := h.TotalAllocatedBytes() - before; bytes != got {
		t.Errorf("samples of %d bytes, %d allocated", bytes, got)
	}
	n, bytes = 0, 0
	if ref := h.AllocWithExtern(KindExotic, 5, 0, new([4]uint64), 32, 1000); ref == RefNull {
		t.Fatal("no object")
	}
	fn := h.AllocFunctionWithExtern(5, 0, 2, 0, new([4]uint64), 32, 500)
	if n != 4 || bytes != ExoticHdrSize+1000+FunctionHdrSize+2*ValueSize+500 {
		t.Errorf("two objects with a payload each are %d samples of %d bytes", n, bytes)
	}
	n = 0
	h.RecordGrew(100)
	h.ShareExtern(new([4]uint64), 100)
	if n != 0 {
		t.Errorf("%d samples of what no object has", n)
	}
	h.ObjResizeExtern(fn, 700)
	if n != 1 || bytes != ExoticHdrSize+1000+FunctionHdrSize+2*ValueSize+700 {
		t.Errorf("a payload that grows by 200 bytes is %d samples, %d bytes in all", n, bytes)
	}
	p.Stop()
	mustRaw(t, h, 8)
	if n != 1 || h.profiles != nil {
		t.Error("a profile that has ended takes samples")
	}
}

// What a profile says comes close to what was allocated, whatever the sizes, and
// an object as large as what is left to the next sample is taken.
func TestProfileEstimates(t *testing.T) {
	t.Parallel()
	for _, rate := range []uint64{16, 100, 4096} {
		h := profileHeap(t, Config{MinorTrigger: 1 << 40})
		p := h.StartProfile(ProfileConfig{Rate: rate, Seed: 1, OnSample: func(_ Ref, size uint64) uint32 { return uint32(size / 8) }})
		const n = 200_000
		for range n {
			mustRaw(t, h, 0)  // 16 bytes
			mustRaw(t, h, 80) // 96
		}
		for _, total := range p.Totals() {
			size := float64(total.Tag) * 8
			// A sample's share is so many of the binomial's n.
			chance := -math.Expm1(-size / float64(rate))
			off := 5 * math.Sqrt((1-chance)/(n*chance))
			if d := total.AllocObjects/n - 1; math.Abs(d) > off {
				t.Errorf("rate %d: %.0f objects of %.0f bytes for %d, more than %.4f off", rate, total.AllocObjects, size, n, off)
			}
			if math.Abs(total.AllocBytes/(total.AllocObjects*size)-1) > 1e-9 {
				t.Errorf("rate %d: %.0f objects of %.0f bytes take %.0f", rate, total.AllocObjects, size, total.AllocBytes)
			}
		}
	}
}

// One large allocation costs one draw at the least rate, and the largest rate
// takes nothing.
func TestProfileRates(t *testing.T) {
	t.Parallel()
	h := profileHeap(t, Config{})
	least := h.StartProfile(ProfileConfig{Rate: 1, Seed: 1})
	most := h.StartProfile(ProfileConfig{Rate: math.MaxInt64, Seed: 1})
	owner, err := h.AllocExotic(KindExotic, 5, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	h.AttachExtern(owner, new([4]uint64), 1<<40)
	if got := profileTotals(least); math.Abs(got.AllocObjects-2) > 1e-9 || math.Abs(got.AllocBytes/(ExoticHdrSize+1<<40)-1) > 1e-9 {
		t.Errorf("rate 1: %+v", got)
	}
	if least.count != 2 {
		t.Errorf("%d samples of two allocations", least.count)
	}
	if got := profileTotals(most); got != (ProfileTotals{}) {
		t.Errorf("the largest rate: %+v", got)
	}
}

// What a collection frees is in use no more, a payload's share with its owner's,
// unless the profile keeps it; and a payload that is let go of or made smaller
// counts as what is left.
func TestProfileInUse(t *testing.T) {
	t.Parallel()
	for _, steps := range []StepMode{{}, {On: true, Small: true, Every: 1, Objects: 2, Hold: 3}} {
		h := profileHeap(t, Config{MinorTrigger: 1 << 40, Steps: steps})
		var roots []Ref
		h.TraceRoots = func(v *Visitor) {
			for _, ref := range roots {
				v.VisitRef(ref)
			}
		}
		live := h.StartProfile(ProfileConfig{})
		minors := h.StartProfile(ProfileConfig{KeepMinor: true})
		all := h.StartProfile(ProfileConfig{KeepMinor: true, KeepMajor: true})
		buffer, err := h.AllocExotic(KindExotic, 5, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		h.AttachExtern(buffer, new([4]uint64), 10_000)
		old, large, dies := mustRaw(t, h, 48), mustRaw(t, h, 20_000), mustRaw(t, h, 112)
		_ = dies
		const kept, largeSize, died = ExoticHdrSize + 10_000 + 64, 20_016, 128
		inUse := func(at string, wantLive, wantMinors float64) {
			t.Helper()
			for _, c := range []struct {
				name string
				p    *Profile
				want float64
			}{{"live", live, wantLive}, {"minors kept", minors, wantMinors}, {"all kept", all, kept + largeSize + died}} {
				if got := profileTotals(c.p); got.InuseBytes != c.want || got.AllocBytes != kept+largeSize+died {
					t.Errorf("steps %v, %s, %s: %.0f of %.0f bytes in use, want %.0f", steps.On, at, c.name, got.InuseBytes, got.AllocBytes, c.want)
				}
			}
		}
		inUse("before", kept+largeSize+died, kept+largeSize+died)
		roots = []Ref{buffer, old, large}
		h.CollectMinor()
		inUse("after a minor collection", kept+largeSize, kept+largeSize+died)
		roots = []Ref{buffer, old}
		h.CollectMinor() // frees nothing old
		inUse("after another", kept+largeSize, kept+largeSize+died)
		h.CollectMajor()
		inUse("after a major one", kept, kept+died)
		list := 0
		all.Samples(func(s ProfileSample) {
			if list++; s.Ordinal < 1 || s.Ordinal > 5 {
				t.Errorf("sample %+v", s)
			}
		})
		if list != 5 {
			t.Errorf("a profile that keeps all lists %d samples of 5", list)
		}
		all.Stop()
		minors.Stop()
		h.ObjResizeExtern(buffer, 4_000)
		if got := profileTotals(live).InuseBytes; got != kept-6_000 {
			t.Errorf("%.0f bytes in use with a buffer made smaller, want %d", got, kept-6_000)
		}
		h.ObjSetExtern(buffer, nil, 0)
		if got := profileTotals(live).InuseBytes; got != kept-10_000 {
			t.Errorf("%.0f bytes in use with a buffer let go of, want %d", got, kept-10_000)
		}
		roots = nil
		h.CollectMajor()
		if got := profileTotals(live); got.InuseObjects != 0 || got.InuseBytes != 0 {
			t.Errorf("with nothing alive %+v", got)
		}
	}
}

// What a payload has shrunk to is noted and not looked for at once: any order of
// allocations, of payloads that grow and shrink, of collections and of looks at
// the profile gives what a list gone over each time does, whatever is kept.
func TestProfileShrunk(t *testing.T) {
	t.Parallel()
	for seed := range uint64(20) {
		rng := rand.New(rand.NewPCG(seed, 1))
		h := profileHeap(t, Config{})
		type owner struct {
			ref   Ref
			bytes uint64
			made  []uint64 // each sample of its payload, as large as it is now
		}
		var owners []*owner
		h.TraceRoots = func(v *Visitor) {
			for _, o := range owners {
				v.VisitRef(o.ref)
			}
		}
		p := h.StartProfile(ProfileConfig{})
		all := h.StartProfile(ProfileConfig{KeepMinor: true, KeepMajor: true})
		freed := 0.0 // of payloads, as large as they were when their owners died
		check := func() {
			t.Helper()
			objects, bytes := 0.0, 0.0
			for _, o := range owners {
				objects += float64(1 + len(o.made))
				bytes += ExoticHdrSize
				for _, n := range o.made {
					bytes += float64(n)
				}
			}
			p.settle()
			alive, size := 0.0, 0.0
			for _, l := range [...][]sample{p.old, p.young} {
				for i := range l {
					if slices.ContainsFunc(owners, func(o *owner) bool { return o.ref == l[i].ref }) {
						alive, size = alive+1, size+float64(l[i].size)
					}
				}
			}
			if alive != objects || size != bytes {
				t.Fatalf("seed %d: %.0f samples of %.0f bytes, want %.0f of %.0f", seed, alive, size, objects, bytes)
			}
		}
		for range 3000 {
			switch k := rng.IntN(100); {
			case k < 20 || len(owners) == 0:
				n := 1 + rng.Uint64N(1000)
				ref := h.AllocWithExtern(KindExotic, 5, 0, new([4]uint64), 32, n)
				owners = append(owners, &owner{ref, n, []uint64{n}})
			case k < 90:
				o := owners[rng.IntN(len(owners))]
				n := rng.Uint64N(1000)
				h.ObjResizeExtern(o.ref, n)
				if n > o.bytes {
					o.made = append(o.made, n-o.bytes)
				} else if n < o.bytes {
					for i := range o.made {
						o.made[i] = min(o.made[i], n)
					}
				}
				o.bytes = n
			case k < 94:
				// Dead from here on; the memory may be another's after a collection.
				h.CollectMinor()
				h.CollectMajor()
				i := rng.IntN(len(owners))
				freed += ExoticHdrSize
				for _, n := range owners[i].made {
					freed += float64(n)
				}
				owners = slices.Delete(owners, i, i+1)
				h.CollectMajor()
			case k < 97:
				h.CollectMinor()
			case k < 98:
				h.CollectMajor()
			default:
				check()
			}
		}
		check()
		h.CollectMajor()
		if got := profileTotals(all).InuseBytes - profileTotals(p).InuseBytes; got != freed {
			t.Errorf("seed %d: what was freed counts %.0f bytes, want %.0f", seed, got, freed)
		}
		p.Stop()
		all.Stop()
	}
}

// A payload that shrinks costs the same however many samples there are.
func TestProfileShrunkLinear(t *testing.T) {
	t.Parallel()
	h := profileHeap(t, Config{})
	var roots []Ref
	h.TraceRoots = func(v *Visitor) {
		for _, ref := range roots {
			v.VisitRef(ref)
		}
	}
	p := h.StartProfile(ProfileConfig{})
	const samples, shrinks = 40000, 200000
	for range samples / 2 {
		ref := h.AllocWithExtern(KindExotic, 5, 0, new([4]uint64), 32, 100)
		roots = append(roots, ref)
	}
	for i := range shrinks {
		h.ObjResizeExtern(roots[i%len(roots)], uint64(99-i/len(roots)))
	}
	if p.settled > samples+shrinks {
		t.Errorf("%d samples were gone over for %d payloads made smaller", p.settled, shrinks)
	}
	if got, want := profileTotals(p).InuseBytes, float64(samples/2*(ExoticHdrSize+90)); got != want {
		t.Errorf("%.0f bytes in use, want %.0f", got, want)
	}
	p.Stop()
}

// A profile's memory goes by what is in use, not by what was ever allocated.
func TestProfileKeepsWhatLives(t *testing.T) {
	t.Parallel()
	h := profileHeap(t, Config{MinorTrigger: 1 << 40})
	p := h.StartProfile(ProfileConfig{})
	for range 20 {
		for range 10_000 {
			mustRaw(t, h, 0)
		}
		h.CollectMajor()
	}
	if p.count != 200_000 || cap(p.young)+cap(p.old)+cap(p.kept) > 4096 {
		t.Errorf("after %d samples, none of them alive, there is room for %d young, %d old and %d kept", p.count, cap(p.young), cap(p.old), cap(p.kept))
	}
}

// Tags with nothing in use may be let go of; what they allocated is counted by
// another.
func TestProfileFoldUnused(t *testing.T) {
	t.Parallel()
	h := profileHeap(t, Config{MinorTrigger: 1 << 40})
	var root Ref
	h.TraceRoots = func(v *Visitor) { v.VisitRef(root) }
	tag, swept := uint32(1), 0
	p := h.StartProfile(ProfileConfig{OnSample: func(Ref, uint64) uint32 { return tag }, OnSwept: func() { swept++ }})
	root = mustRaw(t, h, 16)
	tag = 2
	mustRaw(t, h, 48)
	h.CollectMinor()
	if swept != 0 {
		t.Error("swept told of a minor collection")
	}
	h.CollectMajor()
	if swept != 1 {
		t.Errorf("swept told %d times of a major collection", swept)
	}
	if got := p.FoldUnused(0); len(got) != 1 || got[0] != 2 {
		t.Errorf("unused: %v", got)
	}
	want := []ProfileTotals{{Tag: 0, AllocObjects: 1, AllocBytes: 64}, {Tag: 1, AllocObjects: 1, AllocBytes: 32, InuseObjects: 1, InuseBytes: 32}}
	if got := p.Totals(); len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("%+v", got)
	}
}

// With no profile payloads are compared with the nursery, as collections are due
// by it, whatever becomes of its size; with one, each is told of.
func TestPayloadsAt(t *testing.T) {
	t.Parallel()
	h := profileHeap(t, Config{MinorTrigger: 1 << 20, Steps: StepMode{On: true, Small: true, Every: 1, Objects: 1, Hold: 5}})
	check := func(at string) {
		t.Helper()
		if h.payloadsAt != h.minorTrigger {
			t.Errorf("%s: %d, the nursery %d", at, h.payloadsAt, h.minorTrigger)
		}
	}
	check("new")
	mustRaw(t, h, 8)
	check("used")
	h.CollectMinor()
	if !h.steps.on {
		t.Fatal("no mark is open")
	}
	check("with a mark open")
	p := h.StartProfile(ProfileConfig{Rate: 1 << 20})
	if h.payloadsAt != 0 {
		t.Error("a profile is not told of payloads")
	}
	h.CollectMinor()
	if h.payloadsAt != 0 {
		t.Error("nor after a collection")
	}
	p.Stop()
	check("after a profile")
	h.CollectMajor()
	check("after a major collection")
}

func TestRefIndex(t *testing.T) {
	t.Parallel()
	h := profileHeap(t, Config{})
	seen := map[uint32]Ref{}
	for i := range 1000 {
		ref := mustRaw(t, h, uint32(8*(i%5)))
		at, half := RefIndex(ref)
		if other, ok := seen[at]; ok {
			t.Fatalf("%#x and %#x have one place", other, ref)
		}
		seen[at] = ref
		if got := RefAt(at, half); got != ref {
			t.Fatalf("%#x is had back as %#x", ref, got)
		}
	}
}
