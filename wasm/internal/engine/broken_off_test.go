package engine

import (
	"context"
	"runtime"
	"testing"

	"github.com/go-quickjs/go-quickjs/wasm/internal/decoder"
	"github.com/go-quickjs/go-quickjs/wasm/internal/module"
	"github.com/go-quickjs/go-quickjs/wasm/wat"
)

// breaks are the ways a call of Go's that wasm code makes may end other
// than by returning, that no error or trap of the call's says.
var breaks = []struct {
	name string
	do   func()
}{
	{"panic", func() { panic("broken off") }},
	{"runtime error", func() { var m map[int]int; m[0] = 1 }},
	{"Goexit", runtime.Goexit},
}

// brokenOff runs f on a goroutine of its own, which a panic out of f or a
// runtime.Goexit ends, and reports whether one did.
func brokenOff(f func()) bool {
	off := make(chan bool)
	go func() {
		returned := false
		defer func() {
			recover()
			off <- !returned
		}()
		f()
		returned = true
	}()
	return <-off
}

// A call that a host function's panic or runtime.Goexit ends gives back
// what it held, as one that returns does: its turn of the budget, without
// which no count of the budget's walks its instances again; its exec's
// place among those a budget of an outer meter counts; its native levels.
// Its exec, whose code may have stopped anywhere, no later call is given.
func TestBrokenOffCallGivesBack(t *testing.T) {
	t.Parallel()
	bin, err := wat.Compile([]byte(`(module (import "env" "h" (func $h))
  (func $f (export "f") (param i32)
    (if (local.get 0) (then (call $f (i32.sub (local.get 0) (i32.const 1)))) (else (call $h)))))`))
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range breaks {
		for _, budget := range []*Budget{NewBudget(1 << 20), NewOuterBudget(new(chargeMeter))} {
			m, derr := decoder.Decode(bin, decoder.CoreLimits())
			if derr != nil {
				t.Fatal(derr)
			}
			var during func()
			h := NewHostFunction(module.CanonicalFunc(&module.FuncType{}), "h", func(ctx context.Context, _ *Instance, _, _ []Val) error {
				during()
				b.do()
				return nil
			})
			code := testCode(t, NewCode(m))
			code.EnableJIT(0)
			inst, err := InstantiateBudget(context.Background(), code, []Extern{{Kind: module.ExternFunc, Func: h}}, budget)
			if err != nil {
				t.Fatal(err)
			}
			ext, _ := inst.Export("f")
			for range 50 {
				tr := new(Trace)
				var x *exec
				used := false
				during = func() { x = tr.x }
				if !brokenOff(func() {
					// Back where the call put it, if it did: on this
					// processor, where the pool gives it to the next.
					defer func() { used = execPool.Get().(*exec) == x }()
					InvokeTraced(context.Background(), ext.Func, []Val{{N: 3}}, tr)
				}) {
					t.Fatalf("%s: the call returned", b.name)
				}
				if x == nil || used {
					t.Fatalf("%s: the call's exec %p is given to the next: %v", b.name, x, used)
				}
				if tr.x != nil || x.depth != 0 || len(x.calls) != 0 || x.jitLevel() != 0 {
					t.Fatalf("%s: the call's exec is at depth %d with %d calls and %d native levels", b.name, x.depth, len(x.calls), x.jitLevel())
				}
				if n := budget.busy.Load(); n != 0 {
					t.Fatalf("%s: %d turns of the budget held after the call", b.name, n)
				}
				if n := len(budget.active); n != 0 {
					t.Fatalf("%s: %d execs the budget counts after the call", b.name, n)
				}
			}
		}
	}
}
