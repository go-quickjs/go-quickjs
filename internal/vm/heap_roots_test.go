package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// rootLists are the runtime's lists of roots whose length a script decides: make
// is a script that adds n entries to one, and leaves them there.
var rootLists = []struct{ name, make string }{
	{"jobs of reactions", `for (let i = 0; i < n; i++) Promise.resolve({i}).then(function (v) { return v })`},
	{"jobs of thenables", `for (let i = 0; i < n; i++) Promise.resolve({}).constructor.resolve({then(f) { f({i}) }})`},
	{"jobs of awaits", `async function f(o) { await o; return o } for (let i = 0; i < n; i++) f({i})`},
	{"jobs of an async generator's", `async function* g(o) { yield o; yield {o} } for (let i = 0; i < n; i++) { const it = g({i}); it.next(); it.next() }`},
	{"jobs of combinators", `for (let i = 0; i < n; i++) Promise.all([i, {i}])`},
	{"microtasks", `for (let i = 0; i < n; i++) queueMicrotask(function () { return i })`},
	{"rejections nobody takes", `for (let i = 0; i < n; i++) Promise.reject({i})`},
}

// TestRootsOfAMinorDoNotGrow: what a minor collection reads as roots does not
// grow with what waits in a list since before the last one, and what a major one
// reads grows with it once.
func TestRootsOfAMinorDoNotGrow(t *testing.T) {
	t.Parallel()
	for _, l := range rootLists {
		t.Run(l.name, func(t *testing.T) {
			t.Parallel()
			const n = 1000
			var minor, major [3]int
			for i := range minor {
				r := newTestRuntime(t, Config{})
				stressRun(t, r, fmt.Sprintf(`{ const n = %d; %s }`, n*i, l.make))
				r.heap.CollectMinor()
				minor[i], major[i] = r.heap.RootsVisited(false), r.heap.RootsVisited(true)
				if err := r.DrainJobs(); err != nil {
					t.Fatal(err)
				}
			}
			if minor[2] > minor[0]+n/10 {
				t.Errorf("a minor collection reads %v roots with 0, %d and %d entries", minor, n, 2*n)
			}
			if one, two := major[1]-major[0], major[2]-major[0]; one < n/2 || two > one*21/10 {
				t.Errorf("a major collection reads %v roots with 0, %d and %d entries", major, n, 2*n)
			}
		})
	}
}

// TestSeenRootsAreChecked: a heap that checks what is remembered finds a young
// object in an entry that the last collection visited, and in no other.
func TestSeenRootsAreChecked(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		list, make string
		write      func(r *Runtime, i int, o Object)
	}{
		{"the jobs that wait", `for (let i = 0; i < 10; i++) Promise.resolve({i}).then(function (v) { return v })`,
			func(r *Runtime, i int, o Object) { r.microtasks[i].value = Obj(o) }},
		{"the rejections nobody has taken", `for (let i = 0; i < 10; i++) Promise.reject({i})`,
			func(r *Runtime, i int, o Object) { r.maybeUnhandled[i] = o }},
	} {
		r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Remembered: 1}}})
		stressRun(t, r, c.make)
		r.heap.CollectMinor()
		stressRun(t, r, c.make) // which the next collection looks at
		c.write(r, 12, r.newObj(r.proto.object, ClassObject))
		if l := r.heap.Unremembered(); len(l) != 0 {
			t.Errorf("%s: before the fault: %q", c.list, l)
		}
		c.write(r, 3, r.newObj(r.proto.object, ClassObject))
		want := "in entry 3 of " + c.list
		if l := r.heap.Unremembered(); len(l) != 1 || !strings.Contains(l[0], want) {
			t.Errorf("found %q, want one with %q", l, want)
		}
		r.heap.EndCollections()
	}
}

// TestJobsOverCollections: what jobs hold outlives the minor and the major
// collections that come while they wait, and while the queue is used up, moved
// down and filled again.
func TestJobsOverCollections(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		checks heap.Checks
		steps  heap.StepMode
	}{
		{checks: heap.Checks{Poison: true, Remembered: 1}},
		{checks: heap.Checks{Poison: true, Remembered: 1}, steps: heap.StepMode{On: true, Small: true, Every: 1, Objects: 300, Hold: 4}},
		{checks: heap.Checks{Stress: heap.StressMinor, Every: 50, VerifyMinor: true, Remembered: 1}},
		{checks: heap.Checks{Stress: heap.StressMajor, Every: 50, Remembered: 1}},
	} {
		r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &c.checks, heapSteps: &c.steps}})
		lost := 0
		r.OnUnhandledRejection(func(reason, _ Value) {
			i, err := r.getProp(reason.Object(), r.atoms.intern("i"), reason)
			if err != nil {
				t.Error(err)
			}
			lost += int(i.Number())
		})
		stressRun(t, r, `
			var sum = 0, n = 100;
			async function later(o) { await o; const p = {i: o.i}; await null; return p }
			async function* gen(o) { const got = yield {i: o.i}; yield {i: got.i + o.i} }
			function start(k) {
				for (let i = 0; i < n; i++) {
					Promise.resolve({i}).then(function (v) { sum += v.i; if (k) queueMicrotask(function () { sum += v.i }) });
					later({i}).then(function (v) { sum += v.i });
					Promise.all([{i}, later({i})]).then(function (l) { sum += l[0].i + l[1].i });
					const it = gen({i});
					it.next(); it.next({i}).then(function (v) { sum += v.value.i });
					Promise.reject({i});
				}
			}
			start(1)`)
		r.heap.CollectMinor()
		stressRun(t, r, `start(0)`)
		r.heap.CollectMinor()
		r.heap.CollectMajor()
		stressRun(t, r, `Promise.resolve().then(function () { start(1) })`)
		if err := r.DrainJobs(); err != nil {
			t.Fatal(err)
		}
		// 3 times: the reaction, the async function, the combinator's two and the
		// generator's two; and twice the microtask.
		if got, want := stressRun(t, r, `String(sum)`)+fmt.Sprint(" ", lost), fmt.Sprintf("%d %d", (3*6+2)*100*99/2, 3*100*99/2); got != want {
			t.Errorf("%+v: got %s, want %s", c, got, want)
		}
		// The lists begin anew, each time with fewer entries than the last had.
		for n := 3; n > 0; n-- {
			stressRun(t, r, fmt.Sprintf(`sum = 0; for (let i = 0; i < %d; i++) { Promise.reject({i: 1}); Promise.resolve({i}).then(function (v) { sum++ }) }`, n))
			r.heap.CollectMinor()
			lost = 0
			if err := r.DrainJobs(); err != nil {
				t.Fatal(err)
			}
			if got := stressRun(t, r, `String(sum)`); got != fmt.Sprint(n) || lost != n {
				t.Errorf("%+v: anew, got %s and %d, want %d", c, got, lost, n)
			}
		}
	}
}
