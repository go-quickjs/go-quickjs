package vm

import (
	"fmt"
	"os"
	"os/exec"
	"runtime/debug"
	"strings"
	"testing"
)

// indexChainCases has every kind of holder of the index 1 read by a loop, as the object
// itself, as its prototype and far up its chain, and an index the holder lacks beside it.
// What lies between has no index, so the holder's answer is the read's, with the object
// first read as the receiver of a getter.
const indexChainCases = `
	var holders = {
		record: () => ({1: "rec", 2: 0, 90: 0, 91: 0}),
		oneWord: () => { var o = {a: 0}; o[1] = "word"; return o },
		array: () => ["a0", "arr"],
		hole: () => { var a = ["a0", "x", "a2"]; delete a[1]; return a },
		arrayTable: () => { var a = ["a0"]; Object.defineProperty(a, 1, {value: "at", writable: false, configurable: true}); return a },
		readonly: () => Object.defineProperty({a: 0}, 1, {value: "ro", writable: false, configurable: true}),
		getter: () => ({get 1() { return "get " + this.name }}),
		both: () => Object.defineProperty({0: "r0", 5: 0}, 1, {get() { return "both" }, configurable: true}),
		mapped: () => (function (a, b) { b = "map"; return arguments })(0, "x"),
		unmapped: () => (function () { "use strict"; return arguments })(0, "args"),
		string: () => new String("qs"),
		typed: () => new Uint8Array([7, 8]),
		proxy: () => new Proxy({}, {get: (t, k, r) => k === "1" ? "proxy " + r.name : undefined}),
		bare: () => Object.create(null),
		error: () => { var e = new Error("e"); e[1] = "err"; return e },
		globalHas: () => { globalThis[1] = "glob"; return globalThis },
	};
	function below(o, n) {
		for (var i = 0; i < n; i++) {
			o = Object.create(o);
			o["p" + i % 3] = i; // the same layouts all over
		}
		return o;
	}
	function read(o, k) { return o[k] }
	function run(kind, depth) {
		var o = below(holders[kind](), depth), out = [];
		if (kind != "proxy" && kind != "globalHas") o.name = "n";
		for (var i = 0; i < 60; i++) out = [read(o, 1), read(o, 7), read(o, 1e6)];
		delete globalThis[1];
		return out.join();
	}`

// TestIndexReadsUpTheChain: reads of an index by a number, which ask the layouts up the
// chain with no key made (indexData), answer as the chain says, however long it is.
func TestIndexReadsUpTheChain(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	indexChains(t, r)
}

// indexChains runs the cases in r.
func indexChains(t *testing.T, r *Runtime) {
	t.Helper()
	if _, err := r.Run(compileForTest(t, indexChainCases)); err != nil {
		t.Fatal(err)
	}
	for kind, want := range map[string]string{
		"record": "rec", "oneWord": "word", "array": "arr", "hole": "", "arrayTable": "at",
		"readonly": "ro", "getter": "get n", "both": "both", "mapped": "map", "unmapped": "args",
		"string": "s", "typed": "8", "proxy": "proxy undefined", "bare": "", "error": "err", "globalHas": "glob",
	} {
		for _, depth := range []int{0, 1, 3, 33, 70} {
			v, err := r.Run(compileForTest(t, fmt.Sprintf("run(%q, %d)", kind, depth)))
			if err != nil {
				t.Errorf("%s below %d: %v", kind, depth, err)
				continue
			}
			if got := r.strGo(v.String()); got != want+",," {
				t.Errorf("%s below %d: %q, want %q", kind, depth, got, want+",,")
			}
		}
	}
}

// smallStackChild names the test that a process is to run in a small stack.
const smallStackChild = "QJS_TEST_SMALL_STACK_CHILD"

// inSmallStack runs f in a process of its own whose goroutines' stacks may take 1 MB: a
// stack past that ends a process, which nothing recovers.
func inSmallStack(t *testing.T, f func(t *testing.T)) {
	t.Helper()
	if os.Getenv(smallStackChild) == t.Name() {
		debug.SetMaxStack(1 << 20)
		f(t)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), smallStackChild+"="+t.Name())
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS: "+t.Name()) {
		t.Fatalf("%v\n%.3000s", err, out)
	}
}

// indexLongChains has chains of 37,500 objects read for an index that the first of them
// has, the last, and none: of objects with an index in their tables, of ones with a
// record, and of these, arrays and objects without an index in turn. A call to each object
// takes more than inSmallStack's stack has, be its frame no more than 28 bytes. They are no
// longer, since a small nursery has a collection for each hundred or so of the objects made,
// and a heap that checks itself does so as they come.
func indexLongChains(t *testing.T, r *Runtime) {
	t.Helper()
	const src = `
	function Made() {}
	var kinds = {
		table: (p, i) => Object.defineProperty({__proto__: p}, 3, {value: i, writable: false, configurable: true}),
		record: (p, i) => ({__proto__: p, 3: i, 5: i}),
		array: (p, i) => { Made.prototype = p; return Reflect.construct(Array, [i, i, i, i], Made) },
		neither: (p, i) => ({__proto__: p, k: i}),
		mixed: (p, i) => kinds[["table", "record", "array", "neither"][i % 4]](p, i),
	};
	function read(o, k) { return o[k] }
	var out = [];
	for (var kind in kinds) {
		var o = {7: "last"};
		for (var i = 1; i <= 37500; i++) o = kinds[kind](o, i);
		for (var i = 0; i < 3; i++) var got = [kind, read(o, 3), read(o, 7), read(o, 1e6)].join();
		out.push(got);
	}
	out.join(" ")`
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	const want = "table,37500,last, record,37500,last, array,37500,last, neither,,last, mixed,37500,last,"
	if got := r.strGo(v.String()); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestIndexReadsUpALongChain: a read of an index goes up a chain that a script made as
// long as it liked, whatever its objects hold, in a stack that has no room for a call to
// each.
func TestIndexReadsUpALongChain(t *testing.T) {
	t.Parallel()
	inSmallStack(t, func(t *testing.T) {
		for _, native := range nativeModes {
			r := newTestRuntime(t, Config{}.withNative(native))
			indexLongChains(t, r)
			r.Close()
		}
	})
}
