//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/baseline"
)

// TestBaselineReusedCompilerSameCode compiles functions of every shape of
// blLinearShapes, of global sites in long blocks, of property sites and
// calls, and a large function, each on a compiler of its own and on one
// compiler reused for all of them in turn, forward and back, trimmed
// after the large one as the process's pool trims it (blCompilerPut): the
// same code and pc map, byte for byte. A compiler the process keeps
// compiles each batch's functions one after another, so that any state a
// compile left for the next -- its cache, tables, memos, labels or
// zones -- would make code that depends on what was compiled before.
func TestBaselineReusedCompilerSameCode(t *testing.T) {
	t.Parallel()
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	baselineTierForTest(t)
	var src strings.Builder
	var names []string
	add := func(name, body string) {
		src.WriteString(body)
		names = append(names, name)
	}
	for _, sh := range blLinearShapes() {
		name := sh.name + "60"
		add(name, sh.src(name, 60))
	}
	big := "straight1500"
	add(big, blLinearShapes()[len(blLinearShapes())-1].src(big, 1500))
	// Global sites in one block, a handler's instruction between each two
	// (the array literal), and in a loop of one block.
	var g strings.Builder
	g.WriteString("var g0 = 1, g1 = 2, g2 = 3;\nfunction globals(a, rounds) {\nvar s = 0;\n")
	for i := range 40 {
		fmt.Fprintf(&g, "g%d = g%d + a; s = s + [g%d].length;\n", i%3, (i+1)%3, (i+2)%3)
	}
	g.WriteString("for (var i = 0; i < rounds; i++) { g0 = g0 + g1; g1 = g2 + i }\nreturn s + g0;\n}\n")
	add("globals", g.String())
	add("props", `function props(a, rounds) {
		var o = {x: 1, y: 2}, s = 0
		for (var i = 0; i < rounds; i++) { o.x = o.x + o.y * a; s += o.x === s ? 1 : 0; s = s + Math.abs(o.y - i) }
		return s
	}
	`)
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	if _, err := r.Run(compileForTest(t, src.String())); err != nil {
		t.Fatal(err)
	}
	var ins []blInput
	for _, name := range names {
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
		r.RegNativeCall(fn, []Value{Int32(3), Int32(2)}, false)
		cl := r.objFn(fn.Object()).closure
		in, ok := r.jitBLInput(cl.closureCode, cl.reg)
		if !ok {
			t.Fatalf("%s: no input", name)
		}
		ins = append(ins, in)
	}
	type made struct {
		code []byte
		offs []uint32
	}
	compile := func(c *baseline.Compiler, i int) made {
		code, offs, _, err := c.Compile(blLayout, &ins[i].t)
		if err != nil {
			t.Fatalf("%s: not compiled: %v", names[i], err)
		}
		return made{bytes.Clone(code), slices.Clone(offs)}
	}
	fresh := make([]made, len(ins))
	for i := range ins {
		c := new(baseline.Compiler)
		fresh[i] = compile(c, i)
		c.Release()
	}
	reused := new(baseline.Compiler)
	defer reused.Release()
	order := make([]int, 0, 2*len(ins))
	for i := range ins {
		order = append(order, i)
	}
	for i := len(ins) - 1; i >= 0; i-- {
		order = append(order, i)
	}
	for _, i := range order {
		got := compile(reused, i)
		if !bytes.Equal(got.code, fresh[i].code) || !slices.Equal(got.offs, fresh[i].offs) {
			t.Errorf("%s: a reused compiler made %d bytes, a new one %d: not the same code", names[i], len(got.code), len(fresh[i].code))
		}
		if names[i] == big {
			reused.Trim()
		}
	}
}
