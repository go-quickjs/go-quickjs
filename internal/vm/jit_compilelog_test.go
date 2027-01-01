//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// jitCompileLog is the closures each runtime compiled since
// recordJITCompilesForTest, by function. It is keyed by runtime, and each
// test that records drops only its own runtimes' entries at its end, so
// that tests recording at once, in parallel, keep each other's.
var jitCompileLog struct {
	sync.Mutex
	seen map[*Runtime]map[*bytecode.Function]*closure
}

// recordJITCompilesForTest has every runtime of t note the closures whose
// register code it compiles (jitCompileNote), until t ends.
func recordJITCompilesForTest(t *testing.T) {
	var mine []*Runtime
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.compileNote = func(r *Runtime, cl *closure, _ int) {
			jitCompileLog.Lock()
			defer jitCompileLog.Unlock()
			if jitCompileLog.seen == nil {
				jitCompileLog.seen = map[*Runtime]map[*bytecode.Function]*closure{}
			}
			m := jitCompileLog.seen[r]
			if m == nil {
				m = map[*bytecode.Function]*closure{}
				jitCompileLog.seen[r] = m
				mine = append(mine, r)
			}
			m[cl.fn] = jitTemplateClosure(cl)
		}
	})
	t.Cleanup(func() {
		jitTestSwitch(t, func(jc *jitTestConfig) { jc.compileNote = nil })
		jitCompileLog.Lock()
		for _, r := range mine {
			delete(jitCompileLog.seen, r)
		}
		jitCompileLog.Unlock()
	})
}
