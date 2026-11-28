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
