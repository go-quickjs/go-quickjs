//go:build quickjs_wasm

package wasmjs_test

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
)

// TestDebuggerWorkInWasmsLoop has a debugger's work, a script and a collection, run
// where a loop of wasm's asks whether it is stopped: between two of its instructions.
// What the loop has goes on as the script left it, and what the loop alone still has
// of JavaScript's is kept. Each loop ends once it reads that the script has run.
func TestDebuggerWorkInWasmsLoop(t *testing.T) {
	t.Parallel()
	const src = `(module
		(import "m" "start" (func $start))
		(type $f (func (result i32)))
		(memory (export "mem") 1 100)
		(table $t (export "t") 4 100 externref)
		(table $fs (export "fs") 1 100 funcref)
		(global $g (export "g") (mut externref) (ref.null extern))
		(func (export "one") (result i32) (i32.const 1))
		(func (export "two") (result i32) (i32.const 2))
		(func (export "count") (param $n i32) (result i32) (loop $l (local.set $n (i32.sub (local.get $n) (i32.const 1))) (br_if $l (local.get $n))) (i32.const 7))
		;; stores on both sides of the end, read back from the memory
		(func (export "memory") (result i32) (local $n i32)
			(call $start)
			(loop $l
				(local.set $n (i32.add (local.get $n) (i32.const 1)))
				(i32.store (i32.const 8) (i32.add (i32.load (i32.const 8)) (i32.const 1)))
				(br_if $l (i32.eqz (i32.load (i32.const 0)))))
			(i32.store (i32.const 12) (memory.size))
			(i32.sub (local.get $n) (i32.load (i32.const 8))))
		(func (export "local") (param $x externref) (result externref externref externref) (local $y externref) (local $z externref)
			(local.set $y (table.get $t (i32.const 1)))
			(local.set $z (global.get $g))
			(call $start)
			(loop $l (br_if $l (i32.eqz (i32.load (i32.const 0)))))
			(local.get $x) (local.get $y) (local.get $z))
		(func (export "table") (result externref i32) (local $y externref)
			(call $start)
			(loop $l
				(local.set $y (table.get $t (i32.const 2)))
				(br_if $l (i32.eqz (i32.load (i32.const 0)))))
			(table.get $t (i32.const 2)) (table.size $t))
		(func (export "indirect") (result i32) (local $v i32)
			(call $start)
			(loop $l
				(local.set $v (call_indirect $fs (type $f) (i32.const 0)))
				(br_if $l (i32.eqz (i32.load (i32.const 0)))))
			(call_indirect $fs (type $f) (i32.const 0))))`
	const setup = `
		var out, within = 0, looping = false, bad = [];
		function fresh() { flag(0); new Int32Array(e.mem.buffer)[2] = 0; e.t.set(1, {v: "one"}); e.t.set(2, {v: "two"}); e.g.value = {v: "g"}; e.fs.set(0, e.one) }
		function flag(n) { new Int32Array(e.mem.buffer)[0] = n }
		function churn() { for (let i = 0; i < 2000; i++) junk = {v: "junk" + i, a: [i]} }
		var junk, e = new WebAssembly.Instance(mod, {m: {start() { looping = true; post() }}}).exports;
		// What the debugger posts.
		function work() {
			if (looping) within++;
			looping = false;
			e.mem.grow(3); e.t.grow(20); e.fs.grow(20);
			e.t.set(1, null); e.t.set(2, {v: "new"}); e.g.value = null; e.fs.set(0, e.two);
			if (e.count(100000) !== 7) bad.push("a call from the work");
			churn(); collect(); churn();
			flag(1);
		}`
	for _, c := range []struct{ name, script, want string }{
		{"memory", `out = e.memory() + "," + new Int32Array(e.mem.buffer)[3]`, "0,4"},
		{"local", `out = e.local({v: "x"}).map(o => o.v).join()`, "x,one,g"},
		{"table", `const [o, n] = e.table(); out = o.v + "," + n`, "new,24"},
		{"indirect", `out = e.indirect()`, "2"},
		{"suspendable", `(async () => { out = (await WebAssembly.promising(e.local)({v: "x"})).map(o => o.v).join() })()`, "x,one,g"},
		{"in a sort", `out = [5n ** 40n, 3n ** 60n, 2n ** 90n, {v: 1}].map(String).sort((x, y) => (fresh(), e.memory(), x < y ? -1 : 1)).length`, "4"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			rt := newRuntime(t, quickjs.WithDebugger())
			vmrt := hostaccess.VM(rt)
			work := func(own string) {
				if at := goroutine(); at != own {
					t.Errorf("the work ran on %s, the runtime is %s's", at, own)
				}
				if _, err := vmrt.DebugEvaluate("work()"); err != nil {
					t.Error(err)
				}
			}
			if err := rt.Set("collect", func() { apitest.Heap(rt).CollectMajor() }); err != nil {
				t.Fatal(err)
			}
			later := false
			if err := rt.Set("post", func() {
				own := goroutine()
				if later {
					// Once the loop has code of the last tier.
					time.AfterFunc(50*time.Millisecond, func() { vmrt.DebugPost(func() { work(own) }) })
					return
				}
				vmrt.DebugPost(func() { work(own) })
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := rt.EvalContext(ctx, "var mod = new WebAssembly.Module("+watBytes(t, src)+");"+setup); err != nil {
				t.Fatal(err)
			}
			for i := range 4 {
				later = i%2 == 1
				if _, err := rt.EvalContext(ctx, "within = 0; fresh(); {"+c.script+"}"); err != nil {
					t.Fatal(err)
				}
				if err := rt.RunJobs(); err != nil {
					t.Fatal(err)
				}
				if got := eval(t, rt, `out = out + (bad.length ? bad.join() : "") + (within ? "" : ", the work ran in no loop")`); got != c.want {
					t.Errorf("%s, want %s", got, c.want)
				}
				// The next begins with the sizes the first had.
				if _, err := rt.Eval(`e = new WebAssembly.Instance(mod, {m: {start() { looping = true; post() }}}).exports`); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// goroutine names the goroutine that calls it.
func goroutine() string {
	var b [64]byte
	s := string(b[:runtime.Stack(b[:], false)])
	name, _, _ := strings.Cut(s, " [")
	return name
}
