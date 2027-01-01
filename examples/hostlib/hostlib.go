// Package hostlib is a small standard library built outside go-quickjs's own
// module, on its public API alone: a console, a function that makes bytes, one
// whose answer comes later, and a module that exports both. docs/hosting.md, "A
// standard library of your own", goes through it.
package hostlib

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// Config is what a runtime is given. What is not set is not there.
type Config struct {
	// Out is where console.log writes. Nil discards what is written.
	Out io.Writer
	// Read is what readFile reads with, on a goroutine of its own: it gives the
	// bytes away and keeps no slice of them.
	Read func(ctx context.Context, name string) ([]byte, error)
}

// consoleJS is a function that makes the console out of the host's function. It
// is an argument and no global, so that no script gets at it.
//
// The library's scripts are compiled once, for every runtime of the process, and
// WithoutDebugger, so that whoever debugs a program sees that program alone.
var consoleJS = must(quickjs.Compile("<hostlib:console>", `(function (write) {
	"use strict";
	const show = v => typeof v === "string" ? v
		: v instanceof Error ? String(v)
		: typeof v === "object" && v !== null ? JSON.stringify(v)
		: String(v);
	return { log(...args) { write(args.map(show).join(" ")); } };
})`, quickjs.WithoutDebugger()))

func must(p *quickjs.Program, err error) *quickjs.Program {
	if err != nil {
		panic(err)
	}
	return p
}

// Install gives rt the library: the global console, and the module "hostlib",
// with repeat and, if cfg.Read is set, readFile.
func Install(rt *quickjs.Runtime, cfg Config) error {
	// A runtime that is closed, or that New had no memory for, says so here.
	if err := rt.ReserveMemory(0); err != nil {
		return err
	}
	out := cfg.Out
	if out == nil {
		out = io.Discard
	}
	make, err := rt.RunProgram(consoleJS)
	if err != nil {
		return err
	}
	console, err := make.Call(func(line string) error {
		_, err := fmt.Fprintln(out, line)
		return err
	})
	if err != nil {
		return err
	}
	if err := rt.Set("console", console); err != nil {
		return err
	}
	exports := map[string]any{"repeat": repeat}
	if cfg.Read != nil {
		exports["readFile"] = func(rt *quickjs.Runtime, name string) quickjs.Value {
			return readFile(rt, cfg, name)
		}
	}
	return rt.SetModule("hostlib", exports)
}

// repeat is repeat(bytes, n): a new Uint8Array with n copies of the bytes.
func repeat(rt *quickjs.Runtime, v quickjs.Value, n int) (quickjs.Value, error) {
	defer v.Release() // its bytes are read here alone
	b, ok := v.Bytes()
	if !ok {
		return quickjs.Value{}, rt.ThrowTypeError("repeat takes an ArrayBuffer or a view of one")
	}
	if n < 0 || len(b) > 0 && n > math.MaxInt/len(b) {
		return quickjs.Value{}, rt.ThrowRangeError("repeat cannot make %d copies", n)
	}
	// The script chose the size: the limit is asked before the bytes are made.
	if err := rt.ReserveMemory(int64(len(b) * n)); err != nil {
		return quickjs.Value{}, err
	}
	return quickjs.NewTypedArray(rt, bytes.Repeat(b, n), quickjs.TransferMemory)
}

// readFile is readFile(name): a promise for a Uint8Array of the file's bytes.
func readFile(rt *quickjs.Runtime, cfg Config, name string) quickjs.Value {
	p := rt.NewPromise()
	work := rt.StartAsyncWork() // Run goes on until it is complete
	ctx := rt.Context()         // which ends as the runtime is closed
	go func() {
		b, err := cfg.Read(ctx, name)
		work.Complete(func(closed error) { // on the runtime's goroutine again
			if closed != nil {
				return
			}
			if err != nil {
				p.RejectError(err)
				return
			}
			v, err := quickjs.NewTypedArray(rt, b, quickjs.TransferMemory)
			if err != nil {
				p.RejectError(err)
				return
			}
			p.Resolve(v)
		})
	}()
	return p.Value()
}

// Run is the event loop: it runs what the script has left to do until nothing
// is, or ctx ends.
func Run(ctx context.Context, rt *quickjs.Runtime) error {
	for rt.Busy() {
		select {
		case <-rt.Wake():
			if err := rt.RunJobsContext(ctx); err != nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
