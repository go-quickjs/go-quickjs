//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package verify

import (
	"fmt"
	"strings"
	"testing"

	"golang.org/x/arch/arm64/arm64asm"
	"golang.org/x/arch/x86/x86asm"

	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// growing is stepping of a realm whose arrays' prototypes hold no element, so
// that a store at an array's length may append natively.
type growing struct{ stepping }

func (growing) ArrayProtos() ([2]ssa.Holder, bool) { return hases{protos: true}.ArrayProtos() }

// appendCorpus stores at an array's length, or where it may be: a number and
// any value, at the length read and at an index of the loop's own.
var appendCorpus = []string{
	`function f(a,n){for(var i=0;i<n;i++)a[a.length]=i*0.5;return a}`,
	`function f(a,o,n){for(var i=0;i<n;i++)a[a.length]=o;return a}`,
	`function f(a,o,n){for(var i=0;i<n;i++)a[i]=o;return a}`,
}

// The length a store past an array's last element writes is one more than the
// length the code loads from the array, never than the index, which has just
// been found to be the same number (mir's appendCellAt). No answer can tell
// the two apart, only time: in a loop of a[a.length] = x the index is the last
// turn's length converted to a double and back, which each turn then waits for.
// So each store of a length is followed back, through what adds to it, to the
// load it comes from: in the routine for numbers, in the store of any value,
// and in the one into an array a loop made (StoreFresh).
func TestMirAppendsCountFromTheLength(t *testing.T) {
	t.Parallel()
	enc := verifyEnc()
	// Places of their own, by which a load and a store of them are known.
	enc.ArrLen, enc.ArrArrayLen, enc.ArrElems = 0x5a4, 0x5b0, 0x5bc
	for _, fresh := range []bool{false, true} {
		for _, src := range appendCorpus {
			for _, arch := range arches {
				p := lowered(t, src)[0]
				f, err := ssa.BuildWith(p, growing{stepping{props{p: p}}})
				if err != nil {
					t.Fatalf("%s: %v", src, err)
				}
				regShape(f, p)
				f.CallEntry = true
				ssa.Optimize(f)
				if fresh {
					for _, b := range f.Blocks {
						for _, v := range b.Values {
							if v.Op == ssa.OpElemStore || v.Op == ssa.OpElemWrite {
								v.Index = ssa.StoreFresh
							}
						}
					}
				}
				compile, stores := mir.CompileAMD64, amd64LengthStores
				if arch == "arm64" {
					compile, stores = mir.CompileARM64, arm64LengthStores
				}
				mc, err := compile(f, enc)
				if err != nil {
					t.Fatalf("%s, %s: %v", src, arch, err)
				}
				n, err := stores(mc.Bytes[:mc.Text], int64(enc.ArrLen))
				if err != nil {
					t.Errorf("%s, %s, fresh %v: %v", src, arch, fresh, err)
				} else if n == 0 {
					t.Errorf("%s, %s, fresh %v: no store of a length", src, arch, fresh)
				}
			}
		}
	}
}

// amd64LengthStores is how many stores of an array's length, at disp from its
// address, code has, each of a register that comes of a load of a length.
func amd64LengthStores(code []byte, disp int64) (n int, err error) {
	var ins []x86asm.Inst
	for off := 0; off < len(code); {
		in, err := x86asm.Decode(code[off:], 64)
		if err != nil {
			// A call's marker among the code: no instruction, a byte at a time.
			off++
			continue
		}
		ins = append(ins, in)
		off += in.Len
	}
	wide := func(r x86asm.Reg) x86asm.Reg {
		if r >= x86asm.EAX && r <= x86asm.R15L {
			return r - x86asm.EAX + x86asm.RAX
		}
		return r
	}
	for i, in := range ins {
		to, ok := in.Args[0].(x86asm.Mem)
		r, isReg := in.Args[1].(x86asm.Reg)
		if in.Op != x86asm.MOV || !ok || !isReg || to.Disp != disp || in.MemBytes != 4 {
			continue
		}
		n++
		if err := func() error {
			r := wide(r)
			for j := i - 1; j >= 0; j-- {
				d := ins[j]
				if dst, ok := d.Args[0].(x86asm.Reg); !ok || wide(dst) != r || d.Op == x86asm.CMP || d.Op == x86asm.TEST {
					continue
				}
				from, load := d.Args[1].(x86asm.Mem)
				switch {
				case d.Op == x86asm.ADD || d.Op == x86asm.INC:
				case d.Op == x86asm.LEA && from.Index == 0:
					r = wide(from.Base)
				case d.Op == x86asm.MOV && load && from.Disp == disp:
					return nil
				default:
					return fmt.Errorf("%v stores what comes of %v", in, d)
				}
			}
			return fmt.Errorf("%v stores what nothing before it makes", in)
		}(); err != nil {
			return n, err
		}
	}
	return n, nil
}

// arm64LengthStores is amd64LengthStores of arm64's code.
func arm64LengthStores(code []byte, disp int64) (n int, err error) {
	var ins []arm64asm.Inst
	for pc := 0; pc+4 <= len(code); pc += 4 {
		in, err := arm64asm.Decode(code[pc:])
		if err != nil {
			in = arm64asm.Inst{} // a call's marker
		}
		ins = append(ins, in)
	}
	number := func(a arm64asm.Arg) string {
		if a == nil {
			return ""
		}
		return strings.TrimLeft(a.String(), "WX")
	}
	at := fmt.Sprintf(",#%d]", disp)
	for i, in := range ins {
		if in.Op != arm64asm.STR || !strings.HasSuffix(in.String(), at) {
			continue
		}
		n++
		if err := func() error {
			r := number(in.Args[0])
			for j := i - 1; j >= 0; j-- {
				d := ins[j]
				switch d.Op {
				case 0, arm64asm.STR, arm64asm.STRB, arm64asm.CMP, arm64asm.CBZ, arm64asm.CBNZ, arm64asm.TST:
					continue
				}
				if number(d.Args[0]) != r {
					continue
				}
				switch {
				case d.Op == arm64asm.ADD:
					r = number(d.Args[1])
				case d.Op == arm64asm.LDR && strings.HasSuffix(d.String(), at):
					return nil
				default:
					return fmt.Errorf("%v stores what comes of %v", in, d)
				}
			}
			return fmt.Errorf("%v stores what nothing before it makes", in)
		}(); err != nil {
			return n, err
		}
	}
	return n, nil
}
