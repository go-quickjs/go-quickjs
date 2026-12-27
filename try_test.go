package quickjs_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// eachTry runs fn on a runtime without the JIT and on one with it, whose
// script has throws, an Error's thrower, and boom, a Go function that
// panics with errSentinel.
func eachTry(t *testing.T, fn func(t *testing.T, rt *quickjs.Runtime)) {
	for name, opts := range map[string][]quickjs.Option{"interpreter": nil, "jit": {quickjs.WithJIT()}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt := quickjs.New(opts...)
			t.Cleanup(func() { rt.Close() })
			rt.Set("boom", func() { panic(errSentinel) })
			if _, err := rt.Eval(`function throws() { throw new RangeError("the script's own") }`); err != nil {
				t.Fatal(err)
			}
			fn(t, rt)
		})
	}
}

func getValue(t *testing.T, rt *quickjs.Runtime, src string) quickjs.Value {
	t.Helper()
	v, err := rt.Eval(src)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// checkTryInternal fails t unless err is ErrInternal of a panic with value,
// raised in this file.
func checkTryInternal(t *testing.T, err error, value string) {
	t.Helper()
	if !errors.Is(err, quickjs.ErrInternal) || !strings.HasPrefix(err.Error(), "quickjs: internal error: "+value+"\n") ||
		!strings.Contains(err.Error(), "try_test.go") {
		t.Errorf("got %v; want ErrInternal naming %q and its stack", err, value)
	}
}

func checkOpen(t *testing.T, rt *quickjs.Runtime, open bool) {
	t.Helper()
	want := quickjs.ErrClosed
	if open {
		want = nil
	}
	if _, err := rt.Eval("1"); err != want {
		t.Errorf("the runtime after: %v; want %v", err, want)
	}
}

// TestTryPanic checks a panic inside fn: its own, with no script called; of
// a direct call; and of a value that is no error.
func TestTryPanic(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, value string
		fn          func(rt *quickjs.Runtime) error
	}{
		{"fn's own", "mine", func(*quickjs.Runtime) error { panic("mine") }},
		{"nil", new(runtime.PanicNilError).Error(), func(*quickjs.Runtime) error { panic(nil) }},
		{"a call", errSentinel.Error(), func(rt *quickjs.Runtime) error {
			f, err := rt.Get("boom")
			if err != nil {
				return err
			}
			_, err = f.Call()
			return err
		}},
		{"a getter", errSentinel.Error(), func(rt *quickjs.Runtime) error {
			v, err := rt.Eval("({ get a() { boom() } })")
			if err != nil {
				return err
			}
			_, err = v.Get("a")
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eachTry(t, func(t *testing.T, rt *quickjs.Runtime) {
				checkTryInternal(t, rt.Try(func() error { return tc.fn(rt) }), tc.value)
				checkOpen(t, rt, false)
			})
		})
	}
}

// TestTryUnderScript checks Try in a Go function that script called: a panic
// goes through it to the outermost Eval or Try, which returns ErrInternal of
// the first panic, and nothing of the Go function or the script after it
// runs.
func TestTryUnderScript(t *testing.T) {
	t.Parallel()
	for _, outermost := range []string{"Eval", "Try"} {
		t.Run(outermost, func(t *testing.T) {
			t.Parallel()
			eachTry(t, func(t *testing.T, rt *quickjs.Runtime) {
				ranOn := false
				rt.Set("on", func() { ranOn = true })
				rt.Set("inner", func() {
					rt.Try(func() error {
						boom, err := rt.Get("boom")
						if err != nil {
							return err
						}
						_, err = boom.Call()
						return err
					})
					ranOn = true
				})
				const src = "try { inner() } catch { on() } finally { on() }"
				var err error
				if outermost == "Eval" {
					_, err = rt.Eval(src)
				} else {
					fn := getValue(t, rt, "(function () { "+src+" })")
					err = rt.Try(func() error {
						_, err := fn.Call()
						ranOn = true
						return err
					})
				}
				checkTryInternal(t, err, errSentinel.Error())
				if ranOn {
					t.Error("something ran after the panic")
				}
				checkOpen(t, rt, false)
			})
		})
	}
}

// TestTryUnderScriptFirstPanic checks that the outermost Try's error is of
// the first panic, where the Go function between recovers it and panics
// with another.
func TestTryUnderScriptFirstPanic(t *testing.T) {
	t.Parallel()
	eachTry(t, func(t *testing.T, rt *quickjs.Runtime) {
		boom := getValue(t, rt, "(function () { boom() })")
		rt.Set("inner", func() {
			defer func() {
				recover()
				panic("a second")
			}()
			boom.Call()
		})
		fn := getValue(t, rt, "(function () { inner() })")
		_, err := rt.Eval("inner()")
		checkTryInternal(t, err, errSentinel.Error())
		if err := rt.Try(func() error { _, err := fn.Call(); return err }); err != quickjs.ErrClosed {
			t.Errorf("Try after: %v; want ErrClosed", err)
		}
	})
}

// TestTryGoexit checks a goroutine's exit inside fn: Try does not return,
// and the runtime is closed if script was running, and works on if not.
func TestTryGoexit(t *testing.T) {
	t.Parallel()
	for _, script := range []bool{false, true} {
		t.Run(map[bool]string{false: "no script", true: "script"}[script], func(t *testing.T) {
			t.Parallel()
			eachTry(t, func(t *testing.T, rt *quickjs.Runtime) {
				rt.Set("exit", func() { runtime.Goexit() })
				exit := getValue(t, rt, "(function () { exit() })")
				returned := false
				done := make(chan struct{})
				go func() {
					defer close(done)
					rt.Try(func() error {
						if script {
							exit.Call()
						}
						runtime.Goexit()
						return nil
					})
					returned = true
				}()
				<-done
				if returned {
					t.Error("Try returned")
				}
				want := error(nil)
				if script {
					want = quickjs.ErrClosed
				}
				if err := rt.Try(func() error { return nil }); err != want {
					t.Errorf("the next Try: %v; want %v", err, want)
				}
				checkOpen(t, rt, !script)
			})
		})
	}
}

// TestTryClosed checks Try on a closed runtime: ErrClosed itself, and fn not
// run.
func TestTryClosed(t *testing.T) {
	t.Parallel()
	eachTry(t, func(t *testing.T, rt *quickjs.Runtime) {
		rt.Close()
		ran := 0
		if err := rt.Try(func() error { ran++; return nil }); err != quickjs.ErrClosed || ran != 0 {
			t.Errorf("got %v, and fn ran %d times; want ErrClosed itself, and 0", err, ran)
		}
	})
}

// TestTryCloses checks an fn that closes the runtime: its later calls get
// ErrClosed, and Try returns what fn returns.
func TestTryCloses(t *testing.T) {
	t.Parallel()
	own := errors.New("fn's own error")
	for _, want := range []error{nil, own} {
		t.Run(map[bool]string{true: "nil", false: "error"}[want == nil], func(t *testing.T) {
			t.Parallel()
			eachTry(t, func(t *testing.T, rt *quickjs.Runtime) {
				fn := getValue(t, rt, "(function () {})")
				if err := rt.Try(func() error {
					rt.Close()
					if _, err := fn.Call(); err != quickjs.ErrClosed {
						t.Errorf("a call after Close: %v; want ErrClosed", err)
					}
					return want
				}); err != want {
					t.Errorf("got %v; want fn's %v itself", err, want)
				}
				checkOpen(t, rt, false)
			})
		})
	}
}

// TestTryPanicAfterClose checks an fn that closes the runtime and then
// panics: the panic is Try's error all the same.
func TestTryPanicAfterClose(t *testing.T) {
	t.Parallel()
	eachTry(t, func(t *testing.T, rt *quickjs.Runtime) {
		checkTryInternal(t, rt.Try(func() error { rt.Close(); panic("after Close") }), "after Close")
		checkOpen(t, rt, false)
	})
}

// TestTryException checks that an exception of the script's is Try's error
// as it is Call's: an Error, not ErrInternal, and the runtime works on.
func TestTryException(t *testing.T) {
	t.Parallel()
	eachTry(t, func(t *testing.T, rt *quickjs.Runtime) {
		throws := getValue(t, rt, "throws")
		err := rt.Try(func() error { _, err := throws.Call(); return err })
		var thrown *quickjs.Error
		if !errors.As(err, &thrown) || thrown.Error() != "RangeError: the script's own" || errors.Is(err, quickjs.ErrInternal) {
			t.Errorf("got %v; want the script's RangeError", err)
		}
		checkOpen(t, rt, true)
	})
}

// TestTryAwait checks Await inside Try: its result, and a panic as it reads
// a thenable's then, which no boundary of its own returns.
func TestTryAwait(t *testing.T) {
	t.Parallel()
	eachTry(t, func(t *testing.T, rt *quickjs.Runtime) {
		p := getValue(t, rt, "new Promise(done => Promise.resolve().then(() => done(42)))")
		got := 0.0
		if err := rt.Try(func() error {
			v, err := p.Await(context.Background())
			got = v.Float()
			return err
		}); err != nil || got != 42 {
			t.Errorf("got %v, %v; want 42", got, err)
		}
		thenable := getValue(t, rt, "({ get then() { boom() } })")
		checkTryInternal(t, rt.Try(func() error { _, err := thenable.Await(context.Background()); return err }), errSentinel.Error())
		checkOpen(t, rt, false)
	})
}

// TestTryInAJob checks Try in a function the host queued (EnqueueJob), which
// no script called: it returns the panic to the function, and what runs the
// jobs says the runtime is closed and runs no more of them.
func TestTryInAJob(t *testing.T) {
	t.Parallel()
	eachTry(t, func(t *testing.T, rt *quickjs.Runtime) {
		boom := getValue(t, rt, "(function () { boom() })")
		var err error
		ranOn := false
		rt.EnqueueJob(func() { err = rt.Try(func() error { _, err := boom.Call(); return err }) })
		rt.EnqueueJob(func() { ranOn = true })
		if err := rt.RunJobs(); err != quickjs.ErrClosed {
			t.Errorf("RunJobs: %v; want ErrClosed", err)
		}
		checkTryInternal(t, err, errSentinel.Error())
		if ranOn {
			t.Error("a job ran after the panic")
		}
		checkOpen(t, rt, false)
	})
}

// TestTryRecovered checks an fn that recovers the panic of a call of its
// own: the call has closed the runtime, and Try returns what fn returns.
func TestTryRecovered(t *testing.T) {
	t.Parallel()
	eachTry(t, func(t *testing.T, rt *quickjs.Runtime) {
		boom := getValue(t, rt, "(function () { boom() })")
		own := errors.New("fn's own error")
		if err := rt.Try(func() error {
			if p := recoverCall(boom); p != any(errSentinel) {
				t.Errorf("the call panicked with %v; want the sentinel", p)
			}
			return own
		}); err != own {
			t.Errorf("got %v; want fn's error itself", err)
		}
		checkOpen(t, rt, false)
	})
}

// TestTryOtherGoroutine checks that a panic of a goroutine fn starts ends the
// process, Try or no Try: the test runs itself as the process.
func TestTryOtherGoroutine(t *testing.T) {
	t.Parallel()
	if os.Getenv("QUICKJS_TRY_CHILD") != "" {
		rt := quickjs.New()
		rt.Try(func() error {
			go panic("on another goroutine")
			select {}
		})
		os.Exit(0)
	}
	cmd := exec.Command(os.Args[0], "-test.run", "^TestTryOtherGoroutine$")
	cmd.Env = append(os.Environ(), "QUICKJS_TRY_CHILD=1")
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || !strings.Contains(string(out), "panic: on another goroutine") {
		t.Errorf("the process ended with %v and %s; want it to die of the panic", err, out)
	}
}
