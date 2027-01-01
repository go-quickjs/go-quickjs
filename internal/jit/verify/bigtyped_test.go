//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package verify

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/compiler"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

// bigTypedCorpus reads BigInt typed arrays' elements and sums and compares
// them as BigInts.
var bigTypedCorpus = []string{
	`function f(a,n){let s=0n;for(let i=0;i<n;i++){s+=a[i&7]}return s}`,
	`function f(a,b,n){let c=0;for(let i=0;i<n;i++){if(a[i&7]<b[i&3])c++}return c}`,
}

// bigTyped is feedback whose element reads met BigInt64Arrays, or
// BigUint64Arrays (unsigned) (ssa.BigElementFeedback), and whose
// operators met BigInts.
type bigTyped struct {
	globals
	unsigned bool
}

func (b bigTyped) TypedBigRead(int) (unsigned, ok bool) { return b.unsigned, true }
func (bigTyped) BigInt(int) bool                        { return true }
func (bigTyped) BigIntWide(int) bool                    { return false }
func (bigTyped) BigIntFailed(int) bool                  { return false }

// A BigInt typed array's element read natively (ssa.OpBigElemRead), as an
// Int64 or a Uint64, keeps the rules for each target.
func TestMirBigTypedRead(t *testing.T) {
	enc := verifyEnc()
	enc.Mega, enc.WriteBarrier = false, 0
	enc.ObjectFlags, enc.ObjectClass, enc.ClassArray = 2, 1, 3
	enc.TypedElems, enc.TypedLength, enc.TypedEpoch, enc.TypedKind = 0, 8, 16, 24
	enc.CallGo = 0x72000
	reads := map[ssa.Type]int{}
	for i, src := range bigTypedCorpus {
		prog, err := parser.Parse(src, parser.Options{})
		if err != nil {
			t.Fatal(err)
		}
		top, err := compiler.Compile(prog, compiler.Options{})
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range top.Constants {
			if c.Kind != bytecode.ConstFunction {
				continue
			}
			p, err := regLowerWithForTest(c.Fn, jitcompile.Hints{ElementReads: regElementReads(c.Fn.RegCode())})
			if err != nil {
				t.Fatalf("%s: %v", src, err)
			}
			fb := bigTyped{unsigned: i == 1}
			f, err := ssa.BuildWith(p, fb)
			if err != nil {
				t.Fatalf("%s: %v", src, err)
			}
			// The function's own code exits at its start, where Go makes
			// the BigInt constant 0n; its loop runs natively in the code
			// compiled for it apart.
			osr, err := osrBuilds(p, fb)
			if err != nil {
				t.Fatalf("%s: %v", src, err)
			}
			for _, f := range append([]*ssa.Func{f}, osr...) {
				compileBigTyped(t, src, p, f, enc, reads)
			}
		}
	}
	if reads[ssa.Int64] < 1 || reads[ssa.Uint64] < 2 {
		t.Errorf("BigInt typed reads made natively: %v", reads)
	}
}

// compileBigTyped optimizes f, of src's program p, counts its BigInt typed
// reads by type in reads, and compiles it for both targets, checked.
func compileBigTyped(t *testing.T, src string, p *ir.Program, f *ssa.Func, enc abi.Encoding, reads map[ssa.Type]int) {
	t.Helper()
	regShape(f, p)
	ssa.Optimize(f)
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.Op == ssa.OpBigElemRead {
				reads[v.Type]++
			}
		}
	}
	for _, arch := range arches {
		compile := mir.CompileAMD64
		if arch == "arm64" {
			compile = mir.CompileARM64
		}
		mc, err := compile(f, enc)
		if err != nil {
			t.Fatalf("%s, %s: %v", src, arch, err)
		}
		if err := checkCode(arch, mc); err != nil {
			t.Fatalf("%s, %s: %v", src, arch, err)
		}
	}
}
