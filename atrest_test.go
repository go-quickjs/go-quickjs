package quickjs_test

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/memstat"
)

// asInAHost has a child of a test run as a host's process does, where the tests have marks
// held open, collections forced or what died written over: how often Go's cycles come, and
// what they let go of, is another question, and those make each child take many times as long.
var asInAHost = []string{"QJS_GC_STRESS=", "QJS_HEAP_POISON=", "QJS_GC_IDLE=", "QJS_GC_STEPS="}

// TestRestOverTheLimit: in a process that has more memory of its own than its memory limit,
// and where nobody works, Go's cycles come to an end, as they do in a program without an
// engine. Over its limit Go begins a cycle with the next piece of memory that is taken, so
// that whatever is made as each cycle ends begins the next: thousands came in a second,
// for as long as the process was there.
func TestRestOverTheLimit(t *testing.T) {
	t.Parallel()
	const child = "QUICKJS_TEST_REST_OVER"
	if n := os.Getenv(child); n != "" {
		var runtimes int
		if _, err := fmt.Sscan(n, &runtimes); err != nil {
			t.Fatal(err)
		}
		restOverTheLimit(t, runtimes)
		return
	}
	for _, c := range []struct {
		gogc, procs string
		runtimes    int
	}{{"off", "4", 1}, {"off", "1", 6}, {"100", "4", 6}, {"100", "1", 1}} {
		t.Run(fmt.Sprintf("GOGC=%s/%s CPUs/%d runtimes", c.gogc, c.procs, c.runtimes), func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command(os.Args[0], "-test.run=^TestRestOverTheLimit$", "-test.count=1", "-test.v")
			cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%d", child, c.runtimes), "GOGC="+c.gogc, "GOMAXPROCS="+c.procs, "GOMEMLIMIT=48MiB")
			cmd.Env = append(cmd.Env, asInAHost...)
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), "cycles at rest") {
				t.Fatalf("%v\n%s", err, out)
			}
			t.Logf("%s", out)
		})
	}
}

func restOverTheLimit(t *testing.T, runtimes int) {
	own := make([]byte, 64<<20)
	for i := 0; i < len(own); i += 4096 {
		own[i] = 1
	}
	count := []metrics.Sample{{Name: "/gc/cycles/total:gc-cycles"}}
	cycles := func() uint64 {
		metrics.Read(count)
		return count[0].Value.Uint64()
	}
	// Each has code that is compiled, values of the host's and some that it has let go of,
	// beside as many that are closed and that are let go of as they are.
	open := func() (*quickjs.Runtime, quickjs.Value) {
		rt := quickjs.New(quickjs.WithJIT())
		v, err := rt.Eval(`
			function f(a, b) { return { a, b: [b] } }
			let kept = []
			for (let i = 0; i < 3000; i++) kept.push(f(i, "x" + i))
			for (let i = 0; i < 3000; i++) kept[i] = f(i, i)
			kept`)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rt.Eval(`f`); err != nil {
			t.Fatal(err)
		}
		return rt, v
	}
	var all []*quickjs.Runtime
	var values []quickjs.Value
	for range runtimes {
		closed, _ := open()
		closed.Close()
		open()
		rt, v := open()
		all, values = append(all, rt), append(values, v)
	}
	time.Sleep(time.Second)
	// The engine has what comes of it done within the first of these, where the CPUs are not
	// taken, and what its clocks have it do after is done once.
	const most = 10
	var n uint64
	for range 20 {
		was := cycles()
		time.Sleep(time.Second)
		if n = cycles() - was; n <= most {
			break
		}
	}
	fmt.Println(n, "cycles at rest, in a second")
	if n > most {
		t.Errorf("%d cycles in a second of a process at rest, want at most %d", n, most)
	}
	runtime.KeepAlive(own)
	runtime.KeepAlive(values)
	for _, rt := range all {
		rt.Close()
	}
}

// TestFinalizerThatBlocks: Go runs all of a process's finalizers on one goroutine. Where one
// of a host's never returns, what the host drops is given back all the same, be it a
// runtime's values, also of one that nobody calls any more, or a runtime that it has not
// closed.
func TestFinalizerThatBlocks(t *testing.T) {
	// Serial: forces collections, in a process of its own.
	const child = "QUICKJS_TEST_FINALIZER_BLOCKS"
	if os.Getenv(child) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestFinalizerThatBlocks$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), child+"=1", "GOGC=100", "GOMEMLIMIT=off")
		cmd.Env = append(cmd.Env, asInAHost...)
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "--- PASS: TestFinalizerThatBlocks") {
			t.Fatalf("%v\n%s", err, out)
		}
		t.Logf("%s", out)
		return
	}
	// until forces cycles until done is closed: one may find what it waits for alive still, by
	// a word that a register or the stack has left.
	until := func(done chan struct{}) {
		for {
			runtime.GC()
			select {
			case <-done:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	// cycle forces one, and waits until Go has run its cleanups.
	cycle := func() {
		ended := make(chan struct{})
		runtime.AddCleanup(new([4]uint64), func(ended chan struct{}) { close(ended) }, ended)
		until(ended)
	}
	blocks := make(chan struct{})
	runtime.SetFinalizer(&struct{ p *int }{}, func(*struct{ p *int }) { close(blocks); select {} })
	until(blocks)
	const graph = `(() => { let a = []; for (let i = 0; i < 10000; i++) a.push({ i, s: "x" + i }); return a })()`
	rt := quickjs.New(quickjs.WithJIT())
	defer rt.Close()
	inUse := func() uint64 {
		r := hostaccess.VM(rt)
		r.BeginUse()
		defer r.EndUse()
		return r.Heap().MemoryStats().OccupiedLineBytes
	}
	// The runtime's clock is the test's: a look is made here as soon as it is asked for, and
	// once the host has left the runtime alone only one that waits a second, as the end of a
	// cycle asks for where it has found values dropped.
	var left atomic.Bool
	looks := make(chan func(), 100)
	hostaccess.VM(rt).IdleClock(func(d time.Duration, look func()) {
		if !left.Load() || d <= time.Second {
			looks <- look
		}
	}, false)
	look := func() (n int) {
		for ; len(looks) != 0; n++ {
			(<-looks)()
		}
		return n
	}
	kept := make([]quickjs.Value, 60)
	for i := range kept {
		var err error
		if kept[i], err = rt.Eval(graph); err != nil {
			t.Fatal(err)
		}
	}
	look()
	left.Store(true)
	was, now := inUse(), uint64(0)
	clear(kept)
	// What is asked for as a cycle ends is made on a goroutine: so the wait grows, and no clock
	// ends it.
	for n := 0; ; n++ {
		cycle()
		time.Sleep(min(time.Millisecond<<min(n, 10), 200*time.Millisecond))
		if look() == 0 && n < 60 {
			continue
		}
		if now = inUse(); now <= was/4 {
			break
		}
		if n >= 60 {
			t.Errorf("a runtime that nobody calls has %d MB in use %d cycles after its values were dropped, %d before", now>>20, n, was>>20)
			break
		}
	}
	most := func(what string, n, mb int, drop func()) {
		for i := range n {
			if drop(); i%25 == 0 {
				cycle() // Go's own come late where the CPUs are taken
			}
		}
		if peak := int(memstat.PeakRSS() >> 20); peak > mb {
			t.Errorf("%d MB at the peak of %d %s dropped one by one, want at most %d", peak, n, what, mb)
		} else {
			t.Logf("%d MB at the peak of %d %s", peak, n, what)
		}
	}
	most("values", 500, 400, func() {
		if _, err := rt.Eval(graph); err != nil {
			t.Fatal(err)
		}
	})
	most("runtimes", 300, 400, func() {
		if _, err := quickjs.New(quickjs.WithJIT()).Eval("globalThis.a = " + graph); err != nil {
			t.Fatal(err)
		}
	})
}
