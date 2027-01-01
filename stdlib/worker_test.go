package stdlib_test

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/vm"
	"github.com/go-quickjs/go-quickjs/stdlib"
)

// workerFiles is a Workers that loads code from a map, by the name a script
// gives, and judges a module by its name.
func workerFiles(files map[string]string) *stdlib.Workers {
	return &stdlib.Workers{
		Load: func(specifier string) (string, string, bool, error) {
			src, ok := files[specifier]
			if !ok {
				return "", "", false, fmt.Errorf("Cannot find module '%s'", specifier)
			}
			return src, specifier, strings.HasSuffix(specifier, ".mjs"), nil
		},
	}
}

// TestWorkerThreads pins node:worker_threads as node 26 has it: the events a
// Worker emits and their order, what a worker knows of itself, and how it
// ends -- of itself, by process.exit, by terminate, or by failing.
func TestWorkerThreads(t *testing.T) {
	worker := `
		import { parentPort, workerData, isMainThread, threadId } from "node:worker_threads";
		parentPort.postMessage({ isMainThread, main: threadId === 0, workerData, envX: process.env.X, argv: process.argv.slice(2) });
		parentPort.on("message", (m) => {
			if (m === "exit") { process.exit(7); parentPort.postMessage("after exit"); }
			if (m === "throw") throw new RangeError("from worker");
			if (m === "reject") Promise.reject(new TypeError("rejected"));
			parentPort.postMessage("echo " + m);
		});`
	out, _ := run(t, stdlib.Config{
		Workers: workerFiles(map[string]string{"./w.mjs": worker}),
		Process: &stdlib.Process{Args: []string{"qjs", "main.js"}, Env: map[string]string{"X": "parent"}},
	}, `
		const { Worker, isMainThread, threadId, parentPort, workerData } = require_worker_threads;
		console.log("main", isMainThread, threadId, parentPort, workerData);
		const each = async (cmds) => {
			for (const cmd of cmds) await new Promise((resolve) => {
				const events = [];
				const w = new Worker("./w.mjs", { workerData: { n: 1 }, argv: ["a", 2], env: { X: "y" } });
				w.on("online", () => events.push("online"));
				w.on("message", (m) => {
					events.push("message " + JSON.stringify(m));
					if (typeof m === "object") w.postMessage(cmd);
					else if (cmd === "hi") w.terminate().then((c) => events.push("terminate resolved " + c));
				});
				w.on("error", (e) => events.push("error " + e.constructor.name + " " + e.message));
				w.on("exit", (c) => { events.push("exit " + c + " " + w.threadId); setTimeout(() => { console.log(cmd, "|", events.join(" | ")); resolve(); }, 10); });
			});
			try { new Worker("w.mjs") } catch (e) { console.log(e.code, e.message) }
			const missing = new Worker("./missing.mjs");
			missing.on("error", (e) => console.log("missing", e.message));
			missing.on("exit", (c) => console.log("missing exit", c));
		};
		each(["hi", "exit", "throw", "reject"]);
	`)
	want := strings.Join([]string{
		"main true 0 null null",
		`hi | online | message {"isMainThread":false,"main":false,"workerData":{"n":1},"envX":"y","argv":["a","2"]} | message "echo hi" | exit 1 -1 | terminate resolved 1`,
		`exit | online | message {"isMainThread":false,"main":false,"workerData":{"n":1},"envX":"y","argv":["a","2"]} | exit 7 -1`,
		`throw | online | message {"isMainThread":false,"main":false,"workerData":{"n":1},"envX":"y","argv":["a","2"]} | error RangeError from worker | exit 1 -1`,
		`reject | online | message {"isMainThread":false,"main":false,"workerData":{"n":1},"envX":"y","argv":["a","2"]} | message "echo reject" | error TypeError rejected | exit 1 -1`,
		`ERR_WORKER_PATH The worker script or module filename must be an absolute path or a relative path starting with './' or '../'. Received "w.mjs"`,
		"missing Cannot find module './missing.mjs'",
		"missing exit 1",
	}, "\n")
	if out != want {
		t.Errorf("got\n%s\nwant\n%s", out, want)
	}
}

// TestWebWorker pins the web's Worker: a worker's global scope is its own,
// what it posts is a message event, close ends it, and its error is an error
// event -- which, handled, goes no further.
func TestWebWorker(t *testing.T) {
	worker := `
		self.onmessage = (e) => {
			if (e.data === "close") { postMessage("closing " + name + " " + (e.target === self)); close(); return; }
			if (e.data === "boom") throw new TypeError("web boom");
			postMessage({ echo: e.data, name, self: self === globalThis, port: e.ports.length });
		};`
	out, _ := run(t, stdlib.Config{Workers: workerFiles(map[string]string{"./web.js": worker})}, `
		(async () => {
			await new Promise((resolve) => {
				const w = new Worker("./web.js", { name: "wkr" });
				let n = 0;
				w.onmessage = (e) => {
					console.log("web", e.constructor.name, JSON.stringify(e.data));
					if (++n === 1) w.postMessage("close"); else resolve();
				};
				w.postMessage(1, [new MessageChannel().port1]);
			});
			const w = new Worker("./web.js");
			w.onerror = (e) => {
				console.log("error", e.constructor.name, e.message, e.error.constructor.name);
				e.preventDefault();
				w.terminate();
			};
			w.postMessage("boom");
			try { new Worker("./web.js", { type: "shared" }) } catch (e) { console.log(e.name, e.message) }
		})();
	`)
	want := strings.Join([]string{
		`web MessageEvent {"echo":1,"name":"wkr","self":true,"port":1}`,
		`web MessageEvent "closing wkr true"`,
		`TypeError Worker constructor: 'shared' is not a valid value for enumeration WorkerType.`,
		"error ErrorEvent web boom TypeError",
	}, "\n")
	if out != want {
		t.Errorf("got\n%s\nwant\n%s", out, want)
	}
}

// TestWorkerSharing pins what a worker shares with the runtime that started
// it: memory, which one waits on and the other notifies; a port posted to it;
// and a BroadcastChannel's name.
func TestWorkerSharing(t *testing.T) {
	worker := `
		import { parentPort, workerData } from "node:worker_threads";
		// The channel is open before the main thread hears of the worker: a
		// broadcast reaches only the channels open when it is posted.
		const bc = new BroadcastChannel("news");
		const i = new Int32Array(workerData.sab);
		Atomics.store(i, 1, 1);
		Atomics.wait(i, 0, 0);
		parentPort.postMessage("woken " + Atomics.load(i, 0));
		bc.onmessage = (e) => { parentPort.postMessage("bc " + e.data); bc.close(); };
		workerData.port.on("message", (m) => { workerData.port.postMessage("port got " + m); workerData.port.close(); });`
	out, _ := run(t, stdlib.Config{Workers: workerFiles(map[string]string{"./sab.mjs": worker})}, `
		const { Worker } = require_worker_threads;
		const sab = new SharedArrayBuffer(8), i = new Int32Array(sab);
		const { port1, port2 } = new MessageChannel();
		const w = new Worker("./sab.mjs", { workerData: { sab, port: port2 }, transferList: [port2] });
		const bc = new BroadcastChannel("news");
		const got = [];
		const step = () => {
			if (Atomics.load(i, 1) === 1) { Atomics.store(i, 0, 5); Atomics.notify(i, 0); } else setTimeout(step, 1);
		};
		step();
		w.on("message", (m) => {
			got.push(m);
			if (m.startsWith("woken")) { bc.postMessage("hello"); port1.postMessage("ping"); }
		});
		port1.on("message", (m) => got.push(m));
		w.on("exit", (c) => { console.log(got.sort().join(" | "), "exit", c); bc.close(); });
	`)
	if want := "bc hello | port got ping | woken 5 exit 0"; out != want {
		t.Errorf("got %q, want %q", out, want)
	}
}

// TestWorkerTerminate pins that terminate stops a worker whatever it is
// doing -- here a timer's callback that never returns -- and that a parent
// whose loop closes takes its workers with it.
func TestWorkerTerminate(t *testing.T) {
	worker := `
		import { parentPort } from "node:worker_threads";
		parentPort.postMessage("spinning");
		setTimeout(() => { for (;;) {} }, 0);`
	files := map[string]string{"./spin.mjs": worker}
	out, _ := run(t, stdlib.Config{Workers: workerFiles(files)}, `
		const { Worker } = require_worker_threads;
		const w = new Worker("./spin.mjs");
		w.on("message", async () => { console.log("terminated", await w.terminate(), await w.terminate()); });
	`)
	if want := "terminated 1 undefined"; out != want {
		t.Errorf("got %q, want %q", out, want)
	}

	rt, loop := workerRuntime(t, files)
	if _, err := rt.Eval(`const { Worker } = require_worker_threads; new Worker("./spin.mjs").unref()`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Unref'd, the worker holds nothing, and the loop ends while it spins.
	if err := loop.Run(ctx); err != nil {
		t.Fatal(err)
	}
	loop.Close()
}

// TestWorkerOutlivesParent pins that a parent closed while its worker is
// still posting to it takes the worker with it, and that what the worker
// posts meanwhile goes nowhere rather than racing the close.
func TestWorkerOutlivesParent(t *testing.T) {
	worker := `
		import { parentPort } from "node:worker_threads";
		const spam = () => { parentPort.postMessage(new Uint8Array(64)); setTimeout(spam, 0); };
		spam();`
	for i := 0; i < 5; i++ {
		rt, loop := workerRuntime(t, map[string]string{"./spam.mjs": worker})
		if _, err := rt.Eval(`const { Worker } = require_worker_threads;
			new Worker("./spam.mjs").on("message", () => {})`); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		loop.Run(ctx)
		cancel()
		loop.Close()
		rt.Close()
	}
	// The workers see their loops closed, and end, while this one waits.
	time.Sleep(50 * time.Millisecond)
}

// TestWorkersReleaseTheirHeaps ends a worker in each way there is: its
// runtime's heap is released by the time its parent hears that it has ended,
// or, where the parent ends it by its own Close, by the time that returns.
func TestWorkersReleaseTheirHeaps(t *testing.T) {
	t.Parallel()
	const spin = `import { parentPort } from "node:worker_threads";
		parentPort.postMessage("up"); setTimeout(() => { for (;;) {} }, 0);`
	for _, tc := range []struct {
		name, worker, parent string
		close                bool // by the parent's Close
	}{
		{"of itself", `globalThis.a = [{}]`, `w.on("exit", ended)`, false},
		{"by an exception", `throw new RangeError("w")`, `w.on("error", () => {}); w.on("exit", ended)`, false},
		{"by terminate", spin, `w.on("message", () => w.terminate()); w.on("exit", ended)`, false},
		{"by the parent's Close", spin, `w.on("message", up)`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			made := make(chan *vm.Runtime, 1)
			workers := workerFiles(map[string]string{"./w.mjs": tc.worker})
			workers.New = func() (*quickjs.Runtime, error) {
				rt := quickjs.New()
				made <- hostaccess.VM(rt)
				return rt, nil
			}
			rt, loop := workerRuntimeOf(t, workers)
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			heard := false
			released := func(when string) {
				heard = true
				if w := <-made; !w.HeapClosed() || w.HeapUnmapCount() != 1 {
					t.Errorf("%s the worker's heap is closed: %v, released %d times, want once", when, w.HeapClosed(), w.HeapUnmapCount())
				}
			}
			for name, fn := range map[string]func(){
				"ended": func() { released("as the parent heard of its end") },
				"up":    func() { heard = true; cancel() },
			} {
				if err := rt.Set(name, fn); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := rt.Eval(`const w = new require_worker_threads.Worker("./w.mjs"); ` + tc.parent + `; 0`); err != nil {
				t.Fatal(err)
			}
			if err := loop.Run(ctx); err != nil && !(tc.close && errors.Is(err, context.Canceled)) {
				t.Fatal(err)
			}
			if !heard {
				t.Fatal("the parent heard nothing of its worker")
			}
			if tc.close {
				rt.Close()
				released("after the parent's Close")
			}
		})
	}
}

// workerRuntime is a runtime that may start workers loaded from files.
func workerRuntime(t *testing.T, files map[string]string) (*quickjs.Runtime, *stdlib.Loop) {
	t.Helper()
	return workerRuntimeOf(t, workerFiles(files))
}

// workerRuntimeOf is a runtime that may start workers' workers.
func workerRuntimeOf(t *testing.T, workers *stdlib.Workers) (*quickjs.Runtime, *stdlib.Loop) {
	t.Helper()
	rt := quickjs.New()
	t.Cleanup(func() { rt.Close() })
	loop := stdlib.NewLoop(rt)
	if err := stdlib.Install(rt, stdlib.Config{Loop: loop, Workers: workers}); err != nil {
		t.Fatal(err)
	}
	if err := requireWorkerThreads(rt); err != nil {
		t.Fatal(err)
	}
	return rt, loop
}

// requireWorkerThreads puts node:worker_threads where a script can reach it,
// as require_worker_threads.
func requireWorkerThreads(rt *quickjs.Runtime) error {
	_, err := rt.EvalModule("<require>", `import * as w from "node:worker_threads"; globalThis.require_worker_threads = w;`)
	if err == nil {
		err = rt.RunJobs()
	}
	return err
}

// TestWorkersRefused pins that a runtime not given Workers has no Worker,
// and that node:worker_threads', which is there for the rest of the module,
// refuses to start one.
func TestWorkersRefused(t *testing.T) {
	out, _ := run(t, stdlib.Config{}, `
		console.log(typeof Worker, typeof require_worker_threads.Worker, require_worker_threads.isMainThread)
		try { new require_worker_threads.Worker("./w.mjs") } catch (e) { console.log(e.message) }
	`)
	want := "undefined function true\nthis runtime may not start workers"
	if out != want {
		t.Errorf("got\n%s\nwant\n%s", out, want)
	}
}

// TestLoopDeadlineStopsACallback pins that the context a loop runs under
// stops a callback that never returns, not only the waiting between
// callbacks: qjs's --timeout and Ctrl-C could not stop one (KI-26). The
// runtime is usable after, and a later Run has its own context.
func TestLoopDeadlineStopsACallback(t *testing.T) {
	rt := quickjs.New()
	defer rt.Close()
	loop := stdlib.NewLoop(rt)
	if err := stdlib.Install(rt, stdlib.Config{Loop: loop}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Eval(`setTimeout(() => { for (;;) {} })`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := loop.Run(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Run = %v, want the deadline", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("stopped after %v", d)
	}
	if _, err := rt.Eval(`var later = 0; setTimeout(() => { later = 1 })`); err != nil {
		t.Fatal(err)
	}
	if err := loop.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if v, _ := rt.Eval(`later`); v.Int() != 1 {
		t.Errorf("later = %v", v)
	}
}

// TestWorkerTerminateStopsAHostCall pins that terminate stops a worker waiting
// in a host function -- here a program it runs, which is killed -- and that
// the worker neither catches that nor posts anything after: the program ran
// to its end, and the worker on (KI-20).
func TestWorkerTerminateStopsAHostCall(t *testing.T) {
	sleep := `cp.execFileSync("sleep", ["30"])`
	if runtime.GOOS == "windows" {
		sleep = `cp.execFileSync("ping", ["-n", "30", "127.0.0.1"])`
	}
	worker := `
		import { parentPort } from "node:worker_threads";
		const cp = (await import("child_process")).default;
		parentPort.postMessage("sleeping");
		try { ` + sleep + ` } catch (e) { parentPort.postMessage("caught " + e.message) }
		parentPort.postMessage("after");`
	cfg := stdlib.Config{
		Workers: workerFiles(map[string]string{"./sleep.mjs": worker}),
		Run:     &stdlib.Run{Allow: func(string, []string) error { return nil }},
	}
	start := time.Now()
	out, _ := run(t, cfg, `
		const w = new require_worker_threads.Worker("./sleep.mjs");
		w.on("message", (m) => { console.log(m); if (m === "sleeping") w.terminate(); });
		w.on("exit", (code) => console.log("exit", code));
	`)
	if want := "sleeping\nexit 1"; out != want {
		t.Errorf("got %q, want %q", out, want)
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Errorf("terminated after %v", d)
	}
}

// TestWebWorkerClose pins that a web worker's close ends it once what is
// running returns, as the HTML standard has it: the rest of the script runs,
// what it posts is delivered, and a timer set before is not run.
func TestWebWorkerClose(t *testing.T) {
	worker := `
		setTimeout(() => postMessage("timer"), 0);
		postMessage("before");
		close();
		postMessage("after close");`
	out, _ := run(t, stdlib.Config{Workers: workerFiles(map[string]string{"./close.js": worker})}, `
		new Worker("./close.js").onmessage = (e) => console.log(e.data);
	`)
	if want := "before\nafter close"; out != want {
		t.Errorf("got %q, want %q", out, want)
	}
}

// TestLoopCloseEndsRun pins that closing a loop ends its Run, even one a
// worker is holding: the worker's notice that it has ended is dropped by the
// closed loop, and Run waited for it until its own context ended (KI-21).
func TestLoopCloseEndsRun(t *testing.T) {
	rt, loop := workerRuntime(t, map[string]string{"./spin.mjs": `for (;;) {}`})
	if _, err := rt.Eval(`new require_worker_threads.Worker("./spin.mjs")`); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(100*time.Millisecond, loop.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	start := time.Now()
	if err := loop.Run(ctx); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("Run ended after %v", d)
	}
}

// TestWorkersLikeNode pins a worker's ending as Node has it: a worker
// listening for process's "unhandledRejection" handles a rejection, where it
// was ended by it; one that sets process.exitCode ends with it; code that does
// not compile is a SyntaxError to the parent; and, as the HTML standard has
// it, a web worker's uncaught exception is reported to its parent and the
// worker runs on, where it ended (KI-49).
func TestWorkersLikeNode(t *testing.T) {
	files := map[string]string{
		"./rej.mjs": `import { parentPort } from "node:worker_threads";
			process.on("unhandledRejection", (r) => parentPort.postMessage("handled " + r));
			Promise.reject("nope");
			setTimeout(() => parentPort.postMessage("still running"), 20);`,
		"./code.mjs":   `process.exitCode = 7;`,
		"./syntax.mjs": `let = ;`,
		"./web.js": `self.onmessage = (e) => {
			if (e.data === "boom") throw new TypeError("web boom");
			postMessage("echo " + e.data);
		};`,
	}
	out, _ := run(t, stdlib.Config{Workers: workerFiles(files), Process: &stdlib.Process{}}, `
		const { Worker: NodeWorker } = require_worker_threads;
		const node = (file) => new Promise((res) => {
			const w = new NodeWorker(file), ev = [];
			w.on("message", (m) => ev.push(m));
			w.on("error", (e) => ev.push(e.constructor.name));
			w.on("exit", (c) => { ev.push("exit " + c); res(ev.join(", ")); });
		});
		(async () => {
			for (const f of ["./rej.mjs", "./code.mjs", "./syntax.mjs"]) console.log(await node(f));
			await new Promise((res) => {
				const w = new Worker("./web.js");
				w.onerror = (e) => { console.log("error", e.message); e.preventDefault(); w.postMessage("again"); };
				w.onmessage = (e) => { console.log(e.data); w.terminate(); res(); };
				w.postMessage("boom");
			});
		})();
	`)
	want := strings.Join([]string{
		"handled nope, still running, exit 0",
		"exit 7",
		"SyntaxError, exit 1",
		"error web boom",
		"echo again",
	}, "\n")
	if out != want {
		t.Errorf("got\n%s\nwant\n%s", out, want)
	}
}

// TestWorkersMax pins Workers.Max: at most so many workers run at once,
// those a worker starts counted with the rest, a worker that ends gives its
// place back, and past it new Worker throws. There was no limit, and a
// worker could start workers of its own without one.
func TestWorkersMax(t *testing.T) {
	files := map[string]string{
		"./idle.mjs": `
			import { parentPort } from "node:worker_threads";
			parentPort.on("message", () => process.exit(0));
			parentPort.postMessage("up");`,
		"./nest.mjs": `
			import { Worker, parentPort } from "node:worker_threads";
			let said;
			try { new Worker("./idle.mjs"); said = "nested started" } catch (e) { said = "nested: " + e.message }
			parentPort.on("message", () => process.exit(0));
			parentPort.postMessage(said);`,
	}
	workers := workerFiles(files)
	workers.Max = 2
	out, _ := run(t, stdlib.Config{Workers: workers, Process: &stdlib.Process{}}, `
		const { Worker } = require_worker_threads;
		const first = (w, event) => new Promise((resolve) => { let done = false; w.on(event, (m) => { if (!done) { done = true; resolve(m) } }) });
		(async () => {
			const a = new Worker("./idle.mjs"); await first(a, "message");
			const b = new Worker("./nest.mjs"); console.log(await first(b, "message"));
			try { new Worker("./idle.mjs"); console.log("third started") } catch (e) { console.log("third: " + e.message) }
			a.postMessage("bye"); await first(a, "exit");
			const c = new Worker("./idle.mjs"); await first(c, "message"); console.log("after one ended: started");
			b.postMessage("bye"); c.postMessage("bye");
		})();
	`)
	want := "nested: too many workers: at most 2 may run at once\n" +
		"third: too many workers: at most 2 may run at once\n" +
		"after one ended: started"
	if out != want {
		t.Errorf("got %q, want %q", out, want)
	}
}
