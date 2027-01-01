//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// jitBigPropSource writes a function f of BigInt arithmetic, as
// jitBigProgram does, whose operands come also from an object's properties
// and from globals: K, which is assigned once and is a constant of the
// code, and G, which f assigns. The object is made in f, given to a
// function f calls and written on, so that a BigInt is held by a local, a
// property and a global at once while operators give back the one their
// local held. Half the functions reach the object through calls, which the
// JIT inlines: a function with a property's read of its own has no local
// that gives a BigInt back (regcomp's soleLocals).
func jitBigPropSource(g *jitProgram) string {
	var b strings.Builder
	locals := 2 + g.pick(4)
	names := []string{"x", "y"}
	readA, readB, setA, setB := "getA(o)", "getB(o)", "setA(o, %s); ", "setB(o, %s); "
	if g.pick(2) == 0 {
		readA, readB, setA, setB = "o.a", "o.b", "o.a = %s; ", "o.b = %s; "
	}
	atom := func() string {
		switch g.pick(12) {
		case 0:
			return fmt.Sprintf("%dn", 1+g.pick(9))
		case 1, 2:
			return readA
		case 3:
			return readB
		case 4, 5:
			return "K"
		case 6:
			return "G"
		}
		return names[g.pick(len(names))]
	}
	expr := func() string {
		op := func() string { return []string{" + ", " - ", " * "}[g.pick(3)] }
		switch g.pick(6) {
		case 0:
			return atom()
		case 1:
			return "(" + atom() + op() + atom() + ")" + op() + atom()
		}
		return atom() + op() + atom()
	}
	// held is what a store keeps: a local's own value, often, which the
	// local's next assignment must then not give back.
	held := func() string {
		if g.pick(2) == 0 {
			return fmt.Sprintf("v%d", g.pick(locals))
		}
		return expr()
	}
	b.WriteString("class P { constructor(a, b) { this.a = a; this.b = b } }\n" +
		"function make(a, b) { return " + []string{"{ a, b }", "new P(a, b)"}[g.pick(2)] + " }\n" +
		"function getA(o) { return o.a }\nfunction getB(o) { return o.b }\n" +
		"function setA(o, v) { o.a = v }\nfunction setB(o, v) { o.b = v }\nfunction keep(o) { kept = o.a }\n" +
		"var K = 11n << 90n, G = 7n, kept = 0n;\nfunction f(x, y) { G = 7n; let o = make(x, y); ")
	for i := range locals {
		v := fmt.Sprintf("v%d", i)
		fmt.Fprintf(&b, "let %s = %s; ", v, expr())
		names = append(names, v)
	}
	fmt.Fprintf(&b, "for (let i = 0; i < %d; i++) { ", 2+g.pick(3))
	for range 3 + g.pick(6) {
		switch g.pick(8) {
		case 0:
			fmt.Fprintf(&b, setA, held())
		case 1:
			fmt.Fprintf(&b, setB, held())
		case 2:
			fmt.Fprintf(&b, "G = %s; ", held())
		case 3:
			b.WriteString("keep(o); ")
		default:
			fmt.Fprintf(&b, "v%d = %s; ", g.pick(locals), expr())
		}
	}
	fmt.Fprintf(&b, "} return %s + %s + %s + K + G + kept }\n", strings.Join(names, " + "), readA, readB)
	return b.String()
}

// TestJITBigIntsOfPropertiesRandom compares generated functions of BigInts
// held by properties and globals with the interpreter.
func TestJITBigIntsOfPropertiesRandom(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range jitMarkingModes() {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			owned, native := 0, uint64(0)
			for i := range 60 {
				c := jitStressConfig{}
				if i%3 == 2 {
					c = jitStressConfig{threshold: true, budget: 3, deopt: 7}
				}
				args := []string{"big, 5n", "obj, five", "big, big", "five, big"}
				r := jitBigAgrees(t, c, jitBigPropSource(&jitProgram{data: jitBigSeed(uint64(i), 33)}), args, i)
				native += r.RegNativeStats().Entries
				for _, w := range r.objFn(r.objGetOwn(r.global, r.atoms.intern("f")).value().Object()).closure.reg.rc.Code {
					if w.ArithMarks()&bytecode.RArithOwnA != 0 {
						owned++
					}
				}
			}
			if owned == 0 || native == 0 {
				t.Errorf("%d operators give their destination's BigInt back, %d entries of native code: this tests nothing", owned, native)
			}
		})
	}
}
