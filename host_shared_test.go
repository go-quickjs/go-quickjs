package quickjs_test

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// callsBeside are calls into the runtime that wait, under what the script calls,
// until they are let go on.
var callsBeside = []struct {
	name string
	do   func(rt *quickjs.Runtime, wait func()) error
	// framed calls wait in the host's own code: what they have on the stack tells.
	framed bool
}{
	{"a module's loader", func(rt *quickjs.Runtime, wait func()) error {
		rt.SetModuleLoader(func(name, _ string) (string, string, error) { wait(); return "export default 1", name, nil })
		_, err := rt.EvalModule("main", "import 'one'")
		return err
	}, false},
	{"a built-in's callback", func(rt *quickjs.Runtime, wait func()) error {
		if err := rt.Set("wait", wait); err != nil {
			return err
		}
		_, err := rt.Eval("[1].map(() => wait())")
		return err
	}, false},
	{"a function of the host's", func(rt *quickjs.Runtime, wait func()) error {
		if err := rt.Set("wait", wait); err != nil {
			return err
		}
		_, err := rt.Eval("wait()")
		return err
	}, true},
}

// hostEnds are the ways to the host's own code that runs open: a function that a script
// calls, one that was posted, and one that was queued as a job.
var hostEnds = map[string]func(rt *quickjs.Runtime, fn func()) error{
	"called": func(rt *quickjs.Runtime, fn func()) error {
		if err := rt.Set("host", fn); err != nil {
			return err
		}
		_, err := rt.Eval("(function () { host(); return 1 })()")
		return err
	},
	"posted": func(rt *quickjs.Runtime, fn func()) error {
		rt.StartAsyncWork().Complete(func(error) { fn() })
		return rt.RunJobs()
	},
	"queued": func(rt *quickjs.Runtime, fn func()) error {
		rt.EnqueueJob(fn)
		return rt.RunJobs()
	},
}

// caught is what fn panics with, or its error.
func caught(fn func() error) (p any, err error) {
	defer func() { p = recover() }()
	return nil, fn()
}

// The host's code that returns while a call it had another goroutine make is under
// way panics, and says why.
func TestHostCodeReturnsUnderACall(t *testing.T) {
	t.Parallel()
	for end, run := range hostEnds {
		for _, c := range callsBeside {
			t.Run(end+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				rt := quickjs.New()
				waits, goOn, done := make(chan bool), make(chan bool), make(chan error, 1)
				p, err := caught(func() error {
					return run(rt, func() {
						go func() {
							_, err := caught(func() error { return c.do(rt, func() { waits <- true; <-goOn }) })
							done <- err
						}()
						<-waits
					})
				})
				close(goOn)
				<-done
				rt.Close()
				want := "the runtime is used by two goroutines at once: "
				switch {
				case c.framed && end != "called": // its frames, once the jobs have run
					want = quickjs.ErrClosed.Error()
				case c.framed:
					want = "a call that another goroutine made and that is under way still"
				case end == "called":
					want += "the Go function github.com/go-quickjs/go-quickjs_test.TestHostCodeReturnsUnderACall"
				case end == "queued":
					want += "a function that EnqueueJob was given returned"
				default:
					want += "a function that was posted returned"
				}
				// Eval makes an error of the panic (ErrInternal), RunJobs does not.
				if p == nil && err == nil || !strings.Contains(fmt.Sprint(p, err), want) {
					t.Errorf("it ends with the panic %v and the error %v, want %q", p, err, want)
				}
			})
		}
	}
}

// Whatever way the host's code ends, with no call under way it ends in that way.
func TestHostCodeEndsWithNoCallUnderWay(t *testing.T) {
	t.Parallel()
	beside := func(fn func()) { // on another goroutine, waited for
		done := make(chan bool)
		go func() { defer close(done); defer func() { recover() }(); fn() }()
		<-done
	}
	own := errors.New("its own")
	for _, c := range []struct {
		name string
		host func(rt *quickjs.Runtime)
		want string // the panic; "exit" for the goroutine's end
	}{
		{"returns", func(*quickjs.Runtime) {}, ""},
		{"after a call", func(rt *quickjs.Runtime) { beside(func() { rt.Eval("[1].map(() => 1)") }) }, ""},
		{"after a call that throws", func(rt *quickjs.Runtime) { beside(func() { rt.Eval("throw 1") }) }, ""},
		{"after a call of its own that throws", func(rt *quickjs.Runtime) { rt.Eval("throw 1") }, ""},
		{"after calls within calls", func(rt *quickjs.Runtime) {
			rt.Set("deeper", func() { beside(func() { rt.Eval("1") }) })
			beside(func() { rt.Eval("deeper(); [1].map(() => deeper())") })
		}, ""},
		{"panics", func(*quickjs.Runtime) { panic(own) }, own.Error()},
		{"panics after a call", func(rt *quickjs.Runtime) { beside(func() { rt.Eval("1") }); panic(own) }, own.Error()},
		{"exits", func(*quickjs.Runtime) { runtime.Goexit() }, "exit"},
		{"after a call that panicked", func(rt *quickjs.Runtime) {
			rt.Set("panics", func() { panic(own) })
			beside(func() { rt.Eval("panics()") })
		}, own.Error()},
		{"after a call whose goroutine exited", func(rt *quickjs.Runtime) {
			rt.Set("exits", func() { runtime.Goexit() })
			beside(func() { rt.Eval("exits()") })
		}, "the goroutine exited under a call into the runtime"},
		{"closes the runtime", func(rt *quickjs.Runtime) { rt.Close() }, "closed"},
	} {
		for end, run := range hostEnds {
			t.Run(end+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				rt := quickjs.New()
				got := "exit"
				done := make(chan bool)
				go func() {
					defer close(done)
					p, err := caught(func() error { got = "exit"; err := run(rt, func() { c.host(rt) }); got = ""; return err })
					switch {
					case p != nil:
						got = fmt.Sprint(p)
					case errors.Is(err, quickjs.ErrClosed):
						got = "closed"
					case err != nil:
						got, _, _ = strings.Cut(strings.TrimPrefix(err.Error(), "quickjs: internal error: "), "\n")
					}
				}()
				<-done
				rt.Close()
				want := c.want
				if end != "called" && strings.HasPrefix(c.name, "after a call ") && want != "" {
					want = "closed" // the panic is known, and the jobs' run ends so
				}
				if got != want {
					t.Errorf("it ends with %q, want %q", got, want)
				}
			})
		}
	}
	t.Run("called/an error", func(t *testing.T) {
		t.Parallel()
		rt := quickjs.New()
		defer rt.Close()
		if err := rt.Set("host", func() error { return own }); err != nil {
			t.Fatal(err)
		}
		if v, err := rt.Eval("try { host() } catch (e) { e.message }"); err != nil || v.String() != own.Error() {
			t.Errorf("it throws %v, %v", v, err)
		}
	})
}

// A Go function that script calls comes to another of the host's with no script between:
// by constructing with one, by a getter that is one, by converting an object, through a
// built-in that calls one. Each returns, and what called it had the runtime alone.
func TestHostCodeCallsHostCodeWithNoScriptBetween(t *testing.T) {
	t.Parallel()
	for _, jit := range []bool{false, true} {
		var opts []quickjs.Option
		if jit {
			opts = append(opts, quickjs.WithJIT())
		}
		rt := quickjs.New(opts...)
		defer rt.Close()
		inners := 0
		if err := rt.Set("inner", func() int { inners++; return 7 }); err != nil {
			t.Fatal(err)
		}
		values, err := rt.Eval(`[inner, Promise, class { constructor() { inner() } }, new Proxy(class {}, { construct: inner }),
			Object.defineProperty({}, "got", { get: inner }), { valueOf: inner, toString: inner }, [1, 2].map, () => inner()]`)
		if err != nil {
			t.Fatal(err)
		}
		at := func(i int) quickjs.Value {
			v, err := values.Index(i)
			if err != nil {
				t.Error(err)
			}
			return v
		}
		inner := at(0)
		ways := []struct {
			name string
			do   func() (quickjs.Value, error)
			want string // the error, for one that ends with one
		}{
			{"new Promise(inner)", func() (quickjs.Value, error) { return at(1).New(inner) }, ""},
			{"new of a class whose constructor calls inner", func() (quickjs.Value, error) { return at(2).New() }, ""},
			{"new of a proxy with inner as its trap", func() (quickjs.Value, error) { return at(3).New() }, "TypeError"},
			{"a getter", func() (quickjs.Value, error) { return at(4).Get("got") }, ""},
			{"a conversion to a string", func() (quickjs.Value, error) { _ = at(5).String(); return inner, nil }, ""},
			{"a conversion to a number", func() (quickjs.Value, error) { _ = at(5).Float(); return inner, nil }, ""},
			{"a built-in's callback", func() (quickjs.Value, error) { return at(6).CallWithThis(values, inner) }, ""},
			{"script", func() (quickjs.Value, error) { return at(7).Call() }, ""},
		}
		for _, w := range ways {
			for _, twice := range []int{1, 2} {
				inners = 0
				if err := rt.Set("host", func() {
					for range twice {
						if _, err := w.do(); err == nil != (w.want == "") || err != nil && !strings.Contains(err.Error(), w.want) {
							t.Errorf("%s, jit %v: %v, want %q", w.name, jit, err, w.want)
						}
					}
				}); err != nil {
					t.Fatal(err)
				}
				if v, err := rt.Eval("(function () { host(); return 1 })()"); err != nil || v.Int() != 1 {
					t.Errorf("%s, jit %v: the script returns %v, %v", w.name, jit, v, err)
				}
				if inners < twice && w.want == "" {
					t.Errorf("%s, jit %v: the inner function ran %d times", w.name, jit, inners)
				}
			}
		}
	}
}
