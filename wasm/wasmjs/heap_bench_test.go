//go:build quickjs_wasm

package wasmjs_test

import (
	"fmt"
	"runtime"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/wasm/wasmjs"
	"github.com/go-quickjs/go-quickjs/wasm/wat"
)

// benchWat is a runtime with src's instance as e, its imports m given by the
// script's imports.
func benchWat(b *testing.B, src, imports string) *quickjs.Runtime {
	b.Helper()
	rt := quickjs.New(quickjs.WithJIT())
	b.Cleanup(func() { rt.Close() })
	if err := wasmjs.Install(rt); err != nil {
		b.Fatal(err)
	}
	code, err := wat.Compile([]byte(src))
	if err != nil {
		b.Fatal(err)
	}
	if _, err := rt.Eval(`var e = new WebAssembly.Instance(new WebAssembly.Module(` + jsBytes(code) + `), {m: ` + imports + `}).exports`); err != nil {
		b.Fatal(err)
	}
	return rt
}

// BenchmarkHeapWasmCollection is a major collection of a runtime whose wasm
// has so many MB of structs, each with a reference to another: the time is
// the pause, the walk being part of it.
func BenchmarkHeapWasmCollection(b *testing.B) {
	const src = `(module
		(type $n (struct (field (ref null $n)) (field (ref null $n)) (field i64)))
		(global $top (mut (ref null $n)) (ref.null $n))
		(func $tree (param $d i32) (result (ref null $n))
			(if (result (ref null $n)) (i32.eqz (local.get $d)) (then (ref.null $n))
				(else (struct.new $n (call $tree (i32.sub (local.get $d) (i32.const 1)))
					(call $tree (i32.sub (local.get $d) (i32.const 1))) (i64.const 7)))))
		(func (export "grow") (global.set $top (struct.new $n (global.get $top) (call $tree (i32.const 12)) (i64.const 1)))))`
	for _, mb := range []uint64{0, 10, 50, 200} {
		b.Run(fmt.Sprintf("%dMB", mb), func(b *testing.B) {
			rt := benchWat(b, src, `{}`)
			held := func() uint64 {
				var m runtime.MemStats
				runtime.GC()
				runtime.ReadMemStats(&m) // Go's alone: wasm's structs are
				return m.HeapAlloc
			}
			for from := held(); mb != 0 && held()-from < mb<<20; {
				if _, err := rt.Eval(`for (let i = 0; i < 20; i++) e.grow()`); err != nil {
					b.Fatal(err)
				}
			}
			b.ResetTimer()
			for range b.N {
				rt.GC()
			}
		})
	}
}

// BenchmarkHeapWasmCalls is a call of wasm's from a script, with a number and
// with an object, and one that calls the script back.
func BenchmarkHeapWasmCalls(b *testing.B) {
	const src = `(module
		(import "m" "f" (func $f (param i32) (result i32)))
		(func (export "num") (param i32) (result i32) (local.get 0))
		(func (export "obj") (param externref) (result externref) (local.get 0))
		(func (export "back") (param i32) (result i32) (call $f (local.get 0))))`
	for _, bc := range []struct{ name, arg string }{{"num", "i"}, {"obj", "o"}, {"back", "i"}} {
		b.Run(bc.name, func(b *testing.B) {
			rt := benchWat(b, src, `{f: x => x}`)
			run, err := rt.Eval(`(n => { const o = {}, f = e.` + bc.name + `; for (let i = 0; i < n; i++) f(` + bc.arg + `) })`)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			if _, err := run.Call(b.N); err != nil {
				b.Fatal(err)
			}
		})
	}
}
