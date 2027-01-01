//go:build quickjs_wasm

package wasmjs_test

import (
	"runtime"
	"testing"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/wasm/wasmjs"
)

// TestPromisingStackEndsOnClose pins that closing a runtime ends the
// goroutines of its suspended promising calls, which nothing else would: a
// promise the script still holds, or one only the suspending function holds
// -- which the suspended goroutine itself keeps reachable -- may yet settle
// for all the collector can tell. Close returns once each one's call of wasm
// has, and what the collector does after is harmless.
func TestPromisingStackEndsOnClose(t *testing.T) {
	before := callsInWasm()
	rt := quickjs.New()
	if err := wasmjs.Install(rt); err != nil {
		t.Fatal(err)
	}
	// (import "m" "f" (func (result i32))) (import "m" "g" (func (result i32)))
	// (func (export "run") (result i32) (call 0)) (func (export "run2") (result i32) (call 1))
	mod := watBytes(t, `(module (import "m" "f" (func $f (result i32))) (import "m" "g" (func $g (result i32)))
		(func (export "run") (result i32) (call $f))
		(func (export "run2") (result i32) (drop (call $g)) (call $f)))`)
	if _, err := rt.Eval(`
		globalThis.pending = new Promise(() => {});
		{
			const own = new Promise(() => {});
			let n = 0;
			const e = new WebAssembly.Instance(new WebAssembly.Module(` + mod + `), {m: {
				f: new WebAssembly.Suspending(() => n++ % 2 ? pending : own),
				g: new WebAssembly.Suspending(() => Promise.resolve(1)),
			}}).exports;
			for (let i = 0; i < 10; i++) WebAssembly.promising(e.run)();
			// These resume once, from g's promise, before suspending for good.
			for (let i = 0; i < 10; i++) WebAssembly.promising(e.run2)();
		}`); err != nil {
		t.Fatal(err)
	}
	if err := rt.RunJobs(); err != nil {
		t.Fatal(err)
	}
	if n := callsInWasm(); n != before+20 {
		t.Fatalf("%d promising stacks, want the 20 suspended calls' too (%d before)", n, before)
	}
	for range 3 {
		runtime.GC()
	}
	time.Sleep(10 * time.Millisecond)
	if n := callsInWasm(); n != before+20 {
		t.Fatalf("%d promising stacks after collecting, want 20 more than the %d before", n, before)
	}
	rt.Close()
	// Close has waited for each stack's call to have returned, and nothing
	// but its goroutine's own return is left of any.
	if n := callsInWasm(); n != before {
		t.Fatalf("%d promising calls still in wasm after Close, %d before", n, before)
	}
	awaitStacks(t, before, nil)
	for range 3 {
		runtime.GC()
	}
	awaitStacks(t, before, nil)
}

// TestPromisingStackEndsCollectedAfterResuming pins that a stack that has
// resumed and suspended again on a promise nothing holds ends once the
// collector finds that, the runtime open: each suspension is a cleanup of
// its own.
func TestPromisingStackEndsCollectedAfterResuming(t *testing.T) {
	before := callsInWasm()
	rt := newRuntime(t)
	mod := watBytes(t, `(module (import "m" "f" (func $f (result i32)))
		(func (export "run") (result i32) (drop (call $f)) (call $f)))`)
	if _, err := rt.Eval(`globalThis.pending = [];
		{
			let n = 0;
			const e = new WebAssembly.Instance(new WebAssembly.Module(` + mod + `), {m: {
				f: new WebAssembly.Suspending(() => {
					if (n++ < 10) return Promise.resolve(1);
					const p = new Promise(() => {});
					pending.push(p);
					return p;
				}),
			}}).exports;
			for (let i = 0; i < 10; i++) WebAssembly.promising(e.run)();
		}`); err != nil {
		t.Fatal(err)
	}
	if err := rt.RunJobs(); err != nil {
		t.Fatal(err)
	}
	// Keep each second suspension reachable until its stack is counted;
	// otherwise a collection during RunJobs can already end some of them.
	runtime.GC()
	if n := callsInWasm(); n != before+10 {
		t.Fatalf("%d promising stacks, want 10 more than the %d before", n, before)
	}
	if _, err := rt.Eval(`pending = null`); err != nil {
		t.Fatal(err)
	}
	awaitStacks(t, before, func() {
		runtime.GC()
		if err := rt.RunJobs(); err != nil {
			t.Fatal(err)
		}
	})
}
