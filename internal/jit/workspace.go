//go:build quickjs_jit && !android && !ios && (((linux || windows) && amd64) || ((darwin || linux) && arm64))

package jit

import (
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// A Workspace is the memory one compile builds and compiles in: its
// build's (ssa.Workspace) and its backend's (mir.Workspace). A compile
// takes one from the process's pool (GetWorkspace) and gives it back once
// its code is placed (PutWorkspace), so that a runtime holds none between
// its compiles: kept by each runtime, they were as big as its biggest
// recent compile, and outlived its compiling -- a server rendering React
// held 12.6 MiB of them a runtime after two renders, beside the 6.5 the
// JIT's budget counts. Pooled, the process keeps as many as compile at
// once, each as big as its recent compiles needed (rewind), and lets them
// go once nothing has compiled in them for workspaceAge of the pool's
// cycles, or for a flush age of a runtime's program (DropIdleWorkspaces),
// as V8 gives a compile's zone back. The pool's cycle (workClock) advances
// at each of the collector's cycles and at each flush's look, whichever
// comes first: how long a pooled workspace is kept is counted on it.
type Workspace struct {
	SSA ssa.Workspace
	MIR mir.Workspace
	// cycle is the pool's cycle (workClock) it was given back in, turn
	// the runtimes' flushes' count (workTurn) then, and bytes what it
	// kept.
	cycle uint64
	turn  uint64
	bytes int
	// cycles counts its own cycles, beside the pool's, and work what the
	// compiles in it have used of its arenas since the last (rewind).
	cycles, work uint64
	// dirty marks one given back unrewound (ReturnWorkspace), which its
	// next taker rewinds, bytes what it kept when last rewound.
	dirty bool
}

// workspaceAge is how many of the pool's cycles (workClock) a pooled
// workspace is kept unused.
const workspaceAge = 2

var (
	// workPool holds the workspaces no compile is using, the last given
	// back last: a compile takes the one used most recently, and the
	// others age.
	workPool struct {
		sync.Mutex
		free []*Workspace
	}
	// workPooled is what workPool's workspaces keep, in bytes, and
	// workIdle how many it holds.
	workPooled atomic.Int64
	workIdle   atomic.Int64
	// workCycle counts the collector's cycles, from the first workspace
	// given back (workArm), and workLooks the runtimes' flushes' looks at
	// the pool (DropIdleWorkspaces), whatever they found.
	workCycle atomic.Uint64
	workLooks atomic.Uint64
	workOnce  sync.Once
	// workTurn counts the looks at the pool as runtimes flush their code
	// (DropIdleWorkspaces) that found it holding a workspace.
	// workPool's lock guards it.
	workTurn uint64
)

// GetWorkspace is a workspace for one compile, the caller's until it
// gives it back (PutWorkspace, ReturnWorkspace): of those given back, the
// last one rewound, or else the last one, rewound here; or a new one.
func GetWorkspace() *Workspace { return getWorkspace(false) }

// GetWorkspaceOnWorker is GetWorkspace for a compile in the background's
// worker, which takes the last workspace given back unrewound
// (ReturnWorkspace) first, rewound here: the rewind is the worker's, not
// that of a runtime's goroutine compiling on the spot.
func GetWorkspaceOnWorker() *Workspace { return getWorkspace(true) }

// getWorkspace takes from the pool the last workspace given back that is
// dirty as dirty says, or else the last one, rewound if need be.
func getWorkspace(dirty bool) *Workspace {
	workPool.Lock()
	n := len(workPool.free)
	if n == 0 {
		workPool.Unlock()
		return &Workspace{}
	}
	i := n - 1
	for j := n - 1; j >= 0; j-- {
		if workPool.free[j].dirty == dirty {
			i = j
			break
		}
	}
	w := workPool.free[i]
	copy(workPool.free[i:], workPool.free[i+1:])
	workPool.free[n-1] = nil
	workPool.free = workPool.free[:n-1]
	workPooled.Add(-int64(w.bytes))
	workIdle.Add(-1)
	workPool.Unlock()
	if w.dirty {
		w.rewind()
	}
	return w
}

// rewind clears what the last compile built in w, at the cycle it ended
// in, and measures what it keeps. Its tables keep what the compiles of
// the cycle and the one before needed (ssa's and mir's RewindAt), a cycle
// being the pool's (workStamp) and the workspace's own, which passes each
// time its compiles have used as much of its arenas as it kept when the
// last passed: a compile far bigger than those after it has its chunks
// kept until the compiles after it have used twice as much, so that the
// next as big, should it come later, makes them again for no more than
// the work done meanwhile. Counted by the pool's cycles alone, which are
// few in a program whose heap is large, zlib's chunks in Octane, 55 to 62
// MB, were kept through every compile of Typescript's run and to the
// suite's end.
func (w *Workspace) rewind() {
	w.work += uint64(w.SSA.UsedBytes() + w.MIR.UsedBytes())
	if w.work >= uint64(w.bytes) {
		w.cycles++
		w.work = 0
	}
	w.SSA.RewindAt(w.cycle + w.cycles)
	w.MIR.RewindAt(w.cycle + w.cycles)
	w.bytes = w.SSA.Bytes() + w.MIR.Bytes()
	w.dirty = false
}

// PutWorkspace gives back w, rewound: nothing built in it may be used
// after. Its tables keep what its recent compiles needed (rewind), and the
// pool keeps it for workspaceAge of its cycles.
func PutWorkspace(w *Workspace) {
	workStamp(w)
	w.rewind()
	workGiveBack(w)
}

// ReturnWorkspace gives back w as it is, its next taker rewinding it
// (GetWorkspace, GetWorkspaceOnWorker): nothing built in it may be used
// after. Kept, aged and let go of as one rewound is, its bytes counted as
// it kept them when last rewound, and rewound at the cycle it was given
// back in. A compile in the background's install gives its workspace
// back so, on the runtime's goroutine: rewound there, a clear of what the
// compile built had been more than half of an install's time, and handed
// to a worker to rewind -- a task queued, a worker started -- about a
// quarter of what was left.
func ReturnWorkspace(w *Workspace) {
	workStamp(w)
	w.dirty = true
	workGiveBack(w)
}

// workStamp records in w the pool's cycle its compile ended in, which its
// rewind and its age are counted from.
func workStamp(w *Workspace) {
	workOnce.Do(func() { workArm(&workMark{}) })
	w.cycle = workClock()
}

// workClock is the pool's cycle: the collector's cycles and the flushes'
// looks counted together, so that it advances at whichever of them comes
// first: counted by the collector's alone, they were few in a program
// with a large heap, and an idle workspace was kept long. A workspace no
// compile has used for workspaceAge of them goes. A flush's look comes
// once a second of a program's running.
func workClock() uint64 { return workCycle.Load() + workLooks.Load() }

// workGiveBack puts w in the pool, the last given back.
func workGiveBack(w *Workspace) {
	workPool.Lock()
	w.turn = workTurn
	workPool.free = append(workPool.free, w)
	workPooled.Add(int64(w.bytes))
	workIdle.Add(1)
	workPool.Unlock()
}

// DropIdleWorkspaces, as a runtime's cache flushes its code -- once a
// flush age of its program's running, a second, at a back edge's check, a
// compile or a return to its host (internal/vm's flush) -- lets go of the
// pooled workspaces no compile has given back since the last such look:
// a program that has stopped compiling, and may run again much later or
// never, keeps none of its compiles' working memory past a flush age, as
// it keeps none of the code it no longer runs, which had been tens of
// megabytes after a large function's compile -- 32 MB after Octane, two
// of the collector's cycles past its last compile, which a host's one
// collection does not reach. Not at each return to the host, of which a
// turn has many -- reading a result's string is one -- nor at a parking,
// which comes mid-program: a workspace let go of so was made anew by the
// next turn's compiles, its pages faulted in again, 0.2 ms and a
// megabyte in each of Octane's benchmarks run once. A workspace given
// back since the last look is kept; a compile under way, its workspace
// out of the pool, keeps it; the compiles a turn makes share one as
// before. Each look is a cycle of the pool's (workClock), whatever it
// finds.
func DropIdleWorkspaces() {
	workLooks.Add(1)
	if workIdle.Load() == 0 {
		return
	}
	workPool.Lock()
	defer workPool.Unlock()
	turn := workTurn
	workTurn++
	workPoolDrop(func(w *Workspace) bool { return w.turn < turn })
}

// PooledWorkspaceBytes is what the process's pooled workspaces keep: the
// compiles' working memory, shared by every runtime, which no runtime's
// budget counts.
func PooledWorkspaceBytes() int64 { return workPooled.Load() }

// workMark is what the cycle's finalizer is set on: an object with a
// pointer, so that it is not a tiny allocation, whose finalizer could wait
// for the objects sharing its block.
type workMark struct{ _ *byte }

// workArm counts the collector's cycles: a finalizer it runs once a cycle
// lets go the workspaces unused for workspaceAge of the pool's cycles, and
// sets itself again, on the same object: it makes nothing, as over its
// memory limit Go begins a cycle for what a cycle's end makes.
func workArm(m *workMark) { runtime.SetFinalizer(m, workCycleOver) }

func workCycleOver(m *workMark) {
	workCycle.Add(1)
	workAge(workClock())
	workArm(m)
}

// workAge lets go the pooled workspaces given back workspaceAge of the
// pool's cycles before cycle or earlier, wherever they are in the pool: a
// workspace is stamped with its cycle before it takes the pool's lock
// (workStamp), so one given back by another goroutine meanwhile may lie
// before it in the pool and be younger.
func workAge(cycle uint64) {
	workPool.Lock()
	defer workPool.Unlock()
	workPoolDrop(func(w *Workspace) bool { return w.cycle+workspaceAge <= cycle })
}

// workPoolDrop lets go of the pooled workspaces gone says to, the others
// kept in their order. The caller holds the pool's lock.
func workPoolDrop(gone func(*Workspace) bool) {
	kept := 0
	for _, w := range workPool.free {
		if gone(w) {
			workPooled.Add(-int64(w.bytes))
			continue
		}
		workPool.free[kept] = w
		kept++
	}
	workIdle.Add(-int64(len(workPool.free) - kept))
	clear(workPool.free[kept:])
	workPool.free = workPool.free[:kept]
}
