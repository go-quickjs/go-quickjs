package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestLeafThatCollectsIsFound gives a leaf a function that collects, and has each way of
// calling one without a frame call it: in a heap with checks each is found (watchLeaf),
// and called with its frame, as an argument with a method has it, none is.
func TestLeafThatCollectsIsFound(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, leaf, script string
		framed             bool
	}{
		{"a call", "String.prototype.normalize", `"x".normalize()`, false},
		{"a callback", "Number.isInteger", `[1].map(Number.isInteger)`, false},
		{"a pure body", "Number.isInteger", `[1].map(x => Number.isInteger(x))`, false},
		{"a leaf's body", "String.prototype.normalize", `function f(s) { return s.normalize() } for (let i = 0; i < 9; i++) f("x")`, false},
		{"a construction", "Array", `new Array(3)`, false},
		{"Reflect.construct", "Array", `Reflect.construct(Array, [3])`, false},
		{"exec", "RegExp.prototype.exec", `/x/.exec("x")`, false},
		{"a call with a frame", "String.prototype.normalize", `"x".normalize({ toString() { return "NFC" } })`, true},
	} {
		for _, native := range []testSwitch{switchOn, switchOff} {
			t.Run(fmt.Sprintf("%s/native=%v", c.name, native == switchOn), func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Poison: true}, native: native}})
				v, err := r.Run(compileForTest(t, c.leaf))
				if err != nil {
					t.Fatal(err)
				}
				fd, own, ran := r.objFn(v.Object()), NativeFunc(nil), 0
				own, fd.native = fd.native, nil
				fd.native = r.watchLeaf(fd.elemOp, func(r *Runtime, this Value, args []Value) (Value, error) {
					if ran++; ran == 1 || c.framed {
						collectBelow(r, r.heap.CollectMinor)
					}
					return own(r, this, args)
				})
				defer func() {
					found := recover()
					if s, _ := found.(string); strings.Contains(s, "called without a frame") == c.framed || ran == 0 {
						t.Errorf("of a leaf that collected, called %d times: %v", ran, found)
					}
				}()
				if _, err := r.Run(compileForTest(t, c.script)); err != nil {
					t.Error(err)
				}
			})
		}
	}
}
