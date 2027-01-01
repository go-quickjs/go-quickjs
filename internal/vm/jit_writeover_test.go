//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/compiler/regcomp"
)

// TestHandlersWriteOverAnything: what a register held before an instruction
// writes it is nothing to the instruction, unless bytecode.RegCode's Regs
// lists the register among those it reads too. Before each instruction that
// writes a register, dead there, that it is not said to read, the operator
// sweep's functions are given one that puts a value in it, which no answer may
// tell: a number, which a handler's path for numbers takes, true and null,
// in turn. The handlers of inc and dec in native code step the register they
// write; the JIT, whose exits write only the registers an instruction reads,
// went by its operand alone.
func TestHandlersWriteOverAnything(t *testing.T) {
	t.Parallel()
	forms := opSweepForms()
	for pi, p := range opSweepPlaces {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			jitTestSwitch(t, func(c *jitTestConfig) { c.baselineTier, c.baselineOnly, c.baselineFirst = true, true, true })
			var fns []opSweepFn
			for fi, form := range forms {
				if fi < opSweepSteps || fi%writeOverEvery == pi%writeOverEvery {
					fns = append(fns, opSweepFn{form, (fi + 3*pi) % opSweepKinds})
				}
			}
			src := opSweepSource(pi, fns)
			run := func(code *bytecode.Function, cfg Config) []string {
				r := newTestRuntime(t, cfg)
				t.Cleanup(func() { r.Close() })
				v, err := r.Run(code)
				if err != nil {
					t.Fatal(err)
				}
				return strings.Split(r.strGo(v.String()), "\n")
			}
			want := run(compileForTest(t, src), Config{}.withNative(false))
			baseline := Config{JIT: true}.withNative(true)
			for name, cfg := range map[string]Config{"native": Config{}.withNative(true), "table": Config{}.withNative(false), "baseline": baseline} {
				code := compileForTest(t, src)
				if n := writeOver(t, code, pi); n < 7*len(fns) {
					t.Errorf("%d registers written before the instructions that write them, of %d functions", n, len(fns))
				}
				got, bad := run(code, cfg), 0
				for i := range want {
					if i < len(got) && got[i] == want[i] {
						continue
					}
					if bad++; bad <= 5 {
						var id int
						fmt.Sscan(want[i], &id)
						t.Errorf("%s: %s: %s, want %s", name, fns[id].form.body, strings.Join(got[min(i, len(got)):min(i+1, len(got))], ""), want[i])
					}
				}
			}
		})
	}
}

// writeOverEvery is how many of the sweep's forms the test takes one of in
// each place, beside those of ++ and --, which it takes all of.
const writeOverEvery = 9

// writeOverPuts are the instructions that put a value in a register, their A
// to be made the register.
var writeOverPuts = [...]bytecode.RInstr{
	bytecode.MakeRBC(bytecode.RLoadInt, 0, 0, 1234567),
	bytecode.MakeRBC(bytecode.RLoadTrue, 0, 0, 0),
	bytecode.MakeRBC(bytecode.RLoadNull, 0, 0, 0),
}

// writeOver puts one of writeOverPuts, each in its turn, before each
// instruction of the functions in fn that writes a register which the code has
// done with and which it does not read, and returns how many. Which one a
// function begins with goes by turn and by the function's place. A script's own
// code and functions that suspend are left as they are.
func writeOver(t *testing.T, fn *bytecode.Function, turn int) (n int) {
	t.Helper()
	// The code first: a function compiled as it is first called has its
	// constants then.
	rc := fn.RegCode()
	for i, c := range fn.Pool() {
		if c.Kind == bytecode.ConstFunction && c.Fn != nil {
			n += writeOver(t, c.Fn, turn+i)
		}
	}
	if rc == nil || fn.Generator || fn.Async || fn.TopLevel {
		return n
	}
	// The plans by which a call is made without its frame are of the code as
	// it was, and its body is what is to run.
	rc.Leaf, rc.PureCalls, rc.StepsUpvalue, rc.PureTail, rc.Stores = bytecode.LeafNone, false, false, 0, nil
	old := rc.Code
	// kept are the registers that something but the code may read at any
	// time: a closure, or what the arguments object aliases.
	kept := map[int]bool{0: true, 1: true, rc.This: true}
	for _, caps := range rc.Caps {
		for _, r := range caps {
			kept[int(r)] = true
		}
	}
	for i := range rc.Params {
		kept[2+i] = kept[2+i] || rc.UsesArguments || rc.ForwardsArguments || rc.KeepsArgs
	}
	// at is where each instruction goes, and to where a jump to it does:
	// before what is put before it.
	at, to := make([]uint32, len(old)), make([]uint32, len(old)+1)
	var code []bytecode.RInstr
	for pc, w := range old {
		to[pc] = uint32(len(code))
		if pc == 0 || !oneWithNext(old, pc-1) {
			reads := map[int]bool{}
			var writes []int
			if !rc.Regs(pc, func(r int) { reads[r] = true }, func(r int) { writes = append(writes, r) }) {
				t.Fatalf("what %s reads is not known", rc.Format(pc))
			}
			for _, r := range writes {
				if h := rc.HandlerAt(pc); h != nil && h.Reg != uint16(r) && rc.LiveRegs([]int{int(h.To)})[0][r/64]&(1<<(r%64)) != 0 {
					// Read where the instruction throws.
					continue
				}
				if !reads[r] && !kept[r] {
					code = append(code, writeOverPuts[turn%len(writeOverPuts)].WithA(uint16(r)))
					turn++
					n++
				}
			}
		}
		at[pc] = uint32(len(code))
		code = append(code, w)
	}
	to[len(old)] = uint32(len(code))
	more := len(code) - len(old)
	off := func(pc int, by int32) int32 { return int32(to[pc+1+int(by)]) - int32(at[pc]) - 1 }
	past := func(pc uint32) uint32 {
		if int(pc) < len(old) {
			return to[pc]
		}
		return pc + uint32(more)
	}
	for pc, w := range old {
		switch op := w.Op(); {
		case op == bytecode.RJmp || op == bytecode.RJmpF || op == bytecode.RJmpT:
			w = w.WithBC(uint32(off(pc, int32(w.BC()))))
		case jumpsBySC(op):
			w = w.WithSC(off(pc, w.SC()))
		}
		code[at[pc]] = w
	}
	perPC := func(s []uint32) []uint32 {
		if s == nil {
			return nil
		}
		moved := make([]uint32, len(code))
		for pc, v := range s[:min(len(s), len(old))] {
			moved[at[pc]] = v
		}
		return moved
	}
	rc.Aux, rc.FarNames = perPC(rc.Aux), perPC(rc.FarNames)
	for pc, w := range old {
		switch w.Op() {
		case bytecode.RCharCodeAt, bytecode.RAddI32, bytecode.RSubI32, bytecode.RAddII32, bytecode.RLit,
			bytecode.RAddIndex, bytecode.RAddIndexK, bytecode.RAddIndexI:
			// The position of an error placed apart, past the code's.
			if rc.Aux != nil && int(rc.Aux[at[pc]]) >= len(old) {
				rc.Aux[at[pc]] += uint32(more)
			}
		}
	}
	if rc.Marks != nil {
		moved := make([]uint8, len(code))
		for pc, m := range rc.Marks[:min(len(rc.Marks), len(old))] {
			moved[at[pc]] = m
		}
		rc.Marks = moved
	}
	lines := make([]bytecode.SourceLoc, len(rc.Lines))
	for i, l := range rc.Lines {
		lines[i] = bytecode.SourceLoc{PC: past(l.PC), Pos: l.Pos}
	}
	rc.Lines = lines
	for _, s := range rc.Switches {
		for i := range s {
			s[i].To = to[s[i].To]
		}
	}
	for i := range rc.Handlers {
		h := &rc.Handlers[i]
		h.To = to[h.To]
		for j := range h.Ranges {
			h.Ranges[j] = to[h.Ranges[j]]
		}
	}
	for i := 0; i < len(rc.BackLive); i += 2 {
		rc.BackLive[i] = at[rc.BackLive[i]]
	}
	if rc.Reach > 0 {
		rc.Reach = int32(to[rc.Reach])
	}
	rc.Code = code
	view := fn.CopyWithoutVMCode()
	if rc.Names != nil {
		view.Names = rc.Names
	}
	if rc.Constants != nil {
		view.Constants = rc.Constants
	}
	view.PropSites = rc.PropSites
	if bad := regcomp.Verify(rc, view); bad != "" {
		t.Fatalf("%s: %s\n%s", fn.Name, bad, rc)
	}
	return n
}

// oneWithNext reports whether the instruction at pc of code and the next one
// are to stay together: the one jumps over the other, or a handler of the
// one goes on with the other.
func oneWithNext(code []bytecode.RInstr, pc int) bool {
	switch code[pc].Op() {
	case bytecode.RWrap, bytecode.RGetGlobalInstanceOf, bytecode.RInstanceOfNext, bytecode.RGetPropNext:
		return true
	}
	return bytecode.StepPaired(code, pc)
}

// jumpsBySC reports whether op jumps by its word's SC.
func jumpsBySC(op bytecode.ROp) bool {
	switch op {
	case bytecode.RIterNext, bytecode.RJLt, bytecode.RJNLt, bytecode.RJLe, bytecode.RJNLe, bytecode.RJGt, bytecode.RJNGt,
		bytecode.RJGe, bytecode.RJNGe, bytecode.RJLtI, bytecode.RJNLtI, bytecode.RJLeI, bytecode.RJNLeI, bytecode.RJGtI,
		bytecode.RJNGtI, bytecode.RJGeI, bytecode.RJNGeI, bytecode.RJSEq, bytecode.RJSNe, bytecode.RJSEqI, bytecode.RJSNeI,
		bytecode.RJEq, bytecode.RJNe, bytecode.RJEqI, bytecode.RJNeI, bytecode.RJNull, bytecode.RJNotNull, bytecode.RJLtU,
		bytecode.RJNLtU, bytecode.RJLeU, bytecode.RJNLeU, bytecode.RJTypeof, bytecode.RJBool, bytecode.RStepJLt,
		bytecode.RStepJLe, bytecode.RStepJLtI, bytecode.RStepJGtI, bytecode.RStepJGeI, bytecode.RStepJLeU:
		return true
	}
	return false
}
