package quickjs

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
)

// TestGettersReadByTheHost: Get, Index, Len and Runtime.Get run a getter once, with its
// object as this, give what it returns or throws, and give the runtime back, whatever the
// getter does: it may be gone from its object once it runs, have the heap collect, read
// other getters through the host, panic, or close the runtime. What a Scope's value gives
// is the Scope's.
func TestGettersReadByTheHost(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, get, want, err string }{
		{"a value", `return this === at ? 'own' : 'other'`, "own", ""},
		{"an object", `return {toString() { return 'made' }}`, "made", ""},
		{"gone", `drop(); let s = []; for (let i = 0; i < 50; i++) s.push({i}); collect(); return 'after ' + s.length`, "after 50", ""},
		{"throws", `throw new RangeError('no')`, "", "RangeError: no"},
		{"a host's error", `return fails()`, "", "Error: as the host says"},
		{"reads others", `return host() + 1`, "7:7:3:8:91", ""},
		{"cancelled", `return cancelled()`, "", "Error: context canceled"},
		{"closes", `close(); return 1`, "", "closed"},
		{"panics", `return panics()`, "", "panic: of the host's"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			for _, how := range []string{"Get", "a scope's Get", "Get of a prototype's", "Index", "Len", "Runtime.Get"} {
				rt := New()
				defer rt.Close()
				engine := rt.rt // which Close takes from rt
				set := func(name string, v any) {
					if err := rt.Set(name, v); err != nil {
						t.Fatal(err)
					}
				}
				set("fails", func() error { return errors.New("as the host says") })
				set("cancelled", func() error { return context.Canceled })
				set("close", func() { rt.Close() })
				set("panics", func() { panic("of the host's") })
				set("collect", func() { rt.GC() })
				if _, err := rt.Eval(`var ran = 0, other = Object.defineProperties([1, 2, 3], {g: {get() { return 7 }}, 0: {get() { return 8 }}}),
					arrayLike = {get length() { return 9 }}; Object.defineProperty(globalThis, 'og', {get() { return 7 }})`); err != nil {
					t.Fatal(err)
				}
				get := func(v Value, err error) string {
					if err != nil {
						t.Error(err)
					}
					return v.String()
				}
				other, like := mustGet(t, rt, "other"), mustGet(t, rt, "arrayLike")
				set("host", func() string {
					return fmt.Sprintf("%s:%s:%d:%s:%d", get(other.Get("g")), get(rt.Get("og")), other.Len(), get(other.Index(0)), like.Len())
				})
				src := `var at = {}, drop = () => delete at.p; Object.defineProperty(at, 'p', {configurable: true, get() { ran++; ` + c.get + `}}); at`
				switch how {
				case "Get of a prototype's":
					src = `var up = {}, at = Object.create(up), drop = () => delete up.p; Object.defineProperty(up, 'p', {configurable: true, get() { ran++; ` + c.get + `}}); at`
				case "Index":
					src = strings.ReplaceAll(strings.ReplaceAll(src, "at.p", "at[3]"), "'p'", "3")
				case "Len":
					src = strings.ReplaceAll(strings.ReplaceAll(src, "at.p", "at.length"), "'p'", "'length'")
				case "Runtime.Get":
					src = strings.ReplaceAll(src, "var at = {}", "var at = globalThis")
				}
				at, err := rt.Eval(src)
				if err != nil {
					t.Fatal(err)
				}
				ran := mustGet(t, rt, "ran").Float()
				if ran != 0 {
					t.Fatalf("%s: the getter ran %v times before it was read", how, ran)
				}
				var got Value
				func() {
					defer func() {
						if p := recover(); p != nil {
							err = fmt.Errorf("panic: %v", p)
						}
					}()
					switch how {
					case "Index":
						got, err = at.Index(3)
					case "Len":
						if n := at.Len(); n != 0 {
							t.Errorf("%s: Len is %d of what is no number", how, n)
						}
					case "Runtime.Get":
						got, err = rt.Get("p")
					case "a scope's Get":
						s := rt.NewScope()
						defer s.Close()
						var kept Value
						if kept, err = s.Value(at).Get("p"); err == nil {
							got = kept.Keep()
						}
					default:
						got, err = at.Get("p")
					}
				}()
				if engine.InUse() {
					t.Errorf("%s: the runtime is not given back", how)
				}
				if how == "Len" {
					if c.name == "panics" && (err == nil || !strings.Contains(err.Error(), c.err)) {
						t.Errorf("%s: the error is %v", how, err)
					}
				} else if c.err != "" {
					if err == nil || !strings.Contains(err.Error(), c.err) {
						t.Errorf("%s: the error is %v, want %q in it", how, err, c.err)
					}
				} else {
					rt.GC() // which lets go of what has no root
					if s := get(got, err); s != c.want {
						t.Errorf("%s: %q, want %q", how, s, c.want)
					}
				}
				if c.name == "panics" || c.name == "closes" {
					continue
				}
				if n := mustGet(t, rt, "ran").Float(); n != 1 {
					t.Errorf("%s: the getter ran %v times", how, n)
				}
			}
		})
	}
}

// TestGettersThatEndTheCall: a getter that the host reads ends by the limit on depth or on
// memory, by its goroutine's exit, or as it throws with the script's own trace, as it does
// when a method that enters runs it, and the runtime is given back.
func TestGettersThatEndTheCall(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, src string
		opts      []Option
		check     func(rt *Runtime, err error) bool
	}{
		{"depth", `({get p() { return this.p }})`, []Option{WithMaxCallDepth(50)}, func(rt *Runtime, err error) bool {
			return err != nil && err.Error() == "RangeError: maximum call stack size exceeded"
		}},
		{"memory", `({get p() { const all = []; for (;;) all.push(new Array(50000).fill(all.length)) }})`, []Option{WithMemoryLimit(4 << 20)}, func(rt *Runtime, err error) bool {
			return errors.Is(err, ErrMemoryLimit)
		}},
		{"the goroutine's exit", `({get p() { exit() }})`, nil, func(rt *Runtime, err error) bool {
			_, after := rt.Eval("1")
			return err == nil && after != nil
		}},
		{"a trace", "function thrower() {\n  throw new TypeError('no') }\nclass C { get p() {\n return thrower() } }\nnew C", nil, func(rt *Runtime, err error) bool {
			e, ok := err.(*Error)
			const want = "TypeError: no\n    at thrower (getter.js:2:9)\n    at C.get p (getter.js:4:9)"
			if !ok || e.Stack() != want {
				t.Errorf("the trace is %q, want %q", e.Stack(), want)
			}
			return ok
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			rt := New(c.opts...)
			defer rt.Close()
			if err := rt.Set("exit", func() { runtime.Goexit() }); err != nil {
				t.Fatal(err)
			}
			o, err := rt.EvalFile("getter.js", c.src)
			if err != nil {
				t.Fatal(err)
			}
			engine, done := rt.rt, make(chan struct{})
			go func() {
				defer close(done)
				_, err = o.Get("p")
			}()
			<-done
			if engine.InUse() {
				t.Error("the runtime is not given back")
			}
			if !c.check(rt, err) {
				t.Errorf("the error is %v", err)
			}
		})
	}
}

func mustGet(t *testing.T, rt *Runtime, name string) Value {
	t.Helper()
	v, err := rt.Get(name)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
