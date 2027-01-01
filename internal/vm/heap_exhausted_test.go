package vm

import (
	"errors"
	"fmt"
	"runtime"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestHeapSpentEndsTheScript fills a small engine heap with each kind of
// thing a script makes, from its own code and inside built-ins' calls of it,
// garbage too where a built-in holds collections off (heap.ScansStack). Each
// ends with the error of the memory limit, uncaught, though the code that
// allocates may have no way to fail; and a runtime ended at a safepoint goes
// on with the next script.
func TestHeapSpentEndsTheScript(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, src string
		grows     bool // one table takes most of the heap
		noScan    bool // garbage alone: a collection would find room
	}{
		{"objects", `let a = []; for (;;) a = [a, {x: 1, y: {z: 2}}]`, false, false},
		{"arrays", `let a = []; for (;;) a = [a, [1, 2, 3]]`, false, false},
		{"elements", `let a = []; for (let i = 0; ; i++) a[i] = i + 0.5`, true, false},
		{"properties", `let o = {}; for (let i = 0; ; i++) o["p" + i] = i`, true, false},
		{"closures", `let a = []; for (;;) a = [a, () => a]`, false, false},
		{"strings", `let a = []; for (let i = 0; ; i++) a = [a, "abcdefghij".repeat(20) + i]`, false, false},
		{"map", `let m = new Map; for (let i = 0; ; i++) m.set(i, {i})`, true, false},
		{"set", `let m = new Set; for (let i = 0; ; i++) m.add("k" + i)`, true, false},
		{"weak map", `let m = new WeakMap, a = []; for (;;) { let k = {}; a.push(k); m.set(k, {k}) }`, true, false},
		{"generators", `function* g() { yield 1 } let a = []; for (;;) { let i = g(); i.next(); a = [a, i] }`, false, false},
		{"promises", `let a = []; for (;;) a = [a, Promise.resolve(1).then(() => a)]`, false, false},
		{"bigints", `let a = []; for (let i = 1n; ; i++) a = [a, i << 200n]`, false, false},
		{"inside forEach", `let a = []; [1].forEach(() => { for (;;) a = [a, {x: 1}] })`, false, false},
		{"garbage inside sort", `[2, 1].sort(() => { for (;;) ({x: [1, 2, 3]}) })`, false, true},
		{"Array.from", `Array.from({length: 1e8}, (_, i) => ({i}))`, true, false},
		{"JSON", `let s = "[" + "{\"a\":[1]},".repeat(1e4) + "0]", a = []; for (;;) a = [a, JSON.parse(s)]`, false, false},
		{"split", `let s = "ab,".repeat(1e4), a = []; for (;;) a = [a, s.split(",")]`, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			heavy(t)
			hooks := &heap.ReserveHooks{MaxCageBytes: 32 << 20}
			setTestSwitch(t, func(tc *testConfig) { tc.noStackScan = c.noScan })
			r := newTestRuntime(t, Config{HeapHooks: hooks})
			_, err := entryRun(t, r, "(function () { try { "+c.src+" } catch (e) { return 'caught ' + e } })()")
			if !errors.Is(err, ErrMemoryLimit) {
				t.Fatalf("got %v, want %v", err, ErrMemoryLimit)
			}
			// One allocation, of a table grown at the end, may find no room
			// in the reserve either: that alone closes the runtime.
			if r.AbnormalClosed() {
				if !c.grows {
					t.Error("the runtime was closed")
				}
				return
			}
			for i := range 2 {
				r.ClearStop()
				// No collection under a test's own function, which may hold what
				// it likes, where none reads its stack (mayCollect).
				if live := r.heap.MemoryStats().LastMajorLiveBytes; i == 0 && r.heap.ScansStack() && live > 1<<20 {
					t.Errorf("the next script starts with %d KB of the stopped one's", live>>10)
				}
				v, err := entryRun(t, r, `(() => { let a = []; for (let i = 0; i < 1e5; i++) a[i % 1e3] = {i}; return "" + a.length })()`)
				if err != nil || r.strGo(v.String()) != "1000" {
					t.Fatalf("the next script: %v, %v", v, err)
				}
			}
		})
	}
}

// entryRun runs src as a host's call does.
func entryRun(t *testing.T, r *Runtime, src string) (v Value, err error) {
	t.Helper()
	fn := compileForTest(t, src)
	g := r.EnterEntry(true, nil)
	defer g.ExitTo(&err)
	v, err = r.Run(fn)
	g.Complete()
	return v, err
}

// TestDroppedGoAtTheReserve: a host that drops each value it was given comes to the
// end of the heap's space, and the script is not stopped for it: Go's collector is
// run for what the host dropped. No limit was set, so that the reserve alone asks. A
// value that is held still counts.
func TestDroppedGoAtTheReserve(t *testing.T) {
	// Serial: forces collections.
	const values = 300
	for _, c := range []struct{ name, src string }{
		{"strings", `"x".repeat(1 << 20)`},
		{"small objects", `Array.from({length: 1e4}, (_, i) => ({i}))`},
	} {
		for _, held := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/held=%t", c.name, held), func(t *testing.T) {
				// Serial: forces collections.
				r := newTestRuntime(t, Config{HeapHooks: &heap.ReserveHooks{MaxCageBytes: 64 << 20}})
				fn := compileForTest(t, c.src)
				run := func() (cell *heap.RootCell, err error) {
					g := r.EnterEntry(true, nil)
					defer g.ExitTo(&err)
					v, err := r.Run(fn)
					if err == nil {
						cell = r.NewHostRoot(v)
					}
					g.Complete()
					return cell, err
				}
				var cells []*heap.RootCell
				for i := range values {
					cell, err := run()
					if held && errors.Is(err, ErrMemoryLimit) {
						return
					}
					if err != nil {
						t.Fatalf("value %d: %v (%d host roots)", i, err, r.heap.HostRootsLiveCount())
					}
					if held {
						cells = append(cells, cell)
					}
				}
				if held {
					t.Errorf("%d values held in 64 MiB", len(cells))
				}
			})
		}
	}
}

// TestDroppedBesideKeptGoAtTheLimit: a host that keeps one in so many of the values it is
// given and drops the others comes to its limit of memory, and the script is not stopped:
// what lies beside a value that is kept is asked about by itself then. Nothing else runs
// Go's collector.
func TestDroppedBesideKeptGoAtTheLimit(t *testing.T) {
	// Serial: forces collections, and holds the collector.
	holdCollector(t)
	const values, one = 60_000, 32
	r := newTestRuntime(t, Config{MemoryLimit: 64 << 20})
	fn := compileForTest(t, `new Array(500).fill(1)`) // 4 KB, 240 MB in all
	run := func() (cell *heap.RootCell, err error) {
		g := r.EnterEntry(true, nil)
		defer g.ExitTo(&err)
		v, err := r.Run(fn)
		if err == nil {
			cell = r.NewHostRoot(v)
		}
		g.Complete()
		return cell, err
	}
	var kept []*heap.RootCell
	for i := range values {
		cell, err := run()
		if err != nil {
			t.Fatalf("value %d, with %d kept: %v (%d host roots)", i, len(kept), err, r.heap.HostRootsLiveCount())
		}
		if i%one == 0 {
			kept = append(kept, cell)
		}
	}
	runtime.KeepAlive(kept)
}

// TestHeapCommitRefused has the system give no more memory at some point of
// a script: the host's call returns the error of the memory limit, and the
// process goes on, another runtime in it too. The last asks for its memory at
// once, by a built-in with no safepoint after.
func TestHeapCommitRefused(t *testing.T) {
	t.Parallel()
	if chunkedHeap {
		t.Skip("a 32-bit heap commits nothing: it maps each chunk")
	}
	other := newTestRuntime(t, Config{})
	for i, src := range []string{
		`(function () { let a = []; for (;;) a.push({x: [1]}) })()`,
		`(function () { let m = new Map; for (let i = 0; ; i++) m.set("k" + i, i) })()`,
		`(function () { let a = []; [1].map(() => { for (let i = 0; ; i++) a[i] = i }) })()`,
		`"y".repeat((1 << 29) - 30)`,
	} {
		left := 24 << 20
		r := newTestRuntime(t, Config{HeapHooks: &heap.ReserveHooks{
			MaxCageBytes: 1 << 30, // past what is committed: the system refuses, not the heap
			Commit: func(mem []byte) error {
				if left -= len(mem); left < 0 {
					return errors.New("no memory")
				}
				return nil
			},
		}})
		if _, err := entryRun(t, r, src); !errors.Is(err, ErrMemoryLimit) {
			t.Errorf("%s: got %v, want %v", src, err, ErrMemoryLimit)
		}
		if !r.AbnormalClosed() {
			t.Errorf("%s: the runtime was not closed", src)
		}
		if r.heap.Refusal() == nil {
			t.Errorf("%s: the heap was full", src)
		}
		if v, err := entryRun(t, other, `globalThis.n = (globalThis.n || 0) + 1`); err != nil || v != Int(i+1) {
			t.Errorf("%s: another runtime after it: %v, %v, want %d", src, v, err, i+1)
		}
	}
}

// A table of layouts that has given its last number but those kept back ends the
// script at a safepoint, as the end of the heap's space does; one whose layouts
// die goes on for as long as it likes, their numbers given again; and one that
// comes to no safepoint is ended at the very last, no number given twice.
func TestRecordNumbersEndTheScript(t *testing.T) {
	t.Parallel()
	const most = 30000
	for _, c := range []struct {
		name, src string
		ends      bool
		closes    bool // with no safepoint before the last number
	}{
		{"kept", `const a = []; for (let i = 0; i < 1e5; i++) a.push({["k" + i]: i}); return a.length`, true, false},
		{"kept under a built-in", `const a = []; [1].forEach(() => { for (let i = 0; i < 1e5; i++) a.push({["k" + i]: i}) }); return a.length`, true, false},
		{"made by a built-in", `return JSON.parse("[" + Array.from({length: 1e5}, (_, i) => '{"k' + i + '":1}').join() + "]").length`, true, true},
		{"dropped", `let n = 0; for (let i = 0; i < 1e5; i++) { const o = {["k" + i]: i}; n += o["k" + i] === i } return n`, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{HeapHooks: &heap.ReserveHooks{MaxRecords: most}})
			v, err := entryRun(t, r, "(function () { try { "+c.src+" } catch (e) { return 'caught ' + e } })()")
			if !c.ends {
				if err != nil || v != Int(1e5) {
					t.Fatalf("got %v, %v; want 100000", v, err)
				}
				if r.shapes.stats.Made < 1e5 {
					t.Fatalf("%d layouts were made, want 100000", r.shapes.stats.Made)
				}
				return
			}
			if !errors.Is(err, ErrMemoryLimit) {
				t.Fatalf("got %v, %v; want %v", v, err, ErrMemoryLimit)
			}
			if r.AbnormalClosed() != c.closes {
				t.Fatalf("the runtime was closed %v, want %v", r.AbnormalClosed(), c.closes)
			}
			if c.closes {
				return
			}
			r.ClearStop()
			v, err = entryRun(t, r, `(() => { const a = []; for (let i = 0; i < 5000; i++) a.push({["j" + i]: i}); return a.length })()`)
			if err != nil || v != Int(5000) {
				t.Fatalf("the next script: %v, %v; want 5000", v, err)
			}
		})
	}
}
