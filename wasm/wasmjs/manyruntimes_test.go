//go:build quickjs_wasm

package wasmjs_test

import (
	"fmt"
	"sync"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/stdlib"
	"github.com/go-quickjs/go-quickjs/wasm/wasmjs"
)

// TestInstallInManyRuntimes checks that installing WebAssembly in many
// runtimes at once, each of which has met other names before, leaves each
// one's script what it had, and that each works: the global of a script's
// own keeps its value and is listed; a .wasm module is imported; the first
// error a stack overflow throws, before or after the installation, goes
// through a catch_all as the RangeError it is; and an exported function
// given a property of a script's is an exported function still. Under the
// race detector it fails if the runtimes share a key one of them writes,
// where no test run before it in the process has a runtime use it.
func TestInstallInManyRuntimes(t *testing.T) {
	t.Parallel()
	// (module (import "m" "f" (func $f)) (func (export "run")
	//   (block $h (try_table (catch_all $h) call $f))))
	catchAll := watBytes(t, `(module (import "m" "f" (func $f)) (func (export "run")
		(block $h (try_table (catch_all $h) call $f))))`)
	seven := string(moduleBytes(
		[]byte{1, 1, 0x60, 0, 1, 0x7f},
		[]byte{3, 1, 0},
		[]byte{7, 1, 3, 'r', 'u', 'n', 0, 0},
		[]byte{10, 1, 4, 0, 0x41, 7, 0x0b}))
	const overflow = `(() => { const d = () => 1 + d(); try { d() } catch (e) { globalThis.first = e } })()`
	src := `
		globalThis.out = [];
		out.push(typeof config, JSON.stringify(config), Object.keys(globalThis).includes("config"));
		out.push(Object.keys(globalThis).filter(k => /^own\d+$/.test(k) && k === "own" + globalThis[k]).length);
		const {run} = new WebAssembly.Instance(new WebAssembly.Module(` + catchAll + `), {m: {f() { throw first }}}).exports;
		try { run(); out.push("caught") } catch (e) { out.push(e === first, e.name) }
		const table = new WebAssembly.Table({element: "anyfunc", initial: 1});
		run.config = "mine";
		for (let i = 0; i < own; i++) run["own" + i] = i;
		table.set(0, run);
		out.push(table.get(0) === run, run.config, Object.keys(run).length === own + 1, seven);
		out = out.join()`
	const runtimes = 8
	var wg, ready sync.WaitGroup
	ready.Add(runtimes)
	for k := range runtimes {
		wg.Go(func() {
			rt := quickjs.New()
			defer rt.Close()
			_, err := rt.Eval(fmt.Sprintf(`var own = %d; for (let i = 0; i < own; i++) globalThis["own" + i] = i;
				globalThis.config = {user: "ann"}`, 5*k))
			ready.Done()
			ready.Wait()
			if err != nil {
				t.Error(err)
				return
			}
			install := func() error { return wasmjs.Install(rt) }
			throw := func() error { _, err := rt.Eval(overflow); return err }
			steps := []func() error{install, throw}
			switch k % 4 {
			case 1:
				steps = []func() error{throw, install}
			case 2:
				steps = []func() error{func() error { return stdlib.Install(rt, stdlib.Config{}) }, install, throw}
			}
			for _, f := range steps {
				if err := f(); err != nil {
					t.Errorf("runtime %d: %v", k, err)
					return
				}
			}
			rt.SetModuleLoader(func(s, _ string) (string, string, error) { return seven, s, nil })
			if _, err := rt.EvalModule("main", `import { run } from "seven.wasm"; globalThis.seven = run()`); err != nil {
				t.Errorf("runtime %d: the import of a .wasm: %v", k, err)
				return
			}
			if _, err := rt.Eval(src); err != nil {
				t.Errorf("runtime %d: %v", k, err)
				return
			}
			v, err := rt.Eval(`out`)
			want := fmt.Sprintf(`object,{"user":"ann"},true,%d,true,RangeError,true,mine,true,7`, 5*k)
			if err != nil || v.String() != want {
				t.Errorf("runtime %d: %v, %v\nwant %s", k, v, err, want)
			}
		})
	}
	wg.Wait()
}
