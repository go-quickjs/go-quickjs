//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// jitCPUVariant is a CPU the backend compiles for whatever the host is:
// an architecture and the features its code generation reads (abi.CPU).
type jitCPUVariant struct {
	name, arch string
	cpu        abi.CPU
}

// jitCPUVariants are the CPUs the tests of a compile's work
// (TestJITCompileWork, TestJITCompileLinear,
// TestJITLongCodeCompilesARM64) compile for on every host, so that what a CPU feature changes of the code -- and
// of its length, and of the work of compiling it -- is held on any machine
// the day it changes, not only on the machines that have the feature or
// lack it: amd64 with SSE2 alone, with SSE4.1's rounding (Round), with
// AVX's three-operand arithmetic and BMI2's RORX, and with those and the jumps padded off
// 32-byte boundaries, as on cores with Intel's JCC erratum (PadJCC); arm64
// without and with FEAT_JSCVT's FJCVTZS (JSCVT). FJCVTZS had shortened
// arm64's code, which every arm64 machine the project ran had, so that a
// test that sized its source by the code's length compiled some 4.5 times
// the statements there, and met two quadratic costs of the compile (the
// SSA's int phis' sets and the VM's hint lists) that no machine without it
// would have.
var jitCPUVariants = []jitCPUVariant{
	{"amd64-sse2", "amd64", abi.CPU{}},
	{"amd64-sse41", "amd64", abi.CPU{Round: true}},
	{"amd64-avx", "amd64", abi.CPU{Round: true, AVX: true, BMI2: true}},
	{"amd64-avx-padjcc", "amd64", abi.CPU{Round: true, AVX: true, BMI2: true, PadJCC: true}},
	{"arm64", "arm64", abi.CPU{Round: true}},
	{"arm64-jscvt", "arm64", abi.CPU{Round: true, JSCVT: true}},
}

// encoding is enc made for v's CPU, the binary's own addresses in it made
// the same on every system (jitFixedAddresses).
func (v jitCPUVariant) encoding(enc abi.Encoding) abi.Encoding {
	enc.CPU = v.cpu
	return jitFixedAddresses(enc)
}

// jitFixedAddressBase is where jitFixedAddresses puts the addresses of the
// binary's own: past 4 GB, as a binary loaded high has them, a page apart.
const jitFixedAddressBase = 0x7e0000000000

// jitFixedAddresses is enc with each address in the test binary's own
// image -- its routines', its stubs' and its variables': CallGo, StoreRef,
// WriteBarrier, UndefinedCell, JITIn, the GoStubs, the string routines
// among them -- replaced by one of its own past 4 GB, the n'th address met
// in the struct's order jitFixedAddressBase + n pages, equal addresses
// alike. A compile depends on where the binary is loaded: an address below
// 4 GB is a 32-bit immediate, one past it a load from the code's own
// constants, other fixups and other jumps to shorten, and on arm64 as many
// instructions as it has halfwords that are not zero. Linux's test
// binaries are loaded below 4 GB, Windows' and macOS's and a
// -buildmode=pie build's past it, so that the work recorded on Linux had
// not held on Windows: the hints shape's encoding took 20,865 steps there,
// 41,329 on Linux. The tests compile these functions and never run them.
//
// An address of the image is one within half a gigabyte of the text of
// this function, far from the heap and from every other word of the
// encoding (its tags, past 2^48; BigLenMask, 2^31 - 1).
func jitFixedAddresses(enc abi.Encoding) abi.Encoding {
	at := uint64(reflect.ValueOf(jitFixedAddresses).Pointer())
	lo, hi := uint64(1<<20), at+512<<20
	if at > lo+512<<20 {
		lo = at - 512<<20
	}
	fixed := map[uint64]uint64{}
	var fix func(f reflect.Value)
	fix = func(f reflect.Value) {
		switch f.Kind() {
		case reflect.Uint64, reflect.Uintptr:
			x := f.Uint()
			if x < lo || x >= hi {
				return
			}
			y, ok := fixed[x]
			if !ok {
				y = jitFixedAddressBase + uint64(len(fixed))<<12
				fixed[x] = y
			}
			f.SetUint(y)
		case reflect.Array:
			for k := range f.Len() {
				fix(f.Index(k))
			}
		}
	}
	v := reflect.ValueOf(&enc).Elem()
	for i := range v.NumField() {
		if v.Type().Field(i).IsExported() {
			fix(v.Field(i))
		}
	}
	return enc
}

// compile is f compiled for v, with opts, in no workspace.
func (v jitCPUVariant) compile(f *ssa.Func, enc abi.Encoding, opts mir.Options) (*mir.Code, error) {
	if v.arch == "arm64" {
		return mir.CompileARM64With(f, v.encoding(enc), opts)
	}
	return mir.CompileAMD64With(f, v.encoding(enc), opts)
}

// compileIn is f compiled for v, with opts, in w.
func (v jitCPUVariant) compileIn(w *mir.Workspace, f *ssa.Func, enc abi.Encoding, opts mir.Options) (*mir.Code, error) {
	if v.arch == "arm64" {
		return mir.CompileARM64In(w, f, v.encoding(enc), opts)
	}
	return mir.CompileAMD64In(w, f, v.encoding(enc), opts)
}

// linearRuntime is a runtime with the JIT, src run in it, for the tests
// of a compile's work: its own thresholds and its compiles on the spot, as
// regNativeRuntimes' first, and the native handlers run whatever
// QJS_NONATIVE says, the feedback the tests hold their compiles to --
// the operands' lattice among it, which only the native handlers'
// feedback dispatcher records (jitLatticeMake) -- the same in every mode.
func linearRuntime(t *testing.T, src string) *Runtime {
	t.Helper()
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	t.Cleanup(r.Close)
	jitDefaultsForTest(r)
	r.jitStress.background = false
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	return r
}

// linearDiamondsSource is n diamonds one after another in a loop, each an
// if and its else writing an int32 that the merge after them joins in a
// phi, and a sum of its square: n merges of int phis in the one loop.
// The int phis' uses (ssa's intPhiUses) had made a set of every block for
// each merge it asked about, a loop's header or not, n sets of 4n blocks:
// a loop of 2,500 had made 25 million, and TestJITLongCode's source, sized
// by its code's length, of this shape, 39 GB on arm64.
func linearDiamondsSource(name string, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "function %s(a, rounds) {\nvar s = a | 0, t = 0;\nfor (var r = 0; r < rounds; r++) {\n", name)
	for i := range n {
		fmt.Fprintf(&b, "if (s & %d) { s = (s + a) | 0; } else { s = (s ^ %d) | 0; }\n", 1<<(i%7), i)
		b.WriteString("t = (t + s * s) | 0;\n")
	}
	b.WriteString("}\nreturn s + ':' + t;\n}\n")
	return b.String()
}

// linearHintsSource is n statements in a loop, each reading a string's
// character and an object's property by a key the program computes, and
// adding both to a string: four PCs a statement the VM's hints name --
// the reads that met a string's characters (StringReads), by a key
// (ElementReads), and the additions that met strings (StringAdds) -- from
// what the interpreter's lattice met before the function's first compile
// (linearShape's feed). The hints had been lists searched from their
// start, as the VM recorded each and as the lowering asked of each PC,
// n² steps; now each is sorted, searched by halves (jitcompile.Hints).
func linearHintsSource(name string, n int) string {
	var b strings.Builder
	b.WriteString("var HSTR = 'abcdefgh', HOBJ = {p: 'x', q: 'y'};\n")
	fmt.Fprintf(&b, "function %s(a, rounds) {\nvar s = '', str = HSTR, o = HOBJ, k = a > 2 ? 'p' : 'q';\nfor (var r = 0; r < rounds; r++) {\n", name)
	for i := range n {
		fmt.Fprintf(&b, "s = s + str[(r + %d) & 7] + o[k];\n", i)
	}
	b.WriteString("}\nreturn s.length;\n}\n")
	return b.String()
}

// linearFirstCall calls fn, r's function name, with args natively, its
// compile made at the call; where feed says, after a call by the
// interpreter, whose first run makes the function's lattice and whose
// feedback dispatcher records in it what each site met (jitLatticeMake),
// which the compile's hints then take (jitLatticeHints).
func linearFirstCall(r *Runtime, name string, args []Value, feed bool) {
	fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
	if feed {
		r.Call(fn, Undefined, args)
	}
	r.RegNativeCall(fn, args, false)
	linearLearnElems(r, name)
	linearLearnDeopts(r, name)
}

// linearElemListsSource is n statements in a loop, each reading a
// character of x, a string, at a PC of its own (linearElemListsArgs);
// what a function learns of such reads -- each a string's, at a call of Go
// from native code or a deoptimization (jitRegIndexSeen) -- the test has
// it learn of all of them at once (linearLearnElems), and the compiles
// after ask of each read whether it learned so (jitNativeData's elemIn).
// The element lists had been searched from their start at each: n² steps
// to learn them, and n² to ask.
func linearElemListsSource(name string, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "function %s(a, rounds, x) {\nvar t = 0;\nfor (var r = 0; r < rounds; r++) {\n", name)
	for i := range n {
		fmt.Fprintf(&b, "t = t + (x[(r + %d) & 7] === 'c' ? a : 1);\n", i)
	}
	b.WriteString("}\nreturn t;\n}\n")
	return b.String()
}

// linearElemListsArgs are linearElemListsSource's arguments: x a string.
func linearElemListsArgs(r *Runtime) []Value {
	return []Value{Float(3), Float(2), Str(r.newString("abcdefgh"))}
}

// linearLearnDeopts has r's function name learn each of its element reads
// and additions as a site whose guard failed (jitEntry's failed), in the
// order of their PCs, as a deoptimization at each teaches it
// (jitNumberMissed): what a function whose code deoptimized at every one
// would know, each deoptimization then a compile of its own, which a test
// cannot run so many of. The compiles after ask of each site whether it
// failed (jitNativeData's generic). It is the shape deoptlists' alone,
// linearElemListsSource's statements. The lists of the sites that failed
// and of the BigInt sites and calls not inlined had been searched from
// their start: n² steps to learn them, and n² to ask.
func linearLearnDeopts(r *Runtime, name string) {
	if !strings.HasPrefix(name, "deoptlists") {
		return
	}
	fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
	cl := r.objFn(fn.Object()).closure
	l := r.jit.regLearnedOf(r.jitRegKeyOf(cl))
	for rpc, w := range cl.reg.rc.Code {
		switch w.Op() {
		case bytecode.RGetIndex, bytecode.RGetIndexPost, bytecode.RGetIndexI, bytecode.RGetIndexPre, bytecode.RAdd:
			jitNumberMissed(l, rpc)
		}
	}
}

// linearLearnElems has r's function name learn each of its element reads
// as a string's character, in the order of their PCs, as a call of Go at
// each from native code learns it (jitRegHostSeen): what a function whose
// runs had met every read so would know, which a test cannot have it
// learn a read at a time, each a compile of its own. It is the shape's
// (linearElemListsSource) alone.
func linearLearnElems(r *Runtime, name string) {
	if !strings.HasPrefix(name, "elemlists") {
		return
	}
	fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
	cl := r.objFn(fn.Object()).closure
	l := r.jit.regLearnedOf(r.jitRegKeyOf(cl))
	x := Str(r.newString("abcdefgh"))
	for rpc, w := range cl.reg.rc.Code {
		switch w.Op() {
		case bytecode.RGetIndex, bytecode.RGetIndexPost, bytecode.RGetIndexI, bytecode.RGetIndexPre:
			r.jitRegIndexSeen(l, rpc, x, Float(0), true)
		}
	}
}

// jitFixedAddresses moves every address of the binary's own past 4 GB and
// leaves the encoding's other words as they are.
func TestJITFixedAddresses(t *testing.T) {
	t.Parallel()
	enc := jitFixedAddresses(jitEncoding)
	for name, x := range map[string]uint64{"CallGo": enc.CallGo, "StoreRef": enc.StoreRef, "WriteBarrier": enc.WriteBarrier,
		"UndefinedCell": enc.UndefinedCell, "JITIn": enc.JITIn, "GoStubs[0]": enc.GoStubs[0], "LinkInRoutine": enc.LinkInRoutine} {
		if x < jitFixedAddressBase || x >= jitFixedAddressBase+1<<30 {
			t.Errorf("%s: %#x, not a fixed address", name, x)
		}
	}
	for i, x := range enc.GoStubs {
		if jitEncoding.GoStubs[i] != 0 && x < jitFixedAddressBase {
			t.Errorf("GoStubs[%d]: %#x, not a fixed address", i, x)
		}
	}
	if enc.Undefined != jitEncoding.Undefined || enc.TagObject != jitEncoding.TagObject || enc.TagString != jitEncoding.TagString || enc.TagSymbol != jitEncoding.TagSymbol {
		t.Errorf("a word that is no address moved: %#x %#x %#x %#x", enc.Undefined, enc.TagObject, enc.TagString, enc.TagSymbol)
	}
}
