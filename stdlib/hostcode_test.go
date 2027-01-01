package stdlib_test

import (
	"io"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
	"github.com/go-quickjs/go-quickjs/stdlib"
)

// TestLibraryCallsTheHostsCode calls every function that the library gives a script, and
// constructs with it, with values whose every use calls a Go function with no script
// between: none of the library's own Go functions, returning, is taken for one that
// another goroutine calls the runtime beside. What is new in the library is called too.
func TestLibraryCallsTheHostsCode(t *testing.T) {
	t.Parallel()
	for _, jit := range []bool{false, true} {
		var opts []quickjs.Option
		if jit {
			opts = append(opts, quickjs.WithJIT())
		}
		rt := quickjs.New(opts...)
		defer rt.Close()
		if _, err := rt.Eval(`var before = new Set(Reflect.ownKeys(globalThis))`); err != nil {
			t.Fatal(err)
		}
		if err := stdlib.Install(rt, stdlib.Config{Stdout: io.Discard, Stderr: io.Discard, Loop: stdlib.NewLoop(rt)}); err != nil {
			t.Fatal(err)
		}
		uses := 0
		if err := rt.Set("host", func() { uses++ }); err != nil {
			t.Fatal(err)
		}
		if _, err := rt.EvalModule("<all>", allOfTheLibrary); err != nil {
			what, _ := rt.Get("what") // a panic, which no script catches
			t.Errorf("jit %v: a call of %v: %v", jit, what, err)
			continue
		}
		modules, _ := rt.Get("modules")
		calls, _ := rt.Get("calls")
		if modules.Int() == 0 || calls.Int() == 0 || uses == 0 {
			t.Errorf("jit %v: %d modules, %d calls and %d uses of the host's code; want some of each", jit, modules.Int(), calls.Int(), uses)
		}
	}
}

const allOfTheLibrary = `
// All of node's: what the library has of them is found by asking.
const nodes = "assert assert/strict async_hooks buffer child_process cluster console constants crypto dgram diagnostics_channel " +
	"dns dns/promises domain events fs fs/promises http http2 https inspector inspector/promises module net os path path/posix path/win32 " +
	"perf_hooks process punycode querystring readline readline/promises repl sea sqlite stream stream/consumers stream/promises stream/web " +
	"string_decoder sys test test/reporters timers timers/promises tls trace_events tty url util util/types v8 vm wasi worker_threads zlib";
globalThis.modules = 0;
globalThis.calls = 0; globalThis.what = "";
const all = [];
for (const k of Reflect.ownKeys(globalThis)) if (!before.has(k) && !["before", "host", "modules", "calls", "what"].includes(k)) all.push([String(k), globalThis[k]]);
for (const name of nodes.split(" ")) try { all.push([name, await import("node:" + name)]); modules++ } catch {}

const traps = {};
for (const k of ["get", "set", "has", "deleteProperty", "ownKeys", "getOwnPropertyDescriptor", "defineProperty",
	"getPrototypeOf", "setPrototypeOf", "isExtensible", "preventExtensions", "apply", "construct"]) traps[k] = host;
const hosted = (o) => {
	for (const k of ["toString", "valueOf", Symbol.toPrimitive, Symbol.iterator, Symbol.toStringTag, "length", "then", "constructor",
		"name", "type", "message", "stack", "buffer", "byteLength", "signal", "encoding", "fatal", "transfer"])
		Object.defineProperty(o, k, { get: host, set: host, configurable: true });
	return o;
};
const values = () => [hosted({}), new Proxy(host, traps), host, [{ toString: host, valueOf: host }], hosted(new Uint8Array(8)), hosted(new ArrayBuffer(8)), { [Symbol.toPrimitive]: host }];
const seen = new Set();
function look(path, v, depth) {
	if (v === null || typeof v !== "object" && typeof v !== "function" || seen.has(v) || v === globalThis) return;
	seen.add(v);
	if (typeof v === "function") for (const one of values()) for (const go of [
		() => v(one, one, one), () => v.call(one, one), () => new v(one, one), () => v("utf-8", one), () => v(new Uint8Array(4), one)]) {
		calls++; what = path;
		try { const p = go(); if (p instanceof Promise) p.catch(() => {}); }
		catch {}
	}
	if (depth) for (const k of Reflect.ownKeys(v)) {
		let next; try { next = v[k] } catch { continue }
		look(path + "." + String(k), next, depth - 1);
	}
}
for (const [name, v] of all) look(name, v, 4);
`

// What another goroutine's call drops while a callback of queueMicrotask's or nextTick's
// waits for it is collected as the call runs.
func TestQueuedCallbackThatWaitsLetsCallsCollect(t *testing.T) {
	t.Parallel()
	for _, src := range []string{"queueMicrotask(() => waits())", "process.nextTick(() => waits())", "process.nextTick((a) => a(), waits)"} {
		rt := quickjs.New()
		defer rt.Close()
		loop := stdlib.NewLoop(rt)
		if err := stdlib.Install(rt, stdlib.Config{Loop: loop, Process: &stdlib.Process{}}); err != nil {
			t.Fatal(err)
		}
		var left uint64
		rt.Set("waits", func() {
			done := make(chan bool)
			go func() {
				defer close(done)
				if _, err := rt.Eval("for (let i = 0; i < 400_000; i++) ({ i, o: [i] })"); err != nil {
					t.Errorf("%s: %v", src, err)
				}
				left = apitest.Heap(rt).MemoryStats().CommittedHeapBytes
			}()
			<-done
		})
		if _, err := rt.Eval(src); err != nil {
			t.Fatal(err)
		}
		if err := loop.Run(t.Context()); err != nil {
			t.Fatal(err)
		}
		if left == 0 || left > 16<<20 {
			t.Errorf("%s: %d MB at the call's end, of some it dropped", src, left>>20)
		}
	}
}
