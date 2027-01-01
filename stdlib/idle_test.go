package stdlib_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/stdlib"
)

// TestLibraryBesideACollection installs all of the library and runs a script that
// uses it in a loop while the runtime is collected without pause on other
// goroutines, as an idle one is every now and then. The race detector finds a use
// of the runtime that does not have it to itself (vm.Runtime's EnterEntry,
// BeginUse).
func TestLibraryBesideACollection(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	hostaccess.VM(rt).IdleClock(func(_ time.Duration, f func()) { go f() }, true)
	loop := stdlib.NewLoop(rt)
	if err := stdlib.Install(rt, stdlib.Config{
		Stdout: io.Discard, Stderr: io.Discard, Loop: loop, FS: &stdlib.FS{Root: t.TempDir()},
		Workers: &stdlib.Workers{},
	}); err != nil {
		t.Fatal(err)
	}
	if err := rt.Set("host", map[string]any{"bytes": rt.NewBytes([]byte("bytes"))}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Eval(`
		var done = 0;
		(async () => {
			for (let i = 0; i < 5; i++) {
				await new Promise(go => setTimeout(go, 2));
				const text = new TextDecoder().decode(new TextEncoder().encode("é" + i));
				const { port1, port2 } = new MessageChannel();
				const heard = new Promise(go => port2.onmessage = e => { go(e.data); port2.close() });
				port1.postMessage({ i, text, big: 5n, m: new Map([[1, [2]]]) });
				const got = await heard;
				if (got.text !== "é" + i) throw new Error(got.text);
				structuredClone(got);
				new URL("http://a.b/c?d=" + i).searchParams.get("d");
				console.log("%o", got);
				const r = new Response(new Blob([text, new Uint8Array(3)]));
				if ((await r.arrayBuffer()).byteLength !== text.length + 4) throw new Error("length");
				crypto.getRandomValues(new Uint8Array(8));
				await crypto.subtle.digest("SHA-256", new Uint8Array(100));
				done++;
			}
		})()`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := loop.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if v, err := rt.Get("done"); err != nil || v.Int() != 5 {
		t.Errorf("done %v, %v; want 5", v, err)
	}
}

// A loop that waits is told of a panic of the collection made meanwhile: its Run returns
// it, as it does one of a callback's.
func TestIdlePanicEndsALoop(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	l := stdlib.NewLoop(rt)
	if err := stdlib.Install(rt, stdlib.Config{Loop: l}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Eval("setTimeout(() => {}, 1e8)"); err != nil {
		t.Fatal(err)
	}
	v := hostaccess.VM(rt)
	v.BeginUse() // or it may be collected meanwhile, as one that nobody has
	v.Heap().RegisterWeakSweeper(func(bool, func(heap.Ref) bool) { panic("a fault of the collector's") })
	v.IdleClock(func(_ time.Duration, f func()) { time.AfterFunc(20*time.Millisecond, f) }, true)
	v.EndUse()
	if err := l.Run(t.Context()); !errors.Is(err, quickjs.ErrInternal) || !strings.Contains(err.Error(), "a fault of the collector's") {
		t.Errorf("the loop ends with %v", err)
	}
}
