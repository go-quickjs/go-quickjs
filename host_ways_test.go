package quickjs_test

import (
	"errors"
	"strings"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
)

// A host's call of a function that has typed code, and one at a limit of the frames or
// of the memory, end as a script's call of the same function does.
func TestHostCallAtTheLimits(t *testing.T) {
	t.Parallel()
	for name, opts := range map[string][]quickjs.Option{"interpreter": nil, "jit": jitOnTheSpot} {
		if interpreterAgain(opts) {
			continue
		}
		rounds := 300
		if opts == nil {
			rounds = 3 // the many are for the JIT to compile
		}
		t.Run(name+"/typed", func(t *testing.T) {
			t.Parallel()
			rt := quickjs.New(opts...)
			defer rt.Close()
			mod := evalIn(t, rt, `(function (stdlib) {
				'use asm';
				var sqrt = stdlib.Math.sqrt;
				function add(a, b) { a = a | 0; b = b | 0; return (a + b) | 0 }
				function root(x) { x = +x; return +sqrt(x) }
				function down(n) { n = n | 0; if ((n | 0) == 0) return 0; return (down((n - 1) | 0) | 0) + 1 | 0 }
				return { add: add, root: root, down: down }
			})(globalThis)`)
			for range rounds {
				for _, c := range []struct {
					name string
					args []any
					want string
				}{
					{"add", []any{2147483647, 1}, "-2147483648"},
					{"add", []any{"3", 1.9}, "4"},
					{"add", nil, "0"},
					{"root", []any{2.25}, "1.5"},
					{"root", []any{"x"}, "NaN"},
					{"down", []any{50}, "50"},
				} {
					f, err := mod.Get(c.name)
					if err != nil {
						t.Fatal(err)
					}
					if v, err := f.Call(c.args...); err != nil || v.String() != c.want {
						t.Fatalf("%s(%v) is %v, %v; want %s", c.name, c.args, v, err, c.want)
					}
				}
			}
		})
		t.Run(name+"/frames", func(t *testing.T) {
			t.Parallel()
			rt := quickjs.New(opts...)
			defer rt.Close()
			apitest.CollectSeldom(rt, 50)
			var f quickjs.Value
			depth := 0
			if err := rt.Set("host", func() error {
				depth++
				_, err := f.Call()
				return err
			}); err != nil {
				t.Fatal(err)
			}
			f = evalIn(t, rt, "(function f() { return host() })")
			for range 2 {
				depth = 0
				_, err := f.Call()
				var thrown *quickjs.Error
				if !errors.As(err, &thrown) || !strings.Contains(err.Error(), "RangeError: maximum call stack size exceeded") {
					t.Fatalf("a host's calls without end: %v, want a RangeError", err)
				}
				if depth < 50 {
					t.Fatalf("refused %d calls deep", depth)
				}
				if v, err := rt.Eval("1 + 1"); err != nil || v.String() != "2" {
					t.Fatalf("after it: %v, %v", v, err)
				}
			}
		})
		t.Run(name+"/memory", func(t *testing.T) {
			t.Parallel()
			rt := quickjs.New(append([]quickjs.Option{quickjs.WithMemoryLimit(int64(apitest.Fewer(16<<20, 4<<20)))}, opts...)...)
			defer rt.Close()
			apitest.CollectSeldom(rt, 5000)
			f := evalIn(t, rt, "(function () { let a = []; for (;;) a.push({ x: [1, 2, 3] }) })")
			if _, err := f.Call(); !errors.Is(err, quickjs.ErrMemoryLimit) {
				t.Fatalf("past the limit: %v, want ErrMemoryLimit", err)
			}
		})
	}
}
