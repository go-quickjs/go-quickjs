package stdlib_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/stdlib"
)

// TestAbortReasons holds what an abort says, and what each wait it ends rejects
// with, to Node's answers.
func TestAbortReasons(t *testing.T) {
	t.Parallel()
	streamRows(t, "abort", stdlib.Config{Fetch: &stdlib.Fetch{}})
}

// TestAbortFailsAnArrivingBody pins that a response whose body is still arriving
// fails with the signal's reason, however it is being read, and that the request
// is over at the server. The answers are Node's.
func TestAbortFailsAnArrivingBody(t *testing.T) {
	t.Parallel()
	gone := make(chan struct{}, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("part"))
		w.(http.Flusher).Flush()
		if r.URL.Path == "/whole" {
			return
		}
		<-r.Context().Done()
		gone <- struct{}{}
	}))
	defer srv.Close()
	out, errOut := run(t, stdlib.Config{Fetch: &stdlib.Fetch{}}, `
		const url = "`+srv.URL+`"
		const say = (e) => e instanceof Error ? e.constructor.name + " " + e.name + " " + e.message : typeof e + " " + e
		const listeners = (c) => (c.signal._listeners.get("abort") || []).length
		;(async () => {
			for (const [how, read] of [
				["text", (r) => r.text()],
				["a reader", async (r) => { const d = r.body.getReader(); await d.read(); return d.read() }],
				["a clone", (r) => r.clone().text()],
			]) for (const why of [[], ["why"], [null]]) {
				const c = new AbortController(), r = await fetch(url, {signal: c.signal}), p = read(r)
				setTimeout(() => c.abort(...why), 5)
				await p.catch((e) => console.log(how + ": " + say(e) + " " + (e === c.signal.reason)))
			}
			const early = new AbortController(), r = await fetch(url, {signal: early.signal})
			early.abort()
			await r.text().catch((e) => console.log("aborted before it is read: " + say(e)))

			// A request that is over listens no more: one read to its end, one
			// let go of, one refused.
			const c = new AbortController(), {signal} = c
			console.log(await (await fetch(url + "/whole", {signal})).text(), listeners(c))
			const let_go = await fetch(url, {signal})
			console.log(listeners(c))
			await let_go.body.cancel()
			console.log(listeners(c))
			await fetch("http://127.0.0.1:1/", {signal}).catch((e) => console.log(e.message, listeners(c)))
		})()
	`)
	want := strings.Repeat(`HOW: DOMException AbortError This operation was aborted true
HOW: string why true
HOW: DOMException AbortError The operation was aborted. false
`, 3)
	for _, how := range []string{"text", "a reader", "a clone"} {
		want = strings.Replace(want, "HOW", how, 3)
	}
	want += `aborted before it is read: DOMException AbortError This operation was aborted
part 0
1
0
fetch failed 0`
	if out != want || errOut != "" {
		t.Errorf("got\n%s\n%s\nwant\n%s", out, errOut, want)
	}
	for range 11 {
		select {
		case <-gone:
		case <-time.After(20 * time.Second):
			t.Fatal("a request went on at the server")
		}
	}
}

// TestAbortedRequestBody pins that an abort ends a fetch whose own body has not
// arrived yet.
func TestAbortedRequestBody(t *testing.T) {
	t.Parallel()
	out, _ := run(t, stdlib.Config{Fetch: &stdlib.Fetch{}}, `
		const c = new AbortController()
		fetch("http://127.0.0.1:1/", {method: "POST", body: new ReadableStream(), duplex: "half", signal: c.signal})
			.catch((e) => console.log(e === c.signal.reason, e.name))
		c.abort()
	`)
	if out != "true AbortError" {
		t.Errorf("got %q", out)
	}
}

// TestAbortAsTheRequestBodyEnds aborts a fetch whose own body ends, so many jobs
// after the end as it takes to reach the moments between the last chunk and the
// request: whenever the abort comes, the fetch rejects with its reason, and no
// request goes on at the server.
func TestAbortAsTheRequestBodyEnds(t *testing.T) {
	t.Parallel()
	const most = 24
	var wentOn [most]atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.URL.Path[1:])
		io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(20 * time.Second):
			wentOn[n].Store(true)
		}
	}))
	defer srv.Close()
	out, errOut := run(t, stdlib.Config{Fetch: &stdlib.Fetch{}}, `
		const url = "`+srv.URL+`/"
		Promise.all(Array.from({length: `+strconv.Itoa(most)+`}, async (_, jobs) => {
			const c = new AbortController()
			const body = new ReadableStream({
				async pull(controller) {
					controller.enqueue(new Uint8Array([1]))
					controller.close()
					for (let i = 0; i < jobs; i++) await null
					c.abort("why " + jobs)
				},
			})
			const p = fetch(url + jobs, {method: "POST", body, duplex: "half", signal: c.signal})
			return p.then(() => jobs + " answered", (e) => e === "why " + jobs ? "" : jobs + " " + e)
		})).then((all) => console.log(all.join("") || "each its reason"))
	`)
	if out != "each its reason" || errOut != "" {
		t.Errorf("got %q %q", out, errOut)
	}
	for n := range most {
		if wentOn[n].Load() {
			t.Errorf("aborted %d jobs after its body's end: the request went on at the server", n)
		}
	}
}

// TestAbortTimeoutKeepsNothingRunning pins that a program ends though a signal
// of a time waits, as in Node, and that the signal is aborted while something
// else keeps it running.
func TestAbortTimeoutKeepsNothingRunning(t *testing.T) {
	// Serial: it reads time against a deadline.
	start := time.Now()
	out, _ := run(t, stdlib.Config{}, `
		const long = AbortSignal.timeout(50_000), any = AbortSignal.any([long]), short = AbortSignal.timeout(5)
		any.onabort = () => {}
		setTimeout(() => console.log(long.aborted, any.aborted, short.aborted), 50)
	`)
	if out != "false false true" {
		t.Errorf("got %q", out)
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Errorf("the program ran for %v", took)
	}
}

// TestWaitsStopListening pins that a wait that is over has nothing left on its
// signal, which may outlive many of them.
func TestWaitsStopListening(t *testing.T) {
	t.Parallel()
	out, errOut := run(t, stdlib.Config{}, `
		;(async () => {
			const timers = await import("timers/promises"), events = await import("events")
			const {signal} = new AbortController()
			await timers.setTimeout(1, 0, {signal})
			await timers.setImmediate(0, {signal})
			for await (const _ of timers.setInterval(1, 0, {signal})) break
			const e = new events.EventEmitter(), p = events.once(e, "x", {signal})
			e.emit("x")
			await p
			await new ReadableStream({start(c) { c.close() }}).pipeTo(new WritableStream(), {signal})
			console.log((signal._listeners.get("abort") || []).length)
		})()
	`)
	if out != "0" || errOut != "" {
		t.Errorf("got %q %q", out, errOut)
	}
}

// TestAbortSignalAnyIsLetGoOf pins that a long-lived signal does not keep those
// made of it, but for one something listens to, which is still aborted.
func TestAbortSignalAnyIsLetGoOf(t *testing.T) {
	// Serial: it forces collections.
	rt := quickjs.New()
	defer rt.Close()
	var out strings.Builder
	loop := stdlib.NewLoop(rt)
	if err := stdlib.Install(rt, stdlib.Config{Stdout: &out, Loop: loop}); err != nil {
		t.Fatal(err)
	}
	eval := func(src string) quickjs.Value {
		t.Helper()
		v, err := rt.Eval(src)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if err := loop.Run(ctx); err != nil {
			t.Fatal(err)
		}
		return v
	}
	eval(`
		var c = new AbortController(), made = [], heard = 0;
		(() => {
			for (let i = 0; i < 1000; i++) {
				const s = AbortSignal.any([c.signal]);
				if (i % 100 === 0) s.addEventListener("abort", () => heard++);
				if (i % 100 === 1) { const f = () => {}; s.addEventListener("abort", f); s.removeEventListener("abort", f); }
				made.push(new WeakRef(s));
			}
		})();
	`)
	var left int
	for range 20 {
		runtime.GC()
		left = eval(`made.filter((r) => r.deref() !== undefined).length`).Int()
		if left == 10 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if left != 10 {
		t.Errorf("%d of 1000 signals are left, want the 10 with a listener", left)
	}
	if n := eval(`c.abort(), heard`).Int(); n != 10 {
		t.Errorf("%d of 10 listeners heard the abort", n)
	}
}

// TestPrintedDOMException pins that a console shows a DOMException's name,
// message and stack, as Node does.
func TestPrintedDOMException(t *testing.T) {
	t.Parallel()
	out, _ := run(t, stdlib.Config{}, `
		console.log(AbortSignal.abort().reason)
		console.log({e: new DOMException("gone", "NotFoundError")})
		console.log(DOMException.prototype === Object(DOMException.prototype))
	`)
	lines := strings.Split(out, "\n")
	if lines[0] != "DOMException [AbortError]: This operation was aborted" ||
		!strings.Contains(out, "{ e: DOMException [NotFoundError]: gone\n") || lines[len(lines)-1] != "true" {
		t.Errorf("got %s", out)
	}
}
