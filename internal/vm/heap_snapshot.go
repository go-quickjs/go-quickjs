package vm

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// A snapshot of the heap as V8 writes one (heap-snapshot-generator.cc), which
// DevTools reads (HeapSnapshot.ts): the graph of all that is reachable, as lists
// of numbers. What is a node's edge the collector's own walk says (heap.Walk), so
// that nothing it reaches can be missing; this file gives the edges their names,
// where it knows more of the object.
//
// Node 0 is a root without a name. It leads to (GC roots), and so to all, and by
// a shortcut to each realm's global object: from there DevTools counts the
// distances it shows.

// The types of nodes and edges, by their index in snapshot.meta.
const (
	hsHidden = iota
	hsArray
	hsString
	hsObject
	hsCode
	hsClosure
	hsRegExp
	hsNumber
	hsNative
	hsSynthetic
	hsConsString
	hsSliceString
	hsSymbol
	hsBigInt
)

const (
	hsEdgeContext = iota
	hsEdgeElement
	hsEdgeProperty
	hsEdgeInternal
	hsEdgeHidden
	hsEdgeShortcut
	hsEdgeWeak
)

const hsMeta = `{"snapshot":{"meta":{"node_fields":["type","name","id","self_size","edge_count",@"detachedness"],` +
	`"node_types":[["hidden","array","string","object","code","closure","regexp","number","native","synthetic",` +
	`"concatenated string","sliced string","symbol","bigint","object shape"],"string",#"number","number","number","number"],` +
	`"edge_fields":["type","name_or_index","to_node"],` +
	`"edge_types":[["context","element","property","internal","hidden","shortcut","weak"],"string_or_number","node"],` +
	`"trace_function_info_fields":["function_id","name","script_name","script_id","line","column"],` +
	`"trace_node_fields":["id","function_info_index","count","size","children"],` +
	`"sample_fields":["timestamp_us","last_assigned_id"],` +
	`"location_fields":["object_index","script_id","script_object_index","line","column"]},"node_count":`

// hsText is how much of a string a snapshot has, as V8's
// (heap_snapshot_string_limit).
const hsText = 1024

type hsNode struct {
	_     [0]func()
	self  uint64 // and, in its high 4 bits, the type
	name  uint32
	edges uint32
	id    uint32
	// told is the node that an edge to this one was last written of, one more
	// than its index: what the walk need not tell again.
	told uint32
}

type hsEdge struct {
	_    [0]func()
	name uint32 // or index; the type in its high 3 bits
	to   uint32
}

// hsLate is an edge found once its node had been written.
type hsLate struct {
	_        [0]func()
	from, to uint32
	typ      int
	name     string
}

// hsWeak is a reference that does not hold what it names.
type hsWeak struct {
	_    [0]func()
	from uint32
	ref  heap.Ref
	name string
}

// hsSource is what a node stands for: an object, a record of a table, or
// neither.
type hsSource struct {
	_     [0]func()
	kind  uint8
	table heap.RecordTable
	at    uint32 // the object's reference, or the record's number
}

const (
	hsNeither = iota
	hsHeapObject
	hsRecord
)

// hsList is a list that grows without being copied: a snapshot's have many
// millions.
type hsList[T any] struct {
	_      [0]func()
	n      int
	chunks []*[hsListChunk]T
}

const hsListChunk = 1 << 13

func (l *hsList[T]) at(i int) *T { return &l.chunks[i/hsListChunk][i%hsListChunk] }

func (l *hsList[T]) add(x T) {
	if l.n == len(l.chunks)*hsListChunk {
		l.chunks = append(l.chunks, new([hsListChunk]T))
	}
	*l.at(l.n) = x
	l.n++
}

// hsPair is a key of a table of weak keys, and the value it holds.
type hsPair struct {
	_     [0]func()
	table uint32
	key   heap.Ref
	val   heap.Ref
}

// heapGraph is the graph being made: a queue of nodes, each written, with its
// edges, in its turn.
type heapGraph struct {
	r    *Runtime
	h    *heap.Heap
	walk *heap.Walk
	ids  *heapIDs

	nodes   hsList[hsNode]
	sources hsList[hsSource] // what is behind the node being written is let go of
	edges   hsList[hsEdge]
	late    []hsLate
	weak    []hsWeak
	texts   []string
	text    map[string]uint32

	// objects and records say which node a reference or a record has, one
	// more than its index.
	objects map[uint32]*[heapIDPageSize]uint32
	records [heap.RecordCode + 1][]uint32
	at      uint32 // the node being written
	// waiting are the values held by a weak key that nothing has come to.
	waiting map[heap.Ref][]hsPair
	pairs   []hsPair
	names   map[Object]string // of constructors, by an object's prototype
	globals map[Object]bool
	payload uint64 // the bytes of the payloads that nodes count
}

// The nodes before the first object, whose ids are their places, odd from 1.
const (
	hsRoot = iota
	hsGCRoots
	hsGlobalHandles
	hsStack
	hsHandles
	hsStrongRoots
	hsOwn
)

func (r *Runtime) newHeapGraph() *heapGraph {
	g := &heapGraph{r: r, h: r.heap, ids: &r.heapProfiled().ids, text: make(map[string]uint32),
		objects: make(map[uint32]*[heapIDPageSize]uint32), waiting: make(map[heap.Ref][]hsPair), names: make(map[Object]string), globals: make(map[Object]bool)}
	g.walk = g.h.NewWalk(g.meet, g.meetRecord) // gcroot: nothing collects while the graph is made
	for i, name := range [hsOwn]string{"", "(GC roots)", "(Global handles)", "(Stack roots)", "(Handle scope)", "(Strong roots)"} {
		g.nodes.add(hsNode{name: g.str(name), id: 1 + 2*uint32(i), self: hsSynthetic << 60})
		g.sources.add(hsSource{})
	}
	return g
}

// build makes the graph, telling progress of each few thousand nodes.
func (g *heapGraph) build(progress func(done, total int)) {
	for i := 0; i < g.nodes.n; i++ {
		g.at = uint32(i)
		from := g.edges.n
		g.write(i)
		g.nodes.at(i).edges += uint32(g.edges.n - from)
		if i%hsListChunk == hsListChunk-1 {
			g.sources.chunks[i/hsListChunk] = nil
			if progress != nil && i+1 < g.nodes.n {
				progress(i+1, g.nodes.n)
			}
		}
	}
	if progress != nil {
		progress(g.nodes.n, g.nodes.n)
	}
	for _, p := range g.pairs {
		k, v := g.nodeOf(p.key), g.nodeOf(p.val)
		// By this name DevTools knows the two edges of one pair, and that
		// each of them holds the value only with the other.
		name := " / part of key (" + g.pairName(k) + ") -> value (" + g.pairName(v) + ") pair in WeakMap (table @" +
			g.idText(p.table) + ")"
		g.addLate(k, v, hsEdgeInternal, "1"+name)
		g.addLate(p.table, v, hsEdgeInternal, "2"+name)
	}
	for _, e := range g.weak {
		if to := g.nodeOf(e.ref); to != 0 {
			g.addLate(e.from, to, hsEdgeWeak, e.name)
		}
	}
	for _, e := range g.late {
		g.nodes.at(int(e.from)).edges++
		g.str(e.name)
	}
	slices.SortStableFunc(g.late, func(a, b hsLate) int { return cmp.Compare(a.from, b.from) })
}

func (g *heapGraph) pairName(node uint32) string {
	name := g.texts[g.nodes.at(int(node)).name]
	if len(name) > 64 {
		name = cutText(name, 64)
	}
	return name + " @" + g.idText(node)
}

func (g *heapGraph) idText(node uint32) string {
	return strconv.FormatUint(uint64(g.nodes.at(int(node)).id), 10)
}

func (g *heapGraph) addLate(from, to uint32, typ int, name string) {
	g.late = append(g.late, hsLate{from: from, to: to, typ: typ, name: name})
}

func (g *heapGraph) str(s string) uint32 {
	at, ok := g.text[s]
	if !ok {
		at = uint32(len(g.texts))
		g.texts = append(g.texts, s)
		g.text[s] = at
	}
	return at
}

// nodeOf is ref's node, 0 for none.
func (g *heapGraph) nodeOf(ref heap.Ref) uint32 {
	i, _ := heap.RefIndex(ref)
	if p := g.objects[i/heapIDPageSize]; p != nil && p[i%heapIDPageSize] != 0 {
		return p[i%heapIDPageSize] - 1
	}
	return 0
}

// node is ref's node, made and put in the queue if it has none, and after it those of the
// values that waited for ref.
func (g *heapGraph) node(ref heap.Ref) uint32 {
	n, made := g.ownNode(ref)
	if made && len(g.waiting) != 0 {
		g.holdWaiting(ref)
	}
	return n
}

// ownNode is ref's node, and whether it was made now and put in the queue.
func (g *heapGraph) ownNode(ref heap.Ref) (uint32, bool) {
	i, _ := heap.RefIndex(ref)
	p := g.objects[i/heapIDPageSize]
	if p == nil {
		p = new([heapIDPageSize]uint32)
		g.objects[i/heapIDPageSize] = p
	}
	at := &p[i%heapIDPageSize]
	if *at != 0 {
		return *at - 1, false
	}
	*at = g.add(hsSource{kind: hsHeapObject, at: uint32(ref)}, uint32(heapIDOf(g.ids.of(g.h, ref)))) + 1
	return *at - 1, true
}

// holdWaiting holds the values that waited for key, which has a node now. A value may be a
// key that others wait for, and those are held before the next that waited for key: a work
// list has the pairs still to be held, the next of them last.
func (g *heapGraph) holdWaiting(key heap.Ref) {
	type work struct {
		pair hsPair
		held bool // and only to be written down, after all that its value let be held
	}
	var list []work
	wait := func(key heap.Ref) {
		pairs := g.waiting[key]
		delete(g.waiting, key)
		for i := len(pairs) - 1; i >= 0; i-- {
			list = append(list, work{pair: pairs[i]})
		}
	}
	wait(key)
	for len(list) != 0 {
		next := &list[len(list)-1]
		pair := next.pair
		if next.held {
			list = list[:len(list)-1]
			g.pairs = append(g.pairs, pair)
			continue
		}
		next.held = true
		if _, made := g.ownNode(pair.val); made {
			wait(pair.val)
		}
	}
}

func (g *heapGraph) add(s hsSource, id uint32) uint32 {
	g.nodes.add(hsNode{id: id})
	g.sources.add(s)
	return uint32(g.nodes.n - 1)
}

// addEdge writes an edge of the node being written.
func (g *heapGraph) addEdge(typ int, name, to uint32) {
	g.nodes.at(int(to)).told = g.at + 1
	g.edges.add(hsEdge{name: uint32(typ)<<29 | name&(1<<29-1), to: to})
}

// addHidden writes one that only the walk knows of, if there is none to the node
// yet.
func (g *heapGraph) addHidden(to uint32) {
	if g.nodes.at(int(to)).told != g.at+1 {
		g.addEdge(hsEdgeHidden, uint32(g.edges.n)&(1<<20-1), to)
	}
}

func (g *heapGraph) hold(p hsPair) {
	g.node(p.val)
	g.pairs = append(g.pairs, p)
}

// meet is told by the walk of an object that the node being written refers to.
func (g *heapGraph) meet(ref heap.Ref) { g.addHidden(g.node(ref)) }

// meetRecord is told of a record: a layout, a function's code, a realm.
func (g *heapGraph) meetRecord(table heap.RecordTable, id uint32) {
	l := &g.records[table]
	for int(id) >= len(*l) {
		*l = append(*l, 0)
	}
	if (*l)[id] == 0 {
		// Even, as V8's of what is not in its heap, and from the end of
		// those there are: DevTools keeps ids in 32 bits. A record's number is
		// another's once it has died, and so is this.
		(*l)[id] = g.add(hsSource{kind: hsRecord, table: table, at: id}, uint32(1<<32-2*(uint64(id)*uint64(len(g.records))+uint64(table)+1))) + 1
	}
	g.addHidden((*l)[id] - 1)
}

// edge writes an edge of the node being written to ref, if it is one.
func (g *heapGraph) edge(typ int, name string, ref heap.Ref) {
	if ref == heap.RefNull {
		return
	}
	g.addEdge(typ, g.str(name), g.node(ref))
}

func (g *heapGraph) valueEdge(typ int, name string, v Value) {
	if v.IsHeapRef() {
		g.edge(typ, name, v.HeapValue().Ref())
	}
}

func (g *heapGraph) write(i int) {
	switch s := *g.sources.at(i); {
	case i < hsOwn:
		g.writeRoot(i)
	case s.kind == hsHeapObject:
		g.writeObject(i, heap.Ref(s.at))
		g.walk.Object(heap.Ref(s.at))
	case s.kind == hsRecord:
		g.writeRecord(i, s.table)
		g.walk.Record(s.table, s.at)
	}
}

func (g *heapGraph) writeRoot(i int) {
	switch i {
	case hsRoot:
		g.addEdge(hsEdgeElement, 1, hsGCRoots)
		g.h.RecordsOf(heap.RecordRealm, func(_ uint32, rec heap.Record) {
			if re := rec.(*realmRecord).re; re != nil && re.global != 0 {
				g.globals[re.global] = true
				g.edge(hsEdgeShortcut, strconv.Itoa(len(g.globals)+1), heap.Ref(re.global))
			}
		})
	case hsGCRoots:
		for to := uint32(hsGlobalHandles); to < hsOwn; to++ {
			g.addEdge(hsEdgeElement, to, to)
		}
	case hsGlobalHandles:
		g.walk.HostRoots()
	case hsStack:
		g.walk.Stacks()
	case hsHandles:
		g.walk.Handles()
	case hsStrongRoots:
		g.walk.Roots()
	}
}

func (g *heapGraph) set(i, typ int, name string, self uint64) {
	n := g.nodes.at(i)
	n.name, n.self = g.str(name), uint64(typ)<<60|self
}

func (g *heapGraph) writeRecord(i int, table heap.RecordTable) {
	// Without a size: what records take is Go's, and counted as a whole
	// (extra_native_bytes).
	switch table {
	case heap.RecordShape:
		g.set(i, hsHidden, "(layout)", 0)
	case heap.RecordRealm:
		g.set(i, hsHidden, "(realm)", 0)
	case heap.RecordModule:
		g.set(i, hsHidden, "(module)", 0)
	case heap.RecordTemplate:
		g.set(i, hsCode, "(function code)", 0)
	default:
		g.set(i, hsCode, "(compiled code)", 0)
	}
}

func (g *heapGraph) writeObject(i int, ref heap.Ref) {
	r, h := g.r, g.h
	hdr := h.Header(ref)
	self := h.AllocSize(ref)
	if hdr.HasExtern() {
		n := h.PayloadBytes(ref)
		g.payload += n
		if hdr.Kind < heap.KindValueArray && isBuffer(r.objData(Object(ref))) {
			// A buffer's bytes are a node of their own, which DevTools
			// counts as such by its name.
			to := g.add(hsSource{}, g.nodes.at(i).id+1)
			g.set(int(to), hsNative, "system / JSArrayBufferData", n)
			g.addEdge(hsEdgeInternal, g.str("backing_store"), to)
		} else {
			self += n
		}
	}
	switch hdr.Kind {
	case heap.KindFlatASCIIString, heap.KindFlatUTF8String, heap.KindExternString:
		view, _ := h.StringFlatView(ref)
		g.set(i, hsString, strings.Clone(cutText(view, hsText)), self)
	case heap.KindThinString:
		view, _ := h.StringFlatView(ref)
		g.set(i, hsString, strings.Clone(cutText(view, hsText)), self)
		actual, _ := h.RopeOf(ref)
		g.edge(hsEdgeInternal, "actual", actual)
	case heap.KindConsString:
		// DevTools puts the text together from the two.
		g.set(i, hsConsString, "(concatenated string)", self)
		first, second := h.RopeOf(ref)
		g.edge(hsEdgeInternal, "first", first)
		g.edge(hsEdgeInternal, "second", second)
	case heap.KindSliceString:
		view, _ := h.StringFlatView(ref)
		g.set(i, hsSliceString, strings.Clone(cutText(view, hsText)), self)
	case heap.KindSymbol:
		g.set(i, hsSymbol, r.symbolString(Symbol(ref)), self)
	case heap.KindHeapBigInt:
		g.set(i, hsBigInt, "bigint", self)
	case heap.KindCell:
		g.set(i, hsHidden, "(captured variable)", self)
		if c := h.CellHeader(ref); c.Aux16&heap.CellOpen == 0 {
			g.valueEdge(hsEdgeInternal, "value", Value(c.Value))
		}
	case heap.KindAccessor:
		g.set(i, hsHidden, "(accessor)", self)
		a := h.AccessorHeader(ref)
		g.edge(hsEdgeInternal, "getter", a.Getter)
		g.edge(hsEdgeInternal, "setter", a.Setter)
	case heap.KindValueArray:
		g.set(i, hsArray, "(elements)", self)
	case heap.KindPropStore:
		g.set(i, hsArray, "(properties)", self)
	case heap.KindRecordWord:
		g.set(i, hsArray, "(index properties)", self)
	case heap.KindRawArray:
		g.set(i, hsArray, "(raw data)", self)
	case heap.KindEphemeronTable:
		g.set(i, hsArray, "(weak table)", self)
		table := uint32(i)
		g.walk.Pairs(ref, func(key heap.Ref, val heap.Value) {
			g.weakEdge(key, "key")
			if !val.IsHeapRef() {
				return
			}
			p := hsPair{table: table, key: key, val: val.Ref()}
			if g.nodeOf(key) != 0 {
				g.hold(p)
			} else {
				g.waiting[key] = append(g.waiting[key], p)
			}
		})
	default:
		if hdr.Kind >= heap.KindValueArray {
			g.set(i, hsHidden, "(internal)", self)
			return
		}
		g.writeProperties(Object(ref))
		typ, name := g.objectName(Object(ref))
		g.set(i, typ, name, self)
	}
}

// isBuffer reports whether d is the bytes of an ArrayBuffer.
func isBuffer(d any) bool {
	_, ok := d.(*arrayBufferData)
	return ok
}

// weakEdge is an edge to what the node does not hold, which is in the graph if
// something else does.
func (g *heapGraph) weakEdge(ref heap.Ref, name string) {
	g.weak = append(g.weak, hsWeak{from: g.at, ref: ref, name: name})
}

// objectName is the type and the name of o's node.
func (g *heapGraph) objectName(o Object) (typ int, name string) {
	r := g.r
	switch r.objClass(o) {
	case ClassFunction:
		if fd := r.objFn(o); fd != nil {
			name = fd.name.text()
		}
		return hsClosure, name
	case ClassArray:
		return hsObject, "Array"
	case ClassProxy:
		return hsObject, "Proxy"
	case ClassRegExp:
		if d, ok := r.objData(o).(*regexpData); ok && d.re != nil {
			return hsRegExp, cutText("/"+d.re.Source()+"/", hsText)
		}
		return hsRegExp, "RegExp"
	}
	if g.globals[o] {
		return hsObject, "global"
	}
	proto := r.objProto(o)
	if proto == 0 {
		return hsObject, "Object"
	}
	if r.objFindOwn(o, atomConstructor) >= 0 || r.objFindOwn(o, r.atoms.internSymbol(r.wellKnown.toStringTag)) >= 0 {
		return hsObject, r.constructorName(o)
	}
	name, ok := g.names[proto]
	if !ok {
		name = r.constructorName(o)
		g.names[proto] = name
	}
	return hsObject, name
}

// writeProperties writes the edges of an object whose names it knows.
func (g *heapGraph) writeProperties(o Object) {
	r := g.r
	head := r.head(o)
	if proto := r.objProto(o); proto != 0 {
		g.edge(hsEdgeProperty, "__proto__", heap.Ref(proto))
	}
	for i, k := range r.headKeys(head, r.objShape(o)) {
		v := r.objValAt(o, i)
		if !v.IsHeapRef() && v.accessorPair() == 0 {
			continue
		}
		name := ""
		if r.atoms.IsSymbol(k.key) {
			name = r.symbolString(r.atoms.symbol(k.key))
		} else {
			name = r.atoms.name(k.key)
		}
		if get, set, ok := r.accessorOf(v); ok && k.flags&propAccessor != 0 {
			g.edge(hsEdgeInternal, name, v.HeapValue().Ref())
			g.edge(hsEdgeProperty, "get "+name, heap.Ref(get))
			g.edge(hsEdgeProperty, "set "+name, heap.Ref(set))
			continue
		}
		g.valueEdge(hsEdgeProperty, name, v)
	}
	for i, v := range r.objElems(o) {
		if v.IsHeapRef() {
			g.addEdge(hsEdgeElement, uint32(i), g.node(v.HeapValue().Ref()))
		}
	}
	elems, props := g.h.StoresOf(heap.Ref(o))
	g.edge(hsEdgeInternal, "elements", elems)
	g.edge(hsEdgeInternal, "properties", props)

	switch d := r.objData(o).(type) {
	case *funcData:
		g.writeFunction(o, d)
	case *typedArrayData:
		g.edge(hsEdgeInternal, "buffer", heap.Ref(d.buffer))
	case *dataViewData:
		g.edge(hsEdgeInternal, "buffer", heap.Ref(d.buffer))
	case *jsMap:
		g.edge(hsEdgeInternal, "table", d.entriesRef)
	case *weakMap:
		g.edge(hsEdgeInternal, "table", d.tbl)
	case *weakSet:
		g.edge(hsEdgeInternal, "table", d.m.tbl)
	case *weakRefData:
		if d.target.IsHeapRef() {
			g.weakEdge(d.target.HeapValue().Ref(), "target")
		}
	case *finalizationData:
		g.valueEdge(hsEdgeInternal, "cleanup", d.cleanup)
		for _, c := range d.cells {
			if c == nil || c.unregistered {
				continue
			}
			g.valueEdge(hsEdgeInternal, "held_value", c.held)
			if c.target.IsHeapRef() {
				g.weakEdge(c.target.HeapValue().Ref(), "target")
			}
		}
	case *promiseData:
		g.valueEdge(hsEdgeInternal, "result", d.value)
	case *proxyData:
		g.edge(hsEdgeInternal, "target", heap.Ref(d.target))
		g.edge(hsEdgeInternal, "handler", heap.Ref(d.handler))
	}
}

// writeFunction names what a function has captured, and what a bound one was
// bound to.
func (g *heapGraph) writeFunction(o Object, fd *funcData) {
	if fd.closure != nil {
		names := fd.closure.fn.Upvalues
		for i, cell := range g.r.captures(o) {
			name := ""
			if i < len(names) {
				name = names[i].Name
			}
			g.edge(hsEdgeContext, name, heap.Ref(cell))
		}
	}
	if x := fd.extra; x != nil && x.rare != nil && fd.bound {
		g.edge(hsEdgeInternal, "bound_function", heap.Ref(x.rare.boundTarget))
		g.valueEdge(hsEdgeInternal, "bound_this", x.rare.boundThis)
		for i, v := range x.rare.boundArgs {
			g.valueEdge(hsEdgeInternal, "bound_argument_"+strconv.Itoa(i), v)
		}
	}
}

// cutText is s, or as many of its first bytes as n and no part of a character.
func cutText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// HeapSnapshotConfig is what TakeHeapSnapshot is asked with.
type HeapSnapshotConfig struct {
	// Chunk is given the text, a part at a time. It runs no script.
	Chunk func(string)
	// Progress, if set, is told how many of the nodes found so far are done,
	// and once, at the end, that all are. It runs none either.
	Progress func(done, total int)
	// Timeline and Stacks add what a recording has found: when objects were
	// made, and which stacks made them.
	Timeline *HeapTimeline
	Stacks   *HeapSampler
}

// TakeHeapSnapshot collects the heap, if it can be collected now, and writes a
// snapshot of what is reachable. The ids in it are good while the caller holds
// them (HoldHeapIDs).
func (r *Runtime) TakeHeapSnapshot(cfg HeapSnapshotConfig) {
	if r == nil || r.heap == nil || r.heapClosed {
		return
	}
	defer r.HoldHeapIDs()()
	r.GC()
	g := r.newHeapGraph() // gcroot: neither Chunk nor Progress runs a script or collects
	g.build(cfg.Progress)
	w := hsWriter{to: cfg.Chunk}
	g.writeJSON(&w, cfg)
	w.flush()
}

// hsWriter hands text on in parts of at most a megabyte.
type hsWriter struct {
	_   [0]func()
	to  func(string)
	buf []byte
}

const hsChunk = 1 << 20

func (w *hsWriter) flush() {
	if len(w.buf) != 0 {
		w.to(string(w.buf))
		w.buf = w.buf[:0]
	}
}

func (w *hsWriter) full() {
	if len(w.buf) >= hsChunk-8<<10 {
		w.flush()
	}
}

func (w *hsWriter) text(s string) { w.buf = append(w.buf, s...) }

// numbers writes a row of numbers, after a comma unless it is the first.
func (w *hsWriter) numbers(first bool, list ...uint64) {
	for i, n := range list {
		if i != 0 || !first {
			w.buf = append(w.buf, ',')
		}
		w.buf = strconv.AppendUint(w.buf, n, 10)
	}
	w.full()
}

func (g *heapGraph) writeJSON(w *hsWriter, cfg HeapSnapshotConfig) {
	var trace *hsTrace
	extra, typ := "", ""
	if cfg.Stacks != nil {
		trace = g.newTrace(cfg.Stacks)
		extra, typ = `"trace_node_id",`, `"number",`
	}
	w.text(strings.NewReplacer("@", extra, "#", typ).Replace(hsMeta))
	w.numbers(true, uint64(g.nodes.n))
	w.text(`,"edge_count":`)
	w.numbers(true, uint64(g.edges.n+len(g.late)))
	w.text(`,"trace_function_count":`)
	w.numbers(true, uint64(trace.functions()))
	w.text(`,"extra_native_bytes":`)
	st := g.h.MemoryStats()
	w.numbers(true, st.RecordBytes+st.RecordSideBytes+st.GoExternalBytes-min(g.payload, st.GoExternalBytes))
	w.text("},\n\"nodes\":[")
	for i := range g.nodes.n {
		n := g.nodes.at(i)
		w.numbers(i == 0, n.self>>60, uint64(n.name), uint64(n.id), n.self&(1<<60-1), uint64(n.edges))
		if trace != nil {
			w.numbers(false, uint64(trace.of[uint32(i)]))
		}
		w.text(",0")
	}
	fields := uint64(6)
	if trace != nil {
		fields = 7
	}
	w.text("],\n\"edges\":[")
	late, at := g.late, 0
	first := true
	for i := range g.nodes.n {
		n := int(g.nodes.at(i).edges)
		for len(late) != 0 && late[0].from == uint32(i) {
			w.numbers(first, uint64(late[0].typ), uint64(g.str(late[0].name)), uint64(late[0].to)*fields)
			first, late, n = false, late[1:], n-1
		}
		for ; n > 0; n, at = n-1, at+1 {
			e := g.edges.at(at)
			w.numbers(first, uint64(e.name>>29), uint64(e.name&(1<<29-1)), uint64(e.to)*fields)
			first = false
		}
	}
	w.text("],\n")
	trace.writeJSON(g, w)
	w.text("\"samples\":[")
	if t := cfg.Timeline; t != nil {
		for i, s := range t.spans {
			w.numbers(i == 0, uint64(s.at.Sub(t.spans[0].at)/time.Microsecond), heapIDOf(s.last+1)-2)
		}
	}
	w.text("],\n\"locations\":[],\n\"strings\":[")
	for i, s := range g.texts {
		if i != 0 {
			w.text(",\n")
		}
		w.buf, _ = appendJSONString(w.buf, s, false)
		w.full()
	}
	w.text("]}")
}
