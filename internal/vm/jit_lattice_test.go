//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// latticeSrc has a function of each lattice form, none of them a pure
// body, which pureCall would answer without a frame and so without the
// feedback dispatcher, and values of every kind.
const latticeSrc = `
function sub(a, b) { let r = a - b; return r }
function div(a, b) { let r = a / b; return r }
function addi32(a, b) { let r = (a + b) | 0; return r }
function subi(a) { let r = a - 1; return r }
function andi(a) { let r = a & 3; return r }
function neg(a) { let r = -a; return r }
function inc(a) { let r = ++a; return r }
function lt(a, b) { let r = 2; if (a < b) r = 1; return r }
function lti(a) { let r = 2; if (a < 5) r = 1; return r }
var vals = [1, -1, 0, -0, 2147483647, 2147483648, -2147483648, -2147483649, 1.5, NaN,
	Infinity, -Infinity, 1e300, undefined, null, true, false, "s", "", 1n, -5n,
	2n ** 63n - 1n, -(2n ** 63n), 2n ** 63n, 2n ** 64n - 1n, 2n ** 80n, -(2n ** 70n),
	{}, [], Symbol(), function () {}];
`

// TestJITLattice has the feedback dispatcher run each lattice form's
// instruction on operands of every kind, the function never compiled, and
// checks the instruction's byte of its lattice (jitRegOps), from each of
// latticeFromForTest's, is that and the kinds of what it met, as
// jitLatticeKind finds them -- a number's where the byte had no number's
// bit (latticeAddForTest) -- natively on both of the
// operands' sides: with the collector marking and not, since the handlers
// keep the barrier's flag in the least tag's register they compare with.
func TestJITLattice(t *testing.T) {
	t.Parallel()
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			prog := compileForTest(t, latticeSrc)
			r := newTestRuntime(t, Config{JIT: true})
			t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
			r.jitStress = jitStressConfig{}
			r.SetJITWarmUp(1<<16, 1<<16)
			if _, err := r.Run(prog); err != nil {
				t.Fatal(err)
			}
			global := func(name string) Value {
				v, err := r.GetProp(Obj(r.Global()), r.Intern(name))
				if err != nil {
					t.Fatal(err)
				}
				return v
			}
			arr := global("vals").Object()
			n, _ := r.GetProp(Obj(arr), r.Intern("length"))
			var vals []Value
			for i := 0; i < int(n.Number()); i++ {
				v, _ := r.GetProp(Obj(arr), r.Intern(fmt.Sprint(i)))
				vals = append(vals, v)
			}
			for _, c := range []struct {
				name string
				op   bytecode.ROp
				// binary says the second operand is a register, imm an
				// immediate.
				binary bool
				imm    bool
			}{
				{"sub", bytecode.RSub, true, false},
				{"div", bytecode.RBin, true, false},
				{"addi32", bytecode.RAddI32, true, false},
				{"subi", bytecode.RSubI, false, true},
				{"andi", bytecode.RAndI, false, true},
				{"neg", bytecode.RUnary, false, false},
				{"inc", bytecode.RInc, false, false},
				{"lt", bytecode.RJNLt, true, false},
				{"lti", bytecode.RJNLtI, false, true},
			} {
				fv := global(c.name)
				cl := r.objFn(fv.Object()).closure
				cl.jitRegRefused = true
				// The first call makes the template's code, and its
				// lattice.
				r.Call(fv, Undefined, []Value{Float(0), Float(0)})
				if !regNativeDefault {
					// The Go table records nothing, and no lattice is made
					// for it.
					if cl.jitRegOps != nil {
						t.Fatalf("%s: a lattice without the native handlers", c.name)
					}
					continue
				}
				rpc := -1
				for pc, w := range cl.reg.rc.Code {
					if w.Op() == c.op {
						rpc = pc
					}
				}
				if rpc < 0 || len(cl.jitRegOps) != len(cl.reg.rc.Code)+2 || cl.jitRegOps[len(cl.jitRegOps)-1] != 1 {
					t.Fatalf("%s: no %v, or a lattice of %d bytes for %d instructions, or its one run not counted", c.name, c.op, len(cl.jitRegOps), len(cl.reg.rc.Code))
				}
				seconds := []Value{Float(7)}
				if c.binary {
					seconds = vals
				}
				for _, from := range latticeFromForTest {
					for i, x := range vals {
						for j, y := range seconds {
							cl.jitRegOps[rpc] = uint8(from)
							r.Call(fv, Undefined, []Value{x, y})
							want := latticeAddForTest(from, jitLatticeKind(x))
							switch {
							case c.binary:
								want = latticeAddForTest(want, jitLatticeKind(y))
							case c.imm:
								want |= abi.OperandInt32
							}
							if got := abi.Operands(cl.jitRegOps[rpc]); got != want {
								t.Errorf("%s(vals[%d], #%d) from %#x: lattice %#x, want %#x", c.name, i, j, from, got, want)
							}
						}
					}
				}
			}
		})
	}
}

// latticeFromForTest are the bytes TestJITLattice has a site's hold
// before it runs: nothing, what the handlers find without learning --
// numbers, of an int32 and not, BigInts of the int64 range, with an
// immediate's int32 -- and others.
var latticeFromForTest = []abi.Operands{
	0, abi.OperandInt32, abi.OperandNumber, abi.OperandBigInt64, abi.OperandBigInt64 | abi.OperandInt32,
	abi.OperandBigInt, abi.OperandString | abi.OperandOddball,
}

// latticeAddForTest is byte b with the kind k the feedback dispatcher's
// handler records of an operand (nativegen's lattice.go): a number's
// only where b has no number's bit yet.
func latticeAddForTest(b, k abi.Operands) abi.Operands {
	if k&abi.OperandsNumber != 0 && b&abi.OperandsNumber != 0 {
		return b
	}
	return b | k
}

// TestJITLatticeKind pins jitLatticeKind's answers, which the native
// handlers' are checked against.
func TestJITLatticeKind(t *testing.T) {
	r := newTestRuntime(t, Config{})
	defer r.Close()
	for _, c := range []struct {
		v    Value
		want abi.Operands
	}{
		{Float(0), abi.OperandInt32},
		{Float(-1), abi.OperandInt32},
		{Float(2147483647), abi.OperandInt32},
		{Float(-2147483648), abi.OperandInt32},
		{Float(2147483648), abi.OperandNumber},
		{Float(-2147483649), abi.OperandNumber},
		{Float(0.5), abi.OperandNumber},
		{Float(math.Copysign(0, -1)), abi.OperandNumber},
		{Float(math.NaN()), abi.OperandNumber},
		{Undefined, abi.OperandOddball},
		{Null, abi.OperandOddball},
		{True, abi.OperandOddball},
		{shortBigConst(-5), abi.OperandBigInt64},
		{r.shortBigMag(false, 1<<63), abi.OperandBigInt},
		{uninitialized, abi.OperandOther},
	} {
		if got := jitLatticeKind(c.v); got != c.want {
			t.Errorf("%v: %#x, want %#x", c.v, got, c.want)
		}
	}
}

// TestJITLatticeBigMarks has the feedback dispatcher run a compare of
// two registers, the function never compiled, on a BigInt and a number
// and then on two BigInts of the int64 range: the first teaches the
// lattice BigInts and leaves the site unmarked, and the second, which
// finds BigInts in the byte, learning nothing, still leaves the site to Go
// once, which marks it as one that met BigInts (regBigSeen), as the
// marks' handler does of a site whose byte had nothing.
func TestJITLatticeBigMarks(t *testing.T) {
	if !regNativeDefault {
		t.Skip("no native handlers in this build")
	}
	t.Parallel()
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			r := newTestRuntime(t, Config{JIT: true})
			t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
			r.jitStress = jitStressConfig{}
			r.SetJITWarmUp(1<<16, 1<<16)
			if _, err := r.Run(compileForTest(t, latticeSrc)); err != nil {
				t.Fatal(err)
			}
			fv, err := r.GetProp(Obj(r.Global()), r.Intern("lt"))
			if err != nil {
				t.Fatal(err)
			}
			cl := r.objFn(fv.Object()).closure
			cl.jitRegRefused = true
			call := func(x, y Value, want float64) {
				t.Helper()
				v, err := r.Call(fv, Undefined, []Value{x, y})
				if err != nil || !v.IsNumber() || v.Number() != want {
					t.Fatalf("lt: %v, %v, want %v", v, err, want)
				}
			}
			call(shortBigConst(1), Float(2), 1)
			rpc := -1
			for pc, w := range cl.reg.rc.Code {
				if w.Op() == bytecode.RJNLt {
					rpc = pc
				}
			}
			if rpc < 0 || rpc >= len(cl.jitRegOps) {
				t.Fatal("lt has no jnlt with a lattice")
			}
			if got, want := abi.Operands(cl.jitRegOps[rpc]), abi.OperandBigInt64|abi.OperandInt32; got != want {
				t.Fatalf("lattice after 1n < 2: %#x, want %#x", got, want)
			}
			if big, _, _ := regBigSeen(cl, cl.reg.rc, rpc); big {
				t.Fatal("1n < 2 marked the site")
			}
			call(shortBigConst(1), shortBigConst(2), 1)
			call(shortBigConst(3), shortBigConst(2), 2)
			if got, want := abi.Operands(cl.jitRegOps[rpc]), abi.OperandBigInt64|abi.OperandInt32; got != want {
				t.Fatalf("lattice after 1n < 2n: %#x, want %#x", got, want)
			}
			if big, wide, heap := regBigSeen(cl, cl.reg.rc, rpc); !big || wide || heap {
				t.Fatalf("1n < 2n marked the site %v, wide %v, on the heap %v; want BigInts of the int64 range", big, wide, heap)
			}
		})
	}
}

// latticeSpecSrc's functions are compiled after runs that met strings,
// oddballs beside numbers and, for rare's arithmetic, nothing.
const latticeSpecSrc = `
function strs(a, b) { let r = a + b; return r }
function odd(a) { let r = (a | 0) + 1; return r }
function oadd(a, b) { let r = a + b; return r }
function olt(a, b) { let r = 0; if (a < b) r = 1; return r }
function obj(a, b) { let r = a * b; return r }
var ov = { valueOf() { return 3 } };
function rare(a, flag) { let r = a; if (flag) r = a * 3 - 1; return r }
function drive(n, f, x, y) { let t; for (let i = 0; i < n; i++) t = f(x, y); return t }
function warm() {
	for (let k = 0; k < 4; k++) {
		drive(1000, strs, "a", "b"); drive(1000, strs, "a", 1);
		drive(1000, odd, undefined); drive(1000, odd, 2.5); drive(1000, odd, null);
		drive(1000, oadd, undefined, 1); drive(1000, oadd, 1.5, 2);
		drive(1000, olt, undefined, 1); drive(1000, olt, 1.5, 2);
		drive(1000, obj, ov, 2); drive(1000, obj, 2, 2);
		drive(3000, rare, 2, false);
	}
}
`

// TestJITLatticeSpeculates checks the builder speculates what the lattice
// met (ssa.OperandFeedback): an addition that met strings is generic from
// the first compile, and runs on strings with no deoptimization; an
// operator that met an object is generic from the first compile, with no
// exit at each object and no deoptimization; operators that met oddballs
// beside numbers still give the interpreter's answers; and arithmetic that
// met nothing, left to Go, makes
// its first run at a host exit that invalidates nothing, the lattice
// learning what it met and the code marked to be compiled again for it.
func TestJITLatticeSpeculates(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	// The JIT's own budgets, not QJS_JIT_STRESS's, at which a function is
	// compiled before the lattice has seen it run (jitLatticeRan).
	jitDefaultsForTest(r)
	if _, err := r.Run(compileForTest(t, latticeSpecSrc)); err != nil {
		t.Fatal(err)
	}
	// rare's first runs from a loop of the interpreter's, so that the
	// lattice has seen it run to its end before any compile asks it
	// (jitLatticeRan).
	if _, err := r.Run(compileForTest(t, "for (let q = 0; q < 20; q++) rare(2, false)")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(compileForTest(t, "warm()")); err != nil {
		t.Fatal(err)
	}
	run := func(src, want string) {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		got := fmt.Sprint(v.Number())
		if v.IsString() {
			got = `"` + r.strGo(v.String()) + `"`
		}
		if got != want {
			t.Fatalf("%s = %s, want %s", src, got, want)
		}
	}
	if !regNativeDefault {
		// No lattice: what the code learns, it learns at exits.
		run(`drive(10, rare, 2, true)`, "5")
		return
	}
	// odd is not among them: drive's code inlines it, and its oddballs,
	// converted natively (TestJITLatticeOddballs), deoptimize nothing that
	// had it compiled on its own.
	for _, name := range []string{"strs", "oadd", "olt", "obj", "rare"} {
		if e := jitCodeForTest(r, name); e == nil || e.invalid {
			countSkipf(t, "%s has no code", name)
		}
	}
	run(`drive(100, odd, undefined) + drive(100, odd, 7.5) + drive(100, odd, true)`, "11")
	for _, c := range []struct{ name, src, want string }{
		{"strs", `drive(100, strs, "x", "y") + drive(100, strs, "x", 2)`, `"xyx2"`},
	} {
		e := jitCodeForTest(r, c.name)
		run(c.src, c.want)
		if e.invalid || e.deopts != 0 || len(e.failed) != 0 {
			countErrorf(t, "%s: invalid %v, %d deoptimizations, failed at %v", c.name, e.invalid, e.deopts, e.failed)
		}
	}
	// Oddballs beside numbers, each a number or an oddball converted
	// natively, and then a string: concatenated, and compared as a string.
	run(`drive(100, oadd, null, 2) + drive(100, oadd, true, 0.5)`, "3.5")
	run(`drive(100, olt, null, 1) + drive(100, olt, 2, 1)`, "1")
	run(`drive(10, oadd, "s", 1)`, `"s1"`)
	run(`drive(10, olt, "a", "b") + drive(10, olt, "b", "a") + drive(10, olt, "10", "9")`, "2")
	// An operator that met an object is generic from the first compile:
	// no deoptimization, and no exit at each object.
	if e := jitCodeForTest(r, "obj"); e != nil {
		hosts := e.ssaStats.hosts
		run(`drive(100, obj, ov, 2) + drive(100, obj, 2, 5)`, "16")
		if e.ssaStats.hosts != hosts || e.invalid || e.deopts != 0 {
			countErrorf(t, "obj: %d host exits, invalid %v, %d deoptimizations", e.ssaStats.hosts-hosts, e.invalid, e.deopts)
		}
	}
	e := jitCodeForTest(r, "rare")
	cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern("rare")).value().Object()).closure
	mul := -1
	for pc, w := range cl.reg.rc.Code {
		if w.Op() == bytecode.RMulI {
			mul = pc
		}
	}
	if mul < 0 || cl.jitRegOps[mul] != 0 {
		countSkipf(t, "rare's multiplication at %d, its lattice %v: want one that met nothing", mul, cl.jitRegOps)
	}
	// drive's call meets a fifth function once its code inlines four
	// (ssa's inlinePoly), which deoptimizes it, and drive runs in the
	// interpreter for a fresh budget, entering rare's code at each of its
	// calls for a few instructions' work: judged not to pay
	// (jitRegStretchWork), the code was not entered by the call below.
	// Retried, as the interpreter retries it in time (jitRegRetrySlow).
	if re := r.jit.regCache[r.jitRegKeyOf(cl)]; re != nil {
		for i := 0; e.entrySlow && i < 1<<16; i++ {
			r.jitRegDeclines(re, 1)
		}
	}
	hosts, asks := e.ssaStats.hosts, e.reoptAsks
	run(`rare(2, true)`, "5")
	if e.invalid || e.deopts != 0 {
		countErrorf(t, "rare: invalid %v, %d deoptimizations at a site that met nothing", e.invalid, e.deopts)
	}
	if e.ssaStats.hosts == hosts || e.reoptAsks == asks {
		countErrorf(t, "rare: %d host exits, %d asks to compile again", e.ssaStats.hosts-hosts, e.reoptAsks-asks)
	}
	if got := abi.Operands(cl.jitRegOps[mul]); got != abi.OperandInt32 {
		countErrorf(t, "rare's multiplication learned %#x at its host exit, want an int32's", got)
	}
}

// latticeUnseenSrc's cmp, which sorted inlines, subtracts its second
// fields only where the first are equal, which they never were in the
// runs before its compile: that subtraction met nothing.
const latticeUnseenSrc = `
function cmp(a, b) { let ax = a.x, bx = b.x, ay = a.y, by = b.y, c = ax - bx; if (c !== 0) return c; return ay - by }
function sorted(n, k) { let s = 0; for (let i = 0; i < n; i++) s += cmp({ x: i & k, y: i }, { x: 1, y: 2 }) < 0 ? 1 : 0; return s }
`

// TestJITLatticeUnseenInlined checks an operator that met nothing, in a
// callee inlined (ssa's unseen), deoptimizes the code that inlined it, as
// V8's code does for insufficient feedback: an exit there has no entry to
// go on at, and the caller's run ended in the interpreter at every arrival
// while it was a host exit, until the code was compiled again on the
// learning's budget. The site's lattice learns what it met, and is not
// built generic for it; the code compiled again makes it natively.
func TestJITLatticeUnseenInlined(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	jitDefaultsForTest(r)
	if !regNativeDefault {
		t.Skip("no lattice: the Go table records none")
	}
	run := func(src, want string) {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(v.Number()); got != want {
			t.Fatalf("%s = %s, want %s", src, got, want)
		}
	}
	// k 0: every x 0, never equal to 1, the second subtraction never run.
	if _, err := r.Run(compileForTest(t, latticeUnseenSrc)); err != nil {
		t.Fatal(err)
	}
	run(`for (let q = 0; q < 20; q++) cmp({ x: 0, y: 0 }, { x: 1, y: 2 }); let t = 0; for (let q = 0; q < 40; q++) t += sorted(400, 0); t`, "16000")
	e := jitCodeForTest(r, "sorted")
	if e == nil || e.invalid {
		t.Fatal("sorted has no code")
	}
	cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern("cmp")).value().Object()).closure
	sub := -1
	for pc, w := range cl.reg.rc.Code {
		if w.Op() == bytecode.RSub {
			sub = pc
		}
	}
	if sub < 0 || cl.jitRegOps[sub] != 0 {
		t.Fatalf("cmp's second subtraction at %d, its lattice %v: want one that met nothing", sub, cl.jitRegOps)
	}
	// k 1: x 1 on every other turn, the second subtraction run there.
	run(`sorted(400, 1)`, "201")
	if !e.invalid {
		t.Error("sorted not invalidated at a site inlined that met nothing: want it deoptimized there")
	}
	if got := abi.Operands(cl.jitRegOps[sub]); got != abi.OperandInt32 {
		t.Errorf("cmp's subtraction learned %#x, want an int32's", got)
	}
	if l := r.jit.regLearnedOf(r.jitRegKeyOf(cl)); slices.Contains(l.failed, int32(sub)) {
		t.Errorf("cmp's subtraction built generic for its deoptimization (failed %v)", l.failed)
	}
	// Compiled again, for what the lattice learned: the subtraction native,
	// no deoptimization at it.
	run(`let u = 0; for (let q = 0; q < 40; q++) u += sorted(400, 1); u`, "8040")
	e = jitCodeForTest(r, "sorted")
	if e == nil || e.invalid {
		t.Fatal("sorted not compiled again")
	}
	hosts, deopts := e.ssaStats.hosts, e.deopts
	run(`sorted(400, 1)`, "201")
	if e.invalid || e.deopts != deopts || e.ssaStats.hosts != hosts {
		t.Errorf("sorted compiled again: invalid %v, %d deoptimizations, %d host exits", e.invalid, e.deopts-deopts, e.ssaStats.hosts-hosts)
	}
}

// latticeOddSrc's operators meet oddballs beside numbers from their
// first runs, in the interpreter, before any compile.
const latticeOddSrc = `
function oadd(a, b) { return a + b }
function olt(a, b) { return a < b ? 1 : 0 }
function oneg(a) { return -a }
function oinc(a) { a++; return a }
function loop(n) {
	let s = 0;
	for (let i = 0; i < n; i++) {
		const odd = i & 1, x = odd ? true : 1.5, y = i & 2 ? null : 0.5, z = i & 4 ? undefined : 2;
		s += oadd(x, 2) + olt(y, 1) + oneg(i & 8 ? false : 3) + (oinc(z) | 0);
	}
	return s;
}
`

// TestJITLatticeOddballs checks operators whose lattice met oddballs
// beside numbers are built on a number or an oddball, each converted
// natively, from the first compile: the oddballs they meet make no
// deoptimization. Speculated on numbers alone, as they had been, each
// oddball failed the guard at every compile, the lattice widening nothing,
// until the site's deoptimizations built it generic, its addition Go's.
func TestJITLatticeOddballs(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	jitDefaultsForTest(r)
	if !regNativeDefault {
		t.Skip("no lattice without the native handlers")
	}
	if _, err := r.Run(compileForTest(t, latticeOddSrc)); err != nil {
		t.Fatal(err)
	}
	// The interpreter's answer, n turns of 16 kinds of turn.
	want := 0.0
	for i := 0; i < 16; i++ {
		x := 1.5
		if i&1 != 0 {
			x = 1
		}
		y := 1.0 // 0.5 < 1 and null < 1
		neg := -3.0
		if i&8 != 0 {
			neg = 0
		}
		inc := 3.0
		if i&4 != 0 {
			inc = 0 // NaN | 0
		}
		want += x + 2 + y + neg + inc
	}
	const n = 1 << 16
	want *= n / 16
	v, err := r.Run(compileForTest(t, fmt.Sprintf("loop(%d)", n)))
	if err != nil {
		t.Fatal(err)
	}
	if got := v.Number(); got != want {
		t.Errorf("loop(%d) = %v, want %v", n, got, want)
	}
	if e := jitCodeForTest(r, "loop"); e == nil {
		t.Fatal("loop has no code")
	}
	deopts := 0
	for _, l := range r.jit.regLearned {
		deopts += int(l.deopts)
	}
	if deopts != 0 {
		t.Errorf("%d deoptimizations at oddballs the lattice met", deopts)
	}
}

// latticeStepSrc's loops end in step-and-branches of each form whose
// partner has a lattice, which a do-while whose counter starts at its
// bound runs once and never jumps: the partner, the compare-and-branch
// after the step, then runs only where the step cannot compare.
const latticeStepSrc = `
function gti(n) { let c = 0; do { c++ } while (--n > 0); return c }
function lti(i) { let c = 0; do { c++ } while (++i < 5); return c }
function gei(n) { let c = 0; do { c++ } while (--n >= 0); return c }
function lt(i, b) { let c = 0; do { c++ } while (++i < b); return c }
function le(i, b) { let c = 0; do { c++ } while (++i <= b); return c }
function gtk(n) { let c = 0; do { c++ } while ((n -= 3) > 0); return c }
`

// TestJITLatticeStepPartner has the feedback dispatcher run each form of
// step-and-branch on counters and bounds of the kinds whose comparison the
// step makes itself and of those it leaves to its partner, and checks the
// partner's byte of the lattice, from each of latticeFromForTest's, is
// what the partner's own handler records: the kind of the counter as the
// step leaves it -- an int32 that the step takes past the int32 range a
// number's, a number that it brings into it an int32's -- and the bound's,
// a number's only where the byte had no number's bit. A step that never
// jumps goes on past its partner, which so recorded nothing, and the
// builder took the site for one that never ran and left it to Go: a host
// exit at every call of Octane's Gameboy's DMAWrite. With the collector
// marking and not; under QJS_NONATIVE no lattice is made, and the builder
// speculates numbers. The runtimes have no baseline tier, whose code records
// more of some (TestJITLatticeStepPartnerBaseline) and takes the functions over
// at the polls, wherever those come.
func TestJITLatticeStepPartner(t *testing.T) {
	t.Parallel()
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			r := newTestRuntime(t, Config{JIT: true, JITNoBaseline: true})
			t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
			r.jitStress = jitStressConfig{}
			r.SetJITWarmUp(1<<16, 1<<16)
			if _, err := r.Run(compileForTest(t, latticeStepSrc)); err != nil {
				t.Fatal(err)
			}
			str := func(s string) Value { return keepValue(t, r, Str(r.newString(s))) }
			// The counters, and their numbers, for the steps down and
			// up, each loop's turns few: across the int32 range's ends,
			// fractions, NaN, -0 and strings, which the step's slow
			// function makes numbers of; and the bounds of the forms with
			// a register's.
			type counter struct {
				v Value
				n float64
			}
			down := []counter{
				{Float(1), 1}, {Float(0), 0}, {Float(-1), -1}, {Float(1.5), 1.5}, {Float(0.5), 0.5},
				{Float(-2147483647), -2147483647}, {Float(-2147483648), -2147483648},
				{Float(-2147483649), -2147483649}, {Float(math.NaN()), math.NaN()},
				{Float(math.Copysign(0, -1)), 0}, {str("0"), 0}, {str("-2147483648"), -2147483648},
			}
			up := []counter{
				{Float(4), 4}, {Float(5), 5}, {Float(6), 6}, {Float(4.5), 4.5}, {Float(1), 1},
				{Float(2147483646), 2147483646}, {Float(2147483647), 2147483647},
				{Float(2147483648), 2147483648}, {Float(math.NaN()), math.NaN()},
				{Float(math.Copysign(0, -1)), 0}, {str("4"), 4}, {str("2147483647"), 2147483647},
			}
			bounds := []Value{Float(0), Float(2), Float(2.5), Float(-2147483649), str("1"), Undefined}
			for _, c := range []struct {
				name    string
				op      bytecode.ROp
				k       float64
				partner bytecode.ROp
				binary  bool
			}{
				{"gti", bytecode.RStepJGtI, -1, bytecode.RJGtI, false},
				{"lti", bytecode.RStepJLtI, 1, bytecode.RJLtI, false},
				{"gei", bytecode.RStepJGeI, -1, bytecode.RJGeI, false},
				{"lt", bytecode.RStepJLt, 1, bytecode.RJLt, true},
				{"le", bytecode.RStepJLe, 1, bytecode.RJLe, true},
				{"gtk", bytecode.RStepJGtI, -3, bytecode.RJGtI, false},
			} {
				fv, err := r.GetProp(Obj(r.Global()), r.Intern(c.name))
				if err != nil {
					t.Fatal(err)
				}
				cl := r.objFn(fv.Object()).closure
				cl.jitRegRefused = true
				r.Call(fv, Undefined, []Value{Float(0), Float(0)})
				if !regNativeDefault {
					if cl.jitRegOps != nil {
						t.Fatalf("%s: a lattice without the native handlers", c.name)
					}
					continue
				}
				rpc := -1
				for pc, w := range cl.reg.rc.Code {
					if w.Op() == c.op && pc+1 < len(cl.reg.rc.Code) && cl.reg.rc.Code[pc+1].Op() == c.partner {
						rpc = pc + 1
					}
				}
				if rpc < 0 || len(cl.jitRegOps) != len(cl.reg.rc.Code)+2 {
					t.Fatalf("%s: no %v before %v, or a lattice of %d bytes for %d instructions", c.name, c.op, c.partner, len(cl.jitRegOps), len(cl.reg.rc.Code))
				}
				seconds := []Value{Undefined}
				if c.binary {
					seconds = bounds
				}
				for _, from := range latticeFromForTest {
					counters := down
					if c.k > 0 {
						counters = up
					}
					for i, x := range counters {
						for j, y := range seconds {
							cl.jitRegOps[rpc] = uint8(from)
							if _, err := r.Call(fv, Undefined, []Value{x.v, y}); err != nil {
								t.Fatal(err)
							}
							want := latticeAddForTest(from, jitLatticeKind(Float(x.n+c.k)))
							if c.binary {
								want = latticeAddForTest(want, jitLatticeKind(y))
							} else {
								want |= abi.OperandInt32
							}
							if got := abi.Operands(cl.jitRegOps[rpc]); got != want {
								t.Errorf("%s(counters[%d], bounds[%d]) from %#x: partner's lattice %#x, want %#x", c.name, i, j, from, got, want)
							}
						}
					}
				}
			}
		})
	}
}

// TestJITLatticeStepPartnerBaseline is TestJITLatticeStepPartner in baseline
// code, compiled of a site whose byte is each of latticeFromForTest's. It
// records what the handlers do but where the byte had kinds other than numbers'
// alone and BigInts' alone, and the counter or the bound is no number. The
// comparison is then Go's (nativeBLCompare), which adds the kinds of both, a
// number's though the byte has an int32's.
func TestJITLatticeStepPartnerBaseline(t *testing.T) {
	t.Parallel()
	if !regNativeDefault {
		t.Skip("no baseline code without the native handlers")
	}
	type operand struct {
		v Value
		n float64
	}
	run := func(t *testing.T, name string, op, partner bytecode.ROp, k float64, binary bool, from abi.Operands) {
		jitTestSwitch(t, func(c *jitTestConfig) { c.baselineTier, c.blBatch, c.blCount = true, -1, true })
		r := newTestRuntime(t, Config{JIT: true})
		r.jitStress = jitStressConfig{}
		r.SetJITWarmUp(1<<16, 1<<16)
		if _, err := r.Run(compileForTest(t, latticeStepSrc)); err != nil {
			t.Fatal(err)
		}
		fv, err := r.GetProp(Obj(r.Global()), r.Intern(name))
		if err != nil {
			t.Fatal(err)
		}
		cl := r.objFn(fv.Object()).closure
		cl.jitRegRefused = true
		r.Call(fv, Undefined, []Value{Float(0), Float(0)})
		rpc := slices.IndexFunc(cl.reg.rc.Code, func(w bytecode.RInstr) bool { return w.Op() == op }) + 1
		if rpc == 0 || cl.reg.rc.Code[rpc].Op() != partner {
			t.Fatalf("%s: no %v before %v", name, op, partner)
		}
		cl.jitRegOps[rpc] = uint8(from)
		if r.blDueOf(cl.closureCode); cl.closureCode.jitBL == nil {
			t.Fatalf("%s has no baseline code", name)
		}
		str := func(s string) Value { return keepValue(t, r, Str(r.newString(s))) }
		counters := []operand{
			{Float(4), 4}, {Float(1), 1}, {Float(4.5), 4.5}, {Float(-2147483648), -2147483648}, {Float(2147483647), 2147483647},
			{Float(math.NaN()), math.NaN()}, {str("4"), 4}, {str("-2147483648"), -2147483648}, {str("2147483647"), 2147483647},
		}
		bounds := []Value{Float(0), Float(2.5), Float(-2147483649), str("1"), Undefined}
		if !binary {
			// The instruction's own, an int32.
			bounds = []Value{Float(0)}
		}
		for i, x := range counters {
			if x.v == Float(x.n) && (k < 0 && x.n > 4.5 || k > 0 && x.n < 0) || k < 0 && x.n == 2147483647 || k > 0 && x.n == -2147483648 {
				// Too many turns.
				continue
			}
			for j, y := range bounds {
				cl.jitRegOps[rpc] = uint8(from)
				compares := r.jit.blGoCompares
				if _, err := r.Call(fv, Undefined, []Value{x.v, y}); err != nil {
					t.Fatal(err)
				}
				byGo := from&^abi.OperandsNumber != 0 && from&^abi.OperandsBigInt != 0 && (!x.v.IsNumber() || !y.IsNumber())
				want := from | jitLatticeKind(Float(x.n+k)) | jitLatticeKind(y)
				if !byGo {
					want = latticeAddForTest(from, jitLatticeKind(Float(x.n+k)))
					if binary {
						want = latticeAddForTest(want, jitLatticeKind(y))
					} else {
						want |= abi.OperandInt32
					}
				}
				if got := abi.Operands(cl.jitRegOps[rpc]); got != want || r.jit.blGoCompares != compares != byGo {
					t.Errorf("%s(counters[%d], bounds[%d]) from %#x: partner's lattice %#x, want %#x; %d comparisons by Go, want any: %v", name, i, j, from, got, want, r.jit.blGoCompares-compares, byGo)
				}
			}
		}
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			for _, from := range latticeFromForTest {
				run(t, "gti", bytecode.RStepJGtI, bytecode.RJGtI, -1, false, from)
				run(t, "gei", bytecode.RStepJGeI, bytecode.RJGeI, -1, false, from)
				run(t, "gtk", bytecode.RStepJGtI, bytecode.RJGtI, -3, false, from)
				run(t, "lti", bytecode.RStepJLtI, bytecode.RJLtI, 1, false, from)
				run(t, "lt", bytecode.RStepJLt, bytecode.RJLt, 1, true, from)
				run(t, "le", bytecode.RStepJLe, bytecode.RJLe, 1, true, from)
			}
		})
	}
}

// latticeStepCompileSrc's dma is Octane's Gameboy's DMAWrite in little: a
// do-while whose step-and-branch never jumps, its partner never run by the
// interpreter.
const latticeStepCompileSrc = `
function dma(tiles, a) { let s = 0, i = 0; do { s += a[i]; i++ } while (--tiles > 0); return s }
var arr = [1, 2, 3];
function drive(n) { let t = 0; for (let q = 0; q < n; q++) t += dma(1, arr); return t }
`

// TestJITLatticeStepPartnerCompiles checks that a function whose
// step-and-branch never jumps is compiled with its partner's feedback,
// which the step's feedback handler records: its code makes the partner's
// comparison natively, with no host exit and no deoptimization at it,
// where it left the comparison to Go at every call when the partner's
// byte said it never ran. With the collector marking and not; under
// QJS_NONATIVE no lattice is made, the builder speculates numbers, and
// the code has no host exit either.
func TestJITLatticeStepPartnerCompiles(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	t.Parallel()
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			r := newTestRuntime(t, Config{JIT: true})
			t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
			jitDefaultsForTest(r)
			run := func(src string) Value {
				t.Helper()
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				return v
			}
			run(latticeStepCompileSrc)
			for k := 0; k < 4; k++ {
				run("drive(2000)")
			}
			e := jitCodeForTest(r, "dma")
			if e == nil || e.invalid {
				t.Fatal("dma has no code")
			}
			if v := run("drive(500)"); v.Number() != 500 {
				t.Fatalf("drive(500) = %v, want 500", v.Number())
			}
			// Its whole life: no host exit, which taught the lattice the
			// partner's operands and asked for a compile again for them.
			hosts := e.ssaStats.hosts
			if d := jitCodeForTest(r, "drive"); d != nil {
				hosts += d.ssaStats.hosts
			}
			if hosts != 0 || e.reoptAsks != 0 || e.invalid || e.deopts != 0 {
				t.Errorf("dma: %d host exits, %d asks to compile again, invalid %v, %d deoptimizations", hosts, e.reoptAsks, e.invalid, e.deopts)
			}
		})
	}
}
