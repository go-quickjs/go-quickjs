//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

// jitBigProgram writes a function f of BigInt arithmetic from a byte
// string, as jitProgram writes programs: locals each assigned more than
// once, most by operators that give back the BigInt the local held
// (bytecode.RArithOwnA), of parameters that may be objects, whose
// operators Go runs whole for native code. It returns the sum of all it
// holds, so that a register lost, or a BigInt given back while something
// holds it, changes the result or throws. No BigInt it makes is longer than
// jitBigBits: a multiplication that could make one is an addition, and a
// loop that would come to one ends before it.
type jitBigProgram struct {
	jitProgram
	params int
	bits   map[string]int // what the names may hold, at most
}

// jitBigBits bounds the BigInts of a jitBigProgram, whose multiplications
// would square one another's results to millions of digits.
const jitBigBits = 1 << 14

// jitBigExpr is dst = a op b, or (a op b) op2 c.
type jitBigExpr struct {
	dst, a, op, b, op2, c string
}

func (g *jitBigProgram) atomBits(a string) int {
	if n, ok := g.bits[a]; ok {
		return n
	}
	return 4 // A digit.
}

func jitBigOpBits(op string, a, b int) int {
	if op == "*" {
		return a + b
	}
	return max(a, b) + 1
}

// run gives e's destination its length and reports whether it is within
// jitBigBits.
func (g *jitBigProgram) run(e jitBigExpr) bool {
	n := jitBigOpBits(e.op, g.atomBits(e.a), g.atomBits(e.b))
	if e.op2 != "" {
		n = jitBigOpBits(e.op2, n, g.atomBits(e.c))
	}
	g.bits[e.dst] = n
	return n <= jitBigBits
}

func (e jitBigExpr) String() string {
	s := e.a + " " + e.op + " " + e.b
	if e.op2 != "" {
		s = "(" + s + ") " + e.op2 + " " + e.c
	}
	return e.dst + " = " + s + "; "
}

func (g *jitBigProgram) source() string {
	var b strings.Builder
	locals := 2 + g.pick(5)
	g.params = 2 + g.pick(2)
	names := []string{"x", "y", "z"}[:g.params]
	g.bits = map[string]int{"x": 210, "y": 210, "z": 210} // jitBigAgrees's.
	fmt.Fprintf(&b, "function f(%s) { ", strings.Join(names, ", "))
	kw := []string{"let", "var"}[g.pick(2)]
	atom := func() string {
		switch g.pick(10) {
		case 0:
			return fmt.Sprintf("%dn", 1+g.pick(9))
		case 1:
			return "x"
		case 2:
			return "y"
		}
		return names[g.pick(len(names))]
	}
	op := func() string { return []string{"+", "-", "*"}[g.pick(3)] }
	expr := func(dst func() string) jitBigExpr {
		e := jitBigExpr{dst: dst()}
		e.a, e.op, e.b = atom(), op(), atom()
		if g.pick(3) == 0 {
			e.op2, e.c = op(), atom()
		}
		if !g.run(e) {
			e.op = strings.ReplaceAll(e.op, "*", "+")
			e.op2 = strings.ReplaceAll(e.op2, "*", "+")
			g.run(e)
		}
		return e
	}
	for i := range locals {
		v := fmt.Sprintf("v%d", i)
		b.WriteString(kw + " " + expr(func() string { return v }).String())
		names = append(names, v)
	}
	loop, times := g.pick(2) == 0, 1
	if loop {
		times = 2 + g.pick(3)
	}
	var body []jitBigExpr
	for range 2 + g.pick(6) {
		body = append(body, expr(func() string { return fmt.Sprintf("v%d", g.pick(locals)) }))
	}
	n := 1
	for ; n < times; n++ {
		within := true
		for _, e := range body {
			within = g.run(e) && within
		}
		if !within {
			break
		}
	}
	if loop {
		fmt.Fprintf(&b, "for (%s i = 0; i < %d; i++) { ", kw, n)
	}
	for _, e := range body {
		b.WriteString(e.String())
	}
	if loop {
		b.WriteString("} ")
	}
	fmt.Fprintf(&b, "return %s }", strings.Join(names, " + "))
	return b.String()
}

// jitBigOnly are arguments a test calls f with, in turn (jitBigAgrees):
// BigInts alone, whose operators run in native code, an inlined callee's
// too.
var jitBigOnly = []string{"big, 5n, 2n", "big, big, 7n", "5n, big, 3n << 100n"}

// jitBigAgrees runs f, a function of BigInts, in native code and in the
// interpreter with args, from the first-th on, the JIT under stress c, and
// fails t where a
// result differs. It returns the JIT's runtime.
func jitBigAgrees(t *testing.T, c jitStressConfig, f string, args []string, first int) *Runtime {
	t.Helper()
	setup := f + `
		var big = 3n << 200n, five = { valueOf() { return 5n } }, obj = { valueOf() { return 3n << 100n } };
		function run(x, y, z) { let s; for (let i = 0; i < 30; i++) s = f(x, y, z); return String(s) }`
	want, r := newTestRuntime(t, Config{}), jitRuntimeForTest(t, Config{JIT: true})
	r.jitStress = c
	r.jitState().reporting = true
	for _, x := range []*Runtime{want, r} {
		if _, err := x.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
	}
	for i := range args {
		args := args[(first+i)%len(args)]
		p := compileForTest(t, "try { run("+args+") } catch (e) { ''+e }")
		w, err := want.Run(p)
		if err != nil {
			t.Fatal(err)
		}
		for round := range 5 {
			got, err := r.Run(p)
			if err != nil {
				t.Fatal(err)
			}
			if g, w := got.String().Go(), w.String().Go(); g != w {
				t.Fatalf("f(%s), round %d: %s, interpreter %s\n%s", args, round, g, w, f)
			}
		}
	}
	return r
}

func jitBigSeed(i, stream uint64) []byte {
	data := make([]byte, 160)
	r := rand.New(rand.NewPCG(i, stream))
	for j := range data {
		data[j] = byte(r.Uint32())
	}
	return data
}

// The frame Go makes of an inlined callee's level that goes on in the
// interpreter has undefined in the registers dead there that an operator
// gives back the BigInt of (jitRegInlineOwnedDead), as the frame of the
// code's own level has (TestJITOwnedRegistersDeadUndefined): what the stack
// held was given back while something else held it, or read as a BigInt with
// no pointer.
func TestJITInlinedOwnedRegistersDead(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	frames, dead, bad := 0, 0, ""
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.inlineLeftNote = func(r *Runtime, cl *closure, wb, pc int) {
			frames++
			c := cl.reg
			p, err := r.jitRegLower(cl, c.rc, jitLowerInline)
			if err != nil {
				t.Error(err)
				return
			}
			for _, w := range c.rc.Code {
				reg, ok := regOwnedDest(w)
				if ipc := p.At(uint32(pc)); !ok || ipc < 0 || p.LiveAt(ipc, reg) {
					continue
				}
				dead++
				if v := r.stack[wb+reg]; v.isHeapBig() && bad == "" {
					bad = fmt.Sprintf("register %d of %s, dead at register pc %d, holds a BigInt's tag, its pointer %p", reg, cl.fn.Name, pc, v.ref)
				}
			}
		}
	})
	for i := range 40 {
		jitBigAgrees(t, jitStressConfig{threshold: true, budget: 3, deopt: 7}, (&jitBigProgram{jitProgram: jitProgram{data: jitBigSeed(uint64(i), 99)}}).source(), jitBigOnly, i)
	}
	if bad != "" {
		t.Error(bad)
	}
	if dead == 0 {
		t.Errorf("no inlined callee's frame had such a register dead (%d frames)", frames)
	}
}
