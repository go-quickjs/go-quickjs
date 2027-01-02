package mir

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"

	jscompile "github.com/go-quickjs/go-quickjs/internal/compiler"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

// conversionsForTest counts the instructions of arch's code that convert
// a double to a 64-bit integer, as an element's key is converted to its
// index: amd64's CVTTSD2SI of a 64-bit register (F2, a REX.W prefix, 0F
// 2C), arm64's FCVTZS of a double to a 64-bit register.
func conversionsForTest(arch string, code []byte) int {
	n := 0
	if arch == "amd64" {
		for i := 0; i+4 <= len(code); i++ {
			if code[i] == 0xf2 && code[i+1]&0xf8 == 0x48 && code[i+2] == 0x0f && code[i+3] == 0x2c {
				n++
			}
		}
		return n
	}
	for i := 0; i+4 <= len(code); i += 4 {
		if binary.LittleEndian.Uint32(code[i:])&0xfffffc00 == 0x9e780000 {
			n++
		}
	}
	return n
}

// constIndexCodeForTest compiles the source's one function for arch.
func constIndexCodeForTest(t *testing.T, arch, src string) []byte {
	t.Helper()
	a, err := parser.Parse(src, parser.Options{})
	if err != nil {
		t.Fatal(err)
	}
	fn, err := jscompile.Compile(a, jscompile.Options{})
	if err != nil {
		t.Fatal(err)
	}
	fn = fn.Constants[0].Fn
	p, err := jitcompile.LowerReg(fn.RegCode(), fn)
	if err != nil {
		t.Fatal(err)
	}
	f, err := ssa.Build(p)
	if err != nil {
		t.Fatal(err)
	}
	ssa.Optimize(f)
	enc := abi.Encoding{ValueSize: 8, StoreRef: 1, CallGo: 1}
	var code *Code
	if arch == "amd64" {
		code, err = CompileAMD64(f, enc)
	} else {
		code, err = CompileARM64(f, enc)
	}
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Clone(code.Bytes[:code.Text])
}

// An element's key that is a constant integer is its index as it is, on
// both backends (constIndex), where a key the code does not know is
// converted and checked at each access: the same reads and writes by such
// keys have one conversion more an access. (What else of a write converts
// a key -- the appending routine's, a typed array's store's -- is the
// same in both.)
func TestConstantElementKeysConvertNothing(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			for _, c := range []struct {
				constant, variable string
				accesses           int
			}{
				{"function f(a){return a[3]}", "function f(a,i){return a[i]}", 1},
				{"function f(a){a[3]=1;return a}", "function f(a,i){a[i]=1;return a}", 1},
				{"function f(a){a[3]=a[5];a[7]=a[1];return a}", "function f(a,i,j,k,l){a[i]=a[j];a[k]=a[l];return a}", 4},
			} {
				k := conversionsForTest(arch, constIndexCodeForTest(t, arch, c.constant))
				v := conversionsForTest(arch, constIndexCodeForTest(t, arch, c.variable))
				if v-k != c.accesses {
					t.Errorf("%s: %d conversions of a key, %d with keys the code does not know; want %d fewer, one an access", c.constant, k, v, c.accesses)
				}
			}
			if n := conversionsForTest(arch, constIndexCodeForTest(t, arch, "function f(a){return a[3]}")); n != 0 {
				t.Errorf("a[3]'s read converts %d keys, want 0", n)
			}
		})
	}
}

// The read before the loop proves the incoming index. A read of
// the step in the loop alone cannot prove the first turn.
func TestLoopIndexStep(t *testing.T) {
	t.Parallel()
	entry, loop := &ssa.Block{}, &ssa.Block{LoopHeader: true}
	in := &ssa.Value{ID: 0, Op: ssa.OpMulF64, Block: entry}
	phi := &ssa.Value{ID: 1, Op: ssa.OpPhi, Block: loop}
	delta := &ssa.Value{ID: 2, Op: ssa.OpConstF64}
	step := &ssa.Value{ID: 3, Op: ssa.OpAddF64, Args: []*ssa.Value{phi, delta}, Block: loop}
	phi.Args = []*ssa.Value{in, step}
	c := core{useFlags: make([]byte, 4)}
	check := func(want bool) {
		t.Helper()
		c.useFlags[phi.ID], c.useFlags[step.ID] = 0, readIndex
		c.indexStep(step)
		for _, v := range []*ssa.Value{phi, step} {
			if got := c.useFlags[v.ID]&wholeIndex != 0; got != want {
				t.Fatalf("%v marked integral = %t, want %t", v, got, want)
			}
		}
	}
	delta.Const.Bits = math.Float64bits(1)
	check(false)
	c.useFlags[in.ID] = readIndex
	check(true)
	phi.Args[0], phi.Args[1] = step, in
	step.Op = ssa.OpSubF64
	check(true)
	delta.Const.Bits = math.Float64bits(0.5)
	check(false)
	delta.Const.Bits = math.Float64bits(1)
	phi.Args[0] = in
	check(false)
}

func TestPostIndexStep(t *testing.T) {
	t.Parallel()
	entry, loop := &ssa.Block{}, &ssa.Block{LoopHeader: true}
	start := &ssa.Value{ID: 0, Op: ssa.OpUnboxF64, Block: entry}
	one := &ssa.Value{Op: ssa.OpConstF64}
	one.Const.Bits = math.Float64bits(1)
	first := &ssa.Value{ID: 1, Block: entry, Op: ssa.OpAddF64, Args: []*ssa.Value{start, one}}
	phi := &ssa.Value{ID: 2, Block: loop, Op: ssa.OpPhi}
	step := &ssa.Value{ID: 3, Block: loop, Op: ssa.OpSubF64, Args: []*ssa.Value{phi, one}}
	phi.Args = []*ssa.Value{first, step}
	check := func(checked, want bool) {
		t.Helper()
		c := core{useFlags: make([]byte, 4)}
		if checked {
			c.useFlags[start.ID] = readIndex
		}
		c.useFlags[phi.ID] = readIndex
		c.indexStep(phi)
		for _, v := range []*ssa.Value{phi, step} {
			if got := c.useFlags[v.ID]&wholeIndex != 0; got != want {
				t.Fatalf("%v integral = %t, want %t", v, got, want)
			}
		}
	}
	check(false, false)
	check(true, true)
	phi.Args[0], phi.Args[1] = step, first
	check(true, true)
	half := &ssa.Value{Op: ssa.OpConstF64}
	half.Const.Bits = math.Float64bits(0.5)
	first.Args[1] = half
	check(true, false)
	first.Args[1], step.Args[1] = one, half
	check(true, false)
	step.Args[1], step.Args[0] = one, start
	check(true, false)
}

func TestReadBeforeWrite(t *testing.T) {
	t.Parallel()
	array, key := &ssa.Value{Op: ssa.OpArrayOf}, &ssa.Value{Op: ssa.OpPhi}
	read := &ssa.Value{Op: ssa.OpElemRead, Known: true, Args: []*ssa.Value{array, key}}
	store := &ssa.Value{Op: ssa.OpElemWrite, Known: true, Args: []*ssa.Value{array, key}}
	between := &ssa.Value{Op: ssa.OpAddF64}
	before := []*ssa.Value{read, between}
	if !readBeforeWrite(before, store) {
		t.Fatal("lost the checks on a numeric update")
	}
	if other := (&ssa.Value{Op: ssa.OpElemRead, Known: true, Args: []*ssa.Value{array, {}}}); !readBeforeWrite([]*ssa.Value{read, other}, store) {
		t.Fatal("lost the checks past a read of another element")
	}
	for _, op := range []ssa.Op{ssa.OpPoll, ssa.OpCall, ssa.OpElemStore, ssa.OpElemWrite, ssa.OpPropWrite} {
		between.Op = op
		if readBeforeWrite(before, store) {
			t.Errorf("kept the read across %s", op)
		}
	}
	before = before[:1]
	for i := range read.Args {
		store.Args[i] = &ssa.Value{}
		if readBeforeWrite(before, store) {
			t.Errorf("accepted a different operand %d", i)
		}
		store.Args[i] = read.Args[i]
	}
	read.Known = false
	if readBeforeWrite(before, store) {
		t.Fatal("accepted a possibly typed read")
	}
}
