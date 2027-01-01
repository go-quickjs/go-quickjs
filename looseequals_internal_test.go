package quickjs

import (
	"errors"
	"fmt"
	"runtime"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/vm"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// mustEqual is a.Equal(b), which must not fail.
func mustEqual(t *testing.T, a, b Value) bool {
	t.Helper()
	eq, err := a.Equal(b)
	if err != nil {
		t.Fatal(err)
	}
	return eq
}

// TestEqualKeepsOneFunction: the function Equal converts an object by is made once,
// and answers for each pair by the pair, one compared within another's conversion too.
func TestEqualKeepsOneFunction(t *testing.T) {
	t.Parallel()
	rt := New()
	defer rt.Close()
	get := func(src string) Value {
		t.Helper()
		v, err := rt.Eval(src)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	seven, eight, obj := get(`7`), get(`8`), get(`({ valueOf() { return 7 } })`)
	if !mustEqual(t, obj, seven) {
		t.Error("an object of 7 is not equal to 7")
	}
	kept := rt.looseEquals.v
	if rt.looseEquals.rt == nil || !rt.rt.IsCallable(kept) {
		t.Fatal("no function is kept")
	}
	if err := rt.Set("inner", func() bool { return mustEqual(t, seven, obj) && !mustEqual(t, obj, eight) }); err != nil {
		t.Fatal(err)
	}
	outer := get(`({ valueOf() { return inner() ? 8 : 0 } })`)
	for range 100 {
		if mustEqual(t, obj, eight) || !mustEqual(t, seven, obj) || !mustEqual(t, outer, eight) {
			t.Fatal("a wrong answer from the function kept")
		}
	}
	if rt.looseEquals.v != kept {
		t.Error("another function was made")
	}
	rt.GC()
	if !mustEqual(t, obj, seven) {
		t.Error("a wrong answer after a collection")
	}
	// What one comparison throws is its own.
	if _, err := get(`({ valueOf() { throw "mine" } })`).Equal(seven); err == nil || err.Error() != "mine" {
		t.Errorf("a throwing conversion: %v, want what it throws", err)
	}
	if !mustEqual(t, obj, seven) {
		t.Error("a wrong answer after a conversion that threw")
	}
}

// TestEqualInEachRealm: Equal answers for the values of any realm, and what it throws
// itself is of the realm that is current, the runtime's own or that of the host's
// function it is called in, whichever came first.
func TestEqualInEachRealm(t *testing.T) {
	t.Parallel()
	for _, otherFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("otherFirst=%v", otherFirst), func(t *testing.T) {
			t.Parallel()
			rt := New()
			defer rt.Close()
			re, err := rt.NewRealm()
			if err != nil {
				t.Fatal(err)
			}
			type env struct {
				name                string
				eval                func(string) (Value, error)
				set                 func(string, any) error
				obj, seven, neither Value
			}
			envs := []*env{{name: "own", eval: rt.Eval, set: rt.Set}, {name: "other", eval: re.Eval, set: re.Set}}
			for _, e := range envs {
				for src, to := range map[string]*Value{
					`({ valueOf() { return 7 } })`: &e.obj, `"7"`: &e.seven,
					`({ valueOf() { return {} }, toString() { return {} } })`: &e.neither,
				} {
					if *to, err = e.eval(src); err != nil {
						t.Fatal(err)
					}
				}
			}
			// check compares every pair, called where the errors are to be in's.
			check := func(in *env) {
				for _, a := range envs {
					for _, b := range envs {
						if !mustEqual(t, a.obj, b.seven) || !mustEqual(t, b.seven, a.obj) {
							t.Errorf("in %s: the object of %s is not equal to 7 of %s", in.name, a.name, b.name)
						}
						_, err := a.neither.Equal(b.seven)
						var thrown *Error
						if !errors.As(err, &thrown) {
							t.Fatalf("in %s: no conversion gives a primitive, and the error is %v", in.name, err)
						}
						is, err := in.eval(`(e => e instanceof TypeError)`)
						if err != nil {
							t.Fatal(err)
						}
						if got, err := is.Call(thrown.Value()); err != nil || !got.Bool() {
							t.Errorf("in %s: %v is no TypeError of that realm (%v)", in.name, thrown, err)
						}
					}
				}
			}
			own := func() { check(envs[0]) }
			other := func() {
				if err := re.Set("check", func() { check(envs[1]) }); err != nil {
					t.Fatal(err)
				}
				if _, err := re.Eval(`check()`); err != nil {
					t.Fatal(err)
				}
			}
			if otherFirst {
				own, other = other, own
			}
			own()
			other()
			own()
		})
	}
}

// TestEqualKeepsNoRealm: a realm that Equal was called in, with its values, is
// collected once the host has dropped it, and Equal goes on.
func TestEqualKeepsNoRealm(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	rt := New()
	defer rt.Close()
	seven, err := rt.Eval(`7`)
	if err != nil {
		t.Fatal(err)
	}
	var refs []weak.Pointer[vm.Realm]
	for range 10 {
		re, err := rt.NewRealm()
		if err != nil {
			t.Fatal(err)
		}
		refs = append(refs, weak.Make(re.realm))
		if err := re.Set("same", func(v Value) bool { return mustEqual(t, v, seven) }); err != nil {
			t.Fatal(err)
		}
		v, err := re.Eval(`var o = { valueOf() { return 7 } }; same(o) ? o : null`)
		if err != nil {
			t.Fatal(err)
		}
		if !mustEqual(t, v, seven) {
			t.Fatal("a realm's object of 7 is not equal to 7")
		}
	}
	if n := realmsLeft(t, rt, refs); n != 0 {
		t.Errorf("%d of %d realms alive", n, len(refs))
	}
	obj, err := rt.Eval(`({ valueOf() { return 7 } })`)
	if err != nil {
		t.Fatal(err)
	}
	if !mustEqual(t, obj, seven) {
		t.Error("a wrong answer once the realms are gone")
	}
}

// TestEqualKeepsNoRuntime: the function Equal keeps goes with the runtime, one that is
// closed while the host still has its Runtime and its values, and one that is dropped
// without a Close.
func TestEqualKeepsNoRuntime(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	used := func() (*Runtime, Value, Value) {
		rt := New()
		obj, err := rt.Eval(`({ valueOf() { return 7 } })`)
		if err != nil {
			t.Fatal(err)
		}
		seven, err := rt.Eval(`7`)
		if err != nil {
			t.Fatal(err)
		}
		if !mustEqual(t, obj, seven) || rt.looseEquals.rt == nil {
			t.Fatal("no function is kept: the test tests nothing")
		}
		return rt, obj, seven
	}
	gone := func(w weak.Pointer[vm.Runtime]) bool {
		for range 12 {
			// A cleanup of one cycle's may be what lets go of the rest.
			runtime.GC()
			ran := make(chan struct{})
			runtime.SetFinalizer(new([64]byte), func(*[64]byte) { close(ran) })
			runtime.GC()
			<-ran
			if w.Value() == nil {
				return true
			}
		}
		return false
	}
	t.Run("closed", func(t *testing.T) {
		// Serial: forces collections (runtime.GC).
		rt, obj, seven := used()
		w := weak.Make(rt.rt)
		rt.Close()
		if _, err := obj.Equal(seven); !errors.Is(err, ErrClosed) {
			t.Errorf("Equal once the runtime is closed: %v, want ErrClosed", err)
		}
		if rt.looseEquals != (Value{}) {
			t.Error("a closed runtime has its function still")
		}
		obj, seven = Value{}, Value{}
		if !gone(w) {
			t.Error("a closed runtime's engine is alive")
		}
		runtime.KeepAlive(rt)
	})
	t.Run("closed within", func(t *testing.T) {
		// Serial: forces collections (runtime.GC).
		rt, _, seven := used()
		w := weak.Make(rt.rt)
		if err := rt.Set("stop", func() { rt.Close() }); err != nil {
			t.Fatal(err)
		}
		obj, err := rt.Eval(`({ valueOf() { stop(); return 7 } })`)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := obj.Equal(seven); !errors.Is(err, ErrClosed) {
			t.Errorf("Equal whose conversion closes the runtime: %v, want ErrClosed", err)
		}
		obj, seven = Value{}, Value{}
		if !gone(w) {
			t.Error("the engine of a runtime closed within Equal is alive")
		}
		runtime.KeepAlive(rt)
	})
	t.Run("dropped", func(t *testing.T) {
		// Serial: forces collections (runtime.GC).
		if !gone(func() weak.Pointer[vm.Runtime] { rt, _, _ := used(); return weak.Make(rt.rt) }()) {
			t.Error("a runtime dropped without a Close is alive")
		}
	})
}
