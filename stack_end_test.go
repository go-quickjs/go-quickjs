package quickjs_test

import (
	"fmt"
	"runtime"
	"testing"

	"github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
)

// hostFrame are a host function's variables, the last of them further above the calls it
// makes than what is read of a caller's for its arguments' sake.
type hostFrame [4*heap.ArgumentHomes + 1024]uintptr

// TestHostsWordsKeepNothing: numbers in a frame of the host's, which happen to be those of
// objects that a script makes later, keep none of them over the host's one call, and a
// Value does keep its own.
func TestHostsWordsKeepNothing(t *testing.T) {
	t.Parallel()
	for _, jit := range []bool{false, true} {
		t.Run(fmt.Sprintf("JIT=%v", jit), func(t *testing.T) {
			t.Parallel()
			var opts []quickjs.Option
			if jit {
				opts = append(opts, quickjs.WithJIT())
			}
			r := newStressed(t, opts...)
			if !hostaccess.VM(r).Heap().ScansStack() {
				t.Skip("no stack is read here")
			}
			hostWithWords(t, r)
		})
	}
}

//go:noinline
func hostWithWords(t *testing.T, r *quickjs.Runtime) {
	var a hostFrame
	held := mustEval(t, r, `({ text: 'held by a Value ' + 1 })`)
	first := uintptr(hostaccess.Unwrap(held).HeapValue().Ref())
	words := a[len(a)-1024:]
	for i := range words {
		words[i] = first + uintptr(2*i)
	}
	// What a WeakRef has is kept until the job has ended that made it. The jobs are of one
	// call.
	if err := r.Set("alive", -1); err != nil {
		t.Fatal(err)
	}
	mustEval(t, r, `
		var weak = [];
		(() => { for (let i = 0; i < 3000; i++) weak.push(new WeakRef({ i })) })();
		Promise.resolve().then(() => { churn(); churn() }).then(() => { churn() })
			.then(() => { alive = weak.filter(w => w.deref()).length }); 0`)
	alive := int(mustEval(t, r, `alive`).Float())
	if heap.EndsStack && alive != 0 || alive < 0 {
		t.Errorf("%d objects are kept by what the host has in its variables", alive)
	}
	t.Logf("%d objects are kept", alive)
	if v, err := held.Get("text"); err != nil || v.String() != "held by a Value 1" {
		t.Errorf("the Value's object has %v, %v", v, err)
	}
	runtime.KeepAlive(&a)
}

// TestTwoRuntimesOnOneStack: each of two runtimes whose scripts call each other through the
// host has the stack read as far as its own outermost call: what the built-ins of both have
// in variables is there after collections of either.
func TestTwoRuntimesOnOneStack(t *testing.T) {
	t.Parallel()
	a, b := newStressed(t), newStressed(t)
	try := func(r *quickjs.Runtime, src string) string {
		v, err := r.Eval(src)
		if err != nil {
			t.Error(err)
		}
		return v.String()
	}
	const each = `['x', 'y'].map(s => ({ s: s + 1, other: %s(s) })).map(o => o.s + o.other).join()`
	for name, set := range map[string]struct {
		r *quickjs.Runtime
		f func(s string) string
	}{
		"b":    {a, func(s string) string { return try(b, "churn(); "+fmt.Sprintf(each, "back")) + s }},
		"back": {b, func(s string) string { return try(a, "churn(); ['z'].map(s => { churn(); return s + 1 }).join()") + s }},
	} {
		if err := set.r.Set(name, set.f); err != nil {
			t.Fatal(err)
		}
	}
	const inner = "x1z1x,y1z1y"
	if got, want := try(a, fmt.Sprintf(each, "b")), "x1"+inner+"x,y1"+inner+"y"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
