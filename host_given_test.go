package quickjs_test

import (
	"context"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// TestEveryWayAValueComesIsCounted: each value that names something in the runtime's heap
// counts for the next cycle of Go's, in whatever way it comes to the host, and none that is
// a number, a boolean or the like.
func TestEveryWayAValueComesIsCounted(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	eval := func(src string) quickjs.Value { return evalIn(t, rt, src) }
	must := func(v quickjs.Value, err error) {
		t.Helper()
		if err != nil {
			t.Error(err)
		}
	}
	o := eval(`globalThis.o = { o: {}, n: 1, t: 'a text of some length', a: [{}, 'x', 2], big: 1n << 70n, s: Symbol('s') }`)
	a, err := o.Get("a")
	if err != nil {
		t.Fatal(err)
	}
	f, throws := eval(`(function () { return o })`), eval(`(function () { throw new Error('thrown') })`)
	c, p, rejected := eval(`(class { })`), eval(`Promise.resolve(o)`), eval(`(function () { return Promise.reject(o) })`)
	program, err := quickjs.Compile("p.js", `o`)
	if err != nil {
		t.Fatal(err)
	}
	took := 0
	for name, fn := range map[string]any{
		"takes":  func(quickjs.Value, quickjs.Value) { took++ },
		"passes": func(v quickjs.Value) quickjs.Value { return v },
	} {
		if err := rt.Set(name, fn); err != nil {
			t.Fatal(err)
		}
	}
	rt.OnUnhandledPromiseRejection(func(reason, promise quickjs.Value) { took++ })
	ctx := context.Background()
	h := apitest.Heap(rt)
	for _, way := range []struct {
		name string
		want uint64
		take func()
	}{
		{"Get of an object", 1, func() { must(o.Get("o")) }},
		{"Get of a string", 1, func() { must(o.Get("t")) }},
		{"Get of a BigInt", 1, func() { must(o.Get("big")) }},
		{"Get of a symbol", 1, func() { must(o.Get("s")) }},
		{"Get of a number", 0, func() { must(o.Get("n")) }},
		{"Get of what is not there", 0, func() { must(o.Get("none")) }},
		{"Index of an object", 1, func() { must(a.Index(0)) }},
		{"Index of a number", 0, func() { must(a.Index(2)) }},
		{"Runtime.Get", 1, func() { must(rt.Get("o")) }},
		{"Global", 1, func() { rt.Global() }},
		{"Call", 1, func() { must(f.Call()) }},
		{"CallContext", 1, func() { must(f.CallContext(ctx)) }},
		{"New", 1, func() { must(c.New()) }},
		{"an error's Value", 1, func() {
			if _, err := throws.Call(); err == nil {
				t.Error("nothing was thrown")
			}
		}},
		{"Eval", 1, func() { must(rt.Eval(`o`)) }},
		{"Eval of a number", 0, func() { must(rt.Eval(`1`)) }},
		{"EvalContext", 1, func() { must(rt.EvalContext(ctx, `o`)) }},
		{"RunProgram", 1, func() { must(rt.RunProgram(program)) }},
		{"Encode", 1, func() { must(rt.Encode([]int{1})) }},
		{"NewObject", 1, func() { rt.NewObject() }},
		{"NewArray", 1, func() { must(rt.NewArray()) }},
		{"NewBytes", 1, func() { rt.NewBytes([]byte{1}) }},
		{"NewArrayBuffer", 1, func() { rt.NewArrayBuffer([]byte{1}, quickjs.CopyMemory) }},
		{"NewError", 1, func() { rt.NewError("TypeError", "x") }},
		{"Decode into a Value", 1, func() {
			var v quickjs.Value
			must(v, o.Decode(&v))
		}},
		{"Decode into a list of Values", 2, func() {
			var v []quickjs.Value
			must(quickjs.Value{}, a.Decode(&v))
		}},
		{"Decode into Go's own", 0, func() {
			var v struct{ N int }
			must(quickjs.Value{}, o.Decode(&v))
		}},
		{"a callback's arguments", 2, func() { must(rt.Eval(`takes(o, 'another text'); 1`)) }},
		{"a callback's argument, given back", 1, func() { must(rt.Eval(`passes(o); 1`)) }},
		{"Await", 1, func() { must(p.Await(ctx)) }},
		{"a rejection and its promise", 3, func() { // and what the call gives
			must(rejected.Call())
			if err := rt.RunJobs(); err != nil {
				t.Error(err)
			}
		}},
	} {
		was := h.MemoryStats().HostRootsGiven
		way.take()
		if n := h.MemoryStats().HostRootsGiven - was; n != way.want {
			t.Errorf("%s: %d values count, want %d", way.name, n, way.want)
		}
	}
	if took != 2 {
		t.Errorf("the host's functions were called %d times, want 2", took)
	}
}

// TestReadingAsksForCycles: a host that only reads, for which nothing is allocated in the
// runtime's heap, has Go collect what it drops, where it keeps some of what it reads. Go's
// own goal goes by what the last cycle found alive, and so by all that was dropped beside
// those, or after it had begun to mark. None is asked for where Go's own come sooner than
// that, as in a build whose reads leave garbage of their own (checkptr's).
func TestReadingAsksForCycles(t *testing.T) {
	// Serial: counts cycles of Go's.
	if gopace.Goal(0, 0) > 1<<40 {
		t.Skip("Go's collector is off")
	}
	rt := quickjs.New()
	defer rt.Close()
	o := evalIn(t, rt, `({ o: {} })`)
	h := apitest.Heap(rt)
	was := h.MemoryStats()
	asked := func() uint64 { return h.MemoryStats().HostRootGoGCs - was.HostRootGoGCs }
	const most, apart = 2_000_000, 300_000
	kept, n := make([]quickjs.Value, 20_000), 0
	cycles, since, longest := gopace.Cycles(), 0, 0 // the most that were read from one cycle to the next
	for ; n < most && asked() < 2; n++ {
		v, err := o.Get("o")
		if err != nil {
			t.Fatal(err)
		}
		if n%32 == 0 {
			kept[n/32%len(kept)] = v
		}
		if n%1000 == 0 {
			if c := gopace.Cycles(); c != cycles {
				cycles, since = c, n
			}
			longest = max(longest, n-since)
		}
	}
	if n == most && longest > apart {
		t.Errorf("%d cycles were asked for in %d reads, %d of them with none of Go's", asked(), n, longest)
	}
	if made := h.MemoryStats().HostRootsGiven - was.HostRootsGiven; made != uint64(n) {
		t.Errorf("%d reads gave %d values", n, made)
	}
}
