package vm

import (
	"bytes"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestGivenBackWhole has the host take the runtime and give it back, and another goroutine
// take it as a look does where nobody has it. Each finds all that the last one left and
// leaves something else: words on lines of their own, and bytes that are copied at once. A
// giving back that is seen before what was written shows here, and so does a taking that
// two can do at once. QUICKJS_GIVE_ROUNDS=n has it go on n times as long, for a run by hand.
func TestGivenBackWhole(t *testing.T) {
	t.Parallel()
	holds := 200_000
	if n, err := strconv.Atoi(os.Getenv("QUICKJS_GIVE_ROUNDS")); err == nil && n > 0 {
		holds *= n
	}
	r := newTestRuntime(t, Config{})
	r.IdleClock(nil, false) // no look but the test's
	type line struct {
		n uint64
		_ [120]byte
	}
	left := &struct { // what who has the runtime writes, with no lock and no atomic
		n     uint64
		lines [32]line
		bytes [3000]byte
	}{}
	var wrong atomic.Pointer[string]
	hold := func(who string, buf *[3000]byte) {
		n := left.n
		for i := range left.lines {
			if got := left.lines[i].n; got != n {
				s := fmt.Sprintf("%s finds %d in line %d, and %d before", who, got, i, n)
				wrong.CompareAndSwap(nil, &s)
			}
		}
		*buf = left.bytes
		if bytes.Count(buf[:], []byte{byte(n)}) != len(buf) {
			s := fmt.Sprintf("%s finds bytes that are not all %d", who, byte(n))
			wrong.CompareAndSwap(nil, &s)
		}
		n++
		for i := range buf {
			buf[i] = byte(n)
		}
		left.n = n
		left.bytes = *buf
		for i := range left.lines {
			left.lines[i].n = n
		}
	}
	var stop atomic.Bool
	var looks atomic.Uint64
	done := make(chan struct{})
	go func() {
		defer close(done)
		d, buf := &r.idle, new([3000]byte)
		for !stop.Load() {
			d.mu.Lock()
			if d.use.CompareAndSwap(useNone, useIdle) {
				hold("a look", buf)
				r.giveUp()
				looks.Add(1)
			}
			d.mu.Unlock()
			runtime.Gosched() // for the host, where there is but one CPU
		}
	}()
	buf, seen := new([3000]byte), uint64(0)
	for i := 0; i < holds && wrong.Load() == nil; i++ {
		r.take()
		hold("the host", buf)
		r.giveUp()
		if i%16 == 0 {
			for looks.Load() == seen {
				runtime.Gosched()
			}
			seen = looks.Load()
		}
	}
	stop.Store(true)
	<-done
	if s := wrong.Load(); s != nil {
		t.Fatal(*s)
	}
	if n := left.n; n != uint64(holds)+looks.Load() {
		t.Errorf("%d holds are counted, want %d of the host's and %d looks", n, holds, looks.Load())
	}
	t.Logf("%d holds of the host's, %d looks", holds, looks.Load())
}

// TestReadsBesideLooks reads numbers, objects and strings, and what a getter gives, in scopes
// and without, while the runtime is collected without a pause on other goroutines and what
// dies is overwritten. Each read takes the runtime and gives it back: one that is made while
// a look has it gives a wrong answer. Every round the script lets go of what was read, and the reads go on
// once a collection has been made of it. QUICKJS_GIVE_ROUNDS is TestGivenBackWhole's.
func TestReadsBesideLooks(t *testing.T) {
	t.Parallel()
	rounds := 20
	if n, err := strconv.Atoi(os.Getenv("QUICKJS_GIVE_ROUNDS")); err == nil && n > 0 {
		rounds *= n
	}
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Poison: true}}})
	type rooted struct {
		v    Value
		root *heap.RootCell
	}
	entered, handed := 0, 0
	get := func(o rooted, scope *heap.RootCell, name string) (got rooted) {
		t.Helper()
		v, root, how := r.ReadProp(o.v, scope, name)
		if how != ReadMade {
			var g EntryGuard
			var err error
			if how == ReadGetter {
				handed++
				r.EnterFound(&g, nil)
				defer g.Exit()
				v, err = r.GetFound(v, o.v)
			} else {
				entered++
				r.EnterGuard(true, &g, nil)
				defer g.Exit()
				v, err = r.GetProp(o.v, r.Intern(name))
			}
			if err != nil {
				t.Error(err)
			}
			if root = scope; scope != nil {
				r.KeepInScope(scope, v)
			} else if v.NeedsHostRoot() {
				root = r.NewHostRoot(v)
			}
			g.Complete()
		}
		runtime.KeepAlive(o.root)
		return rooted{v, root}
	}
	text := func(s rooted) string {
		r.BeginUse()
		defer r.EndUse()
		defer runtime.KeepAlive(s.root)
		return r.strGo(s.v.String())
	}
	collections := func() uint64 {
		r.BeginUse()
		defer r.EndUse()
		return r.heap.MemoryStats().MajorGCs
	}
	r.BeginUse()
	global := rooted{v: Obj(r.global)}
	r.EndUse()
	r.IdleClock(func(_ time.Duration, f func()) { go f() }, true) // until the test ends (endLooks)
	began, reads := collections(), 0
	for i := range rounds {
		if _, err := entryRun(t, r, fmt.Sprintf(`globalThis.o = { n: %d, s: "text " + %[1]d, c: { n: %[1]d, s: "child " + %[1]d }, get g() { return { n: this.n, s: "child " + this.n } } }; 0`, i)); err != nil {
			t.Fatal(err)
		}
		o, wantText, wantChild := get(global, nil, "o"), fmt.Sprint("text ", i), fmt.Sprint("child ", i)
		read := func(o rooted, scope *heap.RootCell) {
			t.Helper()
			n, s, c := get(o, scope, "n"), get(o, scope, "s"), get(o, scope, "c")
			m, d := get(c, scope, "n"), get(c, scope, "s")
			if !n.v.IsNumber() || n.v.Number() != float64(i) || !m.v.IsNumber() || m.v.Number() != float64(i) {
				t.Fatalf("round %d: the numbers are %x and %x", i, uint64(n.v), uint64(m.v))
			}
			if s, d := text(s), text(d); s != wantText || d != wantChild {
				t.Fatalf("round %d: the strings are %q and %q", i, s, d)
			}
			c = get(o, scope, "g")
			if m, d = get(c, scope, "n"), get(c, scope, "s"); m.v.Number() != float64(i) || text(d) != wantChild {
				t.Fatalf("round %d: a getter's object has %x and %q", i, uint64(m.v), text(d))
			}
			reads += 8
		}
		for range 50 {
			read(o, nil)
			var s heap.Scope
			s.Begin()
			for range 10 {
				read(o, s.Cell())
			}
			r.BeginUse()
			r.CloseScope(s.Cell())
			r.EndUse()
		}
		for n := collections(); collections() == n; {
			runtime.Gosched()
		}
		read(o, nil)
	}
	n := collections() - began
	if entered*2 > reads {
		t.Errorf("%d of %d reads took an entry, want less than half", entered, reads)
	}
	if handed == 0 {
		t.Error("no read handed on a getter")
	}
	t.Logf("%d collections beside %d reads, %d of which took an entry and %d handed on a getter", n, reads, entered, handed)
}
