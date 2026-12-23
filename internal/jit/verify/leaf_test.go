//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package verify

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// leafCorpus is calls of leaves -- methods and plain calls, of no argument
// to three, with numbers, booleans and references live across them, in
// loops and out of them -- which leaves has every call make as one of its
// own (ssa.GoLeaf): methods' calls, or, for plain, plain calls.
var leafCorpus = []struct {
	src   string
	plain bool
}{
	{src: `function f(s,n){let h=0;for(let i=0;i<n;i++)h=(h*31+s.codePointAt(i&7))|0;return h}`},
	{src: `function f(s,n){let h=0,x=1.5;for(let i=0;i<n;i++){h+=s.at(i)+x;x*=1.01}return h}`},
	{src: `function f(m,n){let h=0,b=n>3;for(let i=0;i<n;i++){h+=m.get(i&3);if(b)h++}return h}`},
	{src: `function f(a,b,n){let h=0;for(let i=0;i<n;i++)if(isNaN(a+i))h++;else h+=parseFloat(b);return h}`, plain: true},
	{src: `function f(s,t,n){let h='';for(let i=0;i<n;i++)h=s.concat(t,i,h.length);return h}`},
	{src: `function f(s,o){const u=s.toUpperCase(),l=s.startsWith(o,1,2);return u.length+l+o.x}`},
}

// leaves is globals whose calls are each a leaf's (ssa.LeafFeedback), a
// call of Go's before that (a GoCall site), of p: a method's or, plain, a
// plain one's.
type leaves struct {
	globals
	p     *ir.Program
	plain bool
}

func (leaves) GoCalls() bool { return true }
func (l leaves) NativeCalls(pc int) []ssa.CallSite {
	// Register code's call, its arguments its instruction's (regCall).
	argc, method, ok := regCall(l.p, pc)
	if !ok || method == l.plain {
		return nil
	}
	return []ssa.CallSite{{Go: ssa.GoCall, Argc: argc, Method: method, ThisSlot: -1}}
}
func (l leaves) Leaf(pc int) (uintptr, bool) {
	// The kind of a leaf of codePointAt's, at's or isNaN's name its own,
	// another's by its PC, which by itself would not put each kind at a
	// call that allows it.
	kind := pc % 6
	switch regCalleeName(l.p, pc) {
	case "at":
		kind = 0
	case "codePointAt":
		kind = 1
	case "isNaN":
		kind = 2
	}
	return 0x86000 + uintptr(6*pc+kind)*16, true
}

// LeafKind has the leaves by their PCs each of the kinds native code makes
// itself where the call allows (ssa.LeafKind): codePointAt, at, and
// Number's four predicates.
func (leaves) LeafKind(fn uintptr) (ssa.LeafKind, ssa.LeafWrites) {
	return [...]ssa.LeafKind{ssa.LeafAt, ssa.LeafCodePointAt, ssa.LeafNumberIsNaN, ssa.LeafNumberIsFinite,
		ssa.LeafNumberIsInteger, ssa.LeafNumberIsSafeInteger}[(fn-0x86000)/16%6], ssa.LeafWritesNothing
}

// The calls of leaves are made through the VM's routine for them
// (abi.Encoding's LeafFast) by code that keeps the rules on both targets,
// each call's description naming its leaf (abi.GoCallState's Leaf); and
// through CallGo, as before, where the encoding has no such routine, the
// other calls of Go through GoFast or the code's routine of them alike. The
// native forms of codePointAt and at, before their calls, and of Number's
// predicates, keep them too.
func TestMirLeafCalls(t *testing.T) {
	enc := abi.Encoding{ValueSize: 16, NumOffset: 0, RefOffset: 8,
		Undefined: 0xFFF8000000000001, Null: 0xFFF8000000000002, True: 0xFFF8000000000103,
		False: 0xFFF8000000000003, Uninitialized: 0xFFF8000000000008, CanonicalNaN: 0x7FF8000000000000,
		Mega: true, UndefinedCell: 0x60000, StoreRef: 0x70000, WriteBarrier: 0x71000, CallGo: 0x72000}
	for _, fast := range []uint64{0x73000, 0} {
		e := enc
		e.LeafFast = fast
		if fast != 0 {
			// And every other call of Go through the VM's routine.
			e.GoFast = fast + 0x100
		}
		named, sites := 0, 0
		natives := map[ssa.Op]int{}
		for _, c := range leafCorpus {
			src := c.src
			for i, p := range lowered(t, src) {
				f, err := ssa.BuildWith(p, leaves{p: p, plain: c.plain})
				if err != nil {
					continue
				}
				regShape(f, p)
				f.CallEntry = true
				ssa.Optimize(f)
				for _, b := range f.Blocks {
					for _, v := range b.Values {
						if calls := v.Calls(); len(calls) == 1 && calls[0].Go == ssa.GoLeaf {
							sites++
						}
						if v.Op == ssa.OpStringCodePointOr || v.Op == ssa.OpStringAtOr || v.Op == ssa.OpNumberIs {
							natives[v.Op]++
						}
					}
				}
				for _, arch := range arches {
					compile := mir.CompileAMD64
					if arch == "arm64" {
						compile = mir.CompileARM64
					}
					name := fmt.Sprintf("%s (%d, LeafFast %#x), %s", src, i, fast, arch)
					mc, err := compile(f, e)
					if err != nil {
						t.Fatalf("%s: %v", name, err)
					}
					if err := checkCode(arch, mc); err != nil {
						t.Fatalf("%s: %v", name, err)
					}
					for _, st := range mc.GoCalls {
						if ssa.GoOp(st.Op&0xff) == ssa.GoLeaf {
							if st.Leaf == 0 {
								t.Errorf("%s: a leaf's call names no leaf", name)
							}
							named++
						}
					}
				}
			}
		}
		if sites < len(leafCorpus) || named < 2*len(leafCorpus) {
			t.Errorf("LeafFast %#x: %d leaves' calls built, %d compiled, want each function's", fast, sites, named)
		}
		if natives[ssa.OpStringCodePointOr] == 0 || natives[ssa.OpStringAtOr] == 0 || natives[ssa.OpNumberIs] == 0 {
			t.Errorf("native forms built: %v", natives)
		}
	}
}

// mathCorpus calls Math's functions Go computes (ssa.OpMathCall) with
// numbers live across the calls, in loops and out.
var mathCorpus = []string{
	`function f(n){let s=0,t=0.5,k=3;for(let i=0;i<n;i++){s+=Math.sin(i*t)*k+Math.atan2(i,k);t+=0.001;k^=i&1}return s+t}`,
	`function f(x,y){const a=Math.sin(x),b=Math.hypot(x,y);return a*b+x-y}`,
	`function f(x,y,n){let a=+x,b=+y,s=0,k=1;for(let i=0;i<n;i++){s+=a**b+a%b*k;k^=i;a+=0.5}return s+k}`,
}

// maths is globals whose method calls of one argument are Math.sin's, of
// two Math.atan2's or Math.hypot's, each a call of Go (OpMathCall).
type maths struct {
	globals
	p *ir.Program
}

func (maths) GoCalls() bool { return true }
func (m maths) Intrinsic(pc int) (ssa.Intrinsic, bool) {
	// Register code's method call, its arguments its instruction's
	// (regCall).
	argc, method, ok := regCall(m.p, pc)
	if !ok || !method {
		return ssa.Intrinsic{}, false
	}
	switch argc {
	case 1:
		return ssa.Intrinsic{Callee: 0x88000, Op: ssa.OpMathCall, Go: ssa.GoMath, Fn: 1}, true
	case 2:
		g := ssa.GoAtan2
		if pc%2 == 1 {
			g = ssa.GoHypot
		}
		return ssa.Intrinsic{Callee: 0x89000, Op: ssa.OpMathCall, Go: g}, true
	}
	return ssa.Intrinsic{}, false
}

// Math's calls of Go save what lives across them and go through each
// function's own routine where the encoding has them (GoStubs), the VM's
// routine for calls of Go where it has that (GoFast), through CallGo saving
// every register where it has neither -- pow's and %'s, which no call is
// to the allocation, every register saved around either routine -- by code
// that keeps the rules on both targets.
func TestMirMathCalls(t *testing.T) {
	enc := abi.Encoding{ValueSize: 16, NumOffset: 0, RefOffset: 8,
		Undefined: 0xFFF8000000000001, Null: 0xFFF8000000000002, True: 0xFFF8000000000103,
		False: 0xFFF8000000000003, Uninitialized: 0xFFF8000000000008, CanonicalNaN: 0x7FF8000000000000,
		Mega: true, UndefinedCell: 0x60000, StoreRef: 0x70000, WriteBarrier: 0x71000, CallGo: 0x72000}
	var stubs [abi.MaxGoStubs]uint64
	for i := range stubs {
		stubs[i] = 0x76000 + uint64(i)*0x100
	}
	for _, c := range []struct {
		fast  uint64
		stubs [abi.MaxGoStubs]uint64
	}{{0x74000, stubs}, {0x74000, [abi.MaxGoStubs]uint64{}}, {0, [abi.MaxGoStubs]uint64{}}} {
		fast := c.fast
		e := enc
		e.GoFast, e.GoStubs = fast, c.stubs
		calls, others := 0, 0
		for _, src := range mathCorpus {
			for i, p := range lowered(t, src) {
				f, err := ssa.BuildWith(p, maths{p: p})
				if err != nil {
					continue
				}
				regShape(f, p)
				f.CallEntry = true
				ssa.Optimize(f)
				for _, b := range f.Blocks {
					for _, v := range b.Values {
						switch v.Op {
						case ssa.OpMathCall:
							calls++
						case ssa.OpPowF64, ssa.OpModF64:
							others++
						}
					}
				}
				for _, arch := range arches {
					compile := mir.CompileAMD64
					if arch == "arm64" {
						compile = mir.CompileARM64
					}
					name := fmt.Sprintf("%s (%d, GoFast %#x, GoStubs %v), %s", src, i, fast, c.stubs[0] != 0, arch)
					mc, err := compile(f, e)
					if err != nil {
						t.Fatalf("%s: %v", name, err)
					}
					if err := checkCode(arch, mc); err != nil {
						t.Fatalf("%s: %v", name, err)
					}
				}
			}
		}
		if calls < len(mathCorpus)-1 || others < 2 {
			t.Errorf("GoFast %#x: %d Math calls built, %d powers and remainders", fast, calls, others)
		}
	}
}
