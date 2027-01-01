//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"errors"
	"fmt"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/crash"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// jitCrashKept is how many of a runtime's compile crashes it keeps
// described past their count: of each function, tier and panic's message
// one, counted.
const jitCrashKept = 64

// JITCrash is a compile of the JIT's that crashed: a panic of the
// compiler's no part of it raised to refuse (crash.Error), which is a bug,
// listed apart from the refusals (-jitreport's "CRASHED"). Tier is
// "optimizing" or "baseline"; Name, Script, Line and Column the function,
// where the compile knows it; Message the panic's, and Stack the first
// frames of the stack it was first raised on; Count how many compiles of
// the function crashed so.
type JITCrash struct {
	// Not comparable, as crash.Error is not: no equality function moves
	// the code after it (the layout lock).
	_                  [0]func()
	Tier, Name, Script string
	Line, Column       int
	Message, Stack     string
	Count              int
}

// JITCrashes is how many of r's compiles crashed, and the first of them,
// described.
func (r *Runtime) JITCrashes() (int, []JITCrash) {
	s := r.jit
	if s == nil {
		return 0, nil
	}
	return s.crashes, s.crashList
}

// jitSSABuild is ssa.BuildInAt on the runtime's goroutine -- a compile on
// the spot, a snapshot's miss built anew -- a panic of the build's a crash
// (crash.Of) as its error, which the compile's refusal notes
// (jitRefusalOf): counted, a refusal outside a test, panicked with in a
// test's runtime. A worker's compile recovers its own
// (workRecovering); unrecovered here, a bug of the SSA's had ended the
// host's call.
//
// The run goes on after the crash, as after the others' here, so that each
// puts the handle stacks back to where they were: a scope that is closed by
// hand, not by a defer, is left open by a panic.
//
// site names which of those it is, for the package's tests'
// jitTestConfig's ssaCrash: jitSiteSpot, jitSiteMiss.
func (r *Runtime) jitSSABuild(site int, w *ssa.Workspace, p *ir.Program, fb ssa.Feedback, at int) (f *ssa.Func, err error) {
	vals, atoms := r.heap.HandleMarks()
	defer func() {
		if v := recover(); v != nil {
			r.heap.RestoreHandleMarks(vals, atoms)
			if _, ok := v.(jitSnapMiss); ok {
				panic(v)
			}
			f, err = nil, crash.Of(v)
		}
	}()
	if h := r.jitTest.ssaCrash; h != nil && h(site, false) {
		panic("a crash of the SSA's build, a test's")
	}
	// The calls it does not inline recorded where the runtime reports.
	w.RecordRefusals = r.jit.reporting
	w.CheckLearned = r.jitTest.ssaChecked
	return ssa.BuildInAt(w, p, fb, at)
}

// The places on the runtime's goroutine that build and optimize the SSA
// (jitSSABuild): a compile on the spot (jitRegCompile), a snapshot's
// miss built anew (jitRegInstall's).
const (
	jitSiteSpot = iota
	jitSiteMiss
)

// jitSSAOptimize is ssa.Optimize of f on the runtime's goroutine, a panic
// of its passes a crash (crash.Of) as its error, as jitSSABuild's.
func (r *Runtime) jitSSAOptimize(site int, f *ssa.Func) (err error) {
	vals, atoms := r.heap.HandleMarks()
	defer func() {
		if v := recover(); v != nil {
			r.heap.RestoreHandleMarks(vals, atoms)
			err = crash.Of(v)
		}
	}()
	if h := r.jitTest.ssaCrash; h != nil && h(site, true) {
		panic("a crash of the SSA's optimization, a test's")
	}
	ssa.Optimize(f)
	return nil
}

// jitRegSnapshotGuarded is jitRegSnapshotOf of rf for p on the runtime's
// goroutine, a panic of its asking or its gathers -- a derivation of their
// copies in the walk among them (discover) -- its error (crash.Of), which
// the caller notes (jitNoteCrash), as jitSSABuild's: unrecovered, it had
// ended the host's call and closed its runtime. A crash of the hand-over's
// gather (jitRegHandOver) has the compile lower the function and gather
// again with its program, for a compile in the background still; a crash
// of that gather has it built on the spot from feedback asked anew
// (jitRegCompile). A gather stopped there leaves nothing half made the
// compile on the spot reads: the snapshot and the feedback it asked are
// its own, let go of, the question's effects with them; what the asking
// wrote of the function's learning, its pools and links, it wrote a whole
// entry, pool or link at a time, as that compile's asking writes it again
// and passes over once there. The walk's room for the targets it finds
// (keptFound) is cleared, holding nothing the stopped walk put there.
func (r *Runtime) jitRegSnapshotGuarded(rf *jitRegFeedback, p *ir.Program) (snap *jitRegSnapshot, err error) {
	vals, atoms := r.heap.HandleMarks()
	defer func() {
		if v := recover(); v != nil {
			r.heap.RestoreHandleMarks(vals, atoms)
			snap, err = nil, crash.Of(v)
			if s := r.jit; s != nil {
				clear(s.keptFound[:cap(s.keptFound)])
				s.keptFound = s.keptFound[:0]
			}
		}
	}()
	return jitRegSnapshotOf(rf, p), nil
}

// jitRegGuarded runs f, a step of a compile in the background on the
// runtime's goroutine that derives its snapshot's answers where no worker
// has -- its root's lowering, which derives as it binds the program
// (jitRegJob's lowerRoot, jitSnapshot's program), or its snapshot's
// finish (finishSnap) -- a panic of it its error (crash.Of), for the
// caller to note, the host's call going on, as jitRegSnapshotGuarded's.
// A derivation stopped there has appended only to its snapshot's copies,
// which nothing but the finish writes into the function's learning: the
// caller finishes no snapshot whose derivations crashed. A finish stopped
// there has written each family's finish of some snapshots whole, a list
// or an entry at a time, and none of the rest: learning lost, none half
// written.
func (r *Runtime) jitRegGuarded(f func()) (err error) {
	vals, atoms := r.heap.HandleMarks()
	defer func() {
		if v := recover(); v != nil {
			r.heap.RestoreHandleMarks(vals, atoms)
			err = crash.Of(v)
		}
	}()
	f()
	return nil
}

// JITCrashesAtEnd is JITCrashes of a runtime about to be closed, which runs
// nothing after: with the crashes of its compiles in the background no
// check has installed, whose noting is the install's, so that the close
// lets them go unseen. A compile no worker has begun is taken back, as the
// close would (jitRegAbandonJobs), and crashes nowhere; one a worker has
// begun is waited for. So is each baseline batch, which a worker begins
// whatever is queued before it: submit bounds no queue, and a worker ends
// only once none is queued (jitWorkerPool).
func (r *Runtime) JITCrashesAtEnd() (int, []JITCrash) {
	if s := r.jit; s != nil {
		for _, j := range s.regJobs {
			if j.state.CompareAndSwap(jitJobQueued, jitJobAbandoned) || j.state.Load() == jitJobAbandoned {
				continue
			}
			<-j.done
			if j.root != nil {
				r.jitNoteCrash("optimizing", j.cl.fn, j.root.err)
			}
			r.jitNoteJobCrash(j)
		}
		for _, j := range s.blJobs {
			<-j.done
			for _, err := range j.crashed {
				r.jitNoteCrash("baseline", nil, err)
			}
		}
	}
	return r.JITCrashes()
}

// jitNoteJobCrash notes the crash j's worker ended in, if it did, where no
// refusal of j's says it: its install throws it away, or it has none.
func (r *Runtime) jitNoteJobCrash(j *jitRegJob) {
	r.jitNoteCrash("optimizing", j.cl.fn, j.buildErr)
	r.jitNoteCrash("optimizing", j.cl.fn, j.err)
}

// CrashJITForTest has each compile of r's optimizing compiler crash, on the
// runtime's goroutine (jitTestConfig's ssaCrash) and on a worker
// (bgReplayed): for a test of another package that its runner fails on a
// crash (JITCrashesAtEnd), wherever the process's switches have it compile.
func (r *Runtime) CrashJITForTest() {
	r.jitTest.ssaCrash = func(int, bool) bool { return true }
	r.jitTest.bgReplayed = func(*jitRegJob) { panic("a crash of a worker's compile, a test's") }
}

// jitRefusalOf is the refusal a compile of fn's ended in, err (jitRefused's
// form), err noted if it is a crash (jitNoteCrash).
func (r *Runtime) jitRefusalOf(fn *bytecode.Function, err error) string {
	r.jitNoteCrash("optimizing", fn, err)
	return fmt.Sprintf("%v: %v", jitRefused, err) // noscript: the compile's own
}

// jitNoteCrash notes err, the error a tier's compile of fn ended in -- fn
// nil where the compile does not know it -- if it is a crash: counted,
// and described, each function's, tier's and message's once, where fewer
// than jitCrashKept were, and, in a test's runtime
// (jitTestConfig's crashPanics), panicked with, so that the test fails on
// it where a refusal would have passed it by.
func (r *Runtime) jitNoteCrash(tier string, fn *bytecode.Function, err error) {
	var ce *crash.Error
	if !errors.As(err, &ce) { // noscript: the compile's own
		return
	}
	s := r.jitState()
	s.crashes++
	c := JITCrash{Tier: tier, Message: fmt.Sprint(ce.Value), Stack: ce.Stack} // noscript: what the compiler panicked with is its own
	if fn != nil {
		f := jitFunctionOf(fn)
		c.Name, c.Script, c.Line, c.Column = f.Name, f.Script, f.Line, f.Column
	}
	c.Count = 1
	for i := range s.crashList {
		if x := &s.crashList[i]; x.Tier == c.Tier && x.Name == c.Name && x.Script == c.Script && x.Line == c.Line && x.Column == c.Column && x.Message == c.Message {
			x.Count++
			c.Count = 0
			break
		}
	}
	if c.Count != 0 && len(s.crashList) < jitCrashKept {
		s.crashList = append(s.crashList, c)
	}
	if r.jitTest.crashPanics {
		panic(fmt.Sprintf("vm: the JIT's %s compiler crashed compiling %s (%s:%d): %v\n%s", tier, c.Name, c.Script, c.Line, ce.Value, ce.Stack)) // noscript: as above
	}
}
