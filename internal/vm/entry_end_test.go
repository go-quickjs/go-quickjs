package vm

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// holderWords are a caller's variables, the last of them further above the frame it calls
// from than what is read of a caller's for its arguments' sake (heap.ArgumentHomes).
type holderWords [4 * heap.ArgumentHomes]uintptr

// holding calls f with a string's reference in a word of its frame, and nowhere else, and
// returns the complement of it.
//
//go:noinline
func holding(r *Runtime, f func()) heap.Ref {
	var a holderWords
	not := holdText(r, &a)
	wipeBelow()
	f()
	runtime.KeepAlive(&a)
	return not
}

//go:noinline
func holdText(r *Runtime, a *holderWords) heap.Ref {
	s := heap.Ref(r.newString("held by a word alone"))
	a[len(a)-1] = uintptr(s)
	return ^s
}

// wipeBelow overwrites what calls that have returned left below the caller.
//
//go:noinline
func wipeBelow() {
	var a [4096]uintptr
	for i := range a {
		a[i] = 0
	}
	runtime.KeepAlive(&a)
}

// asHost calls f in an entry as a method of the public API makes it, whose guard is a
// variable of its own.
//
//go:noinline
func asHost(r *Runtime, f func()) {
	var g EntryGuard
	r.EnterGuard(true, &g, nil)
	defer g.Exit()
	f()
	g.Complete()
}

// TestEntryEndsTheStack: a word of the host's own frames, above its outermost call, keeps
// nothing for as long as the call runs; one of a function that the call has called, or
// that has the runtime some other way, does.
func TestEntryEndsTheStack(t *testing.T) {
	t.Parallel()
	collect := compileForTest(t, `collect()`)
	for _, c := range []struct {
		name string
		run  func(r *Runtime, script func()) heap.Ref
		kept bool
	}{
		{"above the host's call", func(r *Runtime, script func()) heap.Ref {
			return holding(r, func() { asHost(r, script) })
		}, false},
		{"above an entry of the engine's", func(r *Runtime, script func()) heap.Ref {
			return holding(r, func() {
				// Before the script has a frame, a collection would not read the stack.
				g := r.EnterEntry(false, nil)
				defer g.Exit()
				script()
				g.Complete()
			})
		}, true},
		{"above a call within a use", func(r *Runtime, script func()) (not heap.Ref) {
			r.BeginUse()
			defer r.EndUse()
			return holding(r, func() { asHost(r, script) })
		}, true},
		{"above a call within another", func(r *Runtime, script func()) (not heap.Ref) {
			asHost(r, func() { not = holding(r, func() { asHost(r, script) }) })
			return not
		}, true},
		{"above a use that goes on as its call has ended", func(r *Runtime, script func()) (not heap.Ref) {
			return holding(r, func() {
				asHost(r, r.BeginUse)
				defer r.EndUse()
				script()
			})
		}, true},
		{"above the second of two calls", func(r *Runtime, script func()) (not heap.Ref) {
			return holding(r, func() {
				asHost(r, func() {})
				asHost(r, script)
			})
		}, false},
	} {
		for _, major := range []bool{false, true} {
			for _, cfg := range []Config{{}, {JIT: true}} {
				if notBuilt(cfg) {
					continue
				}
				name := c.name + ", minor"
				if major {
					name = c.name + ", major"
				}
				if cfg.JIT {
					name += ", JIT"
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					cfg.test = &testConfig{heapChecks: &heap.Checks{Poison: true}}
					r := newTestRuntime(t, cfg)
					if !r.heap.ScansStack() || !heap.EndsStack {
						t.Skip("the stack is read whole here, or not at all")
					}
					r.objSetOwnRaw(r.global, r.atoms.intern("collect"), r.NewFunction("collect", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
						if r.noGC != 0 {
							r.LeaveNoGC()
							defer r.EnterNoGC()
						}
						if major {
							collectBelow(r, r.heap.CollectMajor)
						} else {
							collectBelow(r, r.heap.CollectMinor)
						}
						return Undefined, nil
					}), propDefault)
					not := c.run(r, func() {
						if _, err := r.Run(collect); err != nil {
							t.Error(err)
						}
					})
					if kept := !r.heap.Poisoned(^not); kept != c.kept {
						t.Errorf("the string is kept: %v, want %v", kept, c.kept)
					}
				})
			}
		}
	}
}

// TestHostBelowItsScript: a function of the host's that a script calls has a string in a
// variable alone while its own calls collect.
func TestHostBelowItsScript(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Stress: heap.StressMajor, Every: 1, Poison: true}}})
	if !r.heap.ScansStack() {
		t.Skip("no stack is read here")
	}
	churn := compileForTest(t, `let a; for (let i = 0; i < 50; i++) a = [{ i }, 's' + i]; a.length`)
	r.objSetOwnRaw(r.global, r.atoms.intern("host"), r.NewFunction("host", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
		s := r.newString("the host function's")
		asHost(r, func() {
			if _, err := r.Run(churn); err != nil {
				t.Error(err)
			}
		})
		return Str(s), nil
	}), propDefault)
	call := compileForTest(t, `host() + '.'`)
	asHost(r, func() {
		v, err := r.Run(call)
		if err != nil {
			t.Fatal(err)
		}
		if got := r.strGo(v.String()); got != "the host function's." {
			t.Errorf("got %q", got)
		}
	})
}

// TestHostUnderAFrameNobodyEntered: code of the engine's that has called the host with a
// script's frame there and no entry is found by the test packages' check, as the end of the
// stack would hide what it has.
func TestHostUnderAFrameNobodyEntered(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	var got any
	r.objSetOwnRaw(r.global, r.atoms.intern("host"), r.NewFunction("host", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
		r.idle.shuts = true
		defer func() { r.idle.shuts, got = false, recover() }()
		asHost(r, func() {})
		return Undefined, nil
	}), propDefault)
	if _, err := r.Run(compileForTest(t, `host()`)); err != nil {
		t.Fatal(err)
	}
	if s, _ := got.(string); !strings.Contains(s, "nobody has entered for") {
		t.Errorf("the entry ended with %v", got)
	}
}

// TestEntryEndsTheStackAsAnotherCollects: while the host's code that a script called
// waits, with nothing held below it, an entry on another goroutine collects, and then the
// script goes on and collects too. Each time what the engine's function has in a variable
// is there after it, and in the end a string that the script had, and a word above the
// host's call has yet, is not.
func TestEntryEndsTheStackAsAnotherCollects(t *testing.T) {
	t.Parallel()
	inner := compileForTest(t, `collect()`)
	outer := compileForTest(t, `collect(); wait(); kept = 0; collect()`)
	for _, cfg := range []Config{{}, {JIT: true}} {
		if notBuilt(cfg) {
			continue
		}
		for _, major := range []bool{false, true} {
			t.Run(fmt.Sprintf("JIT %v, major %v", cfg.JIT, major), func(t *testing.T) {
				t.Parallel()
				cfg.test = &testConfig{heapChecks: &heap.Checks{Poison: true}}
				r := newTestRuntime(t, cfg)
				if !r.heap.ScansStack() || !heap.EndsStack {
					t.Skip("the stack is read whole here, or not at all")
				}
				collections := 0
				run := func(fn *bytecode.Function) {
					var g EntryGuard
					r.EnterGuard(true, &g, nil)
					defer g.Exit()
					r.SayEntry(&g)
					if _, err := r.Run(fn); err != nil {
						t.Error(err)
					}
					g.Complete()
				}
				r.objSetOwnRaw(r.global, r.atoms.intern("collect"), r.NewFunction("collect", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
					if r.noGC != 0 {
						t.Error("no collection can be made")
						return Undefined, nil
					}
					collections++
					s := r.newString("the engine's own")
					wipeBelow()
					if major {
						collectBelow(r, r.heap.CollectMajor)
					} else {
						collectBelow(r, r.heap.CollectMinor)
					}
					if got := r.strGo(s); got != "the engine's own" {
						t.Errorf("collection %d: a variable's string is %q", collections, got)
					}
					return Undefined, nil
				}), propDefault)
				r.objSetOwnRaw(r.global, r.atoms.intern("wait"), r.NewHostFunction("wait", 0, func(r *Runtime, _ Value, _ []Value, open bool) (Value, error) {
					if !open {
						t.Error("a call below the host's code may hold a reference")
					}
					r.HostCode(open)
					done := make(chan struct{})
					go func() {
						defer close(done)
						run(inner)
					}()
					<-done
					if !r.HostBack(open) {
						t.Error("the other goroutine's call goes on")
					}
					return Undefined, nil
				}), propDefault)
				not := heldTwice(r, func() { run(outer) })
				if collections != 3 {
					t.Errorf("%d collections were made, want 3", collections)
				}
				if major && !r.heap.Poisoned(^not) { // the first two minor ones have made it old
					t.Error("a word above the host's call held a string")
				}
			})
		}
	}
}

// heldTwice is holding for a string that the global property kept has too.
//
//go:noinline
func heldTwice(r *Runtime, f func()) heap.Ref {
	var a holderWords
	not := keepText(r, &a)
	wipeBelow()
	f()
	runtime.KeepAlive(&a)
	return not
}

//go:noinline
func keepText(r *Runtime, a *holderWords) heap.Ref {
	not := holdText(r, a)
	r.objSetOwnRaw(r.global, r.atoms.intern("kept"), Str(String(^not)), propDefault)
	return not
}
