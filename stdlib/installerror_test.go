package stdlib_test

import (
	"errors"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/vm"
	"github.com/go-quickjs/go-quickjs/stdlib"
)

// TestErrorOfAnInstallIsHeld installs each part of the library where a script has had
// one of the globals throw that it is made with: what comes back is an *Error, whose
// value is there collections later.
func TestErrorOfAnInstallIsHeld(t *testing.T) {
	t.Parallel()
	installs := map[string]func(rt *quickjs.Runtime) error{
		"Compression": stdlib.Compression, "NodeModules": stdlib.NodeModules, "Path": stdlib.Path, "Streams": stdlib.Streams, "VM": stdlib.VM,
		"Console":   func(rt *quickjs.Runtime) error { return stdlib.Console(rt, nil, nil) },
		"Crypto":    func(rt *quickjs.Runtime) error { return stdlib.Crypto(rt, nil) },
		"Names":     func(rt *quickjs.Runtime) error { return stdlib.Names(rt, &stdlib.DNS{}) },
		"Commands":  func(rt *quickjs.Runtime) error { return stdlib.Commands(rt, &stdlib.Run{}) },
		"Extras":    func(rt *quickjs.Runtime) error { return stdlib.Extras(rt, false) },
		"Network":   func(rt *quickjs.Runtime) error { return stdlib.Network(rt, &stdlib.Fetch{}) },
		"Files":     func(rt *quickjs.Runtime) error { return stdlib.Files(rt, &stdlib.FS{}) },
		"System":    func(rt *quickjs.Runtime) error { return stdlib.System(rt, &stdlib.OSInfo{}) },
		"Processes": func(rt *quickjs.Runtime) error { return stdlib.Processes(rt, &stdlib.Process{}) },
		"Servers":   func(rt *quickjs.Runtime) error { return stdlib.Servers(rt, &stdlib.Serve{}) },
		"Timers":    func(rt *quickjs.Runtime) error { return stdlib.Timers(rt, stdlib.NewLoop(rt)) },
		"WebAPIs":   func(rt *quickjs.Runtime) error { return stdlib.WebAPIs(rt, nil) },
		"Sockets":   func(rt *quickjs.Runtime) error { return stdlib.Sockets(rt, &stdlib.WebSockets{}) },
		"Install":   func(rt *quickjs.Runtime) error { return stdlib.Install(rt, stdlib.Config{}) },
	}
	threw := map[string]bool{}
	for name, install := range installs {
		for _, global := range []string{"ArrayBuffer", "Reflect", "Symbol", "DataView", "Object", "Promise"} {
			rt := quickjs.New()
			defer rt.Close()
			if _, err := rt.Eval(`Object.defineProperty(globalThis, "` + global + `", { get() { throw { code: "c" + 7 } } })
				function churn() { let a; for (let i = 0; i < 9; i++) a = [{ i }, "s" + i]; return a.length }`); err != nil {
				t.Fatal(err)
			}
			apitest.Heap(rt).SetChecks(heap.Checks{Stress: heap.StressMajor, Poison: true})
			err := install(rt)
			var raw *vm.Thrown
			var js *quickjs.Error
			switch {
			case errors.As(err, &raw):
				t.Errorf("%s without %s: an error with the engine's own exception, which nothing holds", name, global)
			case errors.As(err, &js):
				if _, err := rt.Eval("churn()"); err != nil {
					t.Fatal(err)
				}
				if msg, err := js.Value().Get("message"); err == nil && msg.IsString() {
					continue // the library's own, for a part that asks for another
				}
				threw[name] = true
				if code, err := js.Value().Get("code"); err != nil || code.String() != "c7" {
					t.Errorf("%s without %s: the value's code is %v, %v", name, global, code, err)
				}
			}
		}
	}
	for _, name := range []string{"Compression", "Console", "Crypto", "Network", "NodeModules", "WebAPIs", "Install"} {
		if !threw[name] {
			t.Errorf("%s returned no exception", name)
		}
	}
}
