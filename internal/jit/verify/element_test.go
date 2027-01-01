//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package verify

import (
	"fmt"
	"strings"
	"testing"

	"golang.org/x/arch/x86/x86asm"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// An array's number is read, and stored, through the cage's base and its
// index at once, with no address made of the two: the index is compared
// with the array's length and the code leaves where it is not below it
// before memory is reached through the base, and what is loaded is
// compared with the numbers' limit, and the code leaves, before it is taken
// for a number or stored over. The base is loaded within each access and is
// no register's across a poll or a call, which may give the array another
// store: every access by an index is through a base its own code loaded.
func TestAMD64ElementAccess(t *testing.T) {
	t.Parallel()
	enc := verifyEnc()
	enc.WriteBarrier, enc.CallGo = 0, 0x72000
	reads, writes := 0, 0
	for _, src := range []string{
		`function f(a,n){var s=0;for(var i=0;i<n;i++)s+=a[i]*2;return s}`,
		`function f(a,b,n){for(var i=1;i<n;i++)a[i]=b[i]*0.5+b[i-1]*0.25;return n}`,
		`function f(a,n){for(var j=0;j<n;j++)for(var i=1;i<n;i++)a[i]=(a[i-1]+a[i+1])*0.5;return n}`,
	} {
		p := lowered(t, src)[0]
		f, err := ssa.BuildWith(p, stepping{props{p: p}})
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		regShape(f, p)
		f.CallEntry = true
		ssa.Optimize(f)
		mc, err := mir.CompileAMD64With(f, enc, annotated())
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		for i, m := range mc.Marks {
			// The stretches out of line are a typed array's element, and Go's.
			if strings.HasPrefix(m.Tag, "cold ") {
				continue
			}
			read := strings.HasSuffix(m.Tag, " "+ssa.OpElemRead.String())
			if !read && !strings.HasSuffix(m.Tag, " "+ssa.OpElemWrite.String()) {
				continue
			}
			end := mc.Text
			if i+1 < len(mc.Marks) {
				end = mc.Marks[i+1].Off
			}
			n, err := elementAccess(mc.Bytes[m.Off:end], read)
			if err != nil {
				t.Errorf("%s: %s: %v\n%s", src, m.Tag, err, disassembled(mc.Bytes[m.Off:end]))
			}
			if read {
				reads += n
			} else {
				writes += n
			}
		}
	}
	if reads < 5 || writes < 2 {
		t.Errorf("%d reads and %d stores of an element found, want 5 and 2", reads, writes)
	}
}

// elementAccess is how many of an array's elements code, a value's stretch,
// loads by the cage's base and an index, each checked as
// TestAMD64ElementAccess says.
func elementAccess(code []byte, read bool) (n int, err error) {
	const (
		start = iota
		bounded
		based
		loaded
		checked
	)
	at := start
	var base, value x86asm.Reg
	var last x86asm.Inst
	for off := 0; off < len(code); {
		in, err := x86asm.Decode(code[off:], 64)
		if err != nil {
			return n, fmt.Errorf("undecodable at %#x: %v", off, err)
		}
		off += in.Len
		dst, _ := in.Args[0].(x86asm.Reg)
		from, load := in.Args[1].(x86asm.Mem)
		to, store := in.Args[0].(x86asm.Mem)
		switch {
		case in.Op == x86asm.LEA:
			return n, fmt.Errorf("an address made: %v", in)
		case (in.Op == x86asm.JAE || in.Op == x86asm.JBE) && last.Op == x86asm.CMP:
			if at == loaded {
				if in.Op != x86asm.JAE {
					return n, fmt.Errorf("unexpected comparison jump after load: %v", in)
				}
				if r, ok := last.Args[0].(x86asm.Reg); !ok || r != value {
					return n, fmt.Errorf("what is compared after the load is not what was loaded: %v", last)
				}
				at = checked
			} else {
				at = bounded
			}
		case in.Op == x86asm.MOV && load && from.Index == 0 && from.Base == x86asm.RDI && from.Disp == int64(abi.OffCageBase):
			if at != bounded {
				return n, fmt.Errorf("the base is loaded before the index is checked")
			}
			at, base = based, dst
		case in.Op == x86asm.MOV && load && from.Index != 0 && from.Scale == 8:
			if at != based || from.Base != base {
				return n, fmt.Errorf("an element loaded by no base of its own: %v", in)
			}
			at, value = loaded, dst
			n++
		case store && to.Index != 0:
			if read || at != checked || to.Base != base {
				return n, fmt.Errorf("a store before its checks, or by another base: %v", in)
			}
		case in.Op == x86asm.MOVQ && read && at != checked && in.Args[1] == x86asm.Arg(value) && n != 0:
			return n, fmt.Errorf("a value taken for a number unchecked: %v", in)
		}
		last = in
	}
	if n != 0 && at != checked {
		return n, fmt.Errorf("a loaded element that nothing checks")
	}
	return n, nil
}

// disassembled is code's instructions, a line each.
func disassembled(code []byte) string {
	var b strings.Builder
	for off := 0; off < len(code); {
		in, err := x86asm.Decode(code[off:], 64)
		if err != nil {
			return b.String() + err.Error()
		}
		fmt.Fprintf(&b, "%4x  %v\n", off, in)
		off += in.Len
	}
	return b.String()
}
