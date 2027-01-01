package vm

import (
	"encoding/binary"
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// Profiles of the engine's heap (docs/engine-heap-design.md, "Profiles"): which
// functions allocate, by samples, and what a client of the inspector asks of the
// heap (heap_snapshot.go, heap_timeline.go).

// heapProfile is what a runtime keeps for them, made with the first and kept
// until the runtime closes; nil in every other.
type heapProfile struct {
	_ [0]func()
	// sampling is how many HeapSamplers are under way (sampleCalls).
	sampling int
	// walk and stack are sampleStack's, used again by each sample.
	walk  stackWalk
	stack []stackFn
	ids   heapIDs
	// strRefill says that Go fills what a routine of strings' takes them from
	// (jitCallUnderWay).
	strRefill bool
}

// heapSampled reports whether r's allocations are sampled.
func (r *Runtime) heapSampled() bool { return r.heapProf != nil && r.heapProf.sampling != 0 }

func (r *Runtime) heapProfiled() *heapProfile {
	if r.heapProf == nil {
		r.heapProf = &heapProfile{}
	}
	return r.heapProf
}

// HeapUsage is what a runtime's heap has: Used of the Total it has taken of the
// system, as of the last collection and with what was allocated since, and on
// Go's heap Payloads -- buffers, the text of long strings, the tables of maps --
// and Records, the engine's own of layouts and functions.
type HeapUsage struct{ Used, Total, Payloads, Records uint64 }

// HeapUsage is the runtime's now, nothing once it is closed.
func (r *Runtime) HeapUsage() HeapUsage {
	if r == nil || r.heap == nil || r.heapClosed {
		return HeapUsage{}
	}
	st := r.heap.MemoryStats()
	return HeapUsage{
		Used:     st.OccupiedLineBytes + st.SmallAllocatedSinceGC + st.LargeObjectBytes,
		Total:    st.CommittedHeapBytes,
		Payloads: st.GoExternalBytes,
		Records:  st.RecordBytes + st.RecordSideBytes,
	}
}

// HeapSamplerConfig says what a HeapSampler takes.
type HeapSamplerConfig struct {
	// Rate is the mean number of bytes between two samples, 0 to take every
	// allocation.
	Rate uint64
	// Depth is how many frames of a stack are kept, the innermost: 128 if 0.
	Depth int
	// KeepMinor and KeepMajor have what a minor or a major collection frees
	// count as in use still.
	KeepMinor, KeepMajor bool

	seed uint64 // a test's
}

// HeapSampler samples a runtime's allocations with the stacks that made them. A
// runtime may have several, each its owner's.
type HeapSampler struct {
	r      *Runtime
	p      *heap.Profile
	depth  int
	stacks heapStacks
	ended  bool
}

// SampleHeap begins to sample what r allocates; nil for a closed runtime.
func (r *Runtime) SampleHeap(cfg HeapSamplerConfig) *HeapSampler {
	if r == nil || r.heap == nil || r.heapClosed {
		return nil
	}
	if cfg.Depth <= 0 {
		cfg.Depth = 128
	}
	s := &HeapSampler{r: r, depth: cfg.Depth}
	s.stacks.init()
	hp := r.heapProfiled()
	hp.sampling++
	r.sampleCalls()
	s.p = r.heap.StartProfile(heap.ProfileConfig{Rate: cfg.Rate, KeepMinor: cfg.KeepMinor, KeepMajor: cfg.KeepMajor,
		Seed: cfg.seed, OnSample: s.sample, OnSwept: s.swept})
	return s
}

// Stop ends the sampling. What was sampled may be asked for still.
func (s *HeapSampler) Stop() {
	if s.ended {
		return
	}
	s.ended = true
	s.r.heapProf.sampling--
	if !s.r.heapClosed {
		s.p.Stop()
		s.r.sampleCalls()
	}
}

func (s *HeapSampler) sample(heap.Ref, uint64) uint32 {
	hp := s.r.heapProf
	hp.stack = s.r.sampleStack(hp.stack[:0], s.depth)
	tag := s.stacks.of(s.r, hp.stack)
	clear(hp.stack)
	return tag
}

// swept lets go of the stacks that nothing in use was allocated by, once there
// are many: a host that runs new scripts for days would else keep one for each
// function that ever allocated. What they allocated counts as (other stacks)'.
func (s *HeapSampler) swept() {
	s.stacks.known = nil
	if s.stacks.count() >= s.stacks.full {
		s.stacks.let(s.p.FoldUnused(stackOther))
		s.stacks.full = max(stacksLeast, 2*s.stacks.count())
	}
}

// HeapFrame is a frame of a stack that allocated.
type HeapFrame struct {
	_ [0]func()
	// Name is the function's, or the built-in's; empty for a function without
	// one, and "<main>" or the like for the code of a script. Script is where it
	// is, "" for a built-in, and Debug the script as the debugger knows it, nil
	// in a runtime without one.
	Name, Script string
	Debug        *DebugScript
	// Line and Column are where the function allocated or called from, and
	// StartLine and StartColumn where it begins, from 1; 0 where unknown.
	Line, Column, StartLine, StartColumn int32
	// Native says it is a built-in, TopLevel the code of a script or a module
	// that is in no function.
	Native, TopLevel bool
}

// HeapStackTotals are the allocations of one stack, estimated.
type HeapStackTotals struct {
	// Stack are the frames, by their index in HeapProfile's, the innermost
	// first.
	Stack                    []uint32
	tag                      uint32
	AllocObjects, AllocBytes float64
	InuseObjects, InuseBytes float64
}

// HeapSample is an allocation in use: which of HeapProfile's Stacks made it,
// the bytes it stands for and its number.
type HeapSample struct {
	Stack   int
	Bytes   float64
	Ordinal uint64
}

// HeapProfile is what a HeapSampler has found. What was in use is that as of the
// last collection, and what was allocated since.
type HeapProfile struct {
	Rate    uint64
	Frames  []HeapFrame
	Stacks  []HeapStackTotals
	Samples []HeapSample
}

// Profile is what was found so far, its samples listed if they are asked for.
func (s *HeapSampler) Profile(samples bool) *HeapProfile {
	hp := &HeapProfile{Rate: s.p.Rate(), Frames: slices.Clone(s.stacks.frames)}
	index := make(map[uint32]int)
	for _, t := range s.p.Totals() {
		index[t.Tag] = len(hp.Stacks)
		hp.Stacks = append(hp.Stacks, HeapStackTotals{Stack: s.stacks.at[t.Tag], tag: t.Tag,
			AllocObjects: t.AllocObjects, AllocBytes: t.AllocBytes, InuseObjects: t.InuseObjects, InuseBytes: t.InuseBytes})
	}
	if samples {
		s.p.Samples(func(m heap.ProfileSample) {
			hp.Samples = append(hp.Samples, HeapSample{Stack: index[m.Tag], Bytes: m.Bytes, Ordinal: m.Ordinal})
		})
	}
	return hp
}

// HeapTree is a profile's stacks as a tree of functions, each under the one that
// called it, the way V8 has them: one node for a function there, wherever in it
// the calls were made.
type HeapTree struct {
	// Nodes begins with the root, which is no function.
	Nodes []HeapTreeNode
	// Of is, by a stack of the profile, the node of its innermost frame.
	Of []int
}

// HeapTreeNode is a function in the tree.
type HeapTreeNode struct {
	_        [0]func()
	Frame    int // one of the frames that are this function's; the root's -1
	Children []int
}

// Tree makes the tree of p's stacks.
func (p *HeapProfile) Tree() *HeapTree {
	t := &HeapTree{Nodes: []HeapTreeNode{{Frame: -1}}}
	same := func(a, b *HeapFrame) bool {
		return a.Name == b.Name && a.Script == b.Script && a.StartLine == b.StartLine && a.StartColumn == b.StartColumn && a.Debug == b.Debug
	}
	for i := range p.Stacks {
		at := 0
		stack := p.Stacks[i].Stack
	frames:
		for k := len(stack) - 1; k >= 0; k-- {
			f := int(stack[k])
			for _, c := range t.Nodes[at].Children {
				if same(&p.Frames[t.Nodes[c].Frame], &p.Frames[f]) {
					at = c
					continue frames
				}
			}
			t.Nodes = append(t.Nodes, HeapTreeNode{Frame: f})
			c := len(t.Nodes) - 1
			t.Nodes[at].Children = append(t.Nodes[at].Children, c)
			at = c
		}
		t.Of = append(t.Of, at)
	}
	return t
}

// heapStacks has each stack that allocated, once, by its tag. A frame is kept by
// its name and place, and not by its function, which would live as long as the
// profile: code evaluated again and again has one stack.
type heapStacks struct {
	_      [0]func()
	at     [][]uint32 // by tag: the frames, by their index in frames
	free   []uint32   // the tags let go of
	byKey  map[string]uint32
	frames []HeapFrame
	byName map[string]uint32
	// known are the frames of functions seen since the last major collection,
	// whose names hold no function: one lives no longer for being sampled.
	known         map[weak.Pointer[bytecode.Function]][]knownFrame
	key, frameKey []byte
	// full is how many stacks there may be before some are let go of.
	full int
}

type knownFrame struct{ pc, frame uint32 }

// The stack of what is allocated while no script runs, and the one that those
// let go of are counted by.
const (
	stackHost = iota
	stackOther
)

const stacksLeast = 4096

func (t *heapStacks) count() int { return len(t.at) - len(t.free) }

func (t *heapStacks) init() {
	t.byKey, t.byName, t.full = make(map[string]uint32), make(map[string]uint32), stacksLeast
	for _, name := range [...]string{stackHost: "(host)", stackOther: "(other stacks)"} {
		t.at = append(t.at, []uint32{t.frame(HeapFrame{Name: name, Native: true})})
	}
}

// of is the tag of a stack.
func (t *heapStacks) of(r *Runtime, stack []stackFn) uint32 {
	if len(stack) == 0 {
		return stackHost
	}
	key := t.key[:0]
	var frames [128]uint32
	list := frames[:0]
	for i := range stack {
		f := t.frameOf(r, &stack[i])
		list = append(list, f)
		key = binary.LittleEndian.AppendUint32(key, f)
	}
	t.key = key
	if tag, ok := t.byKey[string(key)]; ok {
		return tag
	}
	tag := uint32(len(t.at))
	if n := len(t.free); n != 0 {
		tag, t.free = t.free[n-1], t.free[:n-1]
		t.at[tag] = slices.Clone(list)
	} else {
		t.at = append(t.at, slices.Clone(list))
	}
	t.byKey[string(key)] = tag
	return tag
}

func (t *heapStacks) frameOf(r *Runtime, f *stackFn) uint32 {
	if f.fn == nil {
		return t.frame(HeapFrame{Name: f.native, Native: true})
	}
	fn := weak.Make(f.fn)
	for _, k := range t.known[fn] {
		if k.pc == f.pc {
			return k.frame
		}
	}
	out := HeapFrame{Name: f.fn.Name, TopLevel: f.fn.TopLevel}
	if s := f.fn.Script; s != nil {
		if out.Script = s.SourceURL(); out.Script == "" {
			out.Script = s.Name
		}
		out.StartLine, out.StartColumn = s.Position(f.fn.Start)
		if r.debug != nil {
			out.Debug = r.debug.byScript[s]
		}
	}
	out.Line, out.Column = out.StartLine, out.StartColumn
	if f.pc != noPC {
		if line, col := f.fn.PositionAt(f.pc); line != 0 {
			out.Line, out.Column = line, col
		}
	}
	at := t.frame(out)
	if t.known == nil {
		t.known = make(map[weak.Pointer[bytecode.Function]][]knownFrame)
	}
	t.known[fn] = append(t.known[fn], knownFrame{f.pc, at})
	return at
}

// frame is the index of f in frames.
func (t *heapStacks) frame(f HeapFrame) uint32 {
	key := append(t.frameKey[:0], f.Name...)
	key = append(append(append(key, 0), f.Script...), 0)
	id := 0
	if f.Debug != nil {
		id = f.Debug.ID
	}
	for _, n := range [...]int32{f.Line, f.Column, f.StartLine, f.StartColumn, int32(id)} {
		key = binary.LittleEndian.AppendUint32(key, uint32(n))
	}
	t.frameKey = key
	at, ok := t.byName[string(key)]
	if !ok {
		at = uint32(len(t.frames))
		t.frames = append(t.frames, f)
		t.byName[string(key)] = at
	}
	return at
}

// let gives up the stacks of tags, and the frames that no other has.
func (t *heapStacks) let(tags []uint32) {
	for _, tag := range tags {
		if tag > stackOther {
			t.at[tag] = nil
			t.free = append(t.free, tag)
		}
	}
	old := t.frames
	t.frames, t.known = nil, nil
	clear(t.byName)
	clear(t.byKey)
	for tag, stack := range t.at {
		if stack == nil {
			continue
		}
		// A list of its own: a profile that was given has the old one.
		key, now := t.key[:0], make([]uint32, len(stack))
		for i, f := range stack {
			now[i] = t.frame(old[f])
			key = binary.LittleEndian.AppendUint32(key, now[i])
		}
		t.key, t.at[tag] = key, now
		if tag > stackOther {
			t.byKey[string(key)] = uint32(tag)
		}
	}
}
