package quickjs_test

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
)

// collectedAllTheWhile has rt collected without pause on other goroutines, as an
// idle one is every now and then.
func collectedAllTheWhile(rt *quickjs.Runtime) {
	hostaccess.VM(rt).IdleClock(func(_ time.Duration, f func()) { go f() }, true)
}

// ownRuntime are the methods that one runtime is not asked for after others: they end it,
// give its value back, or take a module's name.
var ownRuntime = map[string]bool{
	"Runtime.AbortOn": true, "Runtime.EvalModule": true, "Runtime.EvalModuleContext": true, "Value.Release": true,
}

// TestEveryMethodBesideACollection calls every exported method from the runtime's
// goroutine while the runtime is collected again and again on others, with values
// whose use runs script and with plain ones. An idle runtime is collected so, and
// a method that reads what a collection writes, or writes what one reads, without
// having the runtime to itself (enterHost, BeginUse) is a race that the race
// detector finds here, and that finds a wrong object without it. Each host's runtime is
// asked for one method after the other, as making one costs more than most calls.
func TestEveryMethodBesideACollection(t *testing.T) {
	t.Parallel()
	hosts := []func(t *testing.T) *entryHost{}
	for v := range hostiles {
		hosts = append(hosts, func(t *testing.T) *entryHost { return newEntryHost(t, v, panics) })
	}
	for v := range plains {
		hosts = append(hosts, func(t *testing.T) *entryHost { return newPlainHost(t, v, panics) })
	}
	probe := newEntryHost(t, 0, panics)
	called := map[string]bool{}
	type method struct {
		typ, name string
		i         int
	}
	var methods []method
	for typ, rv := range probe.receivers(t) {
		for i := range rv.NumMethod() {
			name := typ + "." + rv.Type().Method(i).Name
			called[name] = true
			if name != "Runtime.Close" && notCalled[name] == "" {
				methods = append(methods, method{typ, name, i})
			}
		}
	}
	probe.rt.Close()
	// What changes how the runtime goes on comes after the rest.
	order := func(m method) string {
		if strings.HasPrefix(m.name, "Runtime.Set") {
			return "~" + m.name
		}
		return m.name
	}
	slices.SortFunc(methods, func(a, b method) int { return strings.Compare(order(a), order(b)) })
	for n, host := range hosts {
		t.Run(fmt.Sprint("host ", n), func(t *testing.T) {
			t.Parallel()
			var h *entryHost
			done := func() {
				if h != nil {
					h.rt.Close()
				}
				h = nil
			}
			defer done()
			for _, m := range methods {
				alone := ownRuntime[m.name]
				if alone {
					done()
				}
				if h == nil {
					h = host(t)
					h.armed = false // what it is asked for it does
					collectedAllTheWhile(h.rt)
				}
				rounds := 6
				switch m.name {
				case "Value.Keys", "Runtime.EvalModule", "Runtime.EvalModuleContext", "Value.Release":
					rounds = 1 // a module's name is taken once, and a value given back
				}
				for range rounds {
					for k, call := range h.calls(t, m.name, h.receivers(t)[m.typ].Method(m.i)) {
						if p := onGoroutine(func() { call() }); p != nil {
							t.Errorf("%s, call %d: %v", m.name, k, p)
						}
					}
					if h.rt.Context().Err() != nil {
						break
					}
				}
				if m.name != "Runtime.AbortOn" && h.rt.Context().Err() == nil {
					if v, err := h.rt.Eval("[1, 2, 3].join()"); err != nil || v.String() != "1,2,3" {
						t.Errorf("the runtime after %s gives %v, %v", m.name, v, err)
					}
				}
				if alone || h.rt.Context().Err() != nil {
					done()
				}
			}
		})
	}
	for _, name := range apitest.Calls(t, ".") {
		if !called[name] && notCalled[name] == "" {
			t.Errorf("%s is not called here", name)
		}
	}
}

// Values that the host has made and not used yet have roots between two calls, so
// that a collection there keeps them, and what they refer to.
func TestValuesOfTheHostsBesideACollection(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	collectedAllTheWhile(rt)
	for i := range 300 {
		o := rt.NewObject()
		a, err := rt.NewArray()
		if err != nil {
			t.Fatal(err)
		}
		s, err := rt.Eval(fmt.Sprintf("'text ' + %d + ' joined ' + %d", i, i))
		if err != nil {
			t.Fatal(err)
		}
		if err := o.Set("s", s); err != nil {
			t.Fatal(err)
		}
		if err := a.Set("0", o); err != nil {
			t.Fatal(err)
		}
		if err := rt.Set("held", a); err != nil {
			t.Fatal(err)
		}
		v, err := rt.Eval("held[0].s")
		if want := fmt.Sprintf("text %d joined %d", i, i); err != nil || v.String() != want || s.String() != want {
			t.Fatalf("%q, %q, %v; want %q", v, s, err, want)
		}
	}
}

// The text of a string that compiled code has grown lies beside others in a table on Go's
// heap, which a collection changes: who reads the text has the runtime. Who does not is a
// race that the race detector finds here in a build with the JIT.
func TestTextsBesideACollection(t *testing.T) {
	t.Parallel()
	rt := quickjs.New(quickjs.WithJIT())
	defer rt.Close()
	collectedAllTheWhile(rt)
	if _, err := rt.Eval(`function grow() { let s = ""; for (let i = 0; i < 30; i++) s += "0123456789"; return s }
		for (let i = 0; i < 20000; i++) grow()`); err != nil {
		t.Fatal(err)
	}
	want := strings.Repeat("0123456789", 30)
	var text []byte
	for i := range 20 {
		grown, err := rt.Eval("(() => { const kept = grow(); for (let i = 0; i < 1000; i++) grow(); return kept })()")
		if err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			text, err = grown.AppendString(text[:0])
		} else {
			text = append(text[:0], grown.String()...)
		}
		if err != nil || string(text) != want {
			t.Fatalf("%q, %v; want %q", text, err, want)
		}
	}
}

// A runtime that is left alone gives back what its script let go of, without a call of
// the host's, once and no more; and collectedAllTheWhile, which the tests above go by,
// does collect.
func TestIdleRuntimeIsCollected(t *testing.T) {
	t.Parallel()
	// Small objects: large ones are mappings of their own on 32 bits, gone by then.
	const garbage = `(function () { const all = []; for (let i = 0; i < 100000; i++) all.push({ i, a: [i, i + 1] }) })()`
	synctest.Test(t, func(t *testing.T) {
		rt := quickjs.New()
		defer rt.Close()
		// The product's clock, whatever QJS_GC_IDLE says, but for what is at once: that is
		// by what the process's other tests allocate (TestSettledByTheTurns).
		hostaccess.VM(rt).IdleClock(func(d time.Duration, f func()) {
			if d != 0 {
				time.AfterFunc(d, f)
			}
		}, false)
		if _, err := rt.Eval(garbage); err != nil {
			t.Fatal(err)
		}
		before := hostaccess.VM(rt).HeapStats()
		// A mark in steps that the script has left open is ended, and as it has kept
		// what the script let go of after it was opened, another made (CollectIdle). Where
		// a test's setting opens the marks, the two may be one collection (CollectAll).
		least, most := uint64(1), uint64(1)
		if h := hostaccess.VM(rt).Heap(); h.MarkOpen() {
			if most = 2; !h.Forced() {
				least = 2
			}
		}
		time.Sleep(7 * time.Second)
		if n := hostaccess.VM(rt).HeapStats().GivenBack - before.GivenBack; n != 0 {
			t.Errorf("collected %d times within 7 seconds", n)
		}
		time.Sleep(time.Minute)
		after := hostaccess.VM(rt).HeapStats()
		if n := after.GivenBack - before.GivenBack; n < least || n > most || after.CommittedHeapBytes > before.CommittedHeapBytes*3/4 && before.OccupiedLineBytes > 4<<20 { // of a heap under stress it is gone before
			t.Errorf("collected %d times in a minute, want %d to %d, %d KB committed of %d", n, least, most, after.CommittedHeapBytes>>10, before.CommittedHeapBytes>>10)
		}
	})
	rt := quickjs.New()
	defer rt.Close()
	before := hostaccess.VM(rt).HeapStats().GivenBack
	collectedAllTheWhile(rt)
	for end := time.Now().Add(time.Minute); hostaccess.VM(rt).HeapStats().GivenBack < before+3; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("not collected all the while")
		}
	}
}

// What the host was given and dropped after the runtime's last call goes with it: the
// idle collection finds it alive if Go's collector has not run, and is made once more
// when that has found it dropped.
func TestIdleAnswerDropped(t *testing.T) {
	// Serial: forces collections.
	rt := quickjs.New()
	defer rt.Close()
	r := hostaccess.VM(rt)
	type wait struct {
		d    time.Duration
		look func()
	}
	waits := make(chan wait, 10)
	r.IdleClock(func(d time.Duration, f func()) {
		if d != 0 { // which is by what the process allocates (TestSettledByTheTurns)
			waits <- wait{d, f}
		}
	}, false)
	// look makes the look that was asked for to come after d.
	look := func(what string, d time.Duration) {
		t.Helper()
		for {
			select {
			case w := <-waits:
				if w.d == d {
					w.look()
					return
				}
			case <-time.After(30 * time.Second):
				t.Fatalf("the runtime is not looked at %s", what)
			}
		}
	}
	inUse := func() uint64 {
		s := r.HeapStats()
		return (s.OccupiedLineBytes + s.LargeObjectBytes) >> 20
	}
	func() {
		v, err := rt.Eval(`(() => { let a = []; for (let i = 0; i < 200000; i++) a.push({ i, s: "s" + i }); return a })()`)
		if err != nil {
			t.Fatal(err)
		}
		look("after a call", 8*time.Second)
		if n := inUse(); n < 10 || v.Len() != 200000 {
			t.Errorf("%d MB are in use while the host has the answer, of %d elements", n, v.Len())
		}
	}()
	// The look that follows a cycle a second later is made each time: one that has ended
	// as the collection above did asks for one too, which finds the answer alive.
	for end := time.Now().Add(30 * time.Second); inUse() >= 10 && time.Now().Before(end); time.Sleep(time.Millisecond) {
		runtime.GC()
		for len(waits) != 0 {
			if w := <-waits; w.d == time.Second {
				w.look()
			}
		}
	}
	if n := inUse(); n > 1 {
		t.Errorf("%d MB are in use after the answer was dropped", n)
	}
	if n := len(waits); n != 0 {
		t.Errorf("%d more looks were asked for", n)
	}
}
