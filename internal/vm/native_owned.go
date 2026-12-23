//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64)) && !quickjs_nativelayout

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// The owned variant's handlers (nativegen's owned): the calls baseline
// code makes itself -- call_w, call_method_w, their tail calls and new_w --
// whose callees they enter at their entry words (closureCode's
// jitBLEntry) and whose records return into the caller's baseline code
// (nativeCtx's blRet), its continuation finishing the return by the
// variant's blCont routine. Generated (native_owned_<arch>.s) in builds
// with the JIT alone.

// nativeOwnedTableAddr is the owned variant's table's address.
func nativeOwnedTableAddr() uintptr

// nativeOwnedOps are the owned variant's operations, in its table's
// order (nativegen's ownedOps), and its blCont routine's slot past them
// (slotBLCont): the operations' entries and the routine the baseline
// compiler is given (baseline.Layout's Owned and OwnedCont).
var nativeOwnedOps = [...]bytecode.ROp{bytecode.RCallW, bytecode.RCallMW, bytecode.RCallWT, bytecode.RCallMWT, bytecode.RNewW}

func init() {
	addr := nativeOwnedTableAddr()
	t := (*[512]uintptr)(nativePtr(&addr))
	for i, op := range nativeOwnedOps {
		blLayout.Owned[i] = uint64(t[op])
	}
	// slotExit, slotExitRet, then a slot of plain's handler for each of
	// the overrides, then blCont's.
	blLayout.OwnedCont = uint64(t[256+2+len(nativeOwnedOps)])
	blLayout.CtxBLRet = int32(unsafe.Offsetof(nativeCtx{}.blRet))
	blLayout.CtxBLNext = int32(unsafe.Offsetof(nativeCtx{}.blNext))
	blLayout.BLTable = uint64(nativeBaselineTable)
	scratch := int32(unsafe.Offsetof(nativeCtx{}.scratch))
	blLayout.CtxV0, blLayout.CtxV1 = scratch+8*int32(sV0), scratch+8*int32(sV1)
}

// nativeEntryOf is where nativeEnter enters ctx's top frame: plain's
// entry, whose dispatch goes on through the context's table, the resume
// stub's pc map lookup where that is the baseline table; but where the
// frame starts at its code's first instruction in a template that has
// baseline code -- a callback's run, a frame Go enters -- the code's
// entry word (closureCode's jitBLEntry), as a call the code makes enters
// its callee there, by the context's enterAt. One Go has already given
// an address to (nativeThrow) is entered there.
func nativeEntryOf(ctx *nativeCtx) uintptr {
	if ctx.enterAt != 0 || ctx.table != nativeBaselineTable {
		return nativeBase
	}
	cc := (*closureCode)(unsafe.Add(nativePtr(&ctx.cc), -int(ccBase)))
	if ctx.ip == ctx.codeBase {
		ctx.enterAt = cc.jitBLEntry
	} else if cc.jitBLMap != 0 {
		// The pc map: the code's address, then each instruction's offset
		// in it, 4 bytes for the instruction's 8.
		p := nativePtr(&cc.jitBLMap)
		ctx.enterAt = *(*uintptr)(p) + uintptr(*(*uint32)(unsafe.Add(p, 8+(ctx.ip-ctx.codeBase)/2)))
	}
	return nativeBase
}
