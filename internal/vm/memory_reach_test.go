package vm

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// constantsOf is the constants of the type name that a file of Go source
// declares, by their values.
func constantsOf(t *testing.T, file, name string) map[int64]string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	// What else the file uses is its package's, and not looked for.
	conf := types.Config{Error: func(error) {}}
	pkg, _ := conf.Check(f.Name.Name, fset, []*ast.File{f}, nil)
	of := map[int64]string{}
	for _, n := range pkg.Scope().Names() {
		c, ok := pkg.Scope().Lookup(n).(*types.Const)
		if !ok {
			continue
		}
		if named, ok := c.Type().(*types.Named); ok && named.Obj().Name() == name {
			v, _ := constant.Int64Val(constant.ToInt(c.Val()))
			of[v] = n
		}
	}
	return of
}

// meterReachPrograms hold every kind of thing the heap has.
var meterReachPrograms = []struct{ name, src string }{
	{"objects", `keep.push({a: 1, b: {c: "text"}}, [{}, [1.5]], Object.create({up: {}}), Object.create(null));
		const o = {}; for (let k = 0; k < 40; k++) o["k" + k] = {k}; for (let k = 0; k < 9; k++) delete o["k" + k]; keep.push(o)`},
	{"index keys", `const o = {i: 1}; o[0] = {}; o[3] = {}; const p = {i: 1}; p[1e6] = {}; p[5] = [1]; keep.push(o, p)`},
	{"accessors", `keep.push({get x() { return keep }, set x(v) { }}, Object.defineProperty({}, "y", {get() { return 1 }}))`},
	{"symbols", `keep.push(Symbol("described"), Symbol(), {[Symbol("a key")]: {}}, Object(Symbol("wrapped")))`},
	{"numbers", `keep.push(2n ** 300n, Object(3n ** 300n), Object(1), Object(true), new Date(5))`},
	{"flat strings", `const w = "é漢".repeat(5000); w.charCodeAt(5000); keep.push("ascii".repeat(100), "é漢".repeat(100), w, Object("wrapped " + keep.length))`},
	{"ropes", `keep.push("a".repeat(500) + keep.length, "漢".repeat(500) + keep.length + "é".repeat(500))`},
	{"ropes written out", `const a = "b".repeat(500) + keep.length, w = "漢".repeat(500) + keep.length; a.charCodeAt(3); w.charCodeAt(3);
		a.indexOf("zz"); w.indexOf("zz"); keep.push(a, w, a + w, {[a]: 1, [w]: 2})`},
	{"strings appended to", `let a = "", w = ""; for (let i = 0; i < 500; i++) { a += "piece " + i; w += "漢é " + i } keep.push(a, w);
		let b = ""; for (let i = 0; i < 500; i++) b = "piece " + i + b; keep.push(b);
		let c = ""; for (let i = 0; i < 500; i++) c += "piece " + i; c.charCodeAt(9); c += "more"; keep.push(c)`},
	{"slices", `const a = "xyz".repeat(500), w = "漢é".repeat(500); w.charCodeAt(5); keep.push(a.slice(3, 1200), w.slice(3, 900));
		const x = w.slice(5, 950); x.charCodeAt(7); keep.push(x, (a + keep.length).slice(1, 1300))`},
	{"functions", `let v = {}; keep.push(() => v, function () { return v = this }, class { #p = {}; static s = {}; m() { return this.#p } }, Math.max.bind({}, {}));
		(function () { keep.push(() => [this, arguments]) }).call({}, {}); class A { constructor() { keep.push(() => this) } } class B extends A { constructor() { super(); } } keep.push(new B)`},
	{"arguments", `(function (a, b) { keep.push(arguments, () => a = b) })({}, {}); (function (a) { "use strict"; keep.push(arguments) })({})`},
	{"generators", `function* g(a) { let b = {}; yield a; yield b } const x = g({}); x.next(); keep.push(x, g([{}]));
		async function* h(a) { yield a } const y = h({}); y.next({}); y.next([{}]); keep.push(y); async function f(a) { await new Promise(() => {}); return a } keep.push(f({}))`},
	{"promises", `const p = new Promise(() => {}); p.then((x => () => x)({}), (x => () => x)([])); keep.push(p, Promise.resolve({}), p.finally(() => {}), Promise.all([p, {}]))`},
	{"collections", `keep.push(new Map([[{}, "v".repeat(99) + keep.length], [{}, {}], ["k".repeat(99) + keep.length, 1]]), new Set([{}, [1]])); keep[1].delete(5);
		const m = new Map([[{}, {}], [[], {}]]); m.delete([...m.keys()][0]); keep.push(m, new Map, new Set)`},
	{"weak ones", `const k = {}, s = Symbol("weak"); keep.push(k, s, new WeakMap([[k, {}], [s, {}]]), new WeakSet([k]), new WeakRef(k));
		const fr = new FinalizationRegistry(() => {}); fr.register(k, {}, k); keep.push(fr)`},
	{"iterators", `keep.push([{}][Symbol.iterator](), new Map([[{}, {}]]).entries(), new Set([{}]).values(), "text"[Symbol.iterator](), "a1".matchAll(/\d/g), [{}].values().map(x => x).filter(x => x),
		Iterator.from({next() { return {} }}))`},
	{"cursors", `function* g(o) { for (const k in o) for (const x of [k, {}]) yield x } const x = g({a: {}, b: {}}); x.next(); keep.push(x)`},
	{"buffers", `const b = new ArrayBuffer(64); keep.push(b, new Uint8Array(b, 8), new Float64Array(9), new DataView(b, 4), new SharedArrayBuffer(64), new ArrayBuffer(8, {maxByteLength: 64}))`},
	{"proxies", `keep.push(new Proxy({}, {get() {}}), Proxy.revocable({}, {}))`},
	{"regular expressions", `const r = /(a)(?<n>b)/dg; keep.push(r, r.exec("xxab" + keep.length), new RegExp("p/" + keep.length), r.source); keep[3].source`},
	{"errors", `keep.push(new Error("an error " + keep.length, {cause: {}}), new AggregateError([{}], "of many"))`},
	{"disposables", `const d = new DisposableStack; d.defer((x => () => x)({})); keep.push(d)`},
	{"built-ins", `keep.push(JSON, Math, Reflect.ownKeys(globalThis).length)`},
}

// unmetered are the references that the walk of the memory limit passes over
// though the collector does not, "owner's kind > kind", and why.
var unmetered = map[string]string{}

// kindsUnmade are the kinds and classes that no program makes an object of, and
// why.
var kindsUnmade = map[string]string{
	"KindPrefixString":    "nothing makes one",
	"KindExternString":    "a runtime with a limit makes none: jitAppend, which does, is refused there",
	"ClassAsyncGenerator": "nothing makes one: an async generator is a ClassGenerator",
}

// untaggedInNative stands for native code where an object's kind is asked for.
const untaggedInNative = -1

func kindName(kinds map[int64]string, k int64) string {
	if name := kinds[k]; name != "" {
		return name
	}
	return fmt.Sprintf("kind %d", k)
}

// meterReach walks r's heap as the memory limit does and then asks the
// collector's own walk for what each object met refers to. It says which of
// that the first walk has not met, and notes in made the kinds of all it saw.
// What an object has in a store of its own is the object's.
func meterReach(r *Runtime, made map[heap.Kind]int) (missed []string) {
	m := r.meter
	m.walk(r)
	var met []heap.Ref
	for at, p := range m.seenRefs.pages {
		for i, w := range p {
			for b := range 64 {
				if w&(1<<b) != 0 {
					met = append(met, at<<refPageBits|heap.Ref(i*64+b))
				}
			}
		}
	}
	slices.Sort(met)
	var (
		owner heap.Ref
		walk  *heap.Walk
		gone  = map[heap.Ref]bool{}
		h     = r.heap
	)
	kindOf := func(ref heap.Ref) heap.Kind {
		k := h.Header(ref).Kind
		made[k]++
		return k
	}
	refers := func(ref heap.Ref) {
		k := kindOf(ref)
		if k == heap.Kind(ClassCursor) && r.ordElemsOfRef(ref) != nil {
			k = heap.KindRecordWord // which it is in place of
		}
		switch k {
		case heap.KindValueArray, heap.KindPropStore, heap.KindRecordWord, heap.KindRawArray:
			if !gone[ref] {
				gone[ref] = true
				walk.Object(ref)
			}
		case heap.KindEphemeronTable:
			walk.Pairs(ref, func(key heap.Ref, val heap.Value) {
				if m.seenRefs.has(key) && val.IsHeapRef() && !m.seenRefs.has(val.Ref()) {
					missed = append(missed, fmt.Sprintf("%d > %d", h.Header(ref).Kind, h.Header(val.Ref()).Kind))
				}
			})
		default:
			if !m.seenRefs.has(ref) && String(ref) != emptyString && Object(ref) != absentHolder {
				missed = append(missed, fmt.Sprintf("%d > %d", h.Header(owner).Kind, k))
			}
		}
	}
	walk = h.NewWalk(refers, func(heap.RecordTable, uint32) {})
	for _, owner = range met {
		walk.Object(owner)
	}
	// Native code may hold any of them by its reference alone, without the tag
	// that says what it is.
	for _, ref := range met {
		k := kindOf(ref)
		m.seenRefs.clear()
		m.untagged(ref)
		if !m.seenRefs.has(ref) {
			missed = append(missed, fmt.Sprintf("%d > %d", untaggedInNative, k))
		}
	}
	m.objects, m.strings = nil, nil
	return missed
}

// TestMemoryMeterReachesWhatTheCollectorDoes holds the memory limit's walk to
// the collector's: what an object that the limit counts keeps alive, the limit
// counts too. Each knows by itself what refers to what, and one that the
// limit's does not know lets a script hold more than it may, unseen: the text
// of a string joined and written out was one. Programs hold an object of every
// kind and every class that the heap's and the runtime's sources declare; one
// that is new fails until a program makes it.
func TestMemoryMeterReachesWhatTheCollectorDoes(t *testing.T) {
	t.Parallel()
	kinds := constantsOf(t, "../heap/layout.go", "Kind")
	classNames := constantsOf(t, "vm_object.go", "Class")
	if len(kinds) < 20 || len(classNames) < 30 {
		t.Fatalf("%d kinds and %d classes in the sources", len(kinds), len(classNames))
	}
	// An object that is no plain one, an array or a function has its class for
	// its kind.
	for c, name := range classNames {
		if k := heap.Kind(c); k.IsExoticKind() {
			kinds[c] = name
		}
	}
	kinds[untaggedInNative] = "native code's registers"
	made, found := map[heap.Kind]int{}, map[string]string{}
	for _, c := range meterReachPrograms {
		r := newTestRuntime(t, Config{MemoryLimit: 1 << 30})
		// What only a host makes, for the programs to hold.
		ns, err := r.ModuleNamespace(r.DefineNativeModule("native", []NativeExport{{Name: "x", Value: Str(r.newString("exported"))}}))
		if err != nil {
			t.Fatal(err)
		}
		r.objSetOwnRaw(r.global, r.atoms.intern("ns"), Obj(ns), propDefault)
		if _, err := r.Run(compileForTest(t, "var keep = [ns]; {"+c.src+"}")); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		for _, miss := range meterReach(r, made) {
			var from, to int64
			fmt.Sscanf(miss, "%d > %d", &from, &to)
			found[kindName(kinds, from)+" > "+kindName(kinds, to)] = c.name
		}
		r.Close()
	}
	for _, miss := range slices.Sorted(maps.Keys(found)) {
		if unmetered[miss] == "" {
			t.Errorf("%s: the collector goes from the first kind to the second, the memory limit does not (%s)", miss, found[miss])
		}
	}
	delete(kinds, untaggedInNative)
	for k, name := range kinds {
		if (made[heap.Kind(k)] == 0) != (kindsUnmade[name] != "") {
			t.Errorf("%s: %d in all the programs, and it is listed as not made: %q", name, made[heap.Kind(k)], kindsUnmade[name])
		}
	}
}

// TestMemoryMeterCountsATextOnce has the memory limit count a text once that
// several strings lead to: a joined string's by strings joined of it, and the
// UTF-16 code units of one by the slices cut from it, for each of which it had
// counted its part of them again.
func TestMemoryMeterCountsATextOnce(t *testing.T) {
	t.Parallel()
	const units = 100000
	for _, c := range []struct {
		name, text, more string
		most             int64 // that a hundred strings more may add
	}{
		{"joined of a joined one", `"a".repeat(50000) + keep.length + "b".repeat(49999)`,
			`keep.push(text + i)`, 100 * 100},
		{"joined of a wide one", `"é".repeat(50000) + keep.length + "漢".repeat(49999)`,
			`keep.push(text + i)`, 100 * 100},
		{"slices", `"a".repeat(50000) + keep.length + "b".repeat(49999)`,
			`{ const s = text.slice(i, 90000 + i); s.charCodeAt(45000); keep.push(s) }`, 100 * 100},
		{"slices of a wide one", `"é".repeat(50000) + keep.length + "漢".repeat(49999)`,
			`{ const s = text.slice(i, 90000 + i); s.charCodeAt(45000); keep.push(s) }`, 100 * 100},
	} {
		r := newTestRuntime(t, Config{MemoryLimit: 1 << 30})
		runForTest(t, r, `var keep = new Array(200).fill(0)`)
		before := r.meter.walk(r)
		runForTest(t, r, `var text = `+c.text+`; text.charCodeAt(30000)`)
		one := r.meter.walk(r)
		runForTest(t, r, `for (let i = 0; i < 100; i++) `+c.more)
		all := r.meter.walk(r)
		if one-before < units || all-one > c.most {
			t.Errorf("%s: a text measures %d bytes, and a hundred strings that share it %d more, want at most %d", c.name, one-before, all-one, c.most)
		}
	}
}
