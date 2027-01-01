package regcomp

import (
	"runtime"
	"sync"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/gopace"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// Freezing: when functions no call has run go into blocks (frozenBlock), and
// who puts them there.
//
// A compile's functions not run as their ASTs are let go of (AgeASTs) are
// frozen from then on, a block at a time, by the process's one worker
// (freezeQueue). Counted, an age of its own for the freezing, 4, 6 or 10
// cycles, spared some functions that a load calls late a thaw, and gave no
// load or run of Web Tooling any CPU time back.
// A function is frozen with its maker where the maker is frozen: nothing has
// a hold on it then, since only a maker that has run gives out the functions
// it makes; and with its RegLater left in its place where the maker has run,
// for the closures of it there may be. Either way its first call, on
// whatever runtime's goroutine, thaws its body and the heads of the
// functions it makes, under its RegLater's lock, once for every runtime that
// shares the program.

// freezeBytes is about how much of a block the worker writes before it
// publishes it: some two hundred functions, a third of a millisecond's work.
const freezeBytes = 32 << 10

// freezeQueue is the compiles whose functions are to be frozen, and the
// goroutine that does it, which there is while the queue holds any. It holds
// them weakly, and by a pointer for a block's time alone: a program let go
// of is collected, queued or half frozen. It belongs to no runtime: closing
// one waits for nothing here, and a runtime's memory limit and interrupts
// see nothing of it, functions being the program's, not the runtime's.
type freezeQueue struct {
	mu      sync.Mutex
	queue   []weak.Pointer[ASTGroup]
	running bool
	// dropped is about what the ASTs let go of take that Go's pace has not
	// been told of. A load's were live at Go's last cycle, which set the next
	// for a heap that holds them; the worker tells once it is done, so that
	// one cycle finds them and what it has frozen dead.
	dropped uint64
	// work is held while functions are written and let go of, by the worker,
	// a block at a time, or by FreezeNow: of two at once, each would leave
	// alone what the other holds the lock of.
	work sync.Mutex
}

// freezes is the process's queue.
var freezes freezeQueue

// add queues groups, whose ASTs let go of took about dropped bytes with those
// of what is not to be frozen, and starts the worker where there is none.
func (q *freezeQueue) add(groups []weak.Pointer[ASTGroup], dropped uint64) {
	if len(groups) == 0 && dropped == 0 {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.queue = append(q.queue, groups...)
	q.dropped += dropped
	if !q.running {
		q.running = true
		go q.run()
	}
}

// idle reports whether q holds nothing and has no worker.
func (q *freezeQueue) idle() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return !q.running && q.queue == nil
}

// next is the first compile queued, or false, the worker then done.
func (q *freezeQueue) next() (weak.Pointer[ASTGroup], bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.queue) == 0 {
		if q.dropped != 0 {
			gopace.Dropped(q.dropped)
		}
		q.queue, q.running, q.dropped = nil, false, 0
		return weak.Pointer[ASTGroup]{}, false
	}
	g := q.queue[0]
	q.queue = q.queue[1:]
	return g, true
}

func (q *freezeQueue) run() {
	bytes := freezeBytes
	if runtime.GOARCH == "wasm" {
		// It runs only as a script's goroutine lets it, some times a second
		// at most (gopace's settle).
		bytes *= 4
	}
	for {
		w, ok := q.next()
		if !ok {
			return
		}
		for {
			g := w.Value()
			if g == nil {
				break
			}
			start := time.Now()
			q.work.Lock()
			more := g.freeze(bytes)
			q.work.Unlock()
			g = nil
			if !more {
				break
			}
			freezeRest(time.Since(start))
		}
	}
}

// freezeRest is the worker's rest after a block that took d. With one P it
// has the runtime's goroutine to share it with, and takes a tenth of it: a
// large program's functions, some 0.1 s of work, spread over a second rather
// than all in one of its calls. On wasm the script's goroutine is what lets it
// run at all, and seldom.
func freezeRest(d time.Duration) {
	if runtime.GOMAXPROCS(0) == 1 && runtime.GOARCH != "wasm" {
		time.Sleep(9 * d)
		return
	}
	runtime.Gosched()
}

// freeze freezes functions of g not run into a block of about bytes, and
// reports whether it left any to look at.
func (g *ASTGroup) freeze(bytes int) bool {
	type made struct {
		fn *bytecode.Function
		x  *later
		at uint32
	}
	var z *freezer
	var done []made
	// The compile finished a function before the one that makes it: from the
	// end, a maker comes first, and its functions go with it.
	for len(g.fns) > 0 && (z == nil || len(z.b) < bytes) {
		fn := g.fns[len(g.fns)-1]
		g.fns[len(g.fns)-1] = nil
		g.fns = g.fns[:len(g.fns)-1]
		x := freezable(fn)
		if x == nil || x.group != g {
			// Run, or nothing to freeze, or frozen with its maker.
			continue
		}
		if z == nil {
			z = newFreezer(fn.Script.Text())
		}
		if at, ok := z.body(fn, x); ok {
			done = append(done, made{fn, x, at})
		}
	}
	if len(done) > 0 {
		head := z.seal()
		for _, m := range done {
			if m.fn.Reg.Freeze(&m.x.body, head, m.at) {
				continue
			}
			// Run meanwhile, its functions given out: each for itself.
			for _, c := range m.x.body.Constants {
				if y := freezable(c.Fn); y != nil {
					y.group = g
					g.fns = append(g.fns, c.Fn)
				}
			}
		}
	}
	return len(g.fns) > 0
}

// FreezeNow, a tool's (compilediff -freeze) and the tests', freezes f, or,
// where it cannot be, those of the functions it makes that can, at once. It
// waits for a function's lock, which the aging of its compile takes for a
// moment (AgeASTs), and leaves one the aging has frozen already as it is.
func FreezeNow(f *bytecode.Function) {
	freezes.work.Lock()
	defer freezes.work.Unlock()
	freezeNow(f)
}

// AwaitFreezing, the tests', runs the collector and waits until the aging
// has seen the collection and the freezing worker has finished what it was
// given: a test that then counts the process's allocations, the collector
// held, counts none of the worker's.
func AwaitFreezing() {
	// The aging's sentinel is there before the collection, which ages.
	astAging.started.Do(startAging)
	runtime.GC()
	for {
		astAging.mu.Lock()
		aged := astAging.sentinel.Value() != nil
		astAging.mu.Unlock()
		if aged && freezes.idle() {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

// Frozen, the tests', reports whether no compile's functions wait to be aged, nor
// the freezing worker has any left.
func Frozen() bool { return !astAging.waiting.Load() && freezes.idle() }

// freezeNow is FreezeNow, the queue's work held.
func freezeNow(f *bytecode.Function) {
	if x := freezable(f); x != nil {
		z := newFreezer(f.Script.Text())
		z.wait = true
		if at, ok := z.body(f, x); ok {
			f.Reg.FreezeWaiting(&x.body, z.seal(), at)
		}
	}
	if f.Frozen() {
		return
	}
	for _, c := range f.Pool() {
		if c.Fn != nil {
			freezeNow(c.Fn)
		}
	}
}
