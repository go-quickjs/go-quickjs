//go:build quickjs_jit && !android && !ios && (((linux || windows) && amd64) || ((darwin || linux) && arm64))

package jit

import (
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/compiler"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

// A workspace given back is the next one taken: the one used last.
func TestWorkspaceReused(t *testing.T) {
	a := GetWorkspace()
	PutWorkspace(a)
	if b := GetWorkspace(); b != a {
		t.Error("the workspace given back was not the next taken")
	} else {
		PutWorkspace(b)
	}
}

// A pooled workspace is let go once workspaceAge of the collector's
// cycles have passed with no compile using it, and the pool's bytes with
// it: kept, the collector marks it at every cycle of a process that
// compiles no more.
func TestWorkspaceAged(t *testing.T) {
	w := GetWorkspace()
	PutWorkspace(w)
	cycle := w.cycle
	workAge(cycle + workspaceAge - 1)
	if !pooled(w) {
		t.Fatalf("let go %d cycles after it was given back", workspaceAge-1)
	}
	workAge(cycle + workspaceAge)
	if pooled(w) {
		t.Fatalf("kept %d cycles after it was given back", workspaceAge)
	}
	// And by the collector's cycles themselves.
	w = GetWorkspace()
	PutWorkspace(w)
	for i := 0; i < 100 && pooled(w); i++ {
		runtime.GC()
		time.Sleep(time.Millisecond)
	}
	if pooled(w) {
		t.Fatal("kept through a hundred of the collector's cycles")
	}
}

// A pooled workspace goes as a runtime flushes (DropIdleWorkspaces) when
// no compile has given it back since the flush before, and the pool's
// bytes with it; one given back since is kept, for the next compiles to
// take; one a compile is using stays its.
func TestWorkspaceDroppedIdle(t *testing.T) {
	busy := GetWorkspace()
	w := GetWorkspace()
	PutWorkspace(w)
	if !pooled(w) {
		t.Fatal("not pooled")
	}
	DropIdleWorkspaces()
	if !pooled(w) {
		t.Fatal("a workspace given back since the last flush let go of at this one")
	}
	// A flush age whose compile takes it and gives it back: kept again.
	if GetWorkspace() != w {
		t.Fatal("the workspace given back was not the next taken")
	}
	PutWorkspace(w)
	DropIdleWorkspaces()
	if !pooled(w) {
		t.Fatal("a workspace used since the last flush let go of")
	}
	// A flush age with no compile: it goes.
	DropIdleWorkspaces()
	if pooled(w) {
		t.Fatal("an idle workspace kept through a flush age")
	}
	PutWorkspace(busy)
	if !pooled(busy) {
		t.Fatal("the workspace in use was not given back")
	}
	DropIdleWorkspaces()
	DropIdleWorkspaces()
	if pooled(busy) || workIdle.Load() != 0 || PooledWorkspaceBytes() != 0 {
		t.Fatalf("%d workspaces, %d bytes kept", workIdle.Load(), PooledWorkspaceBytes())
	}
}

// Runtimes on goroutines of their own compile at once, each in a
// workspace no other uses meanwhile.
func TestWorkspaceConcurrent(t *testing.T) {
	var wg sync.WaitGroup
	var mu sync.Mutex
	inUse := map[*Workspace]bool{}
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 1000 {
				w := GetWorkspace()
				mu.Lock()
				if inUse[w] {
					t.Error("a workspace taken twice")
				}
				inUse[w] = true
				mu.Unlock()
				mu.Lock()
				delete(inUse, w)
				mu.Unlock()
				PutWorkspace(w)
			}
		}()
	}
	wg.Wait()
	if n := PooledWorkspaceBytes(); n < 0 {
		t.Fatalf("%d bytes pooled", n)
	}
}

// pooled reports whether w is in the pool.
func pooled(w *Workspace) bool {
	workPool.Lock()
	defer workPool.Unlock()
	for _, x := range workPool.free {
		if x == w {
			return true
		}
	}
	return false
}

// A workspace given back unrewound (ReturnWorkspace) is kept, aged and let
// go of as one given back rewound is, a worker's ask takes it first and
// rewinds it (GetWorkspaceOnWorker), and an ask on the spot takes one
// rewound first (GetWorkspace): an idle process holds none of either.
func TestWorkspaceReturnedUnrewound(t *testing.T) {
	clean, dirty := GetWorkspace(), GetWorkspace()
	PutWorkspace(clean)
	// Past the collector's first cycle, so that a cycle never stamped
	// shows: the unrewound one is stamped with the cycle it is given back
	// in, which its rewind (ssa's and mir's RewindAt) and its age count
	// from, as a rewound one is.
	for i := 0; i < 100 && workCycle.Load() == 0; i++ {
		runtime.GC()
		time.Sleep(time.Millisecond)
	}
	c0 := workCycle.Load()
	if c0 == 0 {
		t.Fatal("no collector cycle counted")
	}
	ReturnWorkspace(dirty)
	if dirty.cycle < c0 {
		t.Fatalf("given back unrewound at cycle %d, stamped %d", c0, dirty.cycle)
	}
	if !pooled(clean) || !pooled(dirty) || !dirty.dirty || clean.dirty {
		t.Fatal("not pooled as given back")
	}
	if w := GetWorkspace(); w != clean {
		t.Fatal("the spot's ask did not take the rewound one first")
	} else {
		PutWorkspace(w)
	}
	if w := GetWorkspaceOnWorker(); w != dirty || w.dirty {
		t.Fatalf("the worker's ask took %p (dirty %v), want %p rewound", w, w.dirty, dirty)
	} else {
		ReturnWorkspace(w)
	}
	// Aged by the collector's cycles, as a rewound one is.
	cycle := dirty.cycle
	workAge(cycle + workspaceAge - 1)
	if !pooled(dirty) {
		t.Fatalf("let go %d cycles after it was given back", workspaceAge-1)
	}
	workAge(cycle + workspaceAge)
	if pooled(dirty) || pooled(clean) {
		t.Fatalf("kept %d cycles after it was given back", workspaceAge)
	}
	// And at two flushes with no compile between.
	w := GetWorkspace()
	ReturnWorkspace(w)
	DropIdleWorkspaces()
	DropIdleWorkspaces()
	if pooled(w) || workIdle.Load() != 0 || PooledWorkspaceBytes() != 0 {
		t.Fatalf("%d workspaces, %d bytes kept idle", workIdle.Load(), PooledWorkspaceBytes())
	}
}

// A workspace given back workspaceAge of the pool's cycles ago goes at an
// aging wherever it lies in the pool. Stamped with its cycle before it
// takes the pool's lock, one may lie after a younger one another
// goroutine gave back meanwhile: the aging let go of the oldest only up to
// the first workspace too young to go, and kept the older one behind it.
func TestWorkspaceAgedOutOfOrder(t *testing.T) {
	// Serial: the pool and its cycles are the process's.
	cycle := workClock()
	young, old := &Workspace{cycle: cycle + 1}, &Workspace{cycle: cycle}
	t.Cleanup(func() {
		workPool.Lock()
		defer workPool.Unlock()
		workPoolDrop(func(w *Workspace) bool { return w == young || w == old })
	})
	// Given back in the order two compiles' givers took the lock in.
	workGiveBack(young)
	workGiveBack(old)
	workAge(cycle + workspaceAge)
	if pooled(old) {
		t.Errorf("kept %d cycles after it was given back, behind a younger one", workspaceAge)
	}
	if !pooled(young) {
		t.Errorf("let go %d cycles after it was given back", workspaceAge-1)
	}
}

// A workspace keeps a big compile's chunks while the compiles after it
// have used less than twice what it kept, and lets them go after, with no
// collector cycle or flush between: counted by the pool's cycles alone,
// zlib's chunks, 55 to 62 MB, were kept to the end of Octane run whole.
// The test sets the compiles' pool cycle itself (what workStamp would),
// holding the pool's clock still: a collection the process's other tests
// or a small GOGC bring would otherwise pass a cycle and let the chunks
// go whatever the work.
func TestWorkspaceLetsGoOfABigCompile(t *testing.T) {
	t.Parallel()
	big := lowerForWorkspace(t, `function f(a,n){var s=0,t=0;for(var i=0;i<n;i++){`+
		strings.Repeat(`if(a[i]>s){s=s+a[i];t=t-1}else{t=t+a[i]}`, 200)+`}return s+t}`)
	small := lowerForWorkspace(t, `function g(a,n){var s=0;for(var i=0;i<n;i++){`+
		strings.Repeat(`if(a[i]>s){s=s+a[i]}`, 4)+`}return s}`)
	// compile compiles p in w and gives w back as PutWorkspace does, but
	// to no pool: what the compile used of w's arenas, and what w keeps
	// for its next compile.
	compile := func(w *Workspace, p *ir.Program) (used, kept int) {
		f, err := ssa.BuildIn(&w.SSA, p, layout{p.Regs, -1, nil, nil, nil, nil, nil})
		if err != nil {
			t.Fatal(err)
		}
		f.FrameLocals, f.ThisSlot = p.Regs, -1
		ssa.Optimize(f)
		if _, err := mir.CompileWith(&w.MIR, f, testEncoding, mir.Settings()); err != nil {
			t.Fatal(err)
		}
		used = w.SSA.UsedBytes() + w.MIR.UsedBytes()
		w.cycle = 1
		w.rewind()
		return used, w.bytes
	}
	alone := new(Workspace)
	compile(alone, small)
	_, want := compile(alone, small)
	w := new(Workspace)
	_, kept := compile(w, big)
	if kept < 8*want {
		t.Fatalf("the big compile keeps %d bytes, small ones %d: not big enough to tell", kept, want)
	}
	work, n := 0, 0
	for ; n < 100000; n++ {
		used, got := compile(w, small)
		work += used
		if work < kept && got < kept/2 {
			t.Fatalf("%d compiles after the big one, which used %d bytes, the workspace keeps %d of its %d: let go of before the compiles after it had used as much", n+1, work, got, kept)
		}
		if got <= kept/4 {
			break
		}
	}
	// Its chunks go once the compiles after it have used twice what it
	// kept, at most a compile later.
	if work > 2*kept+2*want {
		t.Fatalf("the workspace kept the big compile's %d bytes through %d compiles that used %d", kept, n+1, work)
	}
}

// lowerForWorkspace is the register program of src's one function.
func lowerForWorkspace(t *testing.T, src string) *ir.Program {
	t.Helper()
	prog, err := parser.Parse(src, parser.Options{})
	if err != nil {
		t.Fatal(err)
	}
	top, err := compiler.Compile(prog, compiler.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range top.Constants {
		if c.Kind == bytecode.ConstFunction {
			p, err := jitcompile.LowerReg(c.Fn.RegCode(), c.Fn)
			if err != nil {
				t.Fatal(err)
			}
			return p
		}
	}
	t.Fatal("no function")
	return nil
}

// TestCyclesOfThePoolMakeNothing: the pool's count of Go's cycles makes nothing on Go's heap
// as it is told of one and waits for the next: over its memory limit Go would begin that for
// it.
func TestCyclesOfThePoolMakeNothing(t *testing.T) {
	// Serial: counts allocations, and ages the process's pooled workspaces.
	m := &workMark{}
	if n := testing.AllocsPerRun(100, func() {
		workCycleOver(m)
		runtime.SetFinalizer(m, nil)
	}); n != 0 {
		t.Errorf("a cycle counted makes %v objects", n)
	}
}
