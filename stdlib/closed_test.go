package stdlib_test

import (
	"errors"
	"io"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/stdlib"
)

// TestInstallOnAClosedRuntime: each function that installs something says that
// the runtime is closed, and changes nothing.
func TestInstallOnAClosedRuntime(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	rt.Close()
	loop := stdlib.NewLoop(rt)
	for name, f := range map[string]func() error{
		"Install":     func() error { return stdlib.Install(rt, stdlib.Config{Stdout: io.Discard, Loop: loop}) },
		"Compression": func() error { return stdlib.Compression(rt) },
		"Console":     func() error { return stdlib.Console(rt, io.Discard, io.Discard) },
		"Crypto":      func() error { return stdlib.Crypto(rt, nil) },
		"Names":       func() error { return stdlib.Names(rt, &stdlib.DNS{}) },
		"Commands":    func() error { return stdlib.Commands(rt, &stdlib.Run{}) },
		"Extras":      func() error { return stdlib.Extras(rt, true) },
		"Network":     func() error { return stdlib.Network(rt, &stdlib.Fetch{}) },
		"Files":       func() error { return stdlib.Files(rt, &stdlib.FS{}) },
		"NodeModules": func() error { return stdlib.NodeModules(rt) },
		"System":      func() error { return stdlib.System(rt, &stdlib.OSInfo{}) },
		"Path":        func() error { return stdlib.Path(rt) },
		"Processes":   func() error { return stdlib.Processes(rt, &stdlib.Process{}) },
		"Servers":     func() error { return stdlib.Servers(rt, &stdlib.Serve{}) },
		"Streams":     func() error { return stdlib.Streams(rt) },
		"Timers":      func() error { return stdlib.Timers(rt, loop) },
		"VM":          func() error { return stdlib.VM(rt) },
		"WebAPIs":     func() error { return stdlib.WebAPIs(rt, nil) },
		"Sockets":     func() error { return stdlib.Sockets(rt, &stdlib.WebSockets{}) },
	} {
		func() {
			defer func() {
				if p := recover(); p != nil {
					t.Errorf("%s panics: %v", name, p)
				}
			}()
			if err := f(); !errors.Is(err, quickjs.ErrClosed) {
				t.Errorf("%s: %v, want ErrClosed", name, err)
			}
		}()
	}
	if code, ok := stdlib.ExitCode(rt); ok {
		t.Errorf("ExitCode is %d, want none", code)
	}
}
