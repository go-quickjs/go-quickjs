package stdlib_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
	"github.com/go-quickjs/go-quickjs/stdlib"
)

// TestQueueMicrotask pins what a script and a host see of the library's queueMicrotask.
func TestQueueMicrotask(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, src, want string }{
		{"the function", `
			const d = Object.getOwnPropertyDescriptor(globalThis, "queueMicrotask");
			console.log(typeof d.value, JSON.stringify(d.value.name), d.value.length, d.writable, d.enumerable, d.configurable, "prototype" in d.value);
			console.log(queueMicrotask(() => {}));
			try { new queueMicrotask(() => {}) } catch (e) { console.log(e.name) }`,
			"function \"\" 1 true true true false\nundefined\nTypeError"},
		{"no function", `
			for (const v of [undefined, null, 1, "f", {}, []]) try { queueMicrotask(v); console.log("queued") } catch (e) {
				console.log(e instanceof TypeError, String(e), e.stack.split("\n").length)
			}
			try { queueMicrotask() } catch (e) { console.log(String(e)) }`,
			strings.Repeat("true TypeError: the argument must be a function 2\n", 6) + "TypeError: the argument must be a function"},
		{"the call", `
			"use strict";
			queueMicrotask(function () { "use strict"; console.log(this, arguments.length) });
			queueMicrotask(new Proxy(() => console.log("a proxy"), {}));
			queueMicrotask(console.log.bind(null, "bound"));`,
			"undefined 0\na proxy\nbound"},
		{"order", `
			const log = [];
			setTimeout(() => { log.push("timer"); queueMicrotask(() => log.push("the timer's")); Promise.resolve().then(() => log.push("its then")) }, 0);
			setTimeout(() => log.push("timer 2"), 0);
			setTimeout(() => console.log(log.join()), 20);
			Promise.resolve().then(() => { log.push("then 1"); queueMicrotask(() => log.push("nested")) }).then(() => log.push("then 2"));
			queueMicrotask(() => { log.push("micro 1"); Promise.resolve().then(() => log.push("inner then")); queueMicrotask(() => log.push("inner micro")) });
			(async () => { await 0; log.push("await 1"); await 0; log.push("await 2") })();
			queueMicrotask(() => log.push("micro 2"));`,
			"then 1,micro 1,await 1,micro 2,nested,then 2,inner then,inner micro,await 2,timer,the timer's,its then,timer 2"},
		{"async context", `
			import("node:async_hooks").then(({AsyncLocalStorage}) => {
				const als = new AsyncLocalStorage(), log = [];
				als.run("a", () => queueMicrotask(() => { log.push(als.getStore()); queueMicrotask(() => log.push("in " + als.getStore())); als.enterWith("left") }));
				als.run("b", () => queueMicrotask(() => log.push(als.getStore())));
				queueMicrotask(() => log.push(String(als.getStore())));
				setTimeout(() => console.log(log.join()), 5);
			})`,
			"a,b,undefined,in a"},
		{"another context's", `
			import("node:vm").then(({createContext, runInContext}) => {
				const ctx = createContext({queueMicrotask, log: []});
				queueMicrotask(runInContext("() => { log.push([] instanceof Array) }", ctx));
				runInContext("queueMicrotask(() => log.push([] instanceof Array, 'its own call'))", ctx);
				try { runInContext("queueMicrotask(1)", ctx) } catch (e) { console.log(e instanceof TypeError, String(e)) }
				setTimeout(() => console.log(ctx.log.join()), 5);
			})`,
			"true TypeError: the argument must be a function\ntrue,true,its own call"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if out, _ := run(t, stdlib.Config{Process: &stdlib.Process{}}, c.src); out != c.want {
				t.Errorf("got\n%s\nwant\n%s", out, c.want)
			}
		})
	}
}

// TestNextTick pins what a script sees of process.nextTick.
func TestNextTick(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, src, want string }{
		{"the function", `
			const d = Object.getOwnPropertyDescriptor(process, "nextTick");
			console.log(typeof d.value, JSON.stringify(d.value.name), d.value.length, d.writable, d.enumerable, d.configurable, "prototype" in d.value);
			console.log(process.nextTick(() => {}));
			try { new process.nextTick(() => {}) } catch (e) { console.log(e.name) }
			for (const v of [undefined, 1, {}]) try { process.nextTick(v, 1) } catch (e) { console.log(e instanceof TypeError, String(e)) }`,
			"function \"\" 1 true true true false\nundefined\nTypeError" + strings.Repeat("\ntrue TypeError: the argument must be a function", 3)},
		{"the arguments", `
			const show = (() => { "use strict"; return function (...a) { console.log(this === undefined, a.length, a.map(String).join("|")) } })();
			process.nextTick(show);
			process.nextTick(show, undefined);
			process.nextTick(show, 1, undefined, "s", null, 2.5, 3n, Symbol("y"));
			process.nextTick(show, ...Array.from({length: 1000}, () => ""));
			process.nextTick(show.bind("bound", "first"), "second");
			process.nextTick(function () { arguments[0] = 1; show(...arguments) }, 0, "b");
			const list = [1, 2]; process.nextTick(show, ...list); list[0] = 9;
			Object.defineProperty(Array.prototype, "1", {set() { console.log("seen") }, get() { return "seen" }, configurable: true});
			process.nextTick(show, "x", "y", "z");
			delete Array.prototype[1];`,
			"true 0 \ntrue 1 undefined\ntrue 7 1|undefined|s|null|2.5|3|Symbol(y)\ntrue 1000 " + strings.Repeat("|", 999) +
				"\nfalse 2 first|second\ntrue 2 1|b\ntrue 2 1|2\ntrue 3 x|y|z"},
		{"order", `
			const log = [];
			setTimeout(() => { log.push("timer"); process.nextTick(s => log.push(s), "the timer's") }, 0);
			setTimeout(() => log.push("timer 2"), 0);
			setTimeout(() => console.log(log.join()), 20);
			Promise.resolve().then(() => { log.push("then 1"); process.nextTick(s => log.push(s), "nested") }).then(() => log.push("then 2"));
			process.nextTick((a, b) => { log.push(a + b); process.nextTick(s => log.push(s), "inner") }, "tick ", 1);
			queueMicrotask(() => log.push("micro"));
			process.nextTick(s => log.push(s), "tick 2");`,
			"then 1,tick 1,micro,tick 2,nested,then 2,inner,timer,the timer's,timer 2"},
		{"async context", `
			import("node:async_hooks").then(({AsyncLocalStorage}) => {
				const als = new AsyncLocalStorage(), log = [];
				als.run("a", () => process.nextTick(s => { log.push(s + als.getStore()); als.enterWith("left") }, "in "));
				process.nextTick(() => log.push(String(als.getStore())));
				setTimeout(() => console.log(log.join()), 5);
			})`,
			"in a,undefined"},
		{"another context's", `
			import("node:vm").then(({createContext, runInContext}) => {
				const ctx = createContext({process, log: []});
				process.nextTick(runInContext("(a, ...rest) => { log.push(a instanceof Array, rest instanceof Array, rest.length) }", ctx), [], 1, 2);
				runInContext("process.nextTick(a => log.push(a instanceof Array), [])", ctx);
				setTimeout(() => console.log(ctx.log.join()), 5);
			})`,
			"false,true,2,true"},
		{"over collections", `
			let bad = 0, n = 0, sum = 0;
			for (let i = 0; i < 3000; i++) process.nextTick((o, s, f) => {
				if (o.i !== i || s !== "s" + i || f()[0] !== i) bad++;
				for (let j = 0; j < 20; j++) ({j, s: [s + j]});
				if (++n % 100 == 0) process.nextTick(o => { sum += o.n }, {n});
			}, {i}, "s" + i, () => [i]);
			for (let i = 0; i < 300000; i++) ({i, a: [i]});
			setTimeout(() => console.log(n, bad, sum), 0);`,
			"3000 0 46500"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if out, _ := run(t, stdlib.Config{Process: &stdlib.Process{}}, c.src); out != c.want {
				t.Errorf("got\n%s\nwant\n%s", out, c.want)
			}
		})
	}
}

// microtaskLoop is a runtime with the library and its loop.
func microtaskLoop(t *testing.T, opts ...quickjs.Option) (*quickjs.Runtime, *stdlib.Loop) {
	rt := quickjs.New(opts...)
	t.Cleanup(func() { rt.Close() })
	loop := stdlib.NewLoop(rt)
	if err := stdlib.Install(rt, stdlib.Config{Loop: loop, Process: &stdlib.Process{}}); err != nil {
		t.Fatal(err)
	}
	return rt, loop
}

// TestQueueMicrotaskThrows holds that the loop's Run returns the first that a callback
// throws, as it was thrown, once the rest of the queue has run.
func TestQueueMicrotaskThrows(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, src, want, log string }{
		{"an error", `queueMicrotask(function thrower() { log.push("a"); throw new RangeError("first") });
			queueMicrotask(() => { throw new Error("second") }); Promise.resolve().then(() => log.push("b"))`, "RangeError: first", "a,b"},
		{"a value", `queueMicrotask(() => { throw 42 }); queueMicrotask(() => log.push("on"))`, "42", "on"},
		{"another context's", `const {createContext, runInContext} = await import("node:vm");
			queueMicrotask(runInContext("() => { throw new TypeError('theirs') }", createContext({}))); queueMicrotask(() => log.push("on"))`, "TypeError: theirs", "on"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			rt, loop := microtaskLoop(t)
			uncaught := 0
			rt.OnUncaughtException(func(error) { uncaught++ })
			if _, err := rt.Eval(`var log = []; (async () => {` + c.src + `})(); 0`); err != nil {
				t.Fatal(err)
			}
			err := loop.Run(context.Background())
			var e *quickjs.Error
			if !errors.As(err, &e) || err.Error() != c.want {
				t.Fatalf("Run returned %v, want %s", err, c.want)
			}
			if c.name == "an error" && !strings.Contains(e.Stack(), "thrower") {
				t.Errorf("its stack is %q", e.Stack())
			}
			if err := loop.Run(context.Background()); err != nil {
				t.Errorf("the next Run returned %v", err)
			}
			if v, _ := rt.Eval(`log.join()`); v.String() != c.log || uncaught != 0 {
				t.Errorf("the log is %q, want %q; OnUncaughtException was called %d times", v, c.log, uncaught)
			}
		})
	}
}

// TestNextTickThrows holds that what a process.nextTick callback throws is where a
// queueMicrotask callback's is: the loop's Run returns the first, once the rest of the
// queue has run. Without a loop each goes to OnUncaughtException, as what the engine's own
// queueMicrotask throws does.
func TestNextTickThrows(t *testing.T) {
	t.Parallel()
	const src = `log = []; process.nextTick(function thrower(a) { log.push(a); throw new RangeError("first") }, "a");
		process.nextTick(() => { throw 42 }); queueMicrotask(() => { throw new Error("third") }); Promise.resolve().then(() => log.push("b"));
		process.nextTick(() => log.push("c")); 0`
	t.Run("a loop", func(t *testing.T) {
		t.Parallel()
		rt, loop := microtaskLoop(t)
		uncaught := 0
		rt.OnUncaughtException(func(error) { uncaught++ })
		if _, err := rt.Eval(`var log; setTimeout(() => {` + src + `}, 0); setTimeout(() => log.push("later"), 0); 0`); err != nil {
			t.Fatal(err)
		}
		err := loop.Run(context.Background())
		var e *quickjs.Error
		if !errors.As(err, &e) || err.Error() != "RangeError: first" || !strings.Contains(e.Stack(), "thrower") {
			t.Fatalf("Run returned %v", err)
		}
		if v, _ := rt.Eval(`log.join()`); v.String() != "a,b,c" || uncaught != 0 {
			t.Errorf("the log is %q; OnUncaughtException was called %d times", v, uncaught)
		}
		if err := loop.Run(context.Background()); err != nil {
			t.Errorf("the next Run returned %v", err)
		}
		if v, _ := rt.Eval(`log.join()`); v.String() != "a,b,c,later" {
			t.Errorf("after the next Run the log is %q", v)
		}
	})
	t.Run("no loop", func(t *testing.T) {
		t.Parallel()
		rt := quickjs.New()
		t.Cleanup(func() { rt.Close() })
		if err := stdlib.Processes(rt, nil); err != nil {
			t.Fatal(err)
		}
		var uncaught []string
		rt.OnUncaughtException(func(err error) { uncaught = append(uncaught, err.Error()) })
		if _, err := rt.Eval(`var log; ` + src); err != nil {
			t.Fatal(err)
		}
		if v, _ := rt.Eval(`log.join()`); v.String() != "a,b,c" || strings.Join(uncaught, "|") != "RangeError: first|42|Error: third" {
			t.Errorf("the log is %q, and OnUncaughtException had %q", v, uncaught)
		}
	})
	t.Run("a worker's exit", func(t *testing.T) {
		t.Parallel()
		if out, _ := run(t, stdlib.Config{Process: &stdlib.Process{}, Workers: &stdlib.Workers{}}, `
			import("node:worker_threads").then(({Worker}) => {
				const w = new Worker("process.nextTick(code => process.exit(code), 3); process.nextTick(() => { throw 1 })", {eval: true});
				w.on("error", e => console.log("error", e)); w.on("exit", c => console.log("exit", c));
			})`); out != "exit 3" {
			t.Errorf("got %q", out)
		}
	})
	t.Run("in a worker", func(t *testing.T) {
		t.Parallel()
		if out, _ := run(t, stdlib.Config{Process: &stdlib.Process{}, Workers: &stdlib.Workers{}}, `
			import("node:worker_threads").then(({Worker}) => {
				const w = new Worker("process.nextTick(() => { throw new RangeError('x') }); setTimeout(() => {}, 50)", {eval: true});
				w.on("error", e => console.log("error", String(e))); w.on("exit", c => console.log("exit", c));
			})`); out != "error RangeError: x\nexit 1" {
			t.Errorf("got %q", out)
		}
	})
}

// TestUnhandledRejectionListenerThrows holds that what a listener of process's
// "unhandledRejection" throws is uncaught, as in Node: the listeners after it are not
// called, and the loop's Run returns it. Without a loop it goes to OnUncaughtException, and
// the rejections after it are told of all the same.
func TestUnhandledRejectionListenerThrows(t *testing.T) {
	t.Parallel()
	const src = `var log = [];
		process.on("unhandledRejection", function listener(r) { log.push("first " + r); if (r < 3) throw new RangeError("of " + r) });
		process.on("unhandledRejection", r => log.push("second " + r));
		Promise.reject(1); Promise.reject(2); Promise.reject(3); 0`
	const want = "first 1,first 2,first 3,second 3"
	t.Run("a loop", func(t *testing.T) {
		t.Parallel()
		rt, loop := microtaskLoop(t)
		uncaught := 0
		rt.OnUncaughtException(func(error) { uncaught++ })
		if _, err := rt.Eval(src); err != nil {
			t.Fatal(err)
		}
		err := loop.Run(context.Background())
		var e *quickjs.Error
		if !errors.As(err, &e) || err.Error() != "RangeError: of 1" || !strings.Contains(e.Stack(), "listener") {
			t.Fatalf("Run returned %v", err)
		}
		if v, _ := rt.Eval(`log.join()`); v.String() != want || uncaught != 0 {
			t.Errorf("the log is %q; OnUncaughtException was called %d times", v, uncaught)
		}
		if err := loop.Run(context.Background()); err != nil {
			t.Errorf("the next Run returned %v", err)
		}
	})
	t.Run("no loop", func(t *testing.T) {
		t.Parallel()
		rt := quickjs.New()
		t.Cleanup(func() { rt.Close() })
		if err := stdlib.Processes(rt, nil); err != nil {
			t.Fatal(err)
		}
		var uncaught []string
		rt.OnUncaughtException(func(err error) { uncaught = append(uncaught, err.Error()) })
		if _, err := rt.Eval(src); err != nil {
			t.Fatal(err)
		}
		if v, _ := rt.Eval(`log.join()`); v.String() != want || strings.Join(uncaught, "|") != "RangeError: of 1|RangeError: of 2" {
			t.Errorf("the log is %q, and OnUncaughtException had %q", v, uncaught)
		}
	})
	t.Run("in a worker", func(t *testing.T) {
		t.Parallel()
		if out, _ := run(t, stdlib.Config{Process: &stdlib.Process{}, Workers: &stdlib.Workers{}}, `
			import("node:worker_threads").then(({Worker}) => {
				const w = new Worker("process.on('unhandledRejection', r => { throw new RangeError('of ' + r) }); Promise.reject(1); setTimeout(() => {}, 50)", {eval: true});
				w.on("error", e => console.log("error", String(e))); w.on("exit", c => console.log("exit", c));
			})`); out != "error RangeError: of 1\nexit 1" {
			t.Errorf("got %q", out)
		}
	})
}

// TestStopEndsOneRun holds that a callback stopped by the context of Run, or by the memory
// limit, ends that Run and not the next one.
func TestStopEndsOneRun(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"queueMicrotask", "process.nextTick"} {
		for _, stop := range []string{"the context", "the memory limit"} {
			t.Run(how+"/"+stop, func(t *testing.T) {
				t.Parallel()
				rt, loop := microtaskLoop(t, quickjs.WithMemoryLimit(32<<20))
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if err := rt.Set("cancel", func() { cancel() }); err != nil {
					t.Fatal(err)
				}
				body, want := `cancel(); for (;;);`, context.Canceled
				if stop == "the memory limit" {
					body, want = `const a = []; for (;;) a.push(new Array(1000).fill(a));`, quickjs.ErrMemoryLimit
				}
				if _, err := rt.Eval(`var later = false; setTimeout(() => ` + how + `(() => { ` + body + ` }), 0); setTimeout(() => { later = true }, 1); 0`); err != nil {
					t.Fatal(err)
				}
				if err := loop.Run(ctx); !errors.Is(err, want) {
					t.Fatalf("Run returned %v, want %v", err, want)
				}
				if err := loop.Run(context.Background()); err != nil {
					t.Errorf("the next Run returned %v", err)
				}
				if v, err := rt.Eval(`later`); err != nil || !v.Bool() {
					t.Errorf("the timer behind has not run in the next Run: %v, %v", v, err)
				}
			})
		}
	}
}

// TestQueueMicrotaskStops stops a long queue in its middle, and closes a runtime with one.
// Each callback calls step, and the queue is run by the loop.
func TestQueueMicrotaskStops(t *testing.T) {
	t.Parallel()
	queued := apitest.Fewer(200_000, 20_000)
	queue := `var n = 0, kept = []; (() => { for (let i = 0; i < ` + fmt.Sprint(queued) + `; i++) queueMicrotask(() => { n++; step(i) }) })`
	enqueue := func(t *testing.T, rt *quickjs.Runtime, step string) {
		t.Helper()
		// By a promise's job, as the queue is run at the end of an Eval.
		if _, err := rt.Eval(step + `; var fill = ` + queue[strings.Index(queue, "(() =>"):] + `; ` + queue[:strings.Index(queue, "(() =>")] + `setTimeout(fill, 0); 0`); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("the context", func(t *testing.T) {
		t.Parallel()
		rt, loop := microtaskLoop(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := rt.Set("host", cancel); err != nil {
			t.Fatal(err)
		}
		enqueue(t, rt, `var step = i => { if (i == 1000) host() }`)
		if err := loop.Run(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("Run returned %v", err)
		}
		if v, err := rt.Eval(`n`); err != nil || v.Int() < 1001 || v.Int() > queued/4*3 {
			t.Errorf("%v callbacks ran, %v", v, err)
		}
	})
	t.Run("the memory limit", func(t *testing.T) {
		t.Parallel()
		rt, loop := microtaskLoop(t, quickjs.WithMemoryLimit(128<<20))
		enqueue(t, rt, `var step = i => { if (i >= 1000) kept.push(new Array(4096).fill(i)) }`)
		if err := loop.Run(context.Background()); !errors.Is(err, quickjs.ErrMemoryLimit) {
			t.Errorf("Run returned %v", err)
		}
		if v, err := rt.Eval(`kept = null; n`); err != nil || v.Int() < 1001 || v.Int() == queued {
			t.Errorf("%v callbacks ran, %v", v, err)
		}
	})
	t.Run("closed by one", func(t *testing.T) {
		t.Parallel()
		rt, loop := microtaskLoop(t)
		if err := rt.Set("host", func() { rt.Close() }); err != nil {
			t.Fatal(err)
		}
		enqueue(t, rt, `var step = i => { if (i == 1000) host() }`)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := loop.Run(ctx); !errors.Is(err, quickjs.ErrClosed) {
			t.Errorf("Run returned %v", err)
		}
		if rt.HasPendingJobs() {
			t.Error("a closed runtime has jobs")
		}
	})
	t.Run("closed by a tick", func(t *testing.T) {
		t.Parallel()
		rt, loop := microtaskLoop(t)
		if err := rt.Set("host", func() { rt.Close() }); err != nil {
			t.Fatal(err)
		}
		if _, err := rt.Eval(`setTimeout(() => { for (let i = 0; i < 2000; i++) process.nextTick((a, b) => { if (a.i == 1000) host(b) }, {i}, [i]) }, 0)`); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := loop.Run(ctx); !errors.Is(err, quickjs.ErrClosed) {
			t.Errorf("Run returned %v", err)
		}
		if rt.HasPendingJobs() {
			t.Error("a closed runtime has jobs")
		}
	})
}
