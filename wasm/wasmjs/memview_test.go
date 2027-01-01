//go:build quickjs_wasm

package wasmjs_test

import (
	"testing"

	"github.com/go-quickjs/go-quickjs"
)

// A typed array over a memory's buffer, which a function has read and written
// for long, reads what the memory's growth leaves of it, whoever grew it: the
// memory's method, a function of a module the script calls between two reads, or
// a buffer's resize. A fixed buffer is detached, and the array's length 0; a
// resizable one has the new pages, and an array that follows its length has it.
func TestMemoryGrowthEndsViews(t *testing.T) {
	t.Parallel()
	const none = "undefined,undefined,undefined,0"
	grow := watBytes(t, `(module (memory (import "m" "m") 1 16)
		(func (export "grow") (param i32) (result i32) (memory.grow (local.get 0))))`)
	growShared := watBytes(t, `(module (memory (import "m" "m") 1 16 shared)
		(func (export "grow") (param i32) (result i32) (memory.grow (local.get 0))))`)
	setup := `
		function rd(a) { let s = ''; for (let i = 65534; i < 65537; i++) s += a[i] + ','; return s + a.length }
		function wr(a, v) { for (let i = 65534; i < 65537; i++) a[i] = v + i - 65534 }
		function both(a, f) { wr(a, 1); const was = rd(a); f(); wr(a, 5); return was + ' ' + rd(a) }
		const m = new WebAssembly.Memory({ initial: 1, maximum: 16 })
		const inst = new WebAssembly.Instance(new WebAssembly.Module(` + grow + `), { m: { m } })
		const sm = new WebAssembly.Memory({ initial: 1, maximum: 16, shared: true })
		const sinst = new WebAssembly.Instance(new WebAssembly.Module(` + growShared + `), { m: { m: sm } })
		function warm(a) { for (let i = 0; i < 2000; i++) both(a, () => {}) }
	`
	for _, c := range []struct{ name, view, grow, want string }{
		{"method", "new Uint8Array(m.buffer)", "m.grow(1)", "1,2,undefined,65536 " + none},
		{"by nothing", "new Uint8Array(m.buffer)", "m.grow(0)", "1,2,undefined,65536 " + none},
		{"instruction", "new Uint8Array(m.buffer)", "inst.exports.grow(1)", "1,2,undefined,65536 " + none},
		{"resizable, method", "new Uint8Array(m.toResizableBuffer())", "m.grow(1)", "1,2,undefined,65536 5,6,7,131072"},
		{"resizable, instruction", "new Uint8Array(m.toResizableBuffer())", "inst.exports.grow(2)", "1,2,undefined,65536 5,6,7,196608"},
		{"resizable, resize", "new Uint8Array(m.toResizableBuffer())", "m.buffer.resize(131072)", "1,2,undefined,65536 5,6,7,131072"},
		{"resizable, a length of its own", "new Uint8Array(m.toResizableBuffer(), 0, 65536)", "m.grow(1)", "1,2,undefined,65536 5,6,undefined,65536"},
		{"shared, instruction", "new Uint8Array(sm.toResizableBuffer())", "sinst.exports.grow(1)", "1,2,undefined,65536 5,6,7,131072"},
		{"shared, method", "new Uint8Array(sm.toResizableBuffer())", "sm.grow(1)", "1,2,undefined,65536 5,6,7,131072"},
		{"shared, its buffer's", "new Uint8Array(sm.toResizableBuffer())", "sm.buffer.grow(131072)", "1,2,undefined,65536 5,6,7,131072"},
	} {
		for _, mode := range []struct {
			name string
			opts []quickjs.Option
		}{
			{"interpreter", nil},
			{"JIT", []quickjs.Option{quickjs.WithJIT(), quickjs.WithJITBackground(false)}},
			{"background", []quickjs.Option{quickjs.WithJIT(), quickjs.WithJITBackground(true)}},
		} {
			t.Run(c.name+"/"+mode.name, func(t *testing.T) {
				t.Parallel()
				rt := newRuntime(t, mode.opts...)
				got := eval(t, rt, setup+`const a = `+c.view+`; warm(a); globalThis.out = both(a, () => { `+c.grow+` })`)
				if got != c.want {
					t.Errorf("%s: %s, want %s", c.grow, got, c.want)
				}
			})
		}
	}
}
