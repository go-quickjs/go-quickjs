//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"hash/maphash"
	"sync"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// Every compile the package's tests make from a snapshot is held to this: what
// the snapshot shares with the runtime, by a list's header and not by a copy,
// is at the compile's end as it was when the snapshot took it. Exits, installs
// and the collector's sweeps append to such a list or make it anew; one that
// writes into it writes what a worker is reading.
//
// It knows a list by its address and keeps what its words hash to, so that it
// keeps nothing alive.
func init() {
	jitSnapFuncGatherers = append(jitSnapFuncGatherers, func(s *jitSnapshot, _ *jitRegFeedback) {
		held := map[uintptr]jitHeldList{}
		jitSnapShares(s, false, func(name string, p unsafe.Pointer, n uintptr) {
			held[uintptr(p)] = jitHeldList{n, jitHeldSum(p, n)}
		})
		if len(held) != 0 {
			jitHeldLists.Store(weak.Make(s), held)
		}
	})
	jitSnapFinishers[jitFinishEntries] = append(jitSnapFinishers[jitFinishEntries], func(s *jitSnapshot) {
		if name := jitSnapWritten(s); name != "" {
			panic("jit: " + name + ", which a compile's snapshot shares, was written into before the compile ended")
		}
	})
}

// jitHeldLists has the lists of each snapshot that no finish has seen yet, by
// address (map[uintptr]jitHeldList).
var jitHeldLists sync.Map

var jitHeldSeed = maphash.MakeSeed()

// jitHeldList is a list's length in bytes, and what they hashed to.
type jitHeldList struct {
	n   uintptr
	sum uint64
}

func jitHeldSum(p unsafe.Pointer, n uintptr) uint64 {
	return maphash.Bytes(jitHeldSeed, unsafe.Slice((*byte)(p), n))
}

// jitSnapWritten names a list s shares that is not as it was at s's gather, or
// is "".
func jitSnapWritten(s *jitSnapshot) (written string) {
	x, ok := jitHeldLists.LoadAndDelete(weak.Make(s))
	if !ok {
		return ""
	}
	held := x.(map[uintptr]jitHeldList)
	jitSnapShares(s, true, func(name string, p unsafe.Pointer, n uintptr) {
		// A list is longer here where a question asked after the gather
		// appended to it, and another where that made it anew.
		if h, ok := held[uintptr(p)]; ok && h.n <= n && jitHeldSum(p, h.n) != h.sum && written == "" {
			written = name
		}
	})
	return written
}

// jitSnapShares calls f with each list s shares with the runtime. Of what the
// code learned, a snapshot has the lists once its questions are asked (late),
// which taken says they are, and until then its function's.
func jitSnapShares(s *jitSnapshot, taken bool, f func(name string, p unsafe.Pointer, n uintptr)) {
	caches := func(where string, ic []propCache) {
		for i := range ic {
			if ic[i].poly == nil || ic[i].poly.seen == nil {
				continue
			}
			seen := ic[i].poly.seen
			at := fmt.Sprintf("the %s site %d's ", where, i)
			jitSnapSharesList(f, at+"additions", seen.deep)
			jitSnapSharesList(f, at+"reads", seen.reads)
			jitSnapSharesAccessors(f, at, seen.accessors)
		}
	}
	p := &s.d.prop
	caches("property", p.ic)
	for _, m := range []map[int32]jitPropCopied{p.lit, p.known} {
		for _, c := range m {
			if c.c != nil {
				caches("made", []propCache{*c.c})
			}
		}
	}
	jitSnapSharesList(f, "the learned sites", p.poly)
	for i := range p.poly {
		x, at := &p.poly[i], fmt.Sprintf("the learned site at %d's ", p.poly[i].pc)
		jitSnapSharesList(f, at+"cases", x.cases)
		jitSnapSharesList(f, at+"reads", x.reads)
		jitSnapSharesList(f, at+"additions", x.adds)
		jitSnapSharesList(f, at+"missed", x.missed)
		jitSnapSharesAccessors(f, at, x.accessors)
	}
	jitSnapSharesList(f, "the constants", s.d.consts.consts)
	d := &s.d.native
	for name, l := range map[string][]int32{"failed": d.failed, "bigints": d.bigints, "bigwide": d.bigwide,
		"notInline": d.notInline, "hostsLeft": d.hostsLeft, "typedReads": d.typedReads,
		"stringReads": d.stringReads, "keyedReads": d.keyedReads, "keyedWrites": d.keyedWrites} {
		jitSnapSharesList(f, name, l)
	}
	jitSnapSharesList(f, "regCallsMade", d.made)
	l := s.d.calls.tg.live
	if taken {
		l = s.d.calls.tg.learned
	}
	if l == nil || l.jitLearned == nil {
		return
	}
	jitSnapSharesList(f, "resumed", l.resumed)
	jitSnapSharesList(f, "failedEntries", l.failedEntries)
	jitSnapSharesList(f, "genericCalls", l.genericCalls)
	jitSnapSharesList(f, "leafMissed", l.leafMissed)
	jitSnapSharesList(f, "unfedCalls", l.unfedCalls)
	jitSnapSharesList(f, "viaLeaves", l.viaLeaves)
	jitSnapSharesList(f, "stepResults", l.stepResults)
	jitSnapSharesList(f, "genSteps", l.genSteps)
	for i := range l.genSteps {
		jitSnapSharesList(f, "a step's generators", l.genSteps[i].cls)
	}
}

func jitSnapSharesList[T any](f func(string, unsafe.Pointer, uintptr), name string, l []T) {
	if len(l) != 0 {
		f(name, unsafe.Pointer(&l[0]), uintptr(len(l))*unsafe.Sizeof(l[0]))
	}
}

func jitSnapSharesAccessors(f func(string, unsafe.Pointer, uintptr), at string, l []jitAccessorCase) {
	jitSnapSharesList(f, at+"accessors", l)
	for i := range l {
		jitSnapSharesList(f, at+"accessors' holders", l[i].up)
		jitSnapSharesList(f, at+"accessors' holders' layouts", l[i].shapes)
	}
}

// The check finds a list written into, and not one made anew: a sweep of what a
// function learned, of which something died, leaves every list its snapshot
// shares as it was.
func TestSweepLeavesWhatASnapshotShares(t *testing.T) {
	t.Parallel()
	gone, live := &shape{recordID: 1, recordDead: true}, &shape{recordID: 2}
	fresh := func() (*jitSnapshot, *jitLearned) {
		seen := &propSeen{
			deep:      []jitDeepSeen{{from: gone}, {from: live}},
			reads:     []jitDeepRead{{shape: gone, idx: 1}, {shape: live, idx: 2}},
			accessors: []jitAccessorCase{{shape: gone, idx: 1}, {shape: live, idx: 2}},
		}
		l := &jitLearned{
			regLitReads: map[int32]*propCache{0: {poly: &propPoly{seen: seen}}},
			poly: []jitPolySite{{
				cases:     []propCache{{shape: gone}, {shape: live}},
				reads:     []jitDeepRead{{shape: gone}, {shape: live}},
				adds:      []jitDeepAdd{{from: gone}, {from: live}},
				accessors: []jitAccessorCase{{shape: gone}, {shape: live}},
				missed:    []jitMissed{{shape: gone}, {shape: live}},
			}},
			stepResults: []jitStepResult{{pc: 1, shape: gone}, {pc: 2, shape: live}},
		}
		e := &jitEntry{jitLearned: l}
		s := &jitSnapshot{jitSnapRoot: &jitSnapRoot{}}
		s.d.prop.lit = map[int32]jitPropCopied{0: {c: s.propCopyCache(l.regLitReads[0])}}
		s.d.prop.poly = jitPolyTake(e)
		s.d.calls.tg.live, s.d.calls.tg.learned = e, jitLearnedCopy(e)
		jitSnapFuncGatherers[len(jitSnapFuncGatherers)-1](s, nil)
		return s, l
	}
	s, l := fresh()
	seen := l.regLitReads[0].poly.seen
	sweepJITLearnedPropWeak(l, true, func(heap.Ref) bool { return true }, func(_ heap.RecordTable, id uint32) bool { return id != 1 })
	p := &l.poly[0]
	for name, n := range map[string]int{"additions": len(seen.deep), "reads": len(seen.reads), "accessors": len(seen.accessors),
		"learned cases": len(p.cases), "learned reads": len(p.reads), "learned additions": len(p.adds),
		"learned accessors": len(p.accessors), "missed": len(p.missed), "steps' results": len(l.stepResults)} {
		if n != 1 {
			t.Errorf("%d %s after the sweep, want the one that is alive", n, name)
		}
	}
	if name := jitSnapWritten(s); name != "" {
		t.Errorf("the sweep wrote into %s", name)
	}
	s, l = fresh()
	l.stepResults[0].pc = 7
	if name := jitSnapWritten(s); name != "stepResults" {
		t.Errorf("a step's result written in place: the check names %q", name)
	}
}

// TestNoteOwnAccessorLeavesWhatASnapshotShares checks that replacing an own
// accessor function at the same shape and slot copies propSeen.accessors
// instead of overwriting the backing array shared with a snapshot.
func TestNoteOwnAccessorLeavesWhatASnapshotShares(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	v, err := r.Run(compileForTest(t, `
		var o = {};
		Object.defineProperty(o, "x", { get() { return 1; }, configurable: true });
		o;
	`))
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	o := v.Object()
	idx := r.objFindOwn(o, r.Intern("x"))
	if idx < 0 {
		t.Fatal("own accessor slot not found")
	}
	c := &propCache{}
	r.jitNoteOwnAccessor(c, o, idx, false)
	if c.poly == nil || c.poly.seen == nil || len(c.poly.seen.accessors) != 1 {
		t.Fatalf("expected 1 recorded accessor, got %+v", c.poly)
	}
	snap := c.poly.seen.accessors
	origFn := snap[0].fn

	s := &jitSnapshot{jitSnapRoot: &jitSnapRoot{}}
	s.d.prop.ic = []propCache{*c}
	jitSnapFuncGatherers[len(jitSnapFuncGatherers)-1](s, nil)

	if _, err := r.Run(compileForTest(t, `
		Object.defineProperty(o, "x", { get() { return 2; }, configurable: true });
	`)); err != nil {
		t.Fatalf("redefine: %v", err)
	}
	r.jitNoteOwnAccessor(c, o, idx, false)
	if got := c.poly.seen.accessors[0].fn; got == origFn {
		t.Fatal("expected updated accessor function in propSeen.accessors")
	}
	if snap[0].fn != origFn {
		t.Fatalf("snapshot slice mutated: got %v, want %v", snap[0].fn, origFn)
	}
	if name := jitSnapWritten(s); name != "" {
		t.Fatalf("jitNoteOwnAccessor wrote into %s", name)
	}
}
