package heap

import (
	"math"
	"slices"
	"time"
	"unsafe"
)

// A heap's profiles (docs/engine-heap-design.md, "Profiles") sample what is
// allocated. Each allocation is taken with a probability that grows with its
// size: the bytes between two samples are drawn from an exponential
// distribution, so that a sample stands for so many allocations of its size
// (sample.weight), whatever the pattern the script allocates in.
//
// An allocation whose bytes reach a profile's next sample has to come to Go.
// So the bump's limit is lowered to just short of it (profileRoom), and it is
// taken by the slow path that is there for the end of a hole and for a
// collection that is due: neither Go's fast paths nor the handlers nor compiled
// code have an instruction for it, and a heap without a profile runs as if there
// were none.

// ProfileConfig says what a Profile takes and what it keeps.
type ProfileConfig struct {
	// Rate is the mean number of bytes between two samples; 0 takes every
	// allocation.
	Rate uint64
	// KeepMinor and KeepMajor have what a minor or a major collection frees
	// count as in use still.
	KeepMinor, KeepMajor bool
	// Seed is where the random numbers start, 0 for anywhere.
	Seed uint64
	// OnSample is given each object that is taken, before its maker has
	// written more than its header, or the object whose payload has come to
	// be or grown by size bytes. It returns a tag, a small number that
	// Totals and Samples give back: who allocated it. It allocates nothing in
	// the heap and runs no script.
	OnSample func(ref Ref, size uint64) (tag uint32)
	// OnSwept is called in each major collection, once the profile has let go
	// of what died: a place to let go of tags (FoldUnused). A collection may
	// run on a goroutine of its own while the runtime is idle: it asks nothing
	// of the host or of a client.
	OnSwept func()
}

// ProfileTotals are the allocations of one tag, estimated from its samples:
// all there were, and those in use, as of the last collection.
type ProfileTotals struct {
	Tag                      uint32
	AllocObjects, AllocBytes float64
	InuseObjects, InuseBytes float64
}

// ProfileSample is a sample that is in use: the bytes it stands for, and its
// number among the profile's, from 1.
type ProfileSample struct {
	Ref     Ref // RefNull for one that a collection freed (KeepMinor, KeepMajor)
	Tag     uint32
	Bytes   float64
	Ordinal uint64
}

type sample struct {
	_       [0]func()
	ref     Ref
	tag     uint32
	size    uint64
	weight  float64 // how many allocations it stands for
	ordinal uint64
	payload bool // of ref's payload, not of the object
}

// shrink says that an owner's payload has come to hold size bytes when the
// profile had taken upTo samples.
type shrink struct {
	_          [0]func()
	upTo, size uint64
}

type tagTotals struct {
	_                [0]func()
	objects, bytes   float64
	kept, keptBytes  float64 // of those freed that count still
	inuse, inuseSize float64 // Totals' sums
}

// maxKept is how many samples that a collection freed a profile lists: past it
// the oldest are left out of the list, and stay in the totals.
const maxKept = 1 << 16

// Profile takes samples of a heap's allocations, from StartProfile to Stop. A
// heap may have several, each with a rate and samples of its own.
type Profile struct {
	h     *Heap
	cfg   ProfileConfig
	rng   uint64
	left  int64 // the bytes until the next sample
	count uint64
	young []sample
	old   []sample
	kept  []sample
	tags  []tagTotals // by tag
	// shrunk is what payloads have shrunk to that the samples of them do not
	// say yet, by owner, shrinks how many there are, and settled how many
	// samples have been gone over for them. An owner's are in order, and each
	// is larger than the one before, which holds of older samples too.
	shrunk           map[Ref][]shrink
	shrinks, settled int
}

// StartProfile begins a profile. A closed heap has none, and returns nil.
func (h *Heap) StartProfile(cfg ProfileConfig) *Profile {
	if h == nil || h.closed {
		return nil
	}
	h.reconcileConsumed()
	p := &Profile{h: h, cfg: cfg, rng: cfg.Seed}
	if p.rng == 0 {
		p.rng = uint64(time.Now().UnixNano()) ^ uint64(uintptr(unsafe.Pointer(p)))*0x9e3779b97f4a7c15
	}
	p.left = p.draw()
	h.profiles = append(h.profiles, p)
	h.reconcileLimit()
	return p
}

// Stop ends the profile, which keeps what it has.
func (p *Profile) Stop() {
	h := p.h
	i := slices.Index(h.profiles, p)
	if i < 0 {
		return
	}
	h.reconcileConsumed()
	if h.profiles = slices.Delete(h.profiles, i, i+1); len(h.profiles) == 0 {
		h.profiles = nil
	}
	h.reconcileLimit()
}

// Rate is the mean number of bytes between two samples.
func (p *Profile) Rate() uint64 { return p.cfg.Rate }

// draw is the bytes until the next sample, at least 1: so many allocated, the
// last of them is the sample's.
func (p *Profile) draw() int64 {
	if p.cfg.Rate == 0 {
		return 1
	}
	// SplitMix64.
	p.rng += 0x9e3779b97f4a7c15
	z := p.rng
	z = (z ^ z>>30) * 0xbf58476d1ce4e5b9
	z = (z ^ z>>27) * 0x94d049bb133111eb
	z ^= z >> 31
	u := (float64(z>>11) + 0.5) / (1 << 53) // within 0 and 1, neither of them
	return int64(min(max(math.Ceil(-math.Log(u)*float64(p.cfg.Rate)), 1), 1<<62))
}

// take counts an allocation of size bytes, and takes it if it reaches the next
// sample.
func (p *Profile) take(ref Ref, size uint64, payload bool) {
	if p.left -= int64(min(size, 1<<62)); p.left > 0 {
		return
	}
	// The intervals have no memory: past a sample the next is drawn anew,
	// however far past it the allocation goes.
	p.left = p.draw()
	weight := 1.0
	if p.cfg.Rate != 0 {
		weight = -1 / math.Expm1(-float64(size)/float64(p.cfg.Rate))
	}
	tag := uint32(0)
	if p.cfg.OnSample != nil {
		tag = p.cfg.OnSample(ref, size)
	}
	for int(tag) >= len(p.tags) {
		p.tags = append(p.tags, tagTotals{})
	}
	p.tags[tag].objects += weight
	p.tags[tag].bytes += float64(weight * float64(size))
	p.count++
	p.young = append(p.young, sample{ref: ref, tag: tag, size: size, weight: weight, ordinal: p.count, payload: payload})
}

// profileConsumed counts n bytes that the bump has moved by without coming to
// Go: none of the profiles' next samples is among them (profileRoom).
func (h *Heap) profileConsumed(n uint64) {
	for _, p := range h.profiles {
		p.left -= int64(n)
	}
}

// profileRoom is how much of room the bump may move by before an allocation has
// to come to Go: a byte short of the next sample.
func (h *Heap) profileRoom(room uint64) uint64 {
	for _, p := range h.profiles {
		room = min(room, uint64(max(p.left, 1)-1))
	}
	return room
}

// profileAlloc is told of an allocation of size bytes made by a slow path, its
// header written.
func (h *Heap) profileAlloc(ref Ref, size uint64) {
	for _, p := range h.profiles {
		p.take(ref, size, false)
	}
}

// profilePayload is told that the payload of owner has come to be, or has grown
// by size bytes: an allocation of its own, which is in use as long as its owner
// is.
func (h *Heap) profilePayload(owner Ref, size uint64) {
	if size == 0 {
		return
	}
	h.reconcileConsumed()
	for _, p := range h.profiles {
		p.take(owner, size, true)
	}
	h.reconcileLimit()
}

// profileShrunk is told that the payload of owner has come to hold size bytes,
// fewer than it did: a buffer that is detached, a table made smaller. It is
// noted, and the samples of it are looked for once there are as many to look for
// as samples, or someone goes over all of them.
func (h *Heap) profileShrunk(owner Ref, size uint64) {
	for _, p := range h.profiles {
		l := p.shrunk[owner]
		n := len(l)
		for n > 0 && l[n-1].size >= size {
			n--
		}
		p.shrinks -= len(l) - n
		if l = l[:n]; n == 0 || l[n-1].upTo < p.count {
			l = append(l, shrink{upTo: p.count, size: size})
			p.shrinks++
		}
		if p.shrunk == nil {
			p.shrunk = map[Ref][]shrink{}
		}
		p.shrunk[owner] = l
		if p.shrinks > 1024+len(p.old)+len(p.young) {
			p.settle()
		}
	}
}

// sizeOf is the bytes that s has now.
func (p *Profile) sizeOf(s *sample) uint64 {
	if s.payload && len(p.shrunk) != 0 {
		for i := range p.shrunk[s.ref] {
			if k := &p.shrunk[s.ref][i]; k.upTo >= s.ordinal {
				return min(s.size, k.size)
			}
		}
	}
	return s.size
}

// settle has each sample say what it has now.
func (p *Profile) settle() {
	if len(p.shrunk) == 0 {
		return
	}
	for _, l := range [...][]sample{p.old, p.young} {
		p.settled += len(l)
		for i := range l {
			l[i].size = p.sizeOf(&l[i])
		}
	}
	p.shrunk, p.shrinks = nil, 0
}

// profileSweep lets go of the samples a collection has found dead, before their
// memory is used again.
func (h *Heap) profileSweep(major bool) {
	for _, p := range h.profiles {
		if major {
			p.old = p.sweep(p.old, p.old[:0], h.isLiveMajor, p.cfg.KeepMajor)
			p.old = p.sweep(p.young, p.old, h.isLiveMajor, p.cfg.KeepMajor)
			p.shrunk, p.shrinks = nil, 0 // the sweeps have settled all
			if cap(p.old) > 4*len(p.old)+1024 {
				p.old = slices.Clone(p.old)
			}
		} else {
			p.old = p.sweep(p.young, p.old, h.isLiveMinor, p.cfg.KeepMinor)
		}
		if p.young = p.young[:0]; cap(p.young) > 1024 {
			p.young = nil
		}
		if major && p.cfg.OnSwept != nil {
			p.cfg.OnSwept()
		}
	}
}

// sweep appends those of from that live to to, which may lie before them in the
// same array.
func (p *Profile) sweep(from, to []sample, isLive func(Ref) bool, keep bool) []sample {
	for i := range from {
		s := &from[i]
		s.size = p.sizeOf(s)
		if isLive(s.ref) {
			to = append(to, *s)
			continue
		}
		if !keep {
			continue
		}
		t := &p.tags[s.tag]
		t.kept += s.weight
		t.keptBytes += float64(s.weight * float64(s.size))
		if len(p.kept) == 2*maxKept {
			p.kept = append(p.kept[:0], p.kept[maxKept:]...)
		}
		s.ref = RefNull
		p.kept = append(p.kept, *s)
	}
	return to
}

// lists are the samples in use, the oldest first but for those of old objects
// that a collection has freed.
func (p *Profile) lists() [3][]sample {
	kept := p.kept
	return [...][]sample{kept[max(len(kept)-maxKept, 0):], p.old, p.young}
}

// Totals are the totals of each tag that has any, by tag. What died since the
// last collection is in use still.
func (p *Profile) Totals() []ProfileTotals {
	p.sum()
	var out []ProfileTotals
	for tag := range p.tags {
		if t := &p.tags[tag]; t.objects != 0 {
			out = append(out, ProfileTotals{Tag: uint32(tag), AllocObjects: t.objects, AllocBytes: t.bytes,
				InuseObjects: t.inuse, InuseBytes: t.inuseSize})
		}
	}
	return out
}

func (p *Profile) sum() {
	p.settle()
	for i := range p.tags {
		t := &p.tags[i]
		t.inuse, t.inuseSize = t.kept, t.keptBytes
	}
	for _, l := range [...][]sample{p.old, p.young} {
		for i := range l {
			s := &l[i]
			t := &p.tags[s.tag]
			t.inuse += s.weight
			t.inuseSize += float64(s.weight * float64(s.size))
		}
	}
}

// Samples calls f with each sample in use.
func (p *Profile) Samples(f func(ProfileSample)) {
	p.settle()
	for _, l := range p.lists() {
		for i := range l {
			s := &l[i]
			f(ProfileSample{Ref: s.ref, Tag: s.tag, Bytes: float64(s.weight * float64(s.size)), Ordinal: s.ordinal})
		}
	}
}

// Objects calls f with each object that was taken and is alive, and its tag:
// not with one of which only a payload was.
func (p *Profile) Objects(f func(ref Ref, tag uint32)) {
	for _, l := range [...][]sample{p.old, p.young} {
		for i := range l {
			if s := &l[i]; !s.payload {
				f(s.ref, s.tag)
			}
		}
	}
}

// FoldUnused counts the allocations of each tag that has nothing in use as those
// of the tag into, and returns the tags, which may be given again.
func (p *Profile) FoldUnused(into uint32) (unused []uint32) {
	p.sum()
	for tag := range p.tags {
		t := &p.tags[tag]
		if t.inuse != 0 || t.objects == 0 || uint32(tag) == into {
			continue
		}
		p.tags[into].objects += t.objects
		p.tags[into].bytes += t.bytes
		*t = tagTotals{}
		unused = append(unused, uint32(tag))
	}
	return unused
}
