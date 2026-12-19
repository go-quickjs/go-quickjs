package compiler

import (
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// regTablesSources are programs whose functions' register code adds to
// their tables (a property's or a global's name, a site's constant) or
// leaves them as the compile made them.
var regTablesSources = []string{
	`function plain(a, b) { return a + b }`,
	`function props(o) { o.x = o.y + o.z; return o.w }`,
	`function globals() { return Math.max(parseInt("1"), undefined) }`,
	`function lits() { return [{a: 1, b: "s"}, [1, 2, 3], /re/g, ` + "`t${1}`" + `] }`,
	`function calls(f, o) { f(); o.m(1); new f(o); return f?.(o?.p) }`,
	`function nested() { let k = 1; return () => k + function inner(q) { return q.r } }`,
	`class C { #p = 1; m() { return this.#p } static s() { return super.toString() } }`,
	`function* gen(a) { yield a.b; yield* [1] } async function af(p) { return await p.q }`,
	`function sw(x) { switch (x) { case 1: return "a"; case "b": return x.c; default: return null } }`,
	`function tr(o) { try { return o.a() } catch ({message}) { return message } finally { o.f = 1 } }`,
}

// A function's register code is given its function's names and constants
// where it adds none, and a copy of them where it adds some (regcomp.Later):
// a function is shared by the runtimes that run it, so what its code is
// given must leave its tables as the compile made them, and a table it
// shares has no room past its length that an append would write into.
func TestRegCodeSharesOnlyUnchangedTables(t *testing.T) {
	t.Parallel()
	shared, copied := 0, 0
	for _, src := range regTablesSources {
		_, top := compileText(t, src, false, false)
		for _, fn := range functionsOf(top, nil) {
			names := slices.Clone(fn.Names)
			consts := slices.Clone(fn.Constants)
			rc := fn.RegCode()
			if rc == nil || fn.TopLevel {
				// Top-level code is compiled with its function, into its
				// tables (regcomp.CompileTop).
				continue
			}
			if !reflect.DeepEqual(fn.Names, names) || !reflect.DeepEqual(fn.Constants, consts) {
				t.Errorf("%q: compiling %q's register code changed its function's tables", src, fn.Name)
			}
			if rc.Names == nil || rc.Constants == nil {
				t.Errorf("%q: %q's register code has a nil table", src, fn.Name)
			}
			check := func(what string, ownLen, codeLen, codeCap int, same bool) {
				switch {
				case codeLen == ownLen && ownLen > 0:
					shared++
					if !same || codeCap != codeLen {
						t.Errorf("%q: %q's %s, unchanged, are not its function's at their length (same %v, cap %d of %d)",
							src, fn.Name, what, same, codeCap, codeLen)
					}
				case codeLen != ownLen:
					copied++
					if same {
						t.Errorf("%q: %q's %s, grown, share its function's array", src, fn.Name, what)
					}
				}
			}
			check("names", len(fn.Names), len(rc.Names), cap(rc.Names),
				len(fn.Names) > 0 && len(rc.Names) > 0 && &rc.Names[0] == &fn.Names[0])
			check("constants", len(fn.Constants), len(rc.Constants), cap(rc.Constants),
				len(fn.Constants) > 0 && len(rc.Constants) > 0 && &rc.Constants[0] == &fn.Constants[0])
		}
	}
	if shared == 0 || copied == 0 {
		t.Errorf("the sources gave %d shared tables and %d copied: each kind needs a case", shared, copied)
	}
}

// Compiles on separate goroutines, as separate runtimes make them, give
// the register code one compile alone gives: the parser's and the
// compilers' pooled scratch (lists, slabs' scratch, codegen buffers,
// marks, loops, flows) is a compile's own while it runs. Run with -race.
func TestConcurrentCompilesAgree(t *testing.T) {
	t.Parallel()
	type compiled struct {
		fns []*bytecode.Function
		rcs []*bytecode.RegCode
	}
	compileAll := func(src string) compiled {
		_, top := compileText(t, src, false, false)
		var c compiled
		c.fns = functionsOf(top, nil)
		for _, fn := range c.fns {
			c.rcs = append(c.rcs, fn.RegCode())
		}
		return c
	}
	var want []compiled
	for _, src := range regTablesSources {
		want = append(want, compileAll(src))
	}
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers*len(regTablesSources))
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := range 4 * len(regTablesSources) {
				i := (k + w) % len(regTablesSources)
				got := compileAll(regTablesSources[i])
				if len(got.rcs) != len(want[i].rcs) {
					errs <- fmt.Errorf("%q: %d functions, want %d", regTablesSources[i], len(got.rcs), len(want[i].rcs))
					return
				}
				for j := range got.rcs {
					if !sameRegCode(got.rcs[j], want[i].rcs[j]) {
						errs <- fmt.Errorf("%q: function %d's register code differs from a compile alone", regTablesSources[i], j)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}
