package vm

import (
	"strings"
	"testing"
)

// TestDebuggerWorkWaitsForTheScript posts a debugger's work as a built-in goes over
// many values by itself, some of which nothing but a list of Go's has. The work, which
// may run a script and collect, is not run in the walk, but once the script goes on.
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
					if walking {
						within++
					}
					rt.heap.CollectMajor()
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
