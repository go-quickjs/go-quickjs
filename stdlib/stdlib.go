package stdlib

import (
	"errors"
	"io"
	"sync/atomic"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// Config says which capabilities a runtime is given and on what terms.
//
// The zero value installs the things that reach nothing outside the process:
// the console has nowhere to write, and that is all. Everything that can touch
// the world -- a filesystem, the network, the environment -- is a field a host
// has to fill in, so that reading the call says what the script can do.
type Config struct {
	// Stdout and Stderr are where the console writes. Nil discards.
	Stdout, Stderr io.Writer

	// Loop runs timers and the work that finishes on other goroutines. Without
	// one there are no timers, and the promise APIs settle before they return.
	Loop *Loop

	// FS gives the script a filesystem, confined to a root if the host says so.
	// Nil means none: the fs module is not installed at all.
	FS *FS

	// Process describes the process the script thinks it is running in. Nil
	// installs nothing.
	Process *Process

	// OS describes the machine. Nil installs nothing.
	OS *OSInfo

	// Fetch gives the script the network. Nil means none -- though Headers,
	// Request and Response are installed either way, since they are data and
	// a server is written in terms of them.
	Fetch *Fetch

	// DNS lets the script look names up: the dns and dns/promises modules.
	// Asking about a name reaches the network, and tells whoever answers for
	// it what was asked. Nil means none.
	DNS *DNS

	// Run lets the script start programs, which is the largest capability
	// there is: a program can do anything the user can. Nil means none.
	Run *Run

	// Serve lets the script listen for HTTP requests, which is the other half
	// of network access and not the same half. Nil means none.
	Serve *Serve

	// Sockets gives the script WebSocket, and the means to accept one where
	// Serve is set too. Nil means none.
	Sockets *WebSockets

	// Random is where crypto draws its entropy from, both the web's and the
	// crypto module's. Nil uses the system source, which is what a program
	// wants and a test may not.
	//
	// It is host code that answers with bytes and does nothing else: it must
	// never run script or call into the runtime in any other way. The engine
	// calls it in the middle of a built-in and promises nothing about script
	// run from it.
	Random io.Reader

	// WindowsPaths makes the path module path.win32, as node's is on
	// Windows, for a host whose script sees the machine's own paths there --
	// process.cwd(), the files it is given -- rather than paths of its own,
	// and url's pathToFileURL and fileURLToPath take Windows paths unless
	// told otherwise. Without it path is path.posix, whatever the host runs
	// on; both are there either way, as path.posix and path.win32.
	WindowsPaths bool

	// NoWebAPIs leaves out the things a browser has and a language does not --
	// URL, TextEncoder, TextDecoder, structuredClone, performance, crypto,
	// atob, btoa -- and the node modules that need no capability either:
	// events, util, assert, buffer, crypto, zlib and the web's streams. All of
	// it is pure computation, and all of it is installed by default.
	NoWebAPIs bool

	// Workers lets the script start workers, runtimes of its own that run
	// alongside it, each installed with this same Config. Nil means none:
	// node:worker_threads is there, but its Worker refuses to start. Workers
	// need a Loop and the web APIs.
	Workers *Workers

	// worker is set in the Config a worker's runtime is installed with.
	worker *workerContext
	// running counts the workers running, against Workers.Max: Install
	// makes it for a runtime, and a worker's Config, a copy of its
	// parent's, shares it, so that the workers a worker starts count too.
	running *atomic.Int64
}

// usable is why rt runs nothing, that it is closed or that New had no memory for
// it, and nil where it runs: what is installed in it asks this first, as a
// value of such a runtime only says that it is closed.
func usable(rt *quickjs.Runtime) error { return rt.ReserveMemory(0) }

// Install gives a runtime everything the configuration asks for.
//
// A host that wants one thing calls the one function for it; this is for the
// host that wants a familiar environment and has decided what that should
// include:
//
//	loop := stdlib.NewLoop(rt)
//	err := stdlib.Install(rt, stdlib.Config{
//	    Stdout:  os.Stdout,
//	    Stderr:  os.Stderr,
//	    Loop:    loop,
//	    FS:      &stdlib.FS{Root: "/srv/data", ReadOnly: true},
//	    Process: &stdlib.Process{Args: os.Args},
//	})
func Install(rt *quickjs.Runtime, cfg Config) error {
	if err := usable(rt); err != nil {
		return err
	}
	if cfg.Workers != nil {
		if cfg.Loop == nil {
			return errNoLoop
		}
		if cfg.NoWebAPIs {
			return errors.New("stdlib: Workers needs the web APIs")
		}
		// The console and process.stdout are written to from the workers'
		// goroutines too.
		cfg.shareWriters()
		if cfg.running == nil {
			cfg.running = new(atomic.Int64)
		}
	}
	if err := Console(rt, cfg.Stdout, cfg.Stderr); err != nil {
		return err
	}
	if cfg.Loop != nil {
		if err := Timers(rt, cfg.Loop); err != nil {
			return err
		}
	}
	makePath, err := pathMaker(rt)
	if err != nil {
		return err
	}
	if !cfg.NoWebAPIs {
		m, err := webAPIs(rt, cfg.Random, cfg.Loop)
		if err != nil {
			return err
		}
		// The node modules that need no capability go with them: an
		// EventEmitter is a list of functions and a Buffer is bytes.
		events, err := nodeModules(rt)
		if err != nil {
			return err
		}
		if cfg.worker != nil {
			cfg.worker.m = m
			m.halted = cfg.worker.ctx
		}
		// Workers are started from worker_threads, which is there whether
		// or not the script may start one: the rest of it is messaging.
		if err := installWorkers(rt, cfg, m, events); err != nil {
			return err
		}
		// Hashing is arithmetic too, and it comes after the web APIs because
		// it hands the same randomness and the same subtle back.
		if err := Crypto(rt, cfg.Random); err != nil {
			return err
		}
		// A stream reaches nothing by itself, only what is plugged into
		// either end of it.
		if err := Streams(rt); err != nil {
			return err
		}
		// Compressing reads bytes and writes bytes, and the stream form of it
		// needs the streams above.
		if err := Compression(rt); err != nil {
			return err
		}
		// And the smaller modules, which are mostly what is already here
		// under the names node gives it.
		if err := installExtras(rt, makePath, cfg.Loop != nil, cfg.WindowsPaths); err != nil {
			return err
		}
		// A context is a realm of the runtime, and reaches nothing the code
		// running in it is not handed.
		if err := VM(rt); err != nil {
			return err
		}
	}
	if err := installPath(rt, makePath, cfg.WindowsPaths); err != nil {
		return err
	}
	if cfg.FS != nil {
		if cfg.FS.Loop == nil {
			cfg.FS.Loop = cfg.Loop
		}
		if err := Files(rt, cfg.FS); err != nil {
			return err
		}
	}
	if cfg.Process != nil {
		// process.stdout and the console write to the same places unless the
		// host has said otherwise: they are the same two streams.
		if cfg.Process.Stdout == nil {
			cfg.Process.Stdout = cfg.Stdout
		}
		if cfg.Process.Stderr == nil {
			cfg.Process.Stderr = cfg.Stderr
		}
		if err := processes(rt, cfg.Process, cfg.Loop); err != nil {
			return err
		}
	}
	if cfg.OS != nil {
		if err := System(rt, cfg.OS); err != nil {
			return err
		}
	}
	if cfg.Fetch != nil {
		if cfg.Fetch.Loop == nil {
			cfg.Fetch.Loop = cfg.Loop
		}
		if err := Network(rt, cfg.Fetch); err != nil {
			return err
		}
	} else if !cfg.NoWebAPIs {
		// Headers, Request and Response are data rather than access, and a
		// runtime that serves needs them whether or not it may fetch.
		if err := Network(rt, nil); err != nil {
			return err
		}
	}
	if cfg.DNS != nil {
		if cfg.DNS.Loop == nil {
			cfg.DNS.Loop = cfg.Loop
		}
		if err := Names(rt, cfg.DNS); err != nil {
			return err
		}
	}
	if cfg.Serve != nil {
		if cfg.Serve.Loop == nil {
			cfg.Serve.Loop = cfg.Loop
		}
		if err := Servers(rt, cfg.Serve); err != nil {
			return err
		}
	}
	if cfg.Sockets != nil {
		if cfg.Sockets.Loop == nil {
			cfg.Sockets.Loop = cfg.Loop
		}
		// A socket is accepted on the server the same configuration set up,
		// which is the only one there is to accept it on.
		if cfg.Sockets.Serve == nil {
			cfg.Sockets.Serve = cfg.Serve
		}
		if err := Sockets(rt, cfg.Sockets); err != nil {
			return err
		}
	}
	if cfg.Run != nil {
		if cfg.Run.Loop == nil {
			cfg.Run.Loop = cfg.Loop
		}
		if err := Commands(rt, cfg.Run); err != nil {
			return err
		}
	}
	return nil
}
