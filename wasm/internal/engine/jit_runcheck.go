//go:build quickjs_jit && !android && !ios && ((amd64 && (linux || windows)) || (arm64 && (darwin || linux)))

package engine

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// runChecker is what tests check of the placing and dropping of code
// (jit_run.go). It is nil but in the test binaries whose init sets it.
type runChecker struct {
	// bound is how long a writer waits for one exec.
	bound time.Duration
	// inside counts the entries into native code, less the exits, a Code's
	// by its id: a word may name a Code for a moment though its exec turns
	// back.
	inside sync.Map
}

var runChecks *runChecker

// CheckRunsForTest has every place that places or drops code check that no
// thread is in it, and every place that resumes native code check that the
// code its frames return into was not dropped. An init of a test's calls it.
func CheckRunsForTest() { runChecks = &runChecker{bound: 5 * time.Minute} }

// await takes a token (codeJIT.left), and fails where none comes: the exec of
// record r has been in the code for longer than any test's native code runs
// between exits.
func (c *runChecker) await(cj *codeJIT, r *execRun) {
	t := time.NewTimer(c.bound)
	defer t.Stop()
	select {
	case <-cj.left:
	case <-t.C:
		if r.in.Load() != cj.id {
			return
		}
		var x *exec
		jitExecs.mu.Lock()
		for _, e := range jitExecs.list {
			if e.run == r {
				x = e.x.Value()
			}
		}
		jitExecs.mu.Unlock()
		b := make([]byte, 1<<20)
		panic(fmt.Sprintf("wasm jit: code %d waited %v for exec %p, whose record %p still names it\n%s", cj.id, c.bound, x, r, b[:runtime.Stack(b, true)]))
	}
}

// enter notes that exec x goes into lv's code at address at, of code nat,
// which it is in the Code for, and fails unless nat was not dropped, nor the
// code any frame of the level's returns into. A writer reads the chains of
// levels, and would not find a level missing from its chain: the exec reads
// its own.
func (c *runChecker) enter(x *exec, lv *jitLevel, nat *nativeFn, at uintptr) {
	c.count(lv.cj).Add(1)
	if nat.place.dropped.Load() || at < nat.base || at >= nat.end {
		panic(fmt.Sprintf("wasm jit: code %d entered at %#x, code from %#x to %#x, dropped %v", lv.cj.id, at, nat.base, nat.end, nat.place.dropped.Load()))
	}
	rs := x.jit.rs
	entries := x.rsEntries(lv, nil)
	for k := 1; k < len(entries); k++ {
		fn, ret := uint32(rs[entries[k-1]+2]>>32), uintptr(rs[entries[k]])
		n := lv.inst.Code.get(fn).native.Load()
		if n != nil {
			n = n.holding(ret)
		}
		if n == nil || n.place.dropped.Load() || ret < n.base || ret >= n.end {
			panic(fmt.Sprintf("wasm jit: code %d: a frame of function %d returns to %#x, in no code of its", lv.cj.id, fn, ret))
		}
	}
}

// outside fails unless exec x is in no Code, as whatever waits for a writer
// has to be.
func (c *runChecker) outside(x *exec) {
	if id := x.jit.run.in.Load(); id != 0 {
		panic(fmt.Sprintf("wasm jit: exec %p waits for a writer in code %d", x, id))
	}
}

// leave notes that an exec is out of the native code enter saw it into.
func (c *runChecker) leave(cj *codeJIT) { c.count(cj).Add(-1) }

func (c *runChecker) count(cj *codeJIT) *atomic.Int64 {
	n, ok := c.inside.Load(cj.id)
	if !ok {
		n, _ = c.inside.LoadOrStore(cj.id, new(atomic.Int64))
	}
	return n.(*atomic.Int64)
}

// idle fails unless no exec is in cj's code and no frame of cj's levels goes
// on in the bytes from base to end: as those are about to be given back, or
// were just written. The writer calls it.
func (c *runChecker) idle(cj *codeJIT, base, end uintptr) {
	if n := c.count(cj).Load(); n != 0 {
		panic(fmt.Sprintf("wasm jit: code %d written with %d threads in it", cj.id, n))
	}
	for _, p := range cj.pins() {
		if base <= p && p < end {
			panic(fmt.Sprintf("wasm jit: code %d: bytes %#x to %#x reused, a frame goes on at %#x", cj.id, base, end, p))
		}
	}
}
