package quickjs_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
)

// An askedError is an error of the host's own with every method that is asked of one, each
// of which says so first.
type askedError struct{ asked func(method string) }

const askedText = "an error that is asked"

func (e askedError) Error() string { e.asked("Error"); return askedText }
func (e askedError) Unwrap() error { e.asked("Unwrap"); return nil }
func (e askedError) Is(error) bool { e.asked("Is"); return false }
func (e askedError) As(any) bool   { e.asked("As"); return false }

// askedMethods are those of askedError.
var askedMethods = []string{"Error", "Unwrap", "Is", "As"}

// TestHostErrorMakesValues: each method of an error that a host function returns makes
// values and drops them, where what is dead is overwritten, and a built-in that called the
// function back has values of its own. The script's result is that of a plain error.
func TestHostErrorMakesValues(t *testing.T) {
	t.Parallel()
	for _, src := range []string{
		"JSON.stringify({ a: { t: 'text ' + 1 }, get b() { try { f() } catch (e) { return [e.message, { m: 'made ' + 2 }] } }, c: ['more ' + 3] }, (k, v) => v)",
		"'a1b2c3'.replace(/([a-z])(\\d)/g, (m, a, b) => { try { f() } catch (e) { return b + a + m + e.message } })",
		"{ let r = ['kept ' + 1]; try { r.push(JSON.stringify({ a: 'x' + 1, get b() { f() } })) } catch (e) { r.push(e.message, e instanceof Error) } r.join() }",
		"{ let r = ['kept ' + 2]; try { r.push('a1b2'.replace(/\\d/g, d => d > 1 ? f() : 'long text ' + d)) } catch (e) { r.push(e.message) } r.join() }",
		"Array.from({ length: 9 }, (_, i) => ({ i: 9 - i })).sort((a, b) => { try { f() } catch (e) { return a.i - b.i } }).map(o => o.i).join()",
	} {
		for _, opts := range [][]quickjs.Option{nil, {quickjs.WithJIT()}} {
			if interpreterAgain(opts) {
				continue
			}
			runs := 10 // for code to be compiled, and run
			if opts == nil {
				runs = 2
			}
			run := func(rt *quickjs.Runtime, fail error) (got string) {
				if err := rt.Set("f", func() error { return fail }); err != nil {
					t.Fatal(err)
				}
				for range runs {
					v, err := rt.Eval(src)
					if err != nil {
						return "error: " + err.Error()
					}
					got = v.String()
				}
				return got
			}
			plain := quickjs.New(opts...)
			want := run(plain, errors.New(askedText))
			plain.Close()
			rt := newStressedQuiet(t, opts...)
			asked := map[string]int{}
			got := run(rt, askedError{func(method string) {
				asked[method]++
				makeSome(t, rt)
			}})
			if got != want || strings.HasPrefix(want, "error") {
				t.Errorf("%s\nJIT %t: %q, want %q", src, opts != nil, got, want)
			}
			for _, m := range askedMethods {
				if asked[m] == 0 {
					t.Errorf("%s: %s was not asked", src, m)
				}
			}
		}
	}
}

// TestCollectionAsksNoError: a module whose loading was stopped keeps the error it was
// stopped with, which may be one of the host's. A collection asks it nothing.
func TestCollectionAsksNoError(t *testing.T) {
	t.Parallel()
	asked := map[string]int{}
	ctx := &endedContext{context.Background(), make(chan struct{}), askedError{func(method string) { asked[method]++ }}}
	rt := quickjs.New()
	defer rt.Close()
	rt.SetAsyncModuleLoader(func(context.Context, quickjs.ModuleRequest, func(quickjs.LoadedModule, error)) { close(ctx.done) })
	_, err := rt.EvalModuleContext(ctx, "root", `import "never"`)
	if err == nil || !strings.Contains(err.Error(), askedText) {
		t.Fatalf("the module's error: %v", err)
	}
	clear(asked)
	for range 3 {
		apitest.Heap(rt).CollectMajor()
	}
	if len(asked) != 0 {
		t.Errorf("collections asked the error: %v", asked)
	}
}

// TestFailedModuleKeepsItsException: a module that failed with an exception that a host's
// error wraps keeps the exception, whose object nothing else holds, and throws it again.
func TestFailedModuleKeepsItsException(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		install func(rt *quickjs.Runtime, fail func() error) error
		// asked is how often the host is: a graph whose fetch failed is fetched again.
		asked int
	}{
		{"loader", func(rt *quickjs.Runtime, fail func() error) error {
			rt.SetModuleLoader(func(s, _ string) (string, string, error) {
				if s == "root" {
					return `import "inner"`, s, nil
				}
				return "", s, fail()
			})
			return nil
		}, 1},
		{"async loader", func(rt *quickjs.Runtime, fail func() error) error {
			rt.SetAsyncModuleLoader(func(_ context.Context, req quickjs.ModuleRequest, done func(quickjs.LoadedModule, error)) {
				if req.Specifier == "root" {
					done(quickjs.LoadedModule{Source: `import "inner"`}, nil)
					return
				}
				done(quickjs.LoadedModule{}, fail())
			})
			return nil
		}, 2},
		{"synthetic", func(rt *quickjs.Runtime, fail func() error) error {
			rt.SetModuleLoader(func(s, _ string) (string, string, error) { return `import "inner"`, s, nil })
			return rt.DefineSyntheticModule("inner", []string{"x"}, func() (map[string]any, error) { return nil, fail() })
		}, 1},
		{"function in a body", func(rt *quickjs.Runtime, fail func() error) error {
			rt.SetModuleLoader(func(s, _ string) (string, string, error) { return `f()`, s, nil })
			return rt.Set("f", func() error { return fail() })
		}, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			rt := newStressedQuiet(t)
			calls := 0
			fail := func() error {
				calls++
				_, err := rt.Eval(`throw Object.assign(new RangeError("mine"), { made: { text: "made " + 1 } })`)
				return fmt.Errorf("the host's: %w", err)
			}
			if err := c.install(rt, fail); err != nil {
				t.Fatal(err)
			}
			for i, src := range []string{
				`var got, weak; import("root").catch(e => { got = [e.message, e.made.text].join(); weak = new WeakRef(e) }); 0`,
				`import("root").catch(e => { got += "," + [e.message, e.made.text, e === weak.deref()].join() }); 0`,
			} {
				if _, err := rt.Eval(src); err != nil {
					t.Fatal(err)
				}
				for range 3 {
					apitest.Heap(rt).CollectMajor()
				}
				if v, err := rt.Eval("got"); err != nil || v.String() != []string{"mine,made 1", fmt.Sprint("mine,made 1,mine,made 1,", c.asked == 1)}[i] {
					t.Errorf("import %d: %v, %v", i+1, v, err)
				}
			}
			if calls != c.asked {
				t.Errorf("the host was asked %d times, want %d", calls, c.asked)
			}
		})
	}
}
