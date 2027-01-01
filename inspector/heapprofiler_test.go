package inspector

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/wsproto"
)

// ask is call for a request that may be refused: its answer, or the error's text.
func (c *client) ask(method string, params map[string]any) (map[string]any, string) {
	c.t.Helper()
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan map[string]any, 1)
	c.replies[id] = ch
	c.mu.Unlock()
	b, _ := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	if err := c.conn.WriteMessage(wsproto.OpText, b); err != nil {
		c.t.Error(err)
		return nil, ""
	}
	select {
	case m := <-ch:
		if e, ok := m["error"].(map[string]any); ok {
			return nil, fmt.Sprint(e["message"])
		}
		res, _ := m["result"].(map[string]any)
		return res, ""
	case <-time.After(10 * time.Second):
		c.t.Errorf("%s: no answer", method)
		return nil, ""
	}
}

// serve runs the client's side on a goroutine of its own, and the target's here
// until the client is done.
func serve(t *testing.T, tg *Target, client func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	go func() {
		defer cancel()
		client()
	}()
	if err := tg.WaitForDebugger(ctx, false); err != context.Canceled && err != nil {
		t.Fatal(err)
	}
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatal("the client did not finish")
	}
}

func (c *client) eval(src string) {
	c.t.Helper()
	if r := c.call("Runtime.evaluate", map[string]any{"expression": src}); r["exceptionDetails"] != nil {
		c.t.Errorf("%s: %v", src, r["exceptionDetails"])
	}
}

// samplingNodes is a sampling profile's nodes with bytes in use, each under its
// path of functions: "name url:line:column".
func samplingNodes(profile map[string]any) (sizes map[string]float64, byID map[float64]string) {
	sizes, byID = map[string]float64{}, map[float64]string{}
	var walk func(n map[string]any, path string)
	walk = func(n map[string]any, path string) {
		f := n["callFrame"].(map[string]any)
		path += fmt.Sprintf("/%v %v:%v:%v", f["functionName"], f["url"], f["lineNumber"], f["columnNumber"])
		byID[n["id"].(float64)] = path
		if s := n["selfSize"].(float64); s != 0 {
			sizes[path] += s // another script's function may have the path too
		}
		for _, k := range n["children"].([]any) {
			walk(k.(map[string]any), path)
		}
	}
	walk(profile["head"].(map[string]any), "")
	return sizes, byID
}

const heapProgram = `var kept = [];
  function make(i) {
    return { i, j: i };
}
function run(n, keep) {
  for (let i = 0; i < n; i++) {
    const o = make(i);
    if (keep) kept.push(o);
  }
}
//# sourceURL=heap.js`

// The path of make in what run, called by evaluated code, samples.
const makePath = "/(root) :-1:-1/ run.js:0:0/run heap.js:4:0/make heap.js:1:2"

func evalRun(c *client, call string) { c.eval(call + "\n//# sourceURL=run.js") }

func TestHeapProfilerSampling(t *testing.T) {
	t.Parallel()
	_, _, tg := newTarget(t)
	serve(t, tg, func() {
		c := dial(t, tg.WebSocketURL())
		c.call("HeapProfiler.enable", nil)
		refused := func(method string, params map[string]any, want string) {
			t.Helper()
			if _, got := c.ask(method, params); got != want {
				t.Errorf("%s %v: %q, want %q", method, params, got, want)
			}
		}
		refused("HeapProfiler.startSampling", map[string]any{"samplingInterval": 0}, "Invalid sampling interval")
		refused("HeapProfiler.startSampling", map[string]any{"samplingInterval": -5}, "Invalid sampling interval")
		refused("HeapProfiler.startSampling", map[string]any{"stackDepth": 0}, "Invalid stack depth")
		refused("HeapProfiler.getSamplingProfile", nil, "V8 sampling heap profiler was not started.")
		refused("HeapProfiler.stopSampling", nil, "V8 sampling heap profiler was not started.")

		c.eval(heapProgram)
		c.call("HeapProfiler.startSampling", map[string]any{"samplingInterval": 1})
		evalRun(c, "run(100, true); run(5000, false)")
		// Started already: it goes on as it is.
		c.call("HeapProfiler.startSampling", map[string]any{"samplingInterval": 1 << 30})
		p := c.call("HeapProfiler.getSamplingProfile", nil)["profile"].(map[string]any)
		sizes, byID := samplingNodes(p)
		one := sizes[makePath] / 100
		if one < 16 || one > 64 || one != float64(int(one)) {
			t.Errorf("make has %v bytes in use of its 100 objects: %v", sizes[makePath], sizes)
		}
		listed, last := 0.0, 0.0
		for _, s := range p["samples"].([]any) {
			s := s.(map[string]any)
			if byID[s["nodeId"].(float64)] == makePath {
				listed += s["size"].(float64)
			}
			if o := s["ordinal"].(float64); o <= last {
				t.Errorf("sample %v comes after %v", o, last)
			} else {
				last = o
			}
		}
		if listed != sizes[makePath] {
			t.Errorf("the samples of make have %v bytes, its node %v", listed, sizes[makePath])
		}
		if p := c.call("HeapProfiler.stopSampling", nil)["profile"].(map[string]any); p["head"] == nil {
			t.Error("stopSampling gives no profile")
		}
		refused("HeapProfiler.stopSampling", nil, "V8 sampling heap profiler was not started.")

		// What collections free is in it for one who asks, and a stack is as
		// deep as asked for.
		c.call("HeapProfiler.startSampling", map[string]any{"samplingInterval": 1, "stackDepth": 1,
			"includeObjectsCollectedByMajorGC": true, "includeObjectsCollectedByMinorGC": true})
		evalRun(c, "run(1000, false)")
		c.call("HeapProfiler.collectGarbage", nil)
		sizes, _ = samplingNodes(c.call("HeapProfiler.stopSampling", nil)["profile"].(map[string]any))
		if got := sizes["/(root) :-1:-1/make heap.js:1:2"]; got != 1000*one {
			t.Errorf("make has %v bytes of objects collected, want %v", got, 1000*one)
		}
	})
}

// Each client has its own samples and its own recording, and so has the host:
// what one begins, ends or leaves behind is none of the others'.
func TestHeapProfilerClientsApart(t *testing.T) {
	t.Parallel()
	rt, _, tg := newTarget(t)
	var first, second *session
	serve(t, tg, func() {
		a := dial(t, tg.WebSocketURL())
		a.eval(heapProgram)
		first = tg.clients()[0]
		a.call("HeapProfiler.startSampling", map[string]any{"samplingInterval": 1})
		a.call("HeapProfiler.startTrackingHeapObjects", map[string]any{"trackAllocations": true})
		b := dial(t, tg.WebSocketURL())
		b.call("Runtime.enable", nil)
		second = tg.clients()[1]
		evalRun(a, "run(100, true)")
		b.call("HeapProfiler.startSampling", map[string]any{"samplingInterval": 1})
		b.call("HeapProfiler.startTrackingHeapObjects", nil)
		evalRun(a, "run(100, true)")
		of := func(p map[string]any) float64 {
			sizes, _ := samplingNodes(p["profile"].(map[string]any))
			return sizes[makePath]
		}
		all, half := of(a.call("HeapProfiler.getSamplingProfile", nil)), of(b.call("HeapProfiler.stopSampling", nil))
		if all == 0 || all != 2*half {
			t.Errorf("one client has %v bytes, and one that came halfway %v", all, half)
		}
		b.call("HeapProfiler.startSampling", nil)
		b.call("HeapProfiler.disable", nil)
		if _, got := b.ask("HeapProfiler.getSamplingProfile", nil); got == "" {
			t.Error("a domain disabled samples on")
		}
		b.call("HeapProfiler.startSampling", nil)
		b.call("HeapProfiler.startTrackingHeapObjects", map[string]any{"trackAllocations": true})
		b.conn.Close()
		for range 1000 {
			if len(tg.clients()) == 1 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		a.call("Runtime.enable", nil) // after what the target did as b went
		evalRun(a, "run(100, true)")
		if got := of(a.call("HeapProfiler.getSamplingProfile", nil)); got != 3*half {
			t.Errorf("%v bytes once the other client is gone, want %v", got, 3*half)
		}
		a.call("HeapProfiler.stopTrackingHeapObjects", nil)
		a.await("HeapProfiler.addHeapSnapshotChunk")
	})
	// Here, on the runtime's goroutine.
	if h := &second.heap; h.sampler != nil || h.timeline != nil || h.stacks != nil || h.timer != nil || h.releaseIDs != nil {
		t.Errorf("a client that is gone has left %+v", h)
	}
	if h := &first.heap; h.sampler == nil || h.timeline != nil || h.stacks != nil {
		t.Errorf("the other has %+v", h)
	}
	const none = "quickjs: the runtime has no heap profile: make it with WithHeapProfileRate"
	if err := rt.WriteHeapProfile(io.Discard); err == nil || err.Error() != none {
		t.Errorf("the host's profile, that it did not ask for: %v", err)
	}
}

// snapshotText is the snapshot in the chunks sent before the answer to method.
func (c *client) snapshotText(method string, params map[string]any) (text string, finished bool) {
	c.t.Helper()
	for len(c.events) != 0 {
		<-c.events
	}
	c.call(method, params)
	var b strings.Builder
	for len(c.events) != 0 {
		m := <-c.events
		p, _ := m["params"].(map[string]any)
		switch m["method"] {
		case "HeapProfiler.addHeapSnapshotChunk":
			b.WriteString(p["chunk"].(string))
		case "HeapProfiler.reportHeapSnapshotProgress":
			if finished {
				c.t.Error("there is progress past the end")
			}
			finished = p["finished"] == true && p["done"] == p["total"]
		}
	}
	return b.String(), finished
}

type snapshotJSON struct {
	Snapshot struct {
		Meta struct {
			NodeFields []string `json:"node_fields"`
		} `json:"meta"`
		NodeCount int `json:"node_count"`
	} `json:"snapshot"`
	Nodes      []float64 `json:"nodes"`
	Samples    []float64 `json:"samples"`
	TraceTree  []any     `json:"trace_tree"`
	TraceInfos []float64 `json:"trace_function_infos"`
	Strings    []string  `json:"strings"`
}

func TestHeapProfilerSnapshot(t *testing.T) {
	t.Parallel()
	_, _, tg := newTarget(t)
	serve(t, tg, func() {
		c := dial(t, tg.WebSocketURL())
		c.eval("class Found { constructor(){ this.name = 'here'; } } var found = new Found, un = undefined")
		held := func(expr string) string {
			id, _ := get(c.call("Runtime.evaluate", map[string]any{"expression": expr}), "result", "objectId").(string)
			return id
		}
		found := held("found")
		if id := c.call("HeapProfiler.getHeapObjectId", map[string]any{"objectId": found})["heapSnapshotObjectId"]; id != "0" {
			t.Errorf("before any snapshot the object has the id %v", id)
		}
		text, finished := c.snapshotText("HeapProfiler.takeHeapSnapshot", map[string]any{"reportProgress": true})
		var s snapshotJSON
		if err := json.Unmarshal([]byte(text), &s); err != nil || !finished {
			t.Errorf("the snapshot: %v, finished: %v", err, finished)
			return
		}
		if len(s.Samples) != 0 || len(s.TraceInfos) != 0 || len(s.Snapshot.Meta.NodeFields) != 6 {
			t.Errorf("a snapshot of no recording has %d samples, %d functions, fields %q", len(s.Samples), len(s.TraceInfos), s.Snapshot.Meta.NodeFields)
		}
		if _, finished := c.snapshotText("HeapProfiler.takeHeapSnapshot", nil); finished {
			t.Error("progress is told unasked")
		}

		id, _ := c.call("HeapProfiler.getHeapObjectId", map[string]any{"objectId": found})["heapSnapshotObjectId"].(string)
		n, _ := strconv.ParseFloat(id, 64)
		at := -1
		for i := 0; i < len(s.Nodes); i += 6 {
			if s.Nodes[i+2] == n {
				at = i
			}
		}
		if at < 0 || s.Strings[int(s.Nodes[at+1])] != "Found" {
			t.Errorf("the object's id is %q, node %d", id, at)
		}
		back := c.call("HeapProfiler.getObjectByHeapObjectId", map[string]any{"objectId": id})
		if get(back, "result", "className") != "Found" {
			t.Errorf("object %s is %v", id, back)
		}
		c.call("HeapProfiler.addInspectedHeapObject", map[string]any{"heapObjectId": id})
		for _, x := range [][3]string{
			{"HeapProfiler.getObjectByHeapObjectId", "objectId", "Invalid heap snapshot object id"},
			{"HeapProfiler.addInspectedHeapObject", "heapObjectId", "Invalid heap snapshot object id"},
			{"HeapProfiler.getHeapObjectId", "objectId", "Could not find object with given id"},
		} {
			if _, got := c.ask(x[0], map[string]any{x[1]: "none"}); got != x[2] {
				t.Errorf("%s: %q, want %q", x[0], got, x[2])
			}
		}
		const gone = "Object is not available"
		if _, got := c.ask("HeapProfiler.getObjectByHeapObjectId", map[string]any{"objectId": "1"}); got != gone {
			t.Errorf("the root's id: %q", got)
		}
		c.call("HeapProfiler.disable", nil)
		if _, got := c.ask("HeapProfiler.getObjectByHeapObjectId", map[string]any{"objectId": id}); got != gone {
			t.Errorf("an id once the domain is disabled: %q", got)
		}
	})
}

// A recording tells what lives, again and again, also while a script runs, and
// ends with a snapshot that says when its objects were made and by which stacks.
func TestHeapProfilerTimeline(t *testing.T) {
	t.Parallel()
	_, _, tg := newTarget(t)
	serve(t, tg, func() {
		c := dial(t, tg.WebSocketURL())
		c.eval(heapProgram)
		c.eval("var more = true; function busy(){ run(300, true); const end = Date.now() + 400; let n = 0; while (Date.now() < end) n++; return n; }")
		c.call("HeapProfiler.startTrackingHeapObjects", map[string]any{"trackAllocations": true})
		evalRun(c, "run(1, false); busy()")
		// Both came while it ran.
		update := c.await("HeapProfiler.heapStatsUpdate")["statsUpdate"].([]any)
		seen := c.await("HeapProfiler.lastSeenObjectId")
		if len(update)%3 != 0 || len(update) == 0 {
			t.Errorf("the update is %v", update)
		}
		if at := seen["timestamp"].(float64); at < float64(time.Now().Add(-time.Minute).UnixMilli()) || at > float64(time.Now().Add(time.Minute).UnixMilli()) {
			t.Errorf("the time is %v, not in milliseconds", at)
		}
		again := c.await("HeapProfiler.lastSeenObjectId")
		if again["lastSeenObjectId"].(float64) < seen["lastSeenObjectId"].(float64) || again["timestamp"].(float64) <= seen["timestamp"].(float64) {
			t.Errorf("after %v comes %v", seen, again)
		}
		text, _ := c.snapshotText("HeapProfiler.stopTrackingHeapObjects", nil)
		var s snapshotJSON
		if err := json.Unmarshal([]byte(text), &s); err != nil {
			t.Error(err)
			return
		}
		if len(s.Samples) < 4 || len(s.Snapshot.Meta.NodeFields) != 7 {
			t.Errorf("the snapshot has %d samples, the fields %q", len(s.Samples), s.Snapshot.Meta.NodeFields)
		}
		// A function is listed once, wherever it was called from.
		infos := map[string]int{}
		for i := 0; i < len(s.TraceInfos); i += 6 {
			infos[fmt.Sprint(s.Strings[int(s.TraceInfos[i+1])], s.TraceInfos[i+3:i+6])]++
		}
		for name, n := range infos {
			if n != 1 {
				t.Errorf("function %s is listed %d times", name, n)
			}
		}
		// The 300 objects are of make's nodes, one for each script that called run.
		traced := map[float64]int{}
		for i := 0; i < len(s.Nodes); i += 7 {
			traced[s.Nodes[i+5]]++
		}
		var makes []float64
		var walk func(tree []any)
		walk = func(tree []any) {
			for i := 0; i+4 < len(tree); i += 5 {
				info := int(tree[i+1].(float64)) * 6
				if s.Strings[int(s.TraceInfos[info+1])] == "make" {
					makes = append(makes, tree[i].(float64))
				}
				walk(tree[i+4].([]any))
			}
		}
		walk(s.TraceTree)
		objects := 0
		for _, n := range makes {
			objects += traced[n]
		}
		if len(makes) != 2 || objects != 300 {
			t.Errorf("the nodes of make are %v, with %d objects", makes, objects)
		}
		if text, _ := c.snapshotText("Runtime.getHeapUsage", nil); text != "" {
			t.Error("a snapshot comes unasked")
		}
		time.Sleep(3 * timelineTick)
		if len(c.events) != 0 {
			t.Errorf("a recording that has ended tells %v", <-c.events)
		}
	})
}

func TestInspectorHeapUsage(t *testing.T) {
	t.Parallel()
	_, _, tg := newTarget(t)
	serve(t, tg, func() {
		c := dial(t, tg.WebSocketURL())
		before := c.call("Runtime.getHeapUsage", nil)
		c.eval("var buffer = new ArrayBuffer(5 << 20)")
		after := c.call("Runtime.getHeapUsage", nil)
		num := func(m map[string]any, k string) float64 { n, _ := m[k].(float64); return n }
		if used := num(before, "usedSize"); used < 10000 || used > num(before, "totalSize") || num(before, "embedderHeapUsedSize") == 0 {
			t.Errorf("the usage is %v", before)
		}
		if grown := num(after, "backingStorageSize") - num(before, "backingStorageSize"); grown < 5<<20-4096 || grown > 6<<20 {
			t.Errorf("a buffer of 5 MB takes %v bytes", grown)
		}
	})
}

// A collection that panics while the runtime is left alone, with a client that samples
// and records, is told to the host's next call: here the one that serves what the
// client has asked meanwhile, on the host's goroutine and not on one of the
// inspector's. What the client asks after is answered, it may go, and the host closes
// the runtime as ever.
func TestHeapProfilerAfterBrokenCollection(t *testing.T) {
	t.Parallel()
	const fault = "a fault of the collector's"
	rt, _, tg := newTarget(t)
	var c *client
	serve(t, tg, func() {
		c = dial(t, tg.WebSocketURL())
		c.call("HeapProfiler.startSampling", map[string]any{"samplingInterval": 1})
		c.call("HeapProfiler.startTrackingHeapObjects", map[string]any{"trackAllocations": true})
		c.eval("var kept = []; for (let i = 0; i < 1000; i++) kept.push({i})")
	})
	next := make(chan func(), 8)
	tg.vm.IdleClock(func(_ time.Duration, f func()) { next <- f }, true)
	tg.vm.BeginUse()
	tg.vm.Heap().RegisterWeakSweeper(func(bool, func(heap.Ref) bool) { panic(fault) })
	tg.vm.EndUse()
	looked := make(chan bool)
	go func() { defer close(looked); (<-next)() }() // a timer's goroutine
	<-looked

	// ran serves until the client is done, and returns what that panicked with.
	ran := func(client func()) (p any) {
		defer func() { p = recover() }()
		serve(t, tg, client)
		return nil
	}
	posted := make(chan bool)
	if p := ran(func() {
		<-posted // a recording's look, or this, whichever is posted first
	}); p != any(fault) {
		t.Errorf("the host's call that serves the client panics with %v, want %q", p, fault)
	}
	close(posted)
	if p := ran(func() {
		if c.call("HeapProfiler.getSamplingProfile", nil)["profile"] == nil {
			t.Error("no profile of what was sampled before")
		}
		if text, _ := c.snapshotText("HeapProfiler.stopTrackingHeapObjects", nil); !json.Valid([]byte(text)) {
			t.Error("the recording's snapshot is no JSON")
		}
		c.call("HeapProfiler.collectGarbage", nil)
		c.call("Runtime.getHeapUsage", nil)
		c.call("Debugger.enable", nil)
		c.conn.Close()
		for len(tg.clients()) != 0 {
			time.Sleep(time.Millisecond)
		}
	}); p != nil {
		t.Errorf("a call after it panics with %v", p)
	}
	if err := rt.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

// A host's profile is its own beside a client's.
func TestHeapProfilerBesideHost(t *testing.T) {
	t.Parallel()
	rt := quickjs.New(quickjs.WithDebugger(), quickjs.WithHeapProfileRate(1))
	defer rt.Close()
	srv, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	tg, err := srv.Attach(rt, Options{Title: "test"})
	if err != nil {
		t.Fatal(err)
	}
	size := func() int {
		var n countWriter
		if err := rt.WriteHeapProfile(&n); err != nil {
			t.Fatal(err)
		}
		return int(n)
	}
	if _, err := rt.Eval(heapProgram + "\nrun(100, true)"); err != nil {
		t.Fatal(err)
	}
	before := size()
	serve(t, tg, func() {
		c := dial(t, tg.WebSocketURL())
		c.call("HeapProfiler.startSampling", nil)
		c.call("HeapProfiler.stopSampling", nil)
		c.call("HeapProfiler.startTrackingHeapObjects", nil)
		c.call("HeapProfiler.stopTrackingHeapObjects", nil)
	})
	// A profile begun anew has none of the stacks.
	if after := size(); after < before*3/4 {
		t.Errorf("the host's profile is %d bytes after a client's, %d before", after, before)
	}
}

type countWriter int

func (n *countWriter) Write(b []byte) (int, error) { *n += countWriter(len(b)); return len(b), nil }
