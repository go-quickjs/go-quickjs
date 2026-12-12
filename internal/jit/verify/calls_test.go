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
// the context's Ret only for Go: whether a native caller waits is its
// context's Live, tested first, and where it returns to its frame
// record's continuation, read with the caller's window below the
// callee's window -- no context's ReturnTo, which only a generator's code
// keeps.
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
			fnReturns := 0
			for k, m := range mc.Marks {
				end := mc.Text
				if k+1 < len(mc.Marks) {
					end = min(end, mc.Marks[k+1].Off)
				}
				ins := insts(mc.Bytes, m.Off, end)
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
					// whether one waits -- the context's Live, a native
					// call's (abi.LiveCall), the caller's frame record
					// holding where it returns to -- before Ret, which is
					// Go's alone, is written.
					live, ret := -1, -1
					for j, in := range ins {
						if live < 0 && in.Op == x86asm.CMP && ctxMem(in, 0, abi.OffLive) {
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
							// A keep cell: the frame's slot past its spill
							// slots, from the operands' register (mir's
							// keepDisp).
							if m, ok := a.(x86asm.Mem); ok && m.Base == x86asm.RDX && m.Disp >= int64(mc.KeepBase())*16 && m.Disp < int64(mc.KeepBase()+abi.MaxKeeps)*16 {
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
			// ended (RSI) in R8, the continuation read from below it, and
			// the caller's window, the record's pointer word, read into the
			// window's register, RSI -- nothing else of the record, which a
			// continuation that needs it reads itself -- and a jump there.
			if fnReturns > 0 {
				ended, cont, win, jump, other := -1, -1, -1, -1, 0
				for j, in := range insts(mc.Bytes, 0, mc.Text) {
					m, ok := in.Args[1].(x86asm.Mem)
					switch {
					case in.Op == x86asm.MOV && in.Args[0] == x86asm.R8 && in.Args[1] == x86asm.RSI:
						ended = j
					case cont < 0 && ended == j-1 && in.Op == x86asm.MOV && ok && m.Base == x86asm.R8 && m.Disp == -2*int64(enc.ValueSize)+int64(enc.NumOffset):
						cont = j
					case cont < 0:
					case win < 0 && in.Op == x86asm.MOV && ok && m.Base == x86asm.R8 && m.Disp == -int64(enc.ValueSize)+int64(enc.RefOffset) && in.Args[0] == x86asm.RSI:
						win = j
					case win < 0 && ok && m.Base == x86asm.R8:
						other++
					case in.Op == x86asm.JMP && win >= 0 && jump < 0:
						if _, reg := in.Args[0].(x86asm.Reg); reg {
							jump = j
						}
					}
				}
				if cont < 0 || win < cont || jump < win || other != 0 {
					t.Errorf("%s: no return puts the ended window in R8 (%d), reads its continuation (%d) and the caller's window into RSI (%d) from its frame record, %d other words of it, and jumps there (%d)", name, ended, cont, win, other, jump)
				}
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
