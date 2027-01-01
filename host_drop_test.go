package quickjs_test

import (
	"fmt"
	"math"
	"runtime"
	"testing"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
	"github.com/go-quickjs/go-quickjs/internal/gopace"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
)

// givers are the calls that give the host a value, each a new one, which it drops.
func givers(t *testing.T, rt *quickjs.Runtime) map[string]func() {
	made := evalIn(t, rt, `(function () { return { a: new Array(64000).fill(1) } })`)
	holder := evalIn(t, rt, `({ get fresh() { return new Array(64000).fill(1) } })`)
	b := make([]byte, 512<<10)
	return map[string]func(){
		"NewBytes": func() { rt.NewBytes(b) },
		"NewRealm": func() {
			if _, err := rt.NewRealm(); err != nil {
				t.Error(err)
			}
		},
		"Call": func() {
			if _, err := made.Call(); err != nil {
				t.Error(err)
			}
		},
		"Get": func() {
			if _, err := holder.Get("fresh"); err != nil {
				t.Error(err)
			}
		},
	}
}

// inUse is what a heap has in use, on Go's too.
func inUse(h *heap.Heap) uint64 {
	s := h.MemoryStats()
	return s.OccupiedLineBytes + s.SmallAllocatedSinceGC + s.LargeObjectBytes + s.GoExternalBytes
}

// TestHostWithoutTurnsIsAsked: what a host drops goes with the first value it is given
// after a cycle of Go's, though it runs no program and no jobs, which it had waited for
// for good: 2,000 realms were 500 MB. So it is where a script calls the host all the
// while, whose turn does not end, at the script's next safepoint.
func TestHostWithoutTurnsIsAsked(t *testing.T) {
	// Serial: Go's collections
	for _, name := range []string{"NewBytes", "NewRealm", "Call", "Get"} {
		for _, within := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/within=%t", name, within), func(t *testing.T) {
				// Serial: Go's collections. What was dropped is 28 MB at the least; a heap of
				// 16 MB with Go's is left until it has doubled (AfterGoCycle).
				rt := quickjs.New()
				defer rt.Close()
				give, h := givers(t, rt)[name], apitest.Heap(rt)
				// A mark in steps, which a slow machine makes of these too, ends as the script
				// allocates, and this one does not.
				h.SetSteps(heap.StepMode{})
				h.CollectMajor()
				base, slots := inUse(h), h.HostRootsLiveCount()
				// The last of each n values come after a cycle of Go's each: one that comes
				// while Go marks again is told nothing.
				const n, last = 60, 6
				low, left := uint64(math.MaxUint64), uint64(0)
				turn := func(i int) {
					if i%n >= n-last {
						for gopace.Collecting() {
							runtime.Gosched()
						}
						runtime.GC()
					}
					give()
				}
				look := func(i int) {
					if i%n >= n-last {
						low = min(low, inUse(h))
					}
					if i%n == n-1 {
						left, low = max(left, low), math.MaxUint64
					}
				}
				if within {
					if err := rt.Set("turn", turn); err != nil {
						t.Fatal(err)
					}
					if err := rt.Set("look", look); err != nil {
						t.Fatal(err)
					}
					evalIn(t, rt, fmt.Sprintf(`{ const f = () => 1; for (let i = 0; i < %d; i++) { turn(i); for (let k = 0; k < 3; k++) f(); look(i) } }`, 4*n))
				} else {
					for i := range 4 * n {
						turn(i)
						look(i)
					}
				}
				if left > base+16<<20 {
					t.Errorf("%d KB in use after values given as Go's collector had run, of %d to begin with", left>>10, base>>10)
				}
				if got := h.HostRootsLiveCount(); got > slots+n/4 {
					t.Errorf("%d slots are in use, %d of them to begin with", got, slots)
				}
			})
		}
	}
}

// TestHostThatDropsNothingIsNotCollected: a value given after a cycle of Go's makes no
// collection where none was dropped, nor for one dropped where next to nothing was
// allocated since the last: it marks all that lives, at each cycle that the host's own
// garbage brings. The next turn hears of the cycle all the same.
func TestHostThatDropsNothingIsNotCollected(t *testing.T) {
	// Serial: Go's collections
	rt := quickjs.New()
	defer rt.Close()
	apitest.Heap(rt).SetChecks(heap.Checks{}) // which collect for themselves
	apitest.Heap(rt).SetSteps(heap.StepMode{})
	f := evalIn(t, rt, `globalThis.live = []; for (let i = 0; i < 20000; i++) live.push({ i }); globalThis.held = new WeakRef({}); (() => ({ a: 1 }))`)
	h := apitest.Heap(rt)
	give := func() quickjs.Value {
		v, err := f.Call()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	// The first cycle that tells of a dropped one has what the script keeps be known.
	give()
	runtime.GC()
	give()
	before := h.MemoryStats().MajorGCs
	var kept []quickjs.Value
	for i := range 40 {
		v := give()
		switch i % 4 {
		case 0:
			kept = append(kept, v)
		case 1:
			v.Release()
		}
		if i >= 20 {
			runtime.GC()
		}
	}
	live := h.HostRootsLiveCount()
	runtime.GC()
	kept = append(kept, give())
	if n := h.MemoryStats().MajorGCs - before; n != 0 {
		t.Errorf("%d collections were made of a heap that nobody had allocated in", n)
	}
	// Small values given one after another are asked about together, so that those of the
	// last group, of 32, have yet to be.
	if got := h.HostRootsLiveCount(); got > live+1 || got > len(kept)+8+32 {
		t.Errorf("%d slots are in use, the host has %d values", got, len(kept))
	}
	evalIn(t, rt, `1`)
	if n := h.MemoryStats().MajorGCs - before; n == 0 {
		t.Error("the turn after did not hear of the cycle")
	}
	for _, v := range kept {
		if a, err := v.Get("a"); err != nil || a.Int() != 1 {
			t.Fatal("a value the host has kept is", a, err)
		}
	}
}

// TestHostThatOnlyReadsIsDrained: a host that has dropped many values and does nothing
// but read has them let go of by the looks at an idle runtime, which its reads do not
// keep off.
func TestHostThatOnlyReadsIsDrained(t *testing.T) {
	// Serial: Go's collections
	rt := quickjs.New()
	defer rt.Close()
	r := hostaccess.VM(rt)
	looks := make(chan func(), 100)
	r.IdleClock(func(_ time.Duration, f func()) { looks <- f }, false)
	o := evalIn(t, rt, `({ n: 7 })`)
	read := func() {
		if v, err := o.Get("n"); err != nil || v.Int() != 7 {
			t.Fatal(v, err)
		}
	}
	func() {
		f := evalIn(t, rt, `(() => ({}))`)
		for range 1000 {
			if _, err := f.Call(); err != nil {
				t.Fatal(err)
			}
		}
	}()
	live := func() int {
		r.BeginUse()
		defer r.EndUse()
		return r.Heap().HostRootsLiveCount()
	}
	for end := time.Now().Add(20 * time.Second); live() > 20; {
		if time.Now().After(end) {
			t.Fatalf("%d slots are in use of 1,000 values dropped", live())
		}
		runtime.GC()
		for range 100 {
			read()
		}
		select {
		case look := <-looks:
			look()
		case <-time.After(time.Millisecond):
		}
	}
}

// TestHostThatIsAlwaysReadingIsDrained: a host that is within a read whenever its runtime is
// to be looked at has the values it dropped let go of by its reads, those too that lie
// beside one it keeps.
func TestHostThatIsAlwaysReadingIsDrained(t *testing.T) {
	// Serial: Go's collections
	const given, one = 3200, 32
	rt := quickjs.New()
	defer rt.Close()
	r := hostaccess.VM(rt)
	looks := make(chan func(), 100)
	r.IdleClock(func(_ time.Duration, f func()) { looks <- f }, false)
	o := evalIn(t, rt, `({ n: 7 })`)
	var kept []quickjs.Value
	for i := range given {
		if v := rt.NewObject(); i%one == 0 {
			kept = append(kept, v)
		}
	}
	live := func() int {
		r.BeginUse()
		defer r.EndUse()
		return r.Heap().HostRootsLiveCount()
	}
	for end := time.Now().Add(20 * time.Second); live() > len(kept)+20; {
		if time.Now().After(end) {
			t.Fatalf("%d slots are in use of %d values given, %d of them kept", live(), given, len(kept))
		}
		runtime.GC()
		r.BeginUse()
		select {
		case look := <-looks:
			look()
		case <-time.After(time.Millisecond):
		}
		r.EndUse()
		for range 2 * given / one {
			if v, err := o.Get("n"); err != nil || v.Int() != 7 {
				t.Fatal(v, err)
			}
		}
	}
	runtime.KeepAlive(kept)
}

// TestReceiverDroppedByItsLastUse: a call's receiver and arguments are the host's last
// use of them, Go's collector finds their Values dead while the call goes on, and the
// values the call makes meanwhile let go of their slots, and are given them. What dies
// is overwritten, and every safepoint collects.
func TestReceiverDroppedByItsLastUse(t *testing.T) {
	// Serial: Go's collections
	rt := newStressed(t)
	// cycle has Go's collector find what is dropped, and the host be given values, for
	// which slots are let go of.
	var given []quickjs.Value
	if err := rt.Set("cycle", func() {
		runtime.GC()
		given = given[:0]
		for i := range 4 {
			given = append(given, evalIn(t, rt, fmt.Sprintf(`({ other: %d })`, i)))
		}
	}); err != nil {
		t.Fatal(err)
	}
	made := func(i int) quickjs.Value {
		return evalIn(t, rt, fmt.Sprintf(`(() => {
			const text = 'text ' + %d, inner = { text };
			const o = { text, inner, get slow() { cycle(); churn(); return { text: this.text, inner: this.inner } } };
			return new Proxy(o, {
				get(o, k, p) { if (k === '1') { cycle(); churn(); return { text: o.text } } return Reflect.get(o, k, p) },
				set(o, k, v) { cycle(); churn(); o.inner.got = v; o[k] = v; return true },
			}) })()`, i))
	}
	call := evalIn(t, rt, `(function (a, b) { cycle(); churn(); return { text: this.text + a.text + b.text } })`)
	klass := evalIn(t, rt, `(class { constructor(a) { cycle(); churn(); this.text = a.text } })`)
	back := evalIn(t, rt, `(f => { const r = f({ text: 'one' }, { text: 'two' }); churn(); return r })`)
	text := func(what string, v quickjs.Value, err error, want string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		got, err := v.Get("text")
		if err != nil || got.String() != want {
			t.Fatalf("%s: %v, %v, want %s", what, got, err, want)
		}
	}
	for i := range 5 {
		want := fmt.Sprint("text ", i)
		v, err := made(i).Get("slow")
		text("Get", v, err, want)
		v, err = made(i).Index(1)
		text("Index", v, err, want)
		if err := made(i).Set("x", made(i)); err != nil {
			t.Fatal("Set:", err)
		}
		v, err = call.CallWithThis(made(i), made(i), made(i))
		text("CallWithThis", v, err, want+want+want)
		v, err = klass.New(made(i))
		text("New", v, err, want)
		v, err = back.Call(func(a, b quickjs.Value) (quickjs.Value, error) {
			runtime.GC()
			c := evalIn(t, rt, `({ text: 'three' })`)
			if s, err := a.Get("text"); err != nil || s.String() != "one" {
				t.Fatal("a callback's first argument:", s, err)
			}
			runtime.GC()
			evalIn(t, rt, `churn(), {}`)
			if s, err := b.Get("text"); err != nil || s.String() != "two" {
				t.Fatal("a callback's second argument:", s, err)
			}
			return c, nil
		})
		text("a callback's result", v, err, "three")
	}
	for i, v := range given {
		if n, err := v.Get("other"); err != nil || n.Int() != i {
			t.Fatalf("a value given a slot that was let go of is %v, %v, want %d", n, err, i)
		}
	}
}

// TestEveryOtherValueDropped: Go's collector runs before each value that the host is
// given, of which it drops every other one, so that each is given a slot let go of just
// then. Those it keeps stay what they are, by all ways of giving one, and within a call
// as without. What dies is overwritten, and every safepoint collects.
func TestEveryOtherValueDropped(t *testing.T) {
	// Serial: Go's collections
	for _, within := range []bool{false, true} {
		t.Run(fmt.Sprintf("within=%t", within), func(t *testing.T) {
			// Serial: Go's collections
			rt := newStressed(t)
			made := evalIn(t, rt, `(function (i) { churn(); return { text: 'text ' + i } })`)
			holder := evalIn(t, rt, `({ i: 0, get next() { churn(); return { text: 'text ' + this.i } } })`)
			list := evalIn(t, rt, `Array.from({ length: 200 }, (_, i) => ({ text: 'text ' + i }))`)
			h := apitest.Heap(rt)
			ways := []func(i int) (quickjs.Value, error){
				func(i int) (quickjs.Value, error) { return made.Call(i) },
				func(i int) (quickjs.Value, error) { return list.Index(i) },
				func(i int) (quickjs.Value, error) {
					if err := holder.Set("i", i); err != nil {
						return quickjs.Value{}, err
					}
					return holder.Get("next")
				},
				func(i int) (quickjs.Value, error) {
					v := rt.NewObject()
					return v, v.Set("text", fmt.Sprint("text ", i))
				},
				func(i int) (quickjs.Value, error) { return rt.Eval(fmt.Sprintf(`({ text: 'text ' + %d })`, i)) },
			}
			kept := map[int]quickjs.Value{}
			step := func(i int) {
				runtime.GC()
				v, err := ways[i%len(ways)](i)
				if err != nil {
					t.Error(i, err)
					return
				}
				if i%2 == 0 {
					kept[i] = v
				}
				for at := i; at >= 0; at -= 1 + at/3 {
					v, ok := kept[at]
					if !ok {
						continue
					}
					if s, err := v.Get("text"); err != nil || s.String() != fmt.Sprint("text ", at) {
						t.Errorf("the value given %d. is %v, %v once %d were", at, s, err, i+1)
					}
				}
			}
			const n = 200
			if within {
				if err := rt.Set("step", step); err != nil {
					t.Fatal(err)
				}
				evalIn(t, rt, fmt.Sprintf("for (let i = 0; i < %d; i++) { step(i); churn(1) }", n))
			} else {
				for i := range n {
					step(i)
				}
			}
			// Some five values are given in a step, most of them strings that are only
			// compared. Those not let go of yet are the last group of 32, and what was
			// given in the five of Go's cycles that may pass until a group with a value that
			// is kept has been broken up and the others have been found dead.
			if got := h.HostRootsLiveCount(); got > len(kept)+32+5*5 {
				t.Errorf("%d slots are in use for %d values kept", got, len(kept))
			}
			for i, v := range kept {
				if s, err := v.Get("text"); err != nil || s.String() != fmt.Sprint("text ", i) {
					t.Errorf("the value given %d. is %v, %v in the end", i, s, err)
				}
			}
		})
	}
}
