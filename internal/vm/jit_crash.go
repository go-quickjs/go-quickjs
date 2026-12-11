//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"errors"
	"fmt"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/crash"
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

// jitRefusalOf is the refusal a compile of fn's ended in, err (jitRefused's
// form), err noted if it is a crash (jitNoteCrash).
func (r *Runtime) jitRefusalOf(fn *bytecode.Function, err error) string {
	r.jitNoteCrash("optimizing", fn, err)
	return fmt.Sprintf("%v: %v", jitRefused, err)
}

// jitNoteCrash notes err, the error a tier's compile of fn ended in -- fn
// nil where the compile does not know it -- if it is a crash: counted,
// and described, each function's, tier's and message's once, where fewer
// than jitCrashKept were, and, in a test's runtime
// (jitTestConfig's crashPanics), panicked with, so that the test fails on
// it where a refusal would have passed it by.
func (r *Runtime) jitNoteCrash(tier string, fn *bytecode.Function, err error) {
	var ce *crash.Error
	if !errors.As(err, &ce) {
		return
	}
	s := r.jitState()
	s.crashes++
	c := JITCrash{Tier: tier, Message: fmt.Sprint(ce.Value), Stack: ce.Stack}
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
		panic(fmt.Sprintf("vm: the JIT's %s compiler crashed compiling %s (%s:%d): %v\n%s", tier, c.Name, c.Script, c.Line, ce.Value, ce.Stack))
	}
}
