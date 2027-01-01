package vm

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// snapView is a snapshot read back, as a client reads it.
type snapView struct {
	nodes   []snapNode
	byName  map[string][]int
	samples []uint64
	fields  int
}

type snapNode struct {
	typ, name string
	id, self  uint64
	trace     uint64
	edges     []snapEdge
}

type snapEdge struct {
	typ, name string
	to        int
}

func (n *snapNode) edge(typ, name string) int {
	for _, e := range n.edges {
		if e.typ == typ && e.name == name {
			return e.to
		}
	}
	return -1
}

func snapshotOf(t testing.TB, r *Runtime, cfg HeapSnapshotConfig) *snapView {
	t.Helper()
	var text strings.Builder
	cfg.Chunk = func(s string) {
		if len(s) == 0 || len(s) > hsChunk {
			t.Errorf("a chunk of %d bytes", len(s))
		}
		text.WriteString(s)
	}
	r.TakeHeapSnapshot(cfg)
	return readSnapshot(t, text.String())
}

// readSnapshot reads a snapshot and checks what every one must hold: that its
// counts are right, its edges reach nodes, its ids are apart, and that all is
// reached from node 0, by which a client counts distances and retained sizes.
func readSnapshot(t testing.TB, text string) *snapView {
	t.Helper()
	var s struct {
		Snapshot struct {
			Meta struct {
				NodeFields []string `json:"node_fields"`
				NodeTypes  []any    `json:"node_types"`
				EdgeFields []string `json:"edge_fields"`
				EdgeTypes  []any    `json:"edge_types"`
			} `json:"meta"`
			NodeCount  int `json:"node_count"`
			EdgeCount  int `json:"edge_count"`
			TraceCount int `json:"trace_function_count"`
		} `json:"snapshot"`
		Nodes      []uint64 `json:"nodes"`
		Edges      []uint64 `json:"edges"`
		TraceInfos []uint64 `json:"trace_function_infos"`
		TraceTree  []any    `json:"trace_tree"`
		Samples    []uint64 `json:"samples"`
		Locations  []uint64 `json:"locations"`
		Strings    []string `json:"strings"`
	}
	if err := json.Unmarshal([]byte(text), &s); err != nil {
		t.Fatal(err)
	}
	m := &s.Snapshot.Meta
	nf := len(m.NodeFields)
	if len(m.NodeTypes) != nf || len(s.Nodes) != nf*s.Snapshot.NodeCount || len(s.Edges) != 3*s.Snapshot.EdgeCount ||
		len(s.TraceInfos) != 6*s.Snapshot.TraceCount || !slices.Equal(m.EdgeFields, []string{"type", "name_or_index", "to_node"}) {
		t.Fatalf("%d numbers of %d nodes, %d of %d edges, %d of %d functions, fields %q %q", len(s.Nodes), s.Snapshot.NodeCount,
			len(s.Edges), s.Snapshot.EdgeCount, len(s.TraceInfos), s.Snapshot.TraceCount, m.NodeFields, m.EdgeFields)
	}
	at := func(name string) int { return slices.Index(m.NodeFields, name) }
	typ, name, id, self, count, trace := at("type"), at("name"), at("id"), at("self_size"), at("edge_count"), at("trace_node_id")
	nodeTypes, edgeTypes := m.NodeTypes[typ].([]any), m.EdgeTypes[0].([]any)
	v := &snapView{byName: map[string][]int{}, samples: s.Samples, fields: nf}
	ids := map[uint64]bool{}
	edges := s.Edges
	for i := range s.Snapshot.NodeCount {
		row := s.Nodes[i*nf : (i+1)*nf]
		n := snapNode{typ: nodeTypes[row[typ]].(string), name: s.Strings[row[name]], id: row[id], self: row[self]}
		if trace >= 0 {
			n.trace = row[trace]
		}
		if ids[n.id] || n.id >= 1<<32 || n.id == 0 {
			t.Fatalf("node %d, %s: id %d is another's, or none", i, n.name, n.id)
		}
		ids[n.id] = true
		for range row[count] {
			e := snapEdge{typ: edgeTypes[edges[0]].(string), to: int(edges[2]) / nf}
			if edges[2]%uint64(nf) != 0 || e.to >= s.Snapshot.NodeCount {
				t.Fatalf("node %d, %s, has an edge to %d", i, n.name, edges[2])
			}
			if e.typ == "element" || e.typ == "hidden" {
				e.name = strconv.FormatUint(edges[1], 10)
			} else {
				e.name = s.Strings[edges[1]]
			}
			n.edges = append(n.edges, e)
			edges = edges[3:]
		}
		v.byName[n.name] = append(v.byName[n.name], i)
		v.nodes = append(v.nodes, n)
	}
	if len(edges) != 0 {
		t.Fatalf("%d edges are of no node", len(edges)/3)
	}
	seen := make([]bool, len(v.nodes))
	queue := []int{0}
	seen[0] = true
	for len(queue) != 0 {
		n := &v.nodes[queue[0]]
		queue = queue[1:]
		for _, e := range n.edges {
			if e.typ != "weak" && !seen[e.to] {
				seen[e.to] = true
				queue = append(queue, e.to)
			}
		}
	}
	if i := slices.Index(seen, false); i >= 0 {
		t.Errorf("node %d, %s %q, is reached by nothing", i, v.nodes[i].typ, v.nodes[i].name)
	}
	return v
}

// one is the one node of that name.
func (v *snapView) one(t testing.TB, name string) *snapNode {
	t.Helper()
	l := v.byName[name]
	if len(l) != 1 {
		t.Fatalf("%d nodes are named %q", len(l), name)
	}
	return &v.nodes[l[0]]
}

// A snapshot has every object that is alive, whatever holds it, and all their
// bytes. A walk of its own over what it knew of had left out what only a
// generator, an async function, a promise's reaction, a bound function, a Map or
// an iterator held, a fifth of the bytes.
func TestHeapSnapshotHasAll(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	runForTest(t, r, `
class InGenerator {} class InAsync {} class InReaction {} class Bound {} class BoundThis {}
class MapKey {} class MapValue {} class InSet {} class InIterator {} class InHelper {}
class Captured {} class InArray {} class InObject {} class Held {} class InProxy {} class Accessed {}
class InSymbol {} class Private { #p = new InPrivate; } class InPrivate {} class Awaited {}
function* gen(x){ yield 1; yield x; }
var g = gen(new InGenerator); g.next();
var never = new Promise(() => {});
async function wait(x){ await never; return x; }
var p = wait(new InAsync);
var q = new Promise(() => {}); q.then((x => () => x)(new InReaction));
var b = function(){}.bind(new BoundThis, new Bound);
var m = new Map([[new MapKey, new MapValue]]), s = new Set([new InSet]);
var it = [new InIterator][Symbol.iterator]();
var h = [new InHelper].values().map(x => x);
var c = (x => () => x)(new Captured);
var a = [1, , new InArray], o = {x: new InObject, get y(){ return Accessed; }, [Symbol("sym")]: new InSymbol};
var fr = new FinalizationRegistry(() => {}); fr.register(o, new Held);
var px = new Proxy(new InProxy, {});
var pr = new Private;
var buffer = new ArrayBuffer(5000);
var big = 12345678901234567890n, rope = "a long enough string " + a.length, text = "x".repeat(3000);
`)
	defer r.HoldHeapIDs()()
	collectAsHost(r)
	v := snapshotOf(t, r, HeapSnapshotConfig{})
	for _, name := range []string{"InGenerator", "InAsync", "InReaction", "Bound", "BoundThis", "MapKey", "MapValue", "InSet", "InIterator",
		"InHelper", "Captured", "InArray", "InObject", "Held", "InProxy", "InSymbol", "InPrivate"} {
		n := 0
		for _, i := range v.byName[name] {
			if v.nodes[i].typ == "object" && v.nodes[i].edge("property", "constructor") < 0 {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%d instances of %s", n, name)
		}
	}
	// Each object of the heap is a node, and its bytes and its payload's are
	// that node's, or its buffer's. The collector does not count those that never
	// die, short strings and the like.
	st := r.heap.MemoryStats()
	objects, bytes := uint64(0), uint64(0)
	for i := range v.nodes {
		n := &v.nodes[i]
		if n.id >= firstHeapID && n.id%2 == 1 {
			if r.heap.Header(r.heapProf.ids.find(n.id)).Color() == heap.ColorImmortal {
				continue
			}
			objects++
		}
		bytes += n.self
	}
	payloads := uint64(0)
	r.heap.EachExtern(func(owner heap.Ref, _ any, n uint64) {
		if owner != heap.RefNull { // or it is what the closures of one function share
			payloads += n
		}
	})
	if objects != st.LastMajorLiveCount || bytes != st.LastMajorLiveBytes+payloads {
		t.Errorf("%d nodes of %d bytes, and %d objects live of %d and %d bytes", objects, bytes, st.LastMajorLiveCount, st.LastMajorLiveBytes, payloads)
	}
}

// What DevTools goes by: node 0 and its shortcuts, an array's type and name, its
// elements, a buffer's bytes, the parts of a rope, the pair of a WeakMap.
func TestHeapSnapshotForm(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	runForTest(t, r, `
class Key {} class Val {} class Node { constructor(){ this.list = [1, {in: "it"}]; } }
var k = new Key, wm = new WeakMap([[k, new Val]]), dead = new WeakMap; { dead.set({}, new Val); }
var n = new Node, f = function named(){ return n; }, buffer = new ArrayBuffer(5000);
var rope = "0123456789".repeat(3); rope = rope + ("abcdefghij" + rope);
var lone = "\ud800 and \u2028";
var sym = Symbol("s"), wr = new WeakRef(n);
`)
	v := snapshotOf(t, r, HeapSnapshotConfig{})
	root := &v.nodes[0]
	if root.typ != "synthetic" || root.name != "" || root.edge("element", "1") != 1 || v.nodes[1].name != "(GC roots)" {
		t.Errorf("node 0 is %+v", root)
	}
	g := root.edge("shortcut", "2")
	if g < 0 || v.nodes[g].name != "global" || v.nodes[g].typ != "object" {
		t.Fatalf("the global object is node %d", g)
	}
	of := func(from *snapNode, typ, name string) *snapNode {
		t.Helper()
		to := from.edge(typ, name)
		if to < 0 {
			t.Fatalf("%s has no %s %s", from.name, typ, name)
		}
		return &v.nodes[to]
	}
	global := &v.nodes[g]
	node := of(global, "property", "n")
	list := of(node, "property", "list")
	if node.name != "Node" || list.typ != "object" || list.name != "Array" || of(list, "element", "1").name != "Object" || of(list, "internal", "elements").typ != "array" {
		t.Errorf("n is %+v, its list %+v", node, list)
	}
	if f := of(global, "property", "f"); f.typ != "closure" || f.name != "named" {
		t.Errorf("f is %+v", f)
	}
	b := of(global, "property", "buffer")
	if d := of(b, "internal", "backing_store"); b.name != "ArrayBuffer" || d.typ != "native" || d.name != "system / JSArrayBufferData" || d.self < 5000 || d.self > 5100 || d.id != b.id+1 {
		t.Errorf("the buffer is %+v, its bytes %+v", b, d)
	}
	if s := of(global, "property", "rope"); s.typ != "concatenated string" || of(s, "internal", "first").name != strings.Repeat("0123456789", 3) || of(s, "internal", "second").typ == "" {
		t.Errorf("the rope is %+v", s)
	}
	if s := of(global, "property", "lone"); s.typ != "string" || s.name != "\ufffd and \u2028" {
		t.Errorf("the string with half a pair is %+v", s)
	}
	if s := of(global, "property", "sym"); s.typ != "symbol" || s.name != "Symbol(s)" {
		t.Errorf("the symbol is %+v", s)
	}
	if e := of(of(global, "property", "wr"), "weak", "target"); e != node {
		t.Errorf("the weak reference is to %+v", e)
	}

	// The value is held by the table and the key together: an edge of each,
	// of the one name by which DevTools knows them (its ephemerons).
	key, table := of(global, "property", "k"), of(of(global, "property", "wm"), "internal", "table")
	pair := regexp.MustCompile(`^\d+(?P<duplicatedPart> / part of key \(.*? @\d+\) -> value \(.*? @\d+\) pair in WeakMap \(table @(?P<tableId>\d+)\))$`)
	names := map[string]int{}
	for _, n := range []*snapNode{key, table} {
		for _, e := range n.edges {
			if m := pair.FindStringSubmatch(e.name); m != nil && e.typ == "internal" && v.nodes[e.to].name == "Val" && m[2] == fmt.Sprint(table.id) {
				names[m[1]]++
			}
		}
	}
	if len(names) != 1 || slices.Collect(maps.Values(names))[0] != 2 {
		t.Errorf("the pair of the WeakMap is %v", names)
	}
	instances := 0
	for _, i := range v.byName["Val"] {
		if v.nodes[i].typ == "object" && v.nodes[i].edge("property", "constructor") < 0 {
			instances++
		}
	}
	if instances != 1 {
		t.Errorf("%d Vals: the one of a dead key is in", instances)
	}
}

// An object has one id for its life, and no other is given it.
func TestHeapIDs(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.HoldHeapIDs()()
	runForTest(t, r, "class A {} class B {} var old = [], fresh; for (let i = 0; i < 2000; i++) old.push(new A);")
	ids := func(v *snapView, name string) map[uint64]bool {
		m := map[uint64]bool{}
		for _, i := range v.byName[name] {
			if v.nodes[i].typ == "object" && v.nodes[i].edge("property", "constructor") < 0 {
				m[v.nodes[i].id] = true
			}
		}
		return m
	}
	before := snapshotOf(t, r, HeapSnapshotConfig{})
	kept := ids(before, "A")
	if len(kept) != 2000 {
		t.Fatalf("%d objects", len(kept))
	}
	last := uint64(0)
	for i := range before.nodes {
		if n := &before.nodes[i]; n.id%2 == 1 {
			last = max(last, n.id)
		}
	}
	// Half die, and others come to where they lay.
	runForTest(t, r, "old = old.filter((x, i) => i % 2);")
	r.GC()
	runForTest(t, r, "fresh = []; for (let i = 0; i < 2000; i++) fresh.push(new B);")
	after := snapshotOf(t, r, HeapSnapshotConfig{})
	left := ids(after, "A")
	for id := range left {
		if !kept[id] {
			t.Fatalf("an object has the id %d, and had another", id)
		}
	}
	made := ids(after, "B")
	for id := range made {
		if id <= last {
			t.Fatalf("a new object has the id %d, of one before it", id)
		}
	}
	if len(left) != 1000 || len(made) != 2000 {
		t.Fatalf("%d objects of before, and %d new", len(left), len(made))
	}
	for id := range made {
		o, ok := r.HeapObjectByID(id)
		if !ok || r.HeapObjectID(o) != id {
			t.Fatalf("id %d is of %v", id, ok)
		}
	}
	for id := range kept {
		if _, ok := r.HeapObjectByID(id); ok != left[id] {
			t.Fatalf("id %d: %v", id, ok)
		}
	}
	for _, id := range []uint64{0, 1, 2, 11, 1<<32 - 2, 1 << 62} {
		if _, ok := r.HeapObjectByID(id); ok {
			t.Errorf("there is an object %d", id)
		}
	}
}

// Without anyone holding them the ids are let go of.
func TestHeapIDsLetGo(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	release := r.HoldHeapIDs()
	other := r.HoldHeapIDs()
	snapshotOf(t, r, HeapSnapshotConfig{})
	release()
	if len(r.heapProf.ids.pages) == 0 {
		t.Error("the ids went with one of their two holders")
	}
	other()
	if len(r.heapProf.ids.pages) != 0 {
		t.Error("the ids are kept for no one")
	}
	snapshotOf(t, r, HeapSnapshotConfig{})
	if len(r.heapProf.ids.pages) != 0 {
		t.Error("a snapshot's ids are kept after it")
	}
}

// The timeline tells which spans hold what: how much was made between two looks
// and is alive, and what dies later is taken from its span.
func TestHeapTimeline(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.HoldHeapIDs()()
	runForTest(t, r, "var a, b;")
	stacks := r.SampleHeap(HeapSamplerConfig{Depth: 64})
	tl := r.NewHeapTimeline()
	tl.Tick()
	step := func(src string) ([]HeapSpan, uint64) {
		runForTest(t, r, src)
		return tl.Tick()
	}
	// The kept script of each run is of no matter here: compared are objects of
	// a number no run makes besides.
	find := func(l []HeapSpan, index int) HeapSpan {
		for _, s := range l {
			if s.Index == index {
				return s
			}
		}
		return HeapSpan{Index: -1}
	}
	one, last1 := step("a = []; for (let i = 0; i < 3000; i++) a.push({i});")
	at := len(tl.spans) - 1
	if s := find(one, at); s.Count < 3000 || s.Count > 3100 || s.Bytes < 3000*16 {
		t.Errorf("the span has %+v", one)
	}
	two, last2 := step("b = []; for (let i = 0; i < 1000; i++) b.push({i});")
	if s := find(two, at+1); s.Count < 1000 || s.Count > 1100 {
		t.Errorf("the next span has %+v", two)
	}
	three, last3 := step("a = undefined;")
	if s := find(three, at); s.Index != at || s.Count > 100 {
		t.Errorf("the first span has %+v once its objects are dead", three)
	}
	if find(three, at+1).Index != -1 {
		t.Errorf("the next span is told of again: %+v", three)
	}
	if last1 >= last2 || last2 > last3 || last1%2 != 1 {
		t.Errorf("the last ids are %d, %d, %d", last1, last2, last3)
	}

	v := snapshotOf(t, r, HeapSnapshotConfig{Timeline: tl, Stacks: stacks})
	if len(v.samples) != 2*len(tl.spans) || v.samples[2*at+1] != last1 || v.samples[2*at+3] != last2 {
		t.Errorf("the samples are %v, the last ids were %d, %d", v.samples, last1, last2)
	}
	traced := 0
	for i := range v.nodes {
		if v.nodes[i].trace != 0 {
			traced++
		}
	}
	if v.fields != 7 || traced < 1000 {
		t.Errorf("%d nodes of %d fields have a stack", traced, v.fields)
	}
}

// weakRowSource makes a WeakMap each of whose values is the key of the next entry. Both a
// snapshot and a timeline come to the map before the keys.
const weakRowSource = `
	var held = {a: {b: {c: {d: [{}]}}}}, map = new WeakMap;
	for (let i = 0, keys = held.a.b.c.d; i < 20000; i++) { keys.push({i}); map.set(keys[i], keys[i + 1]) }`

// TestSnapshotOfWeakPairsInARow: a snapshot, and a look of a timeline, have every object
// and every pair of a WeakMap each of whose values is the next entry's key.
func TestSnapshotOfWeakPairsInARow(t *testing.T) {
	t.Parallel()
	inSmallStack(t, func(t *testing.T) {
		debug.SetMaxStack(1 << 20)
		r := newTestRuntime(t, Config{})
		defer r.Close()
		defer r.HoldHeapIDs()()
		tl := r.NewHeapTimeline()
		tl.Tick()
		runForTest(t, r, weakRowSource)
		n := uint64(0)
		spans, _ := tl.Tick()
		for _, s := range spans {
			n += s.Count
		}
		if n < 20000 {
			t.Errorf("the timeline counts %d objects", n)
		}
		v := snapshotOf(t, r, HeapSnapshotConfig{})
		pairs := 0
		for i := range v.nodes {
			for _, e := range v.nodes[i].edges {
				if strings.HasPrefix(e.name, "1 / part of key (") {
					pairs++
				}
			}
		}
		if pairs != 20000 {
			t.Errorf("the snapshot has %d pairs", pairs)
		}
	})
}
