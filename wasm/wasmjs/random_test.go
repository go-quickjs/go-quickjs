//go:build quickjs_wasm

package wasmjs_test

import (
	"runtime"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/stdlib"
	"github.com/go-quickjs/go-quickjs/wasm/wasmjs"
)

// readerFunc is a random source that is a function.
type readerFunc func(b []byte) (int, error)

func (f readerFunc) Read(b []byte) (int, error) { return f(b) }

// TestRandomFillOfAGrowingMemory fills a WebAssembly memory with random bytes
// of a host's reader that grows it, makes its buffer another kind, or lets go
// of it and collects: bytes are written where the view still has the memory,
// and none where its buffer was detached.
func TestRandomFillOfAGrowingMemory(t *testing.T) {
	// Serial: it collects.
	const gone = "TypeError the buffer is detached, or no longer holds the view"
	for _, c := range []struct{ name, setup, before, want, holds string }{
		{"grown", `m.buffer`, `m.grow(1)`, gone, "nothing 131072"},
		{"grown by its buffer", `m.toResizableBuffer()`, `m.buffer.resize(131072)`, "filled", "sevens 131072"},
		{"resizable grown", `m.toResizableBuffer()`, `m.grow(3)`, "filled", "sevens 262144"},
		{"made resizable", `m.buffer`, `m.toResizableBuffer()`, gone, "nothing 65536"},
		{"made fixed", `m.toResizableBuffer()`, `m.toFixedLengthBuffer()`, gone, "nothing 65536"},
		{"let go of", `m.buffer`, `m = null`, "filled", "sevens 65536"},
		{"let go of, and detached", `m.buffer`, `m.grow(1); m = null`, gone, ""},
	} {
		for name, fill := range map[string]string{
			"randomFillSync":  `c.randomFillSync(v)`,
			"getRandomValues": `crypto.getRandomValues(v)`,
		} {
			rt := quickjs.New()
			var before func() error
			random := readerFunc(func(b []byte) (int, error) {
				if f := before; f != nil {
					before = nil
					if err := f(); err != nil {
						return 0, err
					}
				}
				for i := range b {
					b[i] = 7
				}
				return len(b), nil
			})
			eval := func(src string) string {
				t.Helper()
				v, err := rt.Eval(src)
				if err != nil {
					t.Fatalf("%s/%s: %v", c.name, name, err)
				}
				return v.String()
			}
			if err := stdlib.Install(rt, stdlib.Config{Random: random, Loop: stdlib.NewLoop(rt)}); err != nil {
				t.Fatal(err)
			}
			if err := wasmjs.Install(rt); err != nil {
				t.Fatal(err)
			}
			if _, err := rt.EvalModule("<setup>", `import * as c from "node:crypto"; globalThis.c = c`); err != nil {
				t.Fatal(err)
			}
			eval(`let m = new WebAssembly.Memory({initial: 1, maximum: 8}), v = new Uint8Array(` + c.setup + `, 16, 1024)`)
			before = func() error {
				_, err := rt.Eval(c.before)
				for range 3 {
					runtime.GC()
				}
				return err
			}
			if got := eval(`(() => { try { return ` + fill + ` === v ? "filled" : "?" } catch (e) { return e.name + " " + e.message } })()`); got != c.want {
				t.Errorf("%s/%s: %s, want %s", c.name, name, got, c.want)
			}
			if c.holds != "" {
				if got := eval(`{ const b = m ? m.buffer : v.buffer, u = new Uint8Array(b); (u.every((x, i) => x === (i >= 16 && i < 1040 ? 7 : 0)) ? "sevens" : u.some(x => x) ? "something else" : "nothing") + " " + b.byteLength }`); got != c.holds {
					t.Errorf("%s/%s: the memory holds %s, want %s", c.name, name, got, c.holds)
				}
			}
			rt.Close()
		}
	}
}
