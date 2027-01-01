package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// farForms counts code's far jumps: a branch over a jmp over a jmp of 32
// bits (regcomp's gen.jump), at each pc where one is.
func farForms(code []bytecode.RInstr) int {
	n := 0
	for k := 0; k+2 < len(code); k++ {
		if w := code[k]; w.Op() != bytecode.RJmp && w.SC() == 1 && code[k+1].Op() == bytecode.RJmp && code[k+1].BC() == 1 && code[k+2].Op() == bytecode.RJmp {
			n++
		}
	}
	return n
}

// TestRegFarJumpsOnlyWhereNeeded compiles a function one of whose jumps,
// an if's over its long body, does not reach as a 16-bit offset, among
// loops of short ifs before and after it: that jump alone is made far
// (regcomp's generate), the others branching as one instruction, and the
// answers are exact. Compiled again with every jump far once one did not
// reach, each of its conditionals had been three instructions.
func TestRegFarJumpsOnlyWhereNeeded(t *testing.T) {
	small := "for (var i = 0; i < 8; i++) { if (x > i) a = (a + 1) | 0; if (x < i) a = (a - 1) | 0; if (i == 3) a = a ^ 5 }"
	src := `
		function f(x) {
			var a = 0;
			` + small + `
			if (x > 3) { ` + strings.Repeat("a = (a + 3) | 0; ", 40000) + ` } else { a = -a }
			` + small + `
			return a
		}
		[f(1), f(2), f(7), f(0)].join()`
	fn := compileForTest(t, src)
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(fn)
	if err != nil {
		t.Fatal(err)
	}
	// Each answer as the source computes it.
	want := func(x int32) int32 {
		a := int32(0)
		loop := func() {
			for i := int32(0); i < 8; i++ {
				if x > i {
					a++
				}
				if x < i {
					a--
				}
				if i == 3 {
					a ^= 5
				}
			}
		}
		loop()
		if x > 3 {
			a += 3 * 40000
		} else {
			a = -a
		}
		loop()
		return a
	}
	if got, w := r.strGo(v.String()), fmt.Sprintf("%d,%d,%d,%d", want(1), want(2), want(7), want(0)); got != w {
		t.Fatalf("got %s, want %s", got, w)
	}
	f := r.objFn(r.objGetOwn(r.global, r.atoms.intern("f")).value().Object()).closure
	rc := r.regOf(f)
	if rc == nil {
		t.Fatal("f has no register code")
	}
	if n := farForms(rc.rc.Code); n < 1 || n > 2 {
		t.Errorf("%d far jumps, want 1 or 2: the if's over its body and no more", n)
	}
}

// TestAsmFarBranches has typed code a branch past a 16-bit offset, an if
// over a body of some 40,000 instructions: the module's function gets its
// typed code, that branch made far (regcomp's CompileTyped), where it had
// had none and ran its ordinary code, and its answers are exact.
func TestAsmFarBranches(t *testing.T) {
	src := `
		function FarBranches(stdlib, foreign, heap) {
			"use asm";
			function f(x) {
				x = x | 0;
				var a = 0, i = 0;
				for (i = 0; (i | 0) < 8; i = (i + 1) | 0)
					if ((x | 0) > (i | 0)) a = (a + 1) | 0;
				if (x & 1) { ` + strings.Repeat("a = (a + 3) | 0; ", 40000) + ` } else { a = (0 - a) | 0; }
				return a | 0;
			}
			return { f: f };
		}
		var farMod = FarBranches(globalThis, {}, new ArrayBuffer(65536));
		[farMod.f(1), farMod.f(2), farMod.f(9)].join()`
	fn := compileForTest(t, src)
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(fn)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.strGo(v.String()), "120001,-2,120008"; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	m, _ := r.GetProp(Obj(r.Global()), r.Intern("farMod"))
	fv, _ := r.GetProp(m, r.Intern("f"))
	if t2 := r.objFn(fv.Object()).closure.regTyped; t2 == nil || !t2.typed {
		t.Fatal("f has no typed code")
	} else if n := farForms(t2.rc.Code); n < 1 || n > 2 {
		t.Errorf("%d far branches in its typed code, want 1 or 2", n)
	}
}

// TestRegFarSwitch runs a switch of 9,000 cases that are calls, whose jumps
// to the last cases do not reach as 16-bit offsets, by the native handlers
// and by the Go table: the first case, one in the middle, the last and
// none.
func TestRegFarSwitch(t *testing.T) {
	t.Parallel()
	var cases strings.Builder
	for i := range 9000 {
		fmt.Fprintf(&cases, "case g(%d): r = %d; break;", i, i)
	}
	src := `
		var calls = 0;
		function g(x) { calls++; return x }
		function f(v) { var r = -1; switch (v) {` + cases.String() + `} return r + ":" + calls }
		[0, 4500, 8999, 9000].map(function (v) { calls = 0; return f(v) }).join()`
	regFarAnswers(t, src, "0:1,4500:4501,8999:9000,-1:9000")
}

// TestRegJumpsAtTheLimit runs jumps of offsets either side of what 16 bits
// hold, 32,767 forward and 32,768 back, each a few instructions nearer and
// farther: an if over its body and its else, a loop's test and its jump
// back, a continue and a break. A body is n statements of one instruction.
func TestRegJumpsAtTheLimit(t *testing.T) {
	t.Parallel()
	var src strings.Builder
	var want []string
	src.WriteString("var out = [];\n")
	for n := 32758; n <= 32769; n++ {
		body := strings.Repeat("a=a+1|0;", n)
		fmt.Fprintf(&src, `
			out.push((function (x) { var a = 0; if (x) { %[1]s } else { a = -7 } return a })(1));
			out.push((function (x) { var a = 0; if (x) { %[1]s } else { a = -7 } return a })(0));
			out.push((function (x) { var a = 0; if (x) { a = -7 } else { %[1]s } return a })(1));
			out.push((function (x) { var a = 0; do { %[1]s } while (--x); return a })(3));
			out.push((function (x) { var a = 0; for (var i = 0; i < x; i++) { if (i == 1) continue; if (i == 3) break; %[1]s } return a + i })(5));
		`, body)
		for _, v := range []int{n, -7, -7, 3 * n, 2*n + 3} {
			want = append(want, fmt.Sprint(v))
		}
	}
	src.WriteString("out.join()")
	regFarAnswers(t, src.String(), strings.Join(want, ","))
}

// regFarAnswers runs src by the native handlers and by the Go table, and
// fails where its value, a string, is not want.
func regFarAnswers(t *testing.T, src, want string) {
	t.Helper()
	for _, native := range []bool{true, false} {
		r := newTestRuntime(t, Config{}.withNative(native))
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatalf("native %v: %v", native, err)
		}
		if got := r.strGo(v.String()); got != want {
			t.Errorf("native %v: got %s, want %s", native, got, want)
		}
		r.Close()
	}
}
