package regcomp_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/compiler"
	"github.com/go-quickjs/go-quickjs/internal/compiler/regcomp"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

// reachSources end their functions every way that decides Reach: a ret
// before the ret_undef every body ends in, a branch, a jump or a handler to
// that ret_undef, a throw, a loop's jump back, a switch, a far jump.
var reachSources = []string{
	`function r1(a) { return a + 1 }`,
	`function r2(a) { if (a) return 1 }`,
	`function r3(a) { if (a) { return 1 } else { return 2 } }`,
	`function r4(a) { while (a) { a-- } return a }`,
	`function r5(a) { for (;;) { if (a--) continue; return a } }`,
	`function r6(a) { try { return a.b } catch (e) { return e } }`,
	`function r7(a) { try { a.b() } finally { a.c = 1 } }`,
	`function r8(a) { throw a }`,
	`function r9(a) { switch (a) { case 1: return 'x'; case 2: return 'y' } }`,
	`function r10(a) { a = a ? a.b : a.c }`,
	`function r11(a) { for (const x of a) { if (x) return x } }`,
	`function r12(a) { label: { if (a) break label; return 1 } }`,
	`function r13(a) { return a && a.b || a.c }`,
	`const r14 = (a) => a ? 1 : 2, r15 = async (a) => { await a }`,
	`function* r16(a) { yield a; return a }`,
	`function r17(a) { if (a) {` + strings.Repeat(" a = a.b + a.c * a.d;", 9000) + ` } return a }`,
}

// TestReachIsTheLabelsAnswer checks every function's Reach, made from the
// last position the compile's jumps were patched to, against labels' table
// of its finished code (regcomp.ReachByLabels): over the shapes a body's
// end takes and over the repository's JavaScript, every function of it.
func TestReachIsTheLabelsAnswer(t *testing.T) {
	t.Parallel()
	srcs := append([]string(nil), reachSources...)
	files, _ := filepath.Glob("../../../internal/v8bench/*.js")
	more, _ := filepath.Glob("../../../testdata/*.js")
	for _, f := range append(files, more...) {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		srcs = append(srcs, string(b))
	}
	if len(srcs) == len(reachSources) {
		t.Fatal("no JavaScript of the repository found")
	}
	checked := 0
	for _, src := range srcs {
		prog, err := parser.Parse(src, parser.Options{})
		if err != nil {
			continue
		}
		top, err := compiler.Compile(prog, compiler.Options{Source: "test", Text: src})
		if err != nil {
			continue
		}
		var walk func(fn *bytecode.Function)
		walk = func(fn *bytecode.Function) {
			for _, c := range fn.Constants {
				if c.Kind == bytecode.ConstFunction && c.Fn != nil {
					walk(c.Fn)
				}
			}
			rc := fn.RegCode()
			if rc == nil {
				return
			}
			checked++
			if got, want := int(rc.Reach), regcomp.ReachByLabels(rc); got != want {
				t.Errorf("%s: Reach %d, labels' answer %d, of %d instructions", fn.Name, got, want, len(rc.Code))
			}
		}
		walk(top)
	}
	if checked < 100 {
		t.Fatalf("%d functions checked", checked)
	}
	t.Logf("%d functions checked", checked)
}
