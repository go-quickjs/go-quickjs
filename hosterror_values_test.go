package quickjs_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// An asError is an error of the host's own that says itself what it is as an exception.
type asError struct{ is *quickjs.Error }

func (e asError) Error() string { return "an error with an As" }

func (e asError) As(target any) bool {
	t, ok := target.(**quickjs.Error)
	if ok {
		*t = e.is
	}
	return ok
}

// endedContext is a context of the host's own that ends with an error of its own.
type endedContext struct {
	context.Context
	done chan struct{}
	err  error
}

func (c *endedContext) Done() <-chan struct{} { return c.done }

func (c *endedContext) Err() error {
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}

// TestHostErrorAsScriptSeesIt: what a script catches of an error that a host function
// returns or a module loader gives, and what of it comes back to the host.
func TestHostErrorAsScriptSeesIt(t *testing.T) {
	t.Parallel()
	plain := errors.New("a plain error")
	for _, c := range []struct {
		name string
		err  func(thrown *quickjs.Error) error
		// caught is what the script says of what it caught, and loaded of what a module's
		// loader failed with; is, whether the host finds plain in what came back, and as,
		// the exception.
		caught, loaded string
		is             bool
	}{
		{"plain", func(*quickjs.Error) error { return plain },
			"false Error: a plain error", `false TypeError: cannot resolve "m": a plain error`, true},
		{"wraps plain", func(*quickjs.Error) error { return fmt.Errorf("outer: %w", plain) },
			"false Error: outer: a plain error", `false TypeError: cannot resolve "m": outer: a plain error`, true},
		{"exception", func(e *quickjs.Error) error { return e }, "true RangeError: mine", "true RangeError: mine", false},
		{"wraps an exception", func(e *quickjs.Error) error { return fmt.Errorf("outer: %w", e) },
			"true RangeError: mine", "true RangeError: mine", false},
		{"joins an exception", func(e *quickjs.Error) error { return errors.Join(plain, e) },
			"true RangeError: mine", "true RangeError: mine", false},
		{"As", func(e *quickjs.Error) error { return asError{e} }, "true RangeError: mine", "true RangeError: mine", false},
		{"wraps an As", func(e *quickjs.Error) error { return fmt.Errorf("outer: %w", asError{e}) },
			"true RangeError: mine", "true RangeError: mine", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			rt := quickjs.New()
			defer rt.Close()
			_, err := rt.Eval(`var mine = new RangeError("mine"), say = e => (e === mine) + " " + e; throw mine`)
			var thrown *quickjs.Error
			if !errors.As(err, &thrown) {
				t.Fatal(err)
			}
			fail := c.err(thrown)
			if err := rt.Set("f", func() error { return fail }); err != nil {
				t.Fatal(err)
			}
			rt.SetModuleLoader(func(s, _ string) (string, string, error) { return "", s, fail })
			for _, way := range []struct{ src, want string }{
				{`try { f() } catch (e) { say(e) }`, c.caught},
				{`var got; import("m").catch(e => { got = say(e) }); 0`, "0"},
				{`got`, c.loaded},
				{`import("m").catch(e => { got = say(e) }); 0`, "0"}, // the module once more
				{`got`, c.loaded},
			} {
				if v, err := rt.Eval(way.src); err != nil || v.String() != way.want {
					t.Errorf("%s: %v, %v; want %s", way.src, v, err, way.want)
				}
			}
			_, err = rt.Eval(`f()`)
			var back *quickjs.Error
			if !errors.As(err, &back) || errors.Is(err, plain) != c.is {
				t.Errorf("back at the host: %v (%T), wrapping the plain error: %t, want %t", err, err, errors.Is(err, plain), c.is)
			} else if s, err := rt.Global().Get("say"); err != nil {
				t.Error(err)
			} else if s, err := s.Call(back.Value()); err != nil || s.String() != c.caught {
				t.Errorf("back at the host: %v, %v; want %s", s, err, c.caught)
			}
		})
	}
}

// TestStopAsTheHostSeesIt: what stopped a script comes back to the host with its own text
// and what it wraps, whatever the script was in the middle of.
func TestStopAsTheHostSeesIt(t *testing.T) {
	t.Parallel()
	reason := errors.New("the reason")
	stopped := fmt.Errorf("stopped by the host: %w", reason)
	for _, c := range []struct {
		src   string
		as    error
		wants string
	}{
		{`stop()`, stopped, "stopped by the host: the reason"},
		{`try { stop() } catch (e) { 1 } finally { 2 }`, stopped, "stopped by the host: the reason"},
		{`new Promise(stop)`, stopped, "stopped by the host: the reason"},
		{`(async () => { try { await stop() } catch { } })()`, stopped, "stopped by the host: the reason"},
		{`(0, eval)("stop()")`, stopped, "stopped by the host: the reason"},
		{`new Function("stop()")()`, stopped, "stopped by the host: the reason"},
		{`JSON.stringify({ get a() { stop() } })`, stopped, "stopped by the host: the reason"},
		{`"abc".replace(/b/, stop)`, stopped, "stopped by the host: the reason"},
		{`end(); /(a*)*b/.exec("a".repeat(40))`, stopped, "stopped by the host: the reason"},
		{`Temporal.PlainDate.from({ get year() { stop() } })`, stopped, "stopped by the host: the reason"},
		{`stop()`, asError{}, "an error with an As"},
		{`new Promise(stop)`, asError{}, "an error with an As"},
	} {
		t.Run(fmt.Sprintf("%s/%T", c.src, c.as), func(t *testing.T) {
			t.Parallel()
			rt := quickjs.New()
			defer rt.Close()
			ctx := &endedContext{context.Background(), make(chan struct{}), c.as}
			if err := rt.Set("end", func() { close(ctx.done) }); err != nil {
				t.Fatal(err)
			}
			if _, err := rt.Eval(`function stop() { end(); for (;;); }`); err != nil {
				t.Fatal(err)
			}
			v, err := rt.EvalContext(ctx, c.src)
			if err == nil || err.Error() != c.wants || !errors.Is(err, c.as) || errors.Is(err, reason) != (c.as == stopped) {
				t.Errorf("%v, %v (%T)", v, err, err)
			}
			if v, err := rt.Eval(`[1, 2].map(x => "x" + x).join()`); err != nil || v.String() != "x1,x2" {
				t.Errorf("the runtime after: %v, %v", v, err)
			}
		})
	}
}
