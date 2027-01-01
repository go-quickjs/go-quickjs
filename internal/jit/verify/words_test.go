//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package verify

import (
	"fmt"
	"strings"
	"testing"

	"golang.org/x/arch/x86/x86asm"

	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// wordCorpus compares values' words with the kinds' -- objects' and
// strings' found through where they came from (mir's reference) -- in
// strict and loose equality, typeof, truth and property reads.
var wordCorpus = []string{
	`function f(o,p,n){let s=0;for(let i=0;i<n;i++){if(o.a===p.a)s++;if(o.b==p.b)s+=2;if(o.c)s+=3}return s}`,
	`function f(o,k){if(typeof o.x==='undefined')return 1;if(o.y==null)return 2;return o.z===k?3:4}`,
	`function f(o){return o.a.b.c+o.d.e}`,
}

// A word is compared with a kind's in one instruction, the constant read
// from the context's table where it is one, not loaded into a register
// first (mir's cmpWord); and a value whose word was just compared with
// the kind's is not compared again before its reference is read: x === y of
// two objects compares x's word, once, and y's none, the two words being one.
func TestMirWordsComparedOnce(t *testing.T) {
	enc := verifyEnc()
	enc.CallGo = 0x72000
	stretches := 0
	for _, src := range wordCorpus {
		for i, p := range lowered(t, src) {
			f, err := ssa.BuildWith(p, props{p: p})
			if err != nil {
				continue
			}
			regShape(f, p)
			ssa.Optimize(f)
			mc, err := mir.CompileAMD64With(f, enc, annotated())
			if err != nil {
				t.Fatalf("%s (%d): %v", src, i, err)
			}
			for k, m := range mc.Marks {
				tag := strings.Fields(m.Tag)
				if len(tag) != 2 || tag[0][0] != 'v' {
					continue
				}
				switch tag[1] {
				case "eqtagged", "objectof", "truth", "loosenullish", "typeis":
				default:
					continue
				}
				stretches++
				ins := stretch(mc, k)
				for j := 0; j+1 < len(ins); j++ {
					mov, cmp := ins[j], ins[j+1]
					if mov.Op != x86asm.MOV || cmp.Op != x86asm.CMP {
						continue
					}
					r, ok := mov.Args[0].(x86asm.Reg)
					m, isMem := mov.Args[1].(x86asm.Mem)
					if ok && isMem && (m.Base == x86asm.RDI || m.Base == x86asm.RIP) && cmp.Args[1] == r {
						t.Errorf("%s (%d): %s loads a constant to compare a word with: %v; %v", src, i, m, mov, cmp)
					}
				}
			}
		}
	}
	if stretches == 0 {
		t.Fatal("the corpus compares no words")
	}
}

// readCorpus reads elements and properties and merges what it reads with a
// slot's value, in loops.
var readCorpus = []string{
	`function f(a,o,n){let x=o,s=0;for(let i=0;i<n;i++){if(x===o)s++;x=a[i]}return s}`,
	`function f(a,o,n){let x=o,y=a,s=0;for(let i=0;i<n;i++){y=x;x=x.p;if(typeof a[i]==='function')s++;if(y===x)s+=o.q}return y}`,
}

// A value is its word once it is read: the check that an element is no hole
// leaves the word to the load, the property's guard its place, and no address
// is made of either cell; and where a merged value was read from, its shadow,
// has no register.
func TestMirReadsLeaveNoAddress(t *testing.T) {
	t.Parallel()
	enc := verifyEnc()
	enc.Mega = false
	loads, shadows := 0, 0
	for _, src := range readCorpus {
		for _, p := range lowered(t, src) {
			f, err := ssa.BuildWith(p, props{p: p})
			if err != nil {
				t.Fatal(err)
			}
			regShape(f, p)
			ssa.Optimize(f)
			mc, err := mir.CompileAMD64With(f, enc, annotated())
			if err != nil {
				t.Fatal(err)
			}
			locs := " " + mc.Locations()
			for _, b := range f.Blocks {
				for i, v := range b.Values {
					name := fmt.Sprintf(" v%d:", v.ID)
					switch {
					case v.Op == ssa.OpPhi && v.Type == ssa.Source:
						shadows++
					case (v.Op == ssa.OpElemCell || v.Op == ssa.OpPropCell) && i+1 < len(b.Values) && b.Values[i+1].Op == ssa.OpLoadCell:
						loads++
					default:
						continue
					}
					if strings.Contains(locs, name) && !strings.Contains(locs, name+"lazy ") {
						t.Errorf("%s: %v (%v) has a location:%s", src, v, v.Op, locs)
					}
				}
			}
			for i, m := range mc.Marks {
				if _, op, _ := strings.Cut(m.Tag, " "); op != "elemcell" {
					continue
				}
				at := 0
				for _, ins := range stretch(mc, i) {
					if m, ok := ins.Args[1].(x86asm.Mem); ok && ins.Op == x86asm.MOV && m.Index != 0 {
						at++
					} else if ins.Op == x86asm.LEA {
						t.Errorf("%s: an element's address is made: %v", src, ins)
					}
				}
				if at != 1 {
					t.Errorf("%s: %d loads of an element in its guard", src, at)
				}
			}
		}
	}
	if loads == 0 || shadows == 0 {
		t.Fatalf("%d loads and %d shadows looked at", loads, shadows)
	}
}

// Which object a callee is, is one comparison of its word and a jump (mir's
// knownObject): its tag is not looked at, nor its address made, where nothing
// else reads that.
func TestMirKnownObjectByWord(t *testing.T) {
	t.Parallel()
	enc := verifyEnc()
	enc.CallGo = 0x72000
	known := 0
	for _, c := range leafCorpus {
		for _, p := range lowered(t, c.src) {
			f, err := ssa.BuildWith(p, leaves{p: p, plain: c.plain})
			if err != nil {
				continue
			}
			regShape(f, p)
			f.CallEntry = true
			ssa.Optimize(f)
			mc, err := mir.CompileAMD64With(f, enc, annotated())
			if err != nil {
				t.Fatalf("%s: %v", c.src, err)
			}
			for i, m := range mc.Marks {
				if _, op, _ := strings.Cut(m.Tag, " "); op != "sameobject" || i == 0 || strings.HasSuffix(mc.Marks[i-1].Tag, " objectof") {
					continue
				}
				known++
				ins := stretch(mc, i)
				for len(ins) > 2 && ins[0].Op == x86asm.MOV {
					ins = ins[1:] // the word, from its slot
				}
				if len(ins) != 2 || ins[0].Op != x86asm.CMP || ins[1].Op != x86asm.JNE {
					t.Errorf("%s: which object by %v", c.src, ins)
				}
			}
		}
	}
	if known == 0 {
		t.Fatal("no callee's check compiled")
	}
}
