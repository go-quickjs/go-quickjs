package stdlib

import (
	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
)

// Timers installs setTimeout, setInterval, their clear counterparts and
// queueMicrotask.
//
// A timer needs somewhere to run, which is the loop: a callback is not run by
// whatever armed it but by the loop, on the loop's goroutine, when its time
// comes. A host that installs timers and never runs the loop has armed nothing.
//
// The identifiers handed back are numbers, as on the web, and are not reused
// while the timer they name is armed.
// maxTimeoutMS is the longest delay a timer keeps, 2**31-1 milliseconds,
// as the web and node keep it.
const maxTimeoutMS = 1<<31 - 1

func Timers(rt *quickjs.Runtime, loop *Loop) error {
	if err := hostaccess.Usable(rt); err != nil {
		return err
	}
	set := func(name string, kind timerKind) error {
		return rt.Set(name, func(r *quickjs.Runtime, fn quickjs.Value, delay quickjs.Value, rest ...quickjs.Value) (float64, error) {
			if !fn.IsFunction() {
				return 0, rt.Throw(rt.NewError("TypeError",
					"the first argument must be a function"))
			}
			args := make([]any, len(rest))
			for i, v := range rest {
				args[i] = v
			}
			return float64(loop.arm(fn, delay.Float(), kind, args)), nil
		})
	}
	if err := set("setTimeout", timerOnce); err != nil {
		return err
	}
	if err := set("setInterval", timerRepeats); err != nil {
		return err
	}

	clear := func(id float64) { loop.timers.cancel(int64(id)) }
	if err := rt.Set("clearTimeout", clear); err != nil {
		return err
	}
	if err := rt.Set("clearInterval", clear); err != nil {
		return err
	}

	// queueMicrotask runs before any timer, whatever its delay: it is a job
	// rather than a task, and the queue drains between them.
	return rt.Set("queueMicrotask", func(fn quickjs.Value) error {
		if !fn.IsFunction() {
			return rt.Throw(rt.NewError("TypeError", "the argument must be a function"))
		}
		rt.EnqueueJob(func() {
			// What it throws is uncaught, as in Node, where it ends the
			// program as a timer's does: Run returns it.
			if _, err := fn.Call(); err != nil {
				loop.fail(err)
			}
		})
		return nil
	})
}
