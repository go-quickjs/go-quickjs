package vm

import (
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestDebuggerWorkWaitsForTheScript posts a debugger's work as a built-in goes over
// many values by itself, some of which nothing but a list of Go's has. The work, which
// may run a script and collect, is not run in the walk, but once the script goes on. It
// may be at once, at the call of the built-in or of posted before anything of that is
// done: a safepoint between two instructions as any other, where a collection that is
// due has the check come early.
func TestDebuggerWorkWaitsForTheScript(t *testing.T) {
	t.Parallel()
	const setup = `var u64 = new BigUint64Array(20000).fill(2n ** 63n).map((x, i) => x + BigInt(i)), o = {};
		for (var i = 0; i < 20000; i++) o["k" + i] = i;
		var text = "ab".repeat(20000), log = [];`
	for _, walk := range []struct{ src, want string }{
		{`u64.toReversed()[19999] + ""`, "9223372036854775808"},
		{`u64.toSorted()[1] + ""`, "9223372036854775809"},
		{`new BigInt64Array(4e4).set(u64)`, "undefined"},
		{`Object.entries(o)[19999] + ""`, "k19999,19999"},
		{`Reflect.ownKeys(o)[19999]`, "k19999"},
		{`JSON.stringify(o).length + ""`, "277781"},
		{`text.replace(/b/g, "cd").length + ""`, "60000"},
		{`text.replace(/b/g, () => "cd").length + ""`, "60000"},
		{`text.split(/b/).length + ""`, "20001"},
		{`text.match(/ab/g).length + ""`, "20000"},
		{`/bb/.test(text) + ""`, "false"},
	} {
		t.Run(walk.src, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{Debug: true})
			run := func(src string) Value {
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				return v
			}
			var walking bool
			var ran, within int
			r.defMethod(r.global, "post", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
				walking = true
				rt.DebugPost(func() {
					ran++
					called := rt.atCall // by the script, unless a built-in is under way
					for i := range rt.frameDepth {
						called = called && rt.frameAt(i).native == ""
					}
					if walking && !called {
						within++
					}
					collectBelow(rt, rt.heap.CollectMajor)
				})
				rt.fillCalls(100) // the walk itself comes to the check
				return Undefined, nil
			})
			r.defMethod(r.global, "posted", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
				walking = false
				return Undefined, nil
			})
			run(setup)
			v := run("post(); var got = " + walk.src + "; posted(); for (var i = 0; i < 5000; i++); String(got)")
			if got := r.strGo(v.String()); got != walk.want {
				t.Errorf("%s, want %s", got, walk.want)
			}
			calls := strings.Contains(walk.src, "=>") // which runs script in the walk
			if ran != 1 || within != 0 && !calls {
				t.Errorf("the work ran %d times, %d within the walk", ran, within)
			}
		})
	}
}

// TestDebuggerWorkWaitsForTheFrame posts a debugger's work for the check of each call
// that a built-in makes of a function with an array of its arguments, which has them
// once its frame is made and nothing before: the work, which collects, waits for that.
func TestDebuggerWorkWaitsForTheFrame(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, setup, call string }{
		{"rest", `var p = new Proxy({}, { get(...a) { return a[1] } })`, `"a" + (p[1e6 + i] - 1e6)`},
		{"arguments", `var p = new Proxy({}, { get() { return arguments[1] } })`, `"a" + (p[1e6 + i] - 1e6)`},
		{"has", `var k, p = new Proxy({}, { has(...a) { k = a[1]; return true } })`, `(1e6 + i in p, "a" + (k - 1e6))`},
		{"define", `var d, p = new Proxy({}, { defineProperty(...a) { d = a[2]; return true } })`, `(Reflect.defineProperty(p, "x", { value: "a" + i }), d.value)`},
		{"apply", `var p = new Proxy(() => 0, { apply(...a) { return a[2] } })`, `p("a" + i, i)[0]`},
		{"construct", `var p = new Proxy(class {}, { construct(...a) { return a[1] } })`, `new p("a" + i, i)[0]`},
		{"derived", `class B { constructor(...a) { this.a = a } } class D extends B {} var p = new Proxy(D, {})`, `new p("a" + i).a[0]`},
		{"replace", `var f = (...a) => a[0]`, `("a" + i).replace(/a\d+/, f)`},
		{"split", `class R extends RegExp { constructor(...a) { super(...a); this.f = a[1] } } var x = new R("b", "g")`, `(x[Symbol.split]("abc"), "a" + i)`},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{Debug: true, test: &testConfig{noStackScan: true, heapChecks: &heap.Checks{Poison: true}}})
			ran := 0
			r.defMethod(r.global, "post", 0, func(rt *Runtime, _ Value, args []Value) (Value, error) {
				rt.DebugPost(func() { ran++; collectBelow(rt, rt.heap.CollectMajor) })
				rt.fillCalls(int(args[0].Number()))
				return Undefined, nil
			})
			v, err := r.Run(compileForTest(t, c.setup+`; var bad = [];
				for (var i = 0; i < 400; i++) { post(1 + i % 8); var got = `+c.call+`; if (got !== "a" + i) bad.push(i + ": " + got) }
				bad.length + " " + bad.slice(0, 3)`))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != "0 " {
				t.Errorf("wrong %s", got)
			}
			if ran < 300 {
				t.Errorf("the work ran %d times", ran)
			}
		})
	}
}
