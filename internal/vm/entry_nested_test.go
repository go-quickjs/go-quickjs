package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestEntryWithinAnotherFindsWhatWaits: a function of the engine that waits for code of
// the host's, with no script's frame below it, has an object in a variable alone. The
// code's own entries end with a collection, or run a script that makes some, on that
// goroutine or on another, and whatever is found dead is overwritten.
func TestEntryWithinAnotherFindsWhatWaits(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		inner func(r *Runtime) error
	}{
		{"an entry", func(r *Runtime) error {
			g := r.EnterEntry(false, nil)
			defer g.Exit()
			r.NewHostRoot(Obj(r.NewPlainObject()))
			g.Complete()
			return nil
		}},
		{"a script", func(r *Runtime) error {
			_, err := entryRun(t, r, `let a; for (let i = 0; i < 50; i++) a = [{ i }, 's' + i]; a.length`)
			return err
		}},
	} {
		for _, other := range []bool{false, true} {
			name := tc.name + " on its goroutine"
			if other {
				name = tc.name + " on another goroutine"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Stress: heap.StressMajor, Every: 1, Poison: true}}})
				key := r.Intern("text")
				collected := r.heap.MemoryStats().MajorGCs
				g := r.EnterEntry(true, nil)
				defer func() {
					g.Exit()
					if r.scanG != 0 || r.entryDepth != 0 {
						t.Errorf("the next entry is not taken for an outermost one: %d, %d", r.scanG, r.entryDepth)
					}
				}()
				waitWith(t, r, key, func() {
					if !other {
						if err := tc.inner(r); err != nil {
							t.Error(err)
						}
						return
					}
					done := make(chan error)
					go func() { done <- tc.inner(r) }()
					if err := <-done; err != nil {
						t.Error(err)
					}
				})
				if n := r.heap.MemoryStats().MajorGCs - collected; (n == 0) != other {
					t.Errorf("%d collections", n)
				}
				g.Complete()
			})
		}
	}
}

// waitWith has an object in a variable while wait runs.
//
//go:noinline
func waitWith(t *testing.T, r *Runtime, key Atom, wait func()) {
	o := r.NewPlainObject()
	if err := r.SetProp(Obj(o), key, Str(r.newString("a text of its own"))); err != nil {
		t.Fatal(err)
	}
	wait()
	v, err := r.GetProp(Obj(o), key)
	if err != nil || !v.IsString() || r.strCopyGo(v.String()) != "a text of its own" {
		t.Errorf("the object's text is %v, %v after the wait", v, err)
	}
}
