package vm

import (
	"errors"
	"testing"
	"unsafe"
)

// TestTypedEntriesHaveTheirHeapsPlace: where a buffer's bytes move, every typed entry
// under way has its heap's base and length as they are then (bufferChanged), the entries
// around the innermost too.
func TestTypedEntriesHaveTheirHeapsPlace(t *testing.T) {
	t.Parallel()
	cfg := nativeConfig(true).withTyped(true)
	if notBuilt(cfg) {
		t.Skip("no native handlers in this build")
	}
	r := newTestRuntime(t, cfg)
	defer r.Close()
	done := errors.New("done")
	entries := 0
	look := func(rt *Runtime, _ Value, args []Value) (Value, error) {
		if entries++; entries < 3 {
			enter, err := rt.GetProp(Obj(rt.Global()), rt.Intern("enter"))
			if err != nil {
				return Undefined, err
			}
			return rt.Call(enter, Undefined, nil)
		}
		buf, err := rt.GetProp(Obj(rt.Global()), rt.Intern("buf"))
		if err != nil {
			return Undefined, err
		}
		b := rt.objData(buf.Object()).(*arrayBufferData)
		place := func(when string) {
			if len(rt.typedRuns) != entries {
				t.Errorf("%s: %d typed entries under way, want %d", when, len(rt.typedRuns), entries)
			}
			for i, run := range rt.typedRuns {
				if run.ctx == nil {
					t.Errorf("%s: entry %d does not run natively", when, i)
					continue
				}
				c := run.ctx.typedCtx()
				if c.heapBase != uintptr(unsafe.Pointer(&b.bytes[0])) || c.heapLen != uintptr(len(b.bytes)) {
					t.Errorf("%s: entry %d has not its heap's place", when, i)
				}
			}
		}
		place("before")
		b.bytes = make([]byte, len(b.bytes))
		rt.bufferChanged(buf.Object(), b)
		place("after")
		return Undefined, done
	}
	if err := r.SetProp(Obj(r.Global()), r.Intern("look"), r.NewFunction("look", 0, look)); err != nil {
		t.Fatal(err)
	}
	_, err := r.Run(compileForTest(t, `
		var buf = new ArrayBuffer(65536);
		var m = (function (stdlib, foreign, heap) {
			"use asm";
			var H32 = new stdlib.Int32Array(heap), look = foreign.look;
			function f() {
				H32[0] = 1;
				look();
			}
			return f;
		})(globalThis, { look: look }, buf);
		function enter() { m() }
		enter()`))
	if !errors.Is(err, done) || entries != 3 {
		t.Errorf("%v after %d entries, want the import's own error after 3", err, entries)
	}
}
