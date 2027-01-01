//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestLeafThatCollectsIsFoundInNativeCode is TestLeafThatCollectsIsFound of native code's
// own call of a leaf (jitLeafGo), which it has made before the leaf collects.
func TestLeafThatCollectsIsFoundInNativeCode(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true, test: &testConfig{heapChecks: &heap.Checks{Poison: true}}})
	v, err := r.Run(compileForTest(t, "String.prototype.normalize"))
	if err != nil {
		t.Fatal(err)
	}
	fd := r.objFn(v.Object())
	own, natively, before := fd.native, false, uint64(0)
	fd.native = r.watchLeaf(fd.elemOp, func(r *Runtime, this Value, args []Value) (Value, error) {
		// The first calls may come before the runtime has anything of the JIT's.
		if r.jit == nil {
			return own(r, this, args)
		}
		// The call before this was native code's, and this one, of the same loop, is too.
		if natively = r.jit.leafFast > before; natively {
			collectBelow(r, r.heap.CollectMinor)
		}
		before = r.jit.leafFast
		return own(r, this, args)
	})
	defer func() {
		found := recover()
		if s, _ := found.(string); !natively || !strings.Contains(s, "called without a frame") {
			t.Errorf("of a leaf that collected, called by native code %v: %v", natively, found)
		}
	}()
	if _, err := r.Run(compileForTest(t, `function f(s) { let n = 0; for (let i = 0; i < 100000; i++) n += s.normalize().length; return n } f("x"); f("xy"); f("xyz")`)); err != nil {
		t.Error(err)
	}
}
