//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// An element read's lattice byte (abi.ElemSeen), which the feedback
// dispatcher's handler fills as the interpreter runs the site, has the
// JIT's first compile read natively what the site met: a typed array's
// element, a string's character, an object's property by its key. Each had
// been learned only where native code left at the site, at a host exit,
// and read so only once the function had spent a budget more -- hundreds
// of exits of Octane's Gameboy's, Typescript's and PdfJS's small functions
// a run, each finished in the interpreter. No exit at a read here, idle
// and marking, and each answer is the interpreter's.
func TestJITElemLatticeFirstCompile(t *testing.T) {
	t.Parallel()
	const src = `
var ta = new Int32Array(16); for (var k = 0; k < 16; k++) ta[k] = k * 3;
var str = "abracadabra";
var obj = { a: 1, b: 2, c: 3, d: 4 }, keys = ["a", "b", "c", "d"];
function typed(n) { var s = 0; for (var i = 0; i < n; i++) s += ta[i & 15]; return s }
function chars(n) { var s = 0; for (var i = 0; i < n; i++) { if (str[i % 11] === "a") s++ } return s }
function keyed(n) { var s = 0; for (var i = 0; i < n; i++) s += obj[keys[i & 3]]; return s }
`
	regBothMarking(t, func(t *testing.T) {
		rts := regNativeRuntimes(t, src)
		r := rts[0]
		if !r.runNative {
			t.Skip("no native handlers, whose feedback dispatcher fills the lattice")
		}
		r.jitStress = jitStressConfig{}
		r.SetJITReport(true)
		for _, c := range []struct{ fn, want string }{{"typed", "112404"}, {"chars", "2273"}, {"keyed", "12500"}} {
			regProfitRun(t, rts, c.fn, 12, c.want, Float(5000))
		}
		st := r.RegNativeStats()
		for _, op := range []string{"get_index", "get_index_imm", "get_index_post", "get_index_pre"} {
			if n := st.HostOps[op]; n != 0 {
				t.Errorf("%d exits at %s: %v; runs ended %v", n, op, st.HostOps, st.Ended)
			}
		}
		for _, fn := range []string{"typed", "chars", "keyed"} {
			if _, e := regProfitEntry(t, r, fn); e.life.ssaStats.work == 0 {
				t.Errorf("%s did no work natively", fn)
			}
		}
	})
}

// What an element read's lattice byte says is read so: one kind of
// receiver beside Arrays, a typed array's elements, a string's
// characters alone, an ordinary object's properties, or an Array's by a
// string; nothing where it met anything else, which the site's exits
// teach.
func TestJITElemReadOf(t *testing.T) {
	for _, c := range []struct {
		op   bytecode.ROp
		k    abi.ElemSeen
		want jitElemRead
	}{
		{bytecode.RGetIndex, 0, jitElemNone},
		{bytecode.RGetIndex, abi.ElemSeenArray, jitElemNone},
		{bytecode.RGetIndex, abi.ElemSeenTyped, jitElemTyped},
		{bytecode.RGetIndexI, abi.ElemSeenTyped | abi.ElemSeenArray, jitElemTyped},
		{bytecode.RGetIndex, abi.ElemSeenTyped | abi.ElemSeenObject, jitElemNone},
		{bytecode.RGetIndex, abi.ElemSeenString, jitElemString},
		{bytecode.RGetIndexPost, abi.ElemSeenString | abi.ElemSeenArray, jitElemNone},
		{bytecode.RGetIndex, abi.ElemSeenString | abi.ElemSeenKeyString, jitElemNone},
		{bytecode.RGetIndex, abi.ElemSeenObject, jitElemKeyed},
		{bytecode.RGetIndex, abi.ElemSeenObject | abi.ElemSeenArray | abi.ElemSeenKeyString, jitElemKeyed},
		{bytecode.RGetIndex, abi.ElemSeenArray | abi.ElemSeenKeyString, jitElemKeyed},
		{bytecode.RGetIndex, abi.ElemSeenObject | abi.ElemSeenOther, jitElemNone},
		{bytecode.RAdd, abi.ElemSeenTyped, jitElemNone},
	} {
		if got := jitElemReadOf(c.op, c.k); got != c.want {
			t.Errorf("%v of %#x: %d, want %d", c.op, c.k, got, c.want)
		}
	}
}

// jitElemReadPCs are the register pcs of cl's element reads whose lattice
// byte says they read as kind (jitElemReadOf): what its first compile
// reads so, which its exits need not teach.
func jitElemReadPCs(cl *closure, kind jitElemRead) []int32 {
	if cl.reg == nil {
		return nil
	}
	var pcs []int32
	for rpc, k := range cl.jitRegOps {
		if rpc < len(cl.reg.rc.Code) && jitElemReadOf(cl.reg.rc.Code[rpc].Op(), abi.ElemSeen(k)) == kind {
			pcs = append(pcs, int32(rpc))
		}
	}
	return pcs
}

// An element write's lattice byte (abi.ElemWroteTyped) has the type of the
// typed arrays it stored into in the interpreter known to its site's cell
// at the first compile: the write is compiled for that type from the
// first, inline, and the function is compiled no second time for it, as
// it had been once native code met the type (jitTypedSeen) -- Octane's
// Gameboy's DMAWrite among them. A site that met two types is compiled
// for neither, and learns them as before. Each answer is the
// interpreter's.
func TestJITElemWriteKindFirstCompile(t *testing.T) {
	t.Parallel()
	const src = `
var u16 = new Uint16Array(64), f32 = new Float32Array(64), i8 = new Int8Array(64);
function fill(a, n) { for (var i = 0; i < n; i++) a[i & 63] = i * 3; return n }
function fillAt(a, n) { for (var i = 0; i < n; i++) a[5] = i; return n }
function both(n) { return fill(u16, n) + fillAt(f32, n) + u16[7] + u16[63] + f32[5] }
`
	rts := regNativeRuntimes(t, src)
	r := rts[0]
	if !r.runNative {
		t.Skip("no native handlers, whose feedback dispatcher fills the lattice")
	}
	r.jitStress = jitStressConfig{}
	f, _ := rts[1].GetProp(Obj(rts[1].Global()), rts[1].Intern("both"))
	v, err := rts[1].Call(f, Undefined, []Value{Float(3000)})
	regProfitRun(t, rts, "both", 12, regNativeShow(rts[1], v, err), Float(3000))
	for _, c := range []struct {
		fn   string
		kind int
	}{{"fill", abi.ElemUint16}, {"fillAt", abi.ElemFloat32}} {
		e := jitNativeForTest(t, r, c.fn)
		if kinds, _ := typedKindCells(t, r, c.fn); kinds != 1<<c.kind {
			t.Errorf("%s's site knows element types %#x, want %#x", c.fn, kinds, 1<<c.kind)
		}
		if e.reopts != 0 {
			t.Errorf("%s compiled again %d times, its write's type known from the first", c.fn, e.reopts)
		}
	}
}

// What an element write's lattice byte says it stored into: one type
// alone, none where it met several or no typed array.
func TestJITElemWroteOf(t *testing.T) {
	for _, c := range []struct {
		op   bytecode.ROp
		b    uint8
		kind int
		ok   bool
	}{
		{bytecode.RSetIndex, 0, 0, false},
		{bytecode.RSetIndex, abi.ElemWroteTyped | (abi.ElemUint8 + 1), abi.ElemUint8, true},
		{bytecode.RSetIndexI, abi.ElemWroteTyped | (abi.ElemFloat64 + 1), abi.ElemFloat64, true},
		{bytecode.RSetIndex, abi.ElemWroteTyped | abi.ElemWroteSeveral | (abi.ElemInt8 + 1), 0, false},
		{bytecode.RGetIndex, abi.ElemWroteTyped | (abi.ElemUint8 + 1), 0, false},
	} {
		if kind, ok := jitElemWroteOf(c.op, c.b); ok != c.ok || ok && kind != c.kind {
			t.Errorf("%v of %#x: %d %v, want %d %v", c.op, c.b, kind, ok, c.kind, c.ok)
		}
	}
}

// jitElemWroteKnown reports whether one of cl's element writes stored only
// into typed arrays of type kind in the interpreter, its lattice byte says
// (jitElemWroteOf): what its first compile's cell knows, which no compile
// again need teach.
func jitElemWroteKnown(cl *closure, kind int) bool {
	if cl.reg == nil {
		return false
	}
	for rpc, b := range cl.jitRegOps {
		if rpc < len(cl.reg.rc.Code) {
			if k, ok := jitElemWroteOf(cl.reg.rc.Code[rpc].Op(), b); ok && k == kind {
				return true
			}
		}
	}
	return false
}
