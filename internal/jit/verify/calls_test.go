//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package verify

import (
	"encoding/binary"
	"fmt"
	"strings"
	"testing"

	"golang.org/x/arch/x86/x86asm"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// calls is props whose calls have each called one function natively, of
// two parameters and five registers (its function, its this, the two and a
// binding of its own), which reads no receiver.
type calls struct{ props }

func (f calls) NativeCalls(pc int) []ssa.CallSite {
	argc, method, ok := regCall(f.p, pc)
	if !ok {
		return nil
	}
	return []ssa.CallSite{regCallee(f.p, pc, argc, 2, 5, method)}
}

// callCorpus calls a function passed in natively: its result dropped and
// used, numbers boxed as its arguments, values live across it.
var callCorpus = []string{
	`function f(g,n){let s=0;for(let i=0;i<n;i++){g(i*0.5,i);s+=g(s,i+1)}return s}`,
	`function f(g,o,n){let s=0;for(let i=0;i<n;i++){const h=i*0.25;g(h,o);s+=h}return s}`,
	`function f(g,a,b){if(a===1){g(a,b);return b}const c=(3-a)-b;g(a-1,c);g(a,b);g(a-1,c);return c}`,
}

// insts decodes code from off to end.
func insts(code []byte, off, end int) []x86asm.Inst {
	var out []x86asm.Inst
	for off < end {
		in, err := x86asm.Decode(code[off:end], 64)
		if err != nil {
			return out
		}
		out = append(out, in)
		off += in.Len
	}
	return out
}

// ctxMem reports an instruction's operand i that is the context's word at
// disp.
func ctxMem(in x86asm.Inst, i int, disp int32) bool {
	m, ok := in.Args[i].(x86asm.Mem)
	return ok && m.Base == x86asm.RDI && m.Disp == int64(disp)
}

// barrierFlag reports an instruction that tests the write-barrier flag's
// byte where it is (test byte ptr [r], 0xff).
func barrierFlag(in x86asm.Inst) bool {
	if in.Op != x86asm.TEST || in.MemBytes != 1 {
		return false
	}
	m, ok := in.Args[0].(x86asm.Mem)
	imm, isImm := in.Args[1].(x86asm.Imm)
	return ok && m.Disp == 0 && isImm && imm == 0xFF
}

// A native call is made in fewer instructions (mir's call): a result
// nothing uses is stored nowhere and tests no write-barrier flag; a number
// boxed before the call is read where it is, not boxed again; the stack's
// room is compared where its end is; the receiver and a local loaded at
// entry are read back from the frame, not saved. The callee's code makes
// its frame's registers at its call entry, which its start does not read
// again, and returns to a native caller from where its result is, writing
// the context's Ret only for Go: whether a native caller waits is the low
// bit of the level's depth word in its frame's core (abi.LevelDepth, clear
// for a native call's level), tested first, and where it returns to its
// frame record's continuation, read with the caller's window and its
// operands' first (the record's call word) below the callee's window --
// no context's ReturnTo, which only a generator's code keeps.
func TestMirCallsLean(t *testing.T) {
	enc := abi.Encoding{ValueSize: 16, NumOffset: 0, RefOffset: 8,
		Undefined: 0xFFF8000000000001, Null: 0xFFF8000000000002, True: 0xFFF8000000000103,
		False: 0xFFF8000000000003, Uninitialized: 0xFFF8000000000008, CanonicalNaN: 0x7FF8000000000000,
		Object: 0xFFF8000000000007, Mega: true, UndefinedCell: 0x60000, StoreRef: 0x70000, WriteBarrier: 0x71000,
		LinkEntry: 8, LinkIn: 16, ClosureUpvalues: 24,
		// Register code's call (ssa.CallSite's Window) is made natively
		// only where Go makes the calls it does not (mir's call), as the
		// VM's encoding always lets it: without CallGo, every call exits.
		CallGo: 0x72000}
	dropped, used, boxes, entries, returns, frames := 0, 0, 0, 0, 0, 0
	for _, src := range callCorpus {
		for i, p := range lowered(t, src) {
			f, err := ssa.BuildWith(p, calls{props{p: p}})
			if err != nil {
				continue
			}
			regShape(f, p)
			f.CallEntry = true
			ssa.Optimize(f)
			mc, err := mir.CompileAMD64With(f, enc, annotated())
			if err != nil {
				t.Fatalf("%s (%d): %v", src, i, err)
			}
			byID := map[string]*ssa.Value{}
			for _, b := range f.Blocks {
				for _, v := range b.Values {
					byID[fmt.Sprintf("v%d", v.ID)] = v
				}
			}
			name := fmt.Sprintf("%s (%d)", src, i)
			// The keep cells, by their slots: those the calls of Go in a
			// native call's place name (abi.GoCallState's Keep, mir's
			// keepSlot). Past them lie the native calls' records, whose
			// words a call writes itself (mir's decideRecords) and which
			// are no keep cells.
			keepSlots := map[int64]bool{}
			for _, st := range mc.GoCalls {
				if st.Keep != abi.NoKeep {
					keepSlots[int64(st.Keep)] = true
				}
			}
			fnReturns := 0
			for k, m := range mc.Marks {
				end := mc.Text
				if k+1 < len(mc.Marks) {
					end = min(end, mc.Marks[k+1].Off)
				}
				if m.Tag == "call marker" || k >= 2 && mc.Marks[k-1].Tag == "call marker" && mc.Marks[k-2].Tag == m.Tag {
					// A call's marker, data, and the rest of the call
					// after it, which the stretch before took.
					continue
				}
				ins := insts(mc.Bytes, m.Off, end)
				if k+2 < len(mc.Marks) && mc.Marks[k+1].Tag == "call marker" && mc.Marks[k+2].Tag == m.Tag {
					// The call goes on past its marker (mir.Code's Data):
					// its continuation, to the next stretch's end.
					end = mc.Text
					if k+3 < len(mc.Marks) {
						end = min(end, mc.Marks[k+3].Off)
					}
					ins = append(ins, insts(mc.Bytes, mc.Marks[k+2].Off, end)...)
				}
				tag := strings.Fields(m.Tag)
				switch {
				case m.Tag == "call entry":
					entries++
					// What follows it is the start's code, not a read of
					// the frame's registers.
					if next := insts(mc.Bytes, end, mc.Text); len(next) != 0 && (ctxMem(next[0], 1, abi.OffLocals) || ctxMem(next[0], 1, abi.OffStack)) {
						t.Errorf("%s: the start reads the frame's registers again after the call entry: %v", name, next[0])
					}
				case len(tag) == 3 && tag[1] == "end" && tag[2] == fmt.Sprint(ssa.BlockReturn):
					returns++
					fnReturns++
					// The return to a native caller first: the test of
					// whether one waits -- the depth word's low bit, clear
					// for a native call's level, whose caller's frame record
					// holds where it returns to -- before Ret, which is
					// Go's alone, is written.
					live, ret := -1, -1
					for j, in := range ins {
						if live < 0 && depthBit(in, mc.Frame, enc) {
							live = j
						}
						if ret < 0 && in.Op == x86asm.MOV && ctxMem(in, 0, abi.OffRet) {
							ret = j
						}
						if ctxMem(in, 0, abi.OffReturnTo) || ctxMem(in, 1, abi.OffReturnTo) {
							t.Errorf("%s: %s reads or writes ReturnTo, which only a generator's code keeps: %v", name, m.Tag, ins)
						}
					}
					if live < 0 || ret >= 0 && ret < live {
						t.Errorf("%s: %s writes Ret (%d) before it tests for a native caller (%d): %v", name, m.Tag, ret, live, ins)
					}
				case len(tag) == 2 && tag[1] == "call":
					v := byID[tag[0]]
					if v == nil || len(v.Calls()) == 0 || v.Calls()[0].Go != 0 {
						continue
					}
					flags, keeps, ucomis, rooms := 0, 0, 0, 0
					for _, in := range ins {
						switch {
						case barrierFlag(in):
							flags++
						case in.Op == x86asm.UCOMISD:
							ucomis++
						case in.Op == x86asm.CMP && ctxMem(in, 1, abi.OffStackEnd):
							rooms++
						}
						for _, a := range in.Args[:1] {
							// A keep cell: a slot of the frame past its spill
							// slots that a call of Go names, from the
							// operands' register (mir's keepDisp), either of
							// its words.
							if m, ok := a.(x86asm.Mem); ok && m.Base == x86asm.RDX && m.Disp >= int64(mc.KeepBase())*16 && m.Disp < int64(mc.KeepBase()+abi.MaxKeeps)*16 && keepSlots[m.Disp/16] {
								keeps++
							}
						}
					}
					// What the callee returns to reads back from the frame
					// is not saved before the jump to it.
					jump := -1
					for j, in := range ins {
						if _, ok := in.Args[0].(x86asm.Mem); ok && in.Op == x86asm.JMP {
							jump = j
						}
					}
					if jump >= 0 {
						reread := map[x86asm.Reg]bool{}
						for _, in := range ins[jump+1:] {
							if m, ok := in.Args[1].(x86asm.Mem); ok && (in.Op == x86asm.MOV || in.Op == x86asm.MOVSD_XMM) &&
								(m.Base == x86asm.RSI || m.Base == x86asm.RDI && m.Disp == int64(abi.OffThis)) {
								if r, ok := in.Args[0].(x86asm.Reg); ok {
									reread[r] = true
								}
							}
						}
						frames += len(reread)
						for _, in := range ins[:jump] {
							if a, ok := in.Args[0].(x86asm.Mem); ok && a.Base == x86asm.RDX && a.Disp >= int64(mc.SpillBase())*16 {
								if r, ok := in.Args[1].(x86asm.Reg); ok && reread[r] {
									t.Errorf("%s: %s saves %v, which it reads back from the frame: %v", name, m.Tag, r, ins)
								}
							}
						}
					}
					if rooms != 1 {
						t.Errorf("%s: %s compares the stack's room with its end in memory %d times: %v", name, m.Tag, rooms, ins)
					}
					if dead := v.Uses == 0; dead {
						dropped++
						if flags != 0 || keeps != 0 {
							t.Errorf("%s: %s, whose result nothing uses, tests the barrier flag %d times and stores %d words to keep cells: %v", name, m.Tag, flags, keeps, ins)
						}
					} else {
						used++
					}
					// A box with a location of its own, an operand: read
					// where it is.
					held := 0
					for _, a := range v.Args {
						if a.Op == ssa.OpBoxF64 {
							held++
						}
					}
					if held > 0 {
						boxes++
						if ucomis != 0 {
							t.Errorf("%s: %s boxes again %d of its operands that are in their places: %v", name, m.Tag, ucomis, ins)
						}
					}
				}
			}
			// The return to a native caller goes where the caller's frame
			// record says, as every tier's return does: the window that
			// ended (RSI) in R8, the VM's stack's top put back at its index,
			// the continuation read from below it, the caller's window, the
			// record's pointer word, read into the window's register, RSI,
			// and the caller's operands' first, the record's call word, into
			// the operands' register, RDX -- nothing else of the record, which
			// a continuation that needs it reads itself -- and a jump there.
			if fnReturns > 0 && !returnsThroughRecord(insts(mc.Bytes, 0, mc.Text), enc) {
				t.Errorf("%s: no return puts the ended window in R8, reads its continuation, the caller's window into RSI and its operands' first into RDX from its frame record, nothing else of it, and jumps there", name)
			}
		}
	}
	if dropped == 0 || used == 0 || boxes == 0 || entries == 0 || returns == 0 || frames == 0 {
		t.Fatalf("calls %d dropped, %d used, %d with boxes held, %d registers read back from frames; %d call entries, %d returns compiled",
			dropped, used, boxes, frames, entries, returns)
	}
	t.Logf("calls %d dropped, %d used, %d with boxes held, %d registers read back from frames; %d call entries, %d returns",
		dropped, used, boxes, frames, entries, returns)
}

// A native call that does not make its call natively -- its callee past
// the deepest context, or with no code -- has Go make it from native code,
// out of line: one such call of Go a call, whichever way leads there, on
// both targets (mir's call) -- a call a peeled loop's first turn copies
// has its own. Each way had had its own copy, the same
// instructions and a description of their own each time: a twentieth of
// Typescript's code.
func TestMirCallsOneGoFallback(t *testing.T) {
	enc := abi.Encoding{ValueSize: 16, NumOffset: 0, RefOffset: 8,
		Undefined: 0xFFF8000000000001, Null: 0xFFF8000000000002, True: 0xFFF8000000000103,
		False: 0xFFF8000000000003, Uninitialized: 0xFFF8000000000008, CanonicalNaN: 0x7FF8000000000000,
		Object: 0xFFF8000000000007, Mega: true, UndefinedCell: 0x60000, StoreRef: 0x70000, WriteBarrier: 0x71000,
		LinkEntry: 8, LinkIn: 16, ClosureUpvalues: 24, CallGo: 0x72000}
	for _, target := range []struct {
		name    string
		compile func(*ssa.Func, abi.Encoding) (*mir.Code, error)
	}{{"amd64", mir.CompileAMD64}, {"arm64", mir.CompileARM64}} {
		made, fallbacks := 0, 0
		for _, src := range callCorpus {
			for i, p := range lowered(t, src) {
				f, err := ssa.BuildWith(p, calls{props{p: p}})
				if err != nil {
					continue
				}
				regShape(f, p)
				f.CallEntry = true
				ssa.Optimize(f)
				mc, err := target.compile(f, enc)
				if err != nil {
					t.Fatalf("%s: %s (%d): %v", target.name, src, i, err)
				}
				// The calls by their PC: a loop's peeled turn has a copy of
				// each of its calls, at the same PC, a call of its own.
				keeps := map[int]bool{}
				calls := map[uint32]int{}
				for _, b := range f.Blocks {
					for _, v := range b.Values {
						if v.Op == ssa.OpCall && len(v.Calls()) != 0 && v.Calls()[0].Go == 0 {
							made++
							keeps[v.Index] = true
							calls[uint32(v.State.PC)]++
						}
					}
				}
				// By the call's PC, which each call of Go in its place says:
				// at most one for each call there.
				per := map[uint32]int{}
				for _, st := range mc.GoCalls {
					// The call's keep cell by its slot in the frame
					// (abi.GoCallState's Keep, mir's keepSlot).
					if ssa.GoOp(st.Op&0xff) == ssa.GoCall && st.Keep != abi.NoKeep && keeps[int(st.Keep)-mc.KeepBase()] {
						per[st.PC]++
						fallbacks++
					}
				}
				for pc, n := range per {
					if n > calls[pc] {
						t.Errorf("%s: %s (%d): the %d calls at %d have %d calls of Go in their place", target.name, src, i, calls[pc], pc, n)
					}
				}
			}
		}
		if made == 0 || fallbacks == 0 {
			t.Fatalf("%s: %d calls, %d calls of Go in their place: the corpus makes none", target.name, made, fallbacks)
		}
	}
}

// depthBit reports an instruction that tests the low bit of the level's
// depth word in its frame's core, f's header word abi.LevelDepth past the
// operands' first (RDX): whether a native call made the level.
func depthBit(in x86asm.Inst, f *abi.ExitFrame, enc abi.Encoding) bool {
	if in.Op != x86asm.TEST || f == nil || f.Header[abi.LevelDepth] < 0 {
		return false
	}
	m, ok := in.Args[0].(x86asm.Mem)
	imm, isImm := in.Args[1].(x86asm.Imm)
	return ok && isImm && imm == 1 && m.Base == x86asm.RDX && m.Disp == int64(f.Header[abi.LevelDepth])*int64(enc.ValueSize)+int64(enc.NumOffset)
}

// returnsThroughRecord reports whether code has a return through the
// caller's frame record: the window that ended moved from RSI into R8,
// then, up to a jump through a register, of the record below it exactly
// its continuation, the caller's window into RSI and the call word into
// RDX.
func returnsThroughRecord(code []x86asm.Inst, enc abi.Encoding) bool {
	vs := int64(enc.ValueSize)
	for j, in := range code {
		if in.Op != x86asm.MOV || in.Args[0] != x86asm.R8 || in.Args[1] != x86asm.RSI {
			continue
		}
		cont, win, call, other := false, false, false, 0
		for _, in := range code[j+1:] {
			if in.Op == x86asm.JMP {
				if _, reg := in.Args[0].(x86asm.Reg); reg && cont && win && call && other == 0 {
					return true
				}
				break
			}
			m, ok := in.Args[1].(x86asm.Mem)
			if !ok || m.Base != x86asm.R8 {
				continue
			}
			switch {
			case in.Op == x86asm.MOV && m.Disp == -2*vs+int64(enc.NumOffset):
				cont = true
			case in.Op == x86asm.MOV && m.Disp == -vs+int64(enc.RefOffset) && in.Args[0] == x86asm.RSI:
				win = true
			case in.Op == x86asm.MOV && m.Disp == -vs+int64(enc.NumOffset) && in.Args[0] == x86asm.RDX:
				call = true
			default:
				other++
			}
		}
	}
	return false
}

// TestMirCallMarkers has each native call's marker checked on both
// architectures (checkCode): laid before the call's continuation and its
// lazy prefix, passed over, naming its call, and the code around it whole
// instructions.
func TestMirCallMarkers(t *testing.T) {
	t.Parallel()
	enc := abi.Encoding{ValueSize: 16, NumOffset: 0, RefOffset: 8,
		Undefined: 0xFFF8000000000001, Null: 0xFFF8000000000002, True: 0xFFF8000000000103,
		False: 0xFFF8000000000003, Uninitialized: 0xFFF8000000000008, CanonicalNaN: 0x7FF8000000000000,
		Object: 0xFFF8000000000007, Mega: true, UndefinedCell: 0x60000, StoreRef: 0x70000, WriteBarrier: 0x71000,
		LinkEntry: 8, LinkIn: 16, ClosureUpvalues: 24, CallGo: 0x72000}
	markers := map[string]int{}
	for _, src := range callCorpus {
		for i, p := range lowered(t, src) {
			for _, arch := range arches {
				f, err := ssa.BuildWith(p, calls{props{p: p}})
				if err != nil {
					continue
				}
				regShape(f, p)
				f.CallEntry = true
				f.Self = 7
				ssa.Optimize(f)
				compile := mir.CompileAMD64
				if arch == "arm64" {
					compile = mir.CompileARM64
				}
				mc, err := compile(f, enc)
				if err != nil {
					t.Fatalf("%s (%d), %s: %v", src, i, arch, err)
				}
				if err := checkCode(arch, mc); err != nil {
					t.Fatalf("%s (%d), %s: %v", src, i, arch, err)
				}
				for _, o := range mc.Data() {
					if code, _ := abi.CallMarkerOf(binary.LittleEndian.Uint64(mc.Bytes[o:])); code != 7 {
						t.Fatalf("%s (%d), %s: the marker at %#x names code %d, not the compile's 7", src, i, arch, o, code)
					}
				}
				markers[arch] += len(mc.Data())
			}
		}
	}
	for _, arch := range arches {
		if markers[arch] == 0 {
			t.Errorf("%s: no call marker laid", arch)
		}
	}
	t.Logf("call markers: %v", markers)
}

// TestCheckMarkersUnreached holds the verifier's check that a call marker
// is never run: it fails a marker that the instruction before falls into,
// or that a branch targets, on each architecture.
func TestCheckMarkersUnreached(t *testing.T) {
	t.Parallel()
	marker := binary.LittleEndian.AppendUint64(nil, abi.CallMarker(7, 0))
	cat := func(parts ...[]byte) []byte {
		var b []byte
		for _, p := range parts {
			b = append(b, p...)
		}
		return b
	}
	w := func(words ...uint32) []byte {
		var b []byte
		for _, x := range words {
			b = binary.LittleEndian.AppendUint32(b, x)
		}
		return b
	}
	ret := []byte{0xC3}
	for _, tc := range []struct {
		name, arch string
		code       []byte
		data       []int
		ok         bool
	}{
		{"amd64 after jmp", "amd64", cat([]byte{0xFF, 0xE0}, marker, ret), []int{2}, true},                 // jmp rax
		{"amd64 after nop", "amd64", cat([]byte{0x90, 0x90}, marker, ret), []int{2}, false},                // falls in
		{"amd64 branch to it", "amd64", cat([]byte{0x74, 0x02, 0xFF, 0xE0}, marker, ret), []int{4}, false}, // je to the marker
		{"arm64 after br", "arm64", cat(w(0xd61f0000), marker, w(0xd65f03c0)), []int{4}, true},             // br x0
		{"arm64 after br, aligned", "arm64", cat(w(0xd61f0000, 0xd503201f), marker, w(0xd65f03c0)), []int{8}, true},
		{"arm64 after b.eq", "arm64", cat(w(0x54000040, 0xd503201f), marker, w(0xd65f03c0)), []int{8}, false},
		{"arm64 branch to it", "arm64", cat(w(0x14000002, 0xd61f0000), marker, w(0xd65f03c0)), []int{8}, false},
	} {
		err := checkMarkersUnreached(tc.arch, tc.code, tc.data)
		if tc.ok != (err == nil) {
			t.Errorf("%s: %v, want ok %v", tc.name, err, tc.ok)
		}
	}
}
