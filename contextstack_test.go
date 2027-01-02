package quickjs_test

import (
	"fmt"
	"strings"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// contextStackSrc is a program that reads errors' stacks in the callbacks of
// built-ins, whose callers keep live values across them, after calls of
// functions with frames of 24 sizes.
func contextStackSrc(live int) string {
	var b strings.Builder
	b.WriteString(`(function () {
function names() { return new Error('s').stack }
function trace(x) { return x % 23 ? '' : names() }
function lv(x) { var s = ''; for (var i = 0; i < 1; i++) s += trace(x + i); return s }
function get(o, k) { return o[k] }
var smalls = []
`)
	for m := range 24 {
		b.WriteString("smalls.push(function (x, o) { var a = [x")
		for q := range m * 2 {
			fmt.Fprintf(&b, ", get(o, 'k%d') + x", q)
		}
		b.WriteString("]; return a.length + lv(x) })\n")
	}
	b.WriteString("function big(x, o) {\n")
	for i := range live {
		fmt.Fprintf(&b, "var v%d = get(o, 'k%d')\n", i, i)
	}
	b.WriteString("var s = ''; [x, x].forEach(function (e) { s += trace(e) })\nvar t = lv(x + 1)\nreturn s + t")
	for i := range live {
		fmt.Fprintf(&b, " + v%d.a + (v%d === o)", i, i)
	}
	b.WriteString(`
}
return function () {
	var o = {}, h = 0, last = ''
	for (var i = 0; i < 60; i++) o['k' + i] = i % 3 == 2 ? 'str' + i : {a: i}
	for (var i = 0; i < 9000; i++) {
		var s = smalls[(i / 23 | 0) % 24](i, o) + big(i, o)
		for (var j = 0; j < s.length; j++) h = h * 31 + s.charCodeAt(j) | 0
		if (s.length > last.length) last = s
	}
	return h + ' ' + last
}
})()()
`)
	return b.String()
}

// TestContextStacks reads errors' stacks in a realm made a context of a
// sandbox, as node:vm makes one, and in one that is none: with the JIT the
// answers are the interpreter's, and the runtime goes on.
func TestContextStacks(t *testing.T) {
	t.Parallel()
	for _, context := range []bool{false, true} {
		for _, live := range []int{3, 5, 8} {
			t.Run(fmt.Sprintf("context=%v/%d", context, live), func(t *testing.T) {
				t.Parallel()
				p, err := quickjs.Compile("test.js", contextStackSrc(live))
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for i, opts := range [][]quickjs.Option{{quickjs.WithJIT()}, nil} {
					if interpreterAgain(opts) {
						continue
					}
					rt := quickjs.New(opts...)
					defer rt.Close()
					var in []quickjs.RealmOption
					if context {
						sandbox, err := rt.Eval("({})")
						if err != nil {
							t.Fatal(err)
						}
						in = append(in, quickjs.WithSandbox(sandbox))
					}
					re, err := rt.NewRealm(in...)
					if err != nil {
						t.Fatal(err)
					}
					v, err := re.RunProgram(p)
					if err != nil {
						t.Fatalf("with the JIT %v: %.300v", i == 0, err)
					}
					got = append(got, v.String())
					if v, err := rt.Eval("1 + 1"); err != nil || v.Int() != 2 {
						t.Fatalf("after it: %v, %v", v, err)
					}
				}
				if len(got) == 2 && got[0] != got[1] {
					t.Errorf("with the JIT %.600s\nwithout %.600s", got[0], got[1])
				}
			})
		}
	}
}
