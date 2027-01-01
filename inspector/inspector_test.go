package inspector

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/vm"
	"github.com/go-quickjs/go-quickjs/internal/wsproto"
	"github.com/go-quickjs/go-quickjs/stdlib"
)

// An allocation in a runtime that nobody has panics.
func init() { vm.HeapsShut = true }

// client speaks the protocol to a target as DevTools does.
type client struct {
	t      *testing.T
	conn   *wsproto.Conn
	nextID int64

	mu      sync.Mutex
	replies map[int64]chan map[string]any
	events  chan map[string]any
}

func dial(t *testing.T, wsURL string) *client {
	t.Helper()
	addr, path, _ := strings.Cut(strings.TrimPrefix(wsURL, "ws://"), "/")
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := wsproto.Key()
	fmt.Fprintf(nc, "GET /%s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n", path, addr, key)
	br := bufio.NewReader(nc)
	res, err := http.ReadResponse(br, nil)
	if err != nil || res.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("handshake: %v %v", res, err)
	}
	c := &client{t: t, conn: wsproto.NewConn(nc, br, true, 0), replies: map[int64]chan map[string]any{},
		events: make(chan map[string]any, 1024)}
	go func() {
		defer close(c.events)
		for {
			op, data, err := c.conn.ReadMessage()
			if err != nil || op == wsproto.OpClose {
				return
			}
			var m map[string]any
			json.Unmarshal(data, &m)
			if id, ok := m["id"].(float64); ok {
				c.mu.Lock()
				ch := c.replies[int64(id)]
				c.mu.Unlock()
				ch <- m
				continue
			}
			c.events <- m
		}
	}()
	t.Cleanup(c.conn.Close)
	return c
}

// call sends a request and waits for its answer.
func (c *client) call(method string, params map[string]any) map[string]any {
	c.t.Helper()
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan map[string]any, 1)
	c.replies[id] = ch
	c.mu.Unlock()
	b, _ := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	if err := c.conn.WriteMessage(wsproto.OpText, b); err != nil {
		c.t.Fatal(err)
	}
	select {
	case m := <-ch:
		if e, ok := m["error"]; ok {
			c.t.Fatalf("%s: %v", method, e)
		}
		res, _ := m["result"].(map[string]any)
		return res
	case <-time.After(10 * time.Second):
		c.t.Fatalf("%s: no answer", method)
	}
	return nil
}

// await is the next event of a method, those before it passed over.
func (c *client) await(method string) map[string]any {
	c.t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case m, ok := <-c.events:
			if !ok {
				c.t.Fatalf("closed waiting for %s", method)
			}
			if m["method"] == method {
				p, _ := m["params"].(map[string]any)
				return p
			}
		case <-timeout:
			c.t.Fatalf("no %s", method)
		}
	}
}

func get(m map[string]any, path ...any) any {
	var v any = m
	for _, k := range path {
		switch k := k.(type) {
		case string:
			v = v.(map[string]any)[k]
		case int:
			v = v.([]any)[k]
		}
	}
	return v
}

// newTarget is a runtime made WithDebugger, with a console, attached to a
// server of its own.
func newTarget(t *testing.T) (*quickjs.Runtime, *Server, *Target) {
	t.Helper()
	rt := quickjs.New(quickjs.WithDebugger())
	t.Cleanup(func() { rt.Close() })
	if err := stdlib.Console(rt, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	srv, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	tg, err := srv.Attach(rt, Options{Title: "test", URL: "file:///test.js"})
	if err != nil {
		t.Fatal(err)
	}
	return rt, srv, tg
}

const program = `function add(a, b) {
  const sum = a + b;
  return sum;
}
console.log("start", 1);
let total = add(2, 3);
total * 10;
`

// TestInspectorSession is a debugging session as DevTools runs one: the
// target listed, a breakpoint set before the program runs, the pause with
// its frames and scopes, evaluation in a frame, a step, the console's
// output, and the program going on to its result.
func TestInspectorSession(t *testing.T) {
	rt, srv, tg := newTarget(t)

	res, err := http.Get("http://" + srv.Addr() + "/json/list")
	if err != nil {
		t.Fatal(err)
	}
	var list []map[string]string
	json.NewDecoder(res.Body).Decode(&list)
	res.Body.Close()
	if len(list) != 1 || list[0]["webSocketDebuggerUrl"] != tg.WebSocketURL() || list[0]["type"] != "node" {
		t.Fatalf("list: %v", list)
	}

	done := make(chan []string, 1)
	go func() {
		var got []string
		c := dial(t, tg.WebSocketURL())
		c.call("Runtime.enable", nil)
		ctx := c.await("Runtime.executionContextCreated")
		got = append(got, fmt.Sprint("context ", get(ctx, "context", "id")))
		c.call("Debugger.enable", nil)
		bp := c.call("Debugger.setBreakpointByUrl", map[string]any{"url": "calc.js", "lineNumber": 1})
		c.call("Runtime.runIfWaitingForDebugger", nil)

		parsed := c.await("Debugger.scriptParsed")
		got = append(got, fmt.Sprint("parsed ", parsed["url"], " lines ", parsed["startLine"], "-", parsed["endLine"]))
		resolved := c.await("Debugger.breakpointResolved")
		got = append(got, fmt.Sprint("resolved ", resolved["breakpointId"] == bp["breakpointId"], " line ", get(resolved, "location", "lineNumber")))

		logged := c.await("Runtime.consoleAPICalled")
		got = append(got, fmt.Sprint("console ", logged["type"], " ", get(logged, "args", 0, "value"), " ", get(logged, "args", 1, "value"),
			" at line ", get(logged, "stackTrace", "callFrames", 0, "lineNumber")))

		p := c.await("Debugger.paused")
		top := get(p, "callFrames", 0).(map[string]any)
		got = append(got, fmt.Sprint("paused ", top["functionName"], " line ", get(top, "location", "lineNumber"),
			" hit ", get(p, "hitBreakpoints", 0) == bp["breakpointId"]))

		r := c.call("Debugger.evaluateOnCallFrame", map[string]any{"callFrameId": top["callFrameId"], "expression": "a * 100 + b"})
		got = append(got, fmt.Sprint("eval ", get(r, "result", "value")))

		local := get(top, "scopeChain", 0, "object", "objectId")
		props := c.call("Runtime.getProperties", map[string]any{"objectId": local, "ownProperties": true})
		var names []string
		for _, e := range props["result"].([]any) {
			e := e.(map[string]any)
			val := any("<unavailable>")
			if v, ok := e["value"].(map[string]any); ok {
				val = v["value"]
			}
			names = append(names, fmt.Sprint(e["name"], "=", val))
		}
		got = append(got, "local "+strings.Join(names, " "))

		thrown := c.call("Debugger.evaluateOnCallFrame", map[string]any{"callFrameId": top["callFrameId"], "expression": "nope.x"})
		got = append(got, fmt.Sprint("thrown ", get(thrown, "exceptionDetails", "exception", "className")))

		c.call("Debugger.stepOver", nil)
		c.await("Debugger.resumed")
		p = c.await("Debugger.paused")
		got = append(got, fmt.Sprint("stepped to line ", get(p, "callFrames", 0, "location", "lineNumber")))
		c.call("Debugger.resume", nil)
		c.await("Debugger.resumed")
		done <- got
	}()

	if err := tg.WaitForDebugger(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	v, err := rt.EvalFile("calc.js", program)
	if err != nil {
		t.Fatal(err)
	}
	if v.String() != "50" {
		t.Errorf("result %s", v)
	}
	want := []string{
		"context 1",
		"parsed calc.js lines 0-7",
		"resolved true line 1",
		"console log start 1 at line 4",
		"paused add line 1 hit true",
		"eval 203",
		"local a=2 b=3 sum=<unavailable>",
		"thrown ReferenceError",
		"stepped to line 2",
	}
	select {
	case got := <-done:
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the client did not finish")
	}
}

// TestInspectorClientGone pins a client disconnecting while the runtime is
// paused for it: the pause goes on, and its breakpoints are gone.
func TestInspectorClientGone(t *testing.T) {
	rt, _, tg := newTarget(t)
	go func() {
		c := dial(t, tg.WebSocketURL())
		c.call("Debugger.enable", nil)
		c.call("Debugger.setBreakpointByUrl", map[string]any{"url": "g.js", "lineNumber": 2})
		c.call("Runtime.runIfWaitingForDebugger", nil)
		c.await("Debugger.paused")
		c.conn.Close()
	}()
	if err := tg.WaitForDebugger(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	v, err := rt.EvalFile("g.js", "let n = 0;\ndebugger;\nn = 1;\nn")
	if err != nil || v.String() != "1" {
		t.Fatalf("%v %v", v, err)
	}
	// The breakpoint on line 3 went with its client: a second run stops
	// nowhere.
	if v, err := rt.EvalFile("g.js", "var m = 1;\nm = 2;\nm = 3;\nm"); err != nil || v.String() != "3" {
		t.Fatalf("%v %v", v, err)
	}
}

// TestInspectorRuntimeClosed pins a runtime closed with a client attached:
// the target leaves the list, and the client is disconnected.
func TestInspectorRuntimeClosed(t *testing.T) {
	rt, srv, tg := newTarget(t)
	c := dial(t, tg.WebSocketURL())
	rt.Close()
	select {
	case _, ok := <-c.events:
		if ok {
			for range c.events {
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the client was not disconnected")
	}
	if l := srv.list(""); len(l) != 0 {
		t.Errorf("listed after Close: %v", l)
	}
}

// TestInspectorHost pins the Host a request must name: an address or
// localhost, not a name a web page could have pointed here.
func TestInspectorHost(t *testing.T) {
	_, srv, _ := newTarget(t)
	for host, want := range map[string]int{"localhost:9229": 200, "127.0.0.1": 200, "[::1]:1": 200, "evil.example": 403} {
		req, _ := http.NewRequest("GET", "http://"+srv.Addr()+"/json/list", nil)
		req.Host = host
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("Host %s: %d, want %d", host, res.StatusCode, want)
		}
	}
}

// TestInspectorServerClose pins the server closed while a client has the
// runtime paused: the pause goes on.
func TestInspectorServerClose(t *testing.T) {
	rt, srv, tg := newTarget(t)
	go func() {
		c := dial(t, tg.WebSocketURL())
		c.call("Debugger.enable", nil)
		c.call("Runtime.runIfWaitingForDebugger", nil)
		c.await("Debugger.paused")
		srv.Close()
	}()
	if err := tg.WaitForDebugger(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if v, err := rt.EvalFile("s.js", "debugger;\n'went on'"); err != nil || v.String() != "went on" {
		t.Fatalf("%v %v", v, err)
	}
}

// TestInspectorSourceURL pins what a client is told of a script's source
// map and of eval code that names itself with //# sourceURL=: the map's URL
// as written, and the name as the code's URL, by which a breakpoint set
// before the code is evaluated stops in it.
func TestInspectorSourceURL(t *testing.T) {
	rt, _, tg := newTarget(t)
	done := make(chan []string, 1)
	go func() {
		var got []string
		c := dial(t, tg.WebSocketURL())
		c.call("Debugger.enable", nil)
		c.call("Debugger.setBreakpointByUrl", map[string]any{"url": "dyn.js", "lineNumber": 1})
		c.call("Runtime.runIfWaitingForDebugger", nil)
		for range 2 {
			p := c.await("Debugger.scriptParsed")
			got = append(got, fmt.Sprint(p["url"], " map=", p["sourceMapURL"], " sourceURL=", p["hasSourceURL"]))
		}
		p := c.await("Debugger.paused")
		top := get(p, "callFrames", 0).(map[string]any)
		got = append(got, fmt.Sprint("paused ", top["url"], ":", get(top, "location", "lineNumber")))
		c.call("Debugger.resume", nil)
		done <- got
	}()
	if err := tg.WaitForDebugger(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	src := "eval('let q = 1;' + String.fromCharCode(10) + 'q + 1;' + String.fromCharCode(10) + '//# sourceURL=dyn.js');\n//# sourceMappingURL=app.js.map\n"
	if _, err := rt.EvalFile("app.js", src); err != nil {
		t.Fatal(err)
	}
	want := "app.js map=app.js.map sourceURL=false|dyn.js map= sourceURL=true|paused dyn.js:1"
	select {
	case got := <-done:
		if strings.Join(got, "|") != want {
			t.Errorf("got  %s\nwant %s", strings.Join(got, "|"), want)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the client did not finish")
	}
}

// TestInspectorScriptURLEndsTheScript checks that where the host's ScriptURL
// recovers a panic of a call it made into the runtime itself, the script the
// debugger asked it for runs no further: the panic goes on, and the runtime
// is closed.
func TestInspectorScriptURLEndsTheScript(t *testing.T) {
	t.Parallel()
	rt, _, tg := newTarget(t)
	armed, called, ranOn := false, false, false
	rt.Set("arm", func() { armed = true })
	rt.Set("on", func() { ranOn = true })
	rt.Set("boom", func() { panic("the host's own panic") })
	rt.SetModuleLoader(func(s, _ string) (string, string, error) { return "on()", s, nil })
	inner, err := rt.Eval("(function () { boom() })")
	if err != nil {
		t.Fatal(err)
	}
	tg.opts.ScriptURL = func(name string) string {
		if armed {
			called = true
			defer func() { recover() }()
			inner.Call()
		}
		return name
	}
	connected := make(chan struct{})
	go func() {
		defer close(connected)
		c := dial(t, tg.WebSocketURL())
		c.call("Debugger.enable", nil)
		c.call("Runtime.runIfWaitingForDebugger", nil)
	}()
	if err := tg.WaitForDebugger(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	<-connected
	_, err = rt.EvalFile("app.js", `arm(); import("m"); 1`)
	if !called {
		t.Fatalf("ScriptURL was not called: %v", err)
	}
	if !errors.Is(err, quickjs.ErrInternal) || !strings.Contains(err.Error(), "the host's own panic") {
		t.Errorf("the script returned %v; want ErrInternal naming the panic", err)
	}
	if _, err := rt.Eval("1"); err != quickjs.ErrClosed || ranOn {
		t.Errorf("the runtime after: %v, the script ran on: %v; want ErrClosed, false", err, ranOn)
	}
}

// TestInspectorNoProfiling pins profiling out of scope: a client may
// enable the Profiler domain, as DevTools does on connecting, but asking it
// to profile is refused, with the reason.
func TestInspectorNoProfiling(t *testing.T) {
	_, _, tg := newTarget(t)
	done := make(chan string, 1)
	go func() {
		c := dial(t, tg.WebSocketURL())
		c.call("Profiler.enable", nil)
		c.mu.Lock()
		c.nextID++
		id := c.nextID
		ch := make(chan map[string]any, 1)
		c.replies[id] = ch
		c.mu.Unlock()
		b, _ := json.Marshal(map[string]any{"id": id, "method": "Profiler.start"})
		c.conn.WriteMessage(wsproto.OpText, b)
		m := <-ch
		msg, _ := get(m, "error", "message").(string)
		c.call("Runtime.runIfWaitingForDebugger", nil)
		done <- msg
	}()
	if err := tg.WaitForDebugger(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if msg := <-done; !strings.Contains(msg, "pprof") {
		t.Errorf("Profiler.start: %q", msg)
	}
}

// TestInspectorValueWhileScriptRuns has an array written by value whose first
// element is the namespace of a deferred module: reading its keys evaluates
// the module, which empties the array and collects. What was read of the
// array is by then in a list of Go's, which no collection reads. There are
// many elements, since a word left on the goroutine's stack keeps one or two.
func TestInspectorValueWhileScriptRuns(t *testing.T) {
	t.Parallel()
	rt, _, tg := newTarget(t)
	rt.SetModuleLoader(func(s, _ string) (string, string, error) {
		return `
			made.length = 0;
			for (let i = 0; i < 3; i++) globalThis.pad = {i, s: "s" + i};
			export const ran = true;`, s, nil
	})
	if _, err := rt.Eval(`
		var made = [];
		import.defer("./late.js").then(ns => {
			made.push(ns);
			for (let i = 0; i < 30; i++) made.push({value: "value " + i});
		});`); err != nil {
		t.Fatal(err)
	}
	if err := rt.RunJobs(); err != nil {
		t.Fatal(err)
	}
	r := hostaccess.VM(rt)
	r.BeginUse() // or it may be collected meanwhile, as one that nobody has
	r.Heap().SetChecks(heap.Checks{Stress: heap.StressMajor, Every: 1, Poison: true})
	r.EndUse()
	serve(t, tg, func() {
		c := dial(t, tg.WebSocketURL())
		got := c.call("Runtime.evaluate", map[string]any{"expression": "made", "returnByValue": true})
		list, _ := get(got, "result", "value").([]any)
		if len(list) != 31 {
			t.Errorf("%d elements: %v", len(list), got)
			return
		}
		if ran := get(c.call("Runtime.evaluate", map[string]any{"expression": "made.length"}), "result", "value"); ran != 0.0 {
			t.Errorf("the module did not run: %v elements are left", ran)
		}
		for i, e := range list[1:] {
			if v := get(e.(map[string]any), "value"); v != fmt.Sprint("value ", i) {
				t.Errorf("element %d is %v", i+1, e)
			}
		}
	})
}

// What a client was given is kept, whichever collection came since, and one that
// it was given long ago is not given to a minor collection again.
func TestInspectorValuesOverCollections(t *testing.T) {
	t.Parallel()
	rt, _, tg := newTarget(t)
	r := hostaccess.VM(rt)
	h := r.Heap()
	r.BeginUse() // or it may be collected meanwhile, as one that nobody has
	h.SetChecks(heap.Checks{Stress: heap.StressMinor, Every: 50, Poison: true})
	h.CollectMinor()
	before := h.MinorVisits()
	r.EndUse()
	serve(t, tg, func() {
		c := dial(t, tg.WebSocketURL())
		ids := make([]any, 100)
		for i := range ids {
			got := c.call("Runtime.evaluate", map[string]any{"expression": fmt.Sprintf("({value: 'value ' + %d})", i)})
			ids[i] = get(got, "result", "objectId")
		}
		for i, id := range ids {
			l := c.call("Runtime.getProperties", map[string]any{"objectId": id, "ownProperties": true})
			if v := get(l, "result", 0, "value", "value"); v != fmt.Sprint("value ", i) {
				t.Errorf("object %d has %v", i, l)
			}
		}
	})
	r.BeginUse()
	defer r.EndUse()
	h.CollectMinor()
	if n := h.MinorVisits(); n >= before+50 {
		t.Errorf("a minor collection is given %d references with 100 objects given to a client, and %d before", n, before)
	}
}
