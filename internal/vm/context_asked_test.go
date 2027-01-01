package vm

import (
	"context"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// askedContext is a host's own context, whose Err comes to a safepoint of the runtime's
// and says nothing, though its Done has closed.
type askedContext struct {
	context.Context
	done  chan struct{}
	asked func()
}

func (c askedContext) Done() <-chan struct{} { return c.done }

func (c askedContext) Err() error { c.asked(); return nil }

// TestContextAskedInAWalk has a host's context answer in the midst of a built-in's walk
// with a call that would collect: nothing does, for some of what the built-in has is in
// a list of Go's alone.
func TestContextAskedInAWalk(t *testing.T) {
	t.Parallel()
	for _, walk := range []struct{ src, want string }{
		{`u64.toSorted()[1] + ""`, "9223372036854775809"},
		{`Object.entries(o)[19999] + ""`, "k19999,19999"},
		{`Object.values(big)[19999] + ""`, "9223372036854795807"},
		{`list.splice(0, 20000, ...list.slice(1)).length + String(list[19998])`, "200009223372036854795807"},
		{`Array.from(new Set(u64))[19999] + ""`, "9223372036854795807"},
		{`JSON.parse(text)[19999] + ""`, "s19999"},
	} {
		t.Run(walk.src, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Poison: true}}})
			ctx := askedContext{context.Background(), make(chan struct{}), nil}
			asked, collected := 0, 0
			ctx.asked = func() {
				if asked++; asked > 20 {
					return
				}
				n := r.heap.GCCycles()
				r.heap.RequestMajorGC()
				r.safepointGC()
				collected += int(r.heap.GCCycles() - n)
			}
			r.SetContext(ctx)
			r.defMethod(r.global, "end", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
				close(ctx.done)
				return Undefined, nil
			})
			v, err := r.Run(compileForTest(t, `var u64 = new BigUint64Array(20000).fill(2n ** 63n).map((x, i) => x + BigInt(i));
				var o = {}, big = {}, list = [...u64], text = JSON.stringify(Array.from(u64, (x, i) => "s" + i));
				for (var i = 0; i < 20000; i++) { o["k" + i] = i; big["k" + i] = 2n ** 63n + BigInt(i) }
				end(); String(`+walk.src+`)`))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != walk.want {
				t.Errorf("%s, want %s", got, walk.want)
			}
			if asked == 0 || collected != 0 {
				t.Errorf("asked %d times, with %d collections", asked, collected)
			}
		})
	}
}

// stoppedContext is a host's own context that ends with an error of the host's own.
type stoppedContext struct {
	context.Context
	done chan struct{}
	err  error
}

func (c stoppedContext) Done() <-chan struct{} { return c.done }

func (c stoppedContext) Err() error { return c.err }

// askedError is an error of the host's own with every method that is asked of one.
type askedError struct{ asked func(method string) }

func (e askedError) Error() string { e.asked("Error"); return "stopped by the host" }
func (e askedError) Unwrap() error { e.asked("Unwrap"); return nil }
func (e askedError) Is(error) bool { e.asked("Is"); return false }
func (e askedError) As(any) bool   { e.asked("As"); return false }

// TestStopAskedInABuiltin: what stops a script may be an error of the host's own, whose
// methods may come to a safepoint. In the middle of a built-in it is asked with
// collections held off, and by a collection not at all.
func TestStopAskedInABuiltin(t *testing.T) {
	t.Parallel()
	for _, src := range []string{
		`JSON.stringify({ a: "x" + 1, b: { toJSON() { stop() } } })`,
		`JSON.parse('[1, { "a": 2 }]', stop)`,
		`"a1b2".replace(/\d/g, stop)`,
		`"a1b2".replaceAll("b", stop)`,
		`end(); /(a*)*b/.exec("a".repeat(40))`,
		`end(); "a".repeat(40).replace(/(a*)*b/g, "c")`,
		`end(); "a".repeat(40).split(/(a*)*b/)`,
		`end(); "a".repeat(40).match(/(a*)*b/g)`,
		`end(); /(a*)*b/y.test("a".repeat(40))`,
		`[3, 2, 1].sort(stop)`,
		`new Promise(stop)`,
		`(async () => { stop() })()`,
		`Promise.resolve(1).then(stop)`,
		`for (const x of { [Symbol.iterator]() { return { next() { return { value: 1 } }, return: stop } } }) break`,
		`Array.from({ [Symbol.iterator]() { return { next: stop, return() { return {} } } } })`,
		`Temporal.PlainDate.from({ get year() { stop() }, month: 1, day: 1 })`,
		`new Date(2026, 1, 1).toLocaleString("en", { get era() { stop() } })`,
		`new Proxy({}, { get: stop }).x + ""`,
		`{ using a = { [Symbol.dispose]: stop } }`,
	} {
		t.Run(src, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Poison: true}}})
			open := map[string]int{}
			fail := askedError{func(method string) {
				if r.heap.NoGC() == 0 {
					open[method]++
				}
				r.heap.RequestMajorGC()
				r.safepointGC()
			}}
			ctx := stoppedContext{context.Background(), make(chan struct{}), fail}
			r.SetContext(ctx)
			r.defMethod(r.global, "end", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
				close(ctx.done)
				return Undefined, nil
			})
			_, err := r.Run(compileForTest(t, `function stop() { end(); for (;;); }; `+src))
			if err == nil {
				err = r.DrainJobs()
			}
			if got, ok := err.(askedError); !ok {
				t.Fatalf("ended with %v (%T), not what stopped it", got, err)
			}
			r.heap.CollectMajor()
			if len(open) != 0 {
				t.Errorf("asked where a collection may run: %v", open)
			}
		})
	}
}
