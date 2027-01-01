package quickjs_test

import (
	"errors"
	"io"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/stdlib"
)

// TestInstallWhereThereIsNoHeap has the standard library install what it has
// into a runtime that New had no memory for: each says so, and none faults.
func TestInstallWhereThereIsNoHeap(t *testing.T) {
	t.Parallel()
	refused := errors.New("the system refuses")
	rt := quickjs.New(quickjs.WithNoHeapForTest(refused))
	defer rt.Close()
	loop := stdlib.NewLoop(rt)
	defer loop.Close()
	for name, err := range map[string]error{
		"Install":     stdlib.Install(rt, stdlib.Config{Stdout: io.Discard, Loop: loop}),
		"Compression": stdlib.Compression(rt),
		"Console":     stdlib.Console(rt, io.Discard, io.Discard),
		"Crypto":      stdlib.Crypto(rt, nil),
		"Names":       stdlib.Names(rt, &stdlib.DNS{}),
		"Commands":    stdlib.Commands(rt, &stdlib.Run{}),
		"Extras":      stdlib.Extras(rt, true),
		"Network":     stdlib.Network(rt, &stdlib.Fetch{}),
		"Files":       stdlib.Files(rt, &stdlib.FS{}),
		"NodeModules": stdlib.NodeModules(rt),
		"System":      stdlib.System(rt, &stdlib.OSInfo{}),
		"Path":        stdlib.Path(rt),
		"Processes":   stdlib.Processes(rt, &stdlib.Process{}),
		"Servers":     stdlib.Servers(rt, &stdlib.Serve{}),
		"Streams":     stdlib.Streams(rt),
		"Timers":      stdlib.Timers(rt, loop),
		"VM":          stdlib.VM(rt),
		"WebAPIs":     stdlib.WebAPIs(rt, nil),
		"Sockets":     stdlib.Sockets(rt, &stdlib.WebSockets{}),
		"Loop.Run":    loop.Run(rt.Context()),
	} {
		if !errors.Is(err, quickjs.ErrMemoryLimit) || !errors.Is(err, refused) {
			t.Errorf("%s: %v, want an ErrMemoryLimit that wraps %q", name, err, refused)
		}
	}
	if code, ok := stdlib.ExitCode(rt); ok {
		t.Errorf("ExitCode is %d, want none", code)
	}
}
