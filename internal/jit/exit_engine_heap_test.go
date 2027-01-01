package jit

import (
	"runtime"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

func engineHeapTestEncoding() abi.Encoding {
	return abi.Encoding{
		ValueSize:     8,
		NumOffset:     0,
		HeapRefPrefix: 0xFFF9,
		TagBase:       0xFFF8_0000_0000_0000,
		TagObject:     0xFFF9_0100_0000_0000,
		TagString:     0xFFF9_0200_0000_0000,
		TagSymbol:     0xFFF9_0300_0000_0000,
		TagHeapBigInt: 0xFFF9_0400_0000_0000,
		TagAccessor:   0xFFF9_0500_0000_0000,
		TagCell:       0xFFF9_0600_0000_0000,
		ShortBigBase:  0xFFFC_0000_0000_0000,
		HeaderAux32:   4,
		Undefined:     0xFFF8_0001_0000_0000,
		Null:          0xFFF8_0002_0000_0000,
		False:         0xFFF8_0003_0000_0000,
		True:          0xFFF8_0003_0000_0001,
		Uninitialized: 0xFFF8_0004_0000_0000,
		CanonicalNaN:  0x7FF8_0000_0000_0000,
	}
}

// TestEngineHeapApplyExit verifies that ApplyExit under the 8-byte EngineHeap
// ABI writes single-word NaN-boxed slots without touching RefOffset, boxes
// ExitObjectReg with TagObject, boxes 50-bit BigInts inline as ShortBigInt,
// records overflowing 64-bit BigInts in ExitNotes.BigInts (writing Undefined
// to keep the slot GC-safe), and resolves ExitInCell via CageBase and Aux32.
func TestEngineHeapApplyExit(t *testing.T) {
	t.Parallel()
	enc := engineHeapTestEncoding()

	// Simulated 8-byte aligned cage memory holding a closed Cell (16 bytes:
	// Header{Kind,Flags,Aux16,Aux32} + Value) and an open stack slot.
	cage := onHeap([16]uint64{})
	cageBase := uintptr(unsafe.Pointer(&cage[0]))
	// Cell at word index 2 (ref = 2, byte offset 16): Aux32 points to word 3
	// (ref = 3, byte offset 24), where Value = TagString | 77 lives.
	const cellRef = uint32(2)
	const valRef = uint32(3)
	const wantCellVal = uint64(0xFFF9_0200_0000_004D)
	cage[2] = uint64(valRef) << 32
	cage[3] = wantCellVal

	upvals := [1]uint32{cellRef}

	// Frame slots: 5 locals + 4 operands + header slot (at operand index 4).
	frame := onHeap([16]uint64{})
	for i := range frame {
		frame[i] = enc.Undefined
	}
	// Header word LevelUpvalues lives at operand slot 4 (frame[9]).
	frame[9] = uint64(uintptr(unsafe.Pointer(&upvals[0])))

	ef := &abi.ExitFrame{
		Enc:         &enc,
		FrameLocals: 5,
		CallRegs:    5,
		Locals:      6, // 5 locals + 1 cell (slot 5)
		ThisSlot:    -1,
		SpillBase:   6,
		Words:       []uint64{abi.VirtualWord(10, 2)},
		Slots: []abi.ExitSlot{
			{Slot: 0, Value: abi.ExitLoc{Kind: abi.ExitObjectReg, N: 1}},
			{Slot: 1, Value: abi.ExitLoc{Kind: abi.ExitI64Reg, N: 2}},
			{Slot: 2, Value: abi.ExitLoc{Kind: abi.ExitU64Reg, N: 3}},
			{Slot: 3, Value: abi.ExitLoc{Kind: abi.ExitSlotWord, N: 5}},
			{Slot: 4, Value: abi.ExitLoc{Kind: abi.ExitConst, N: 0}},
		},
		Tree: []uint32{0, (5 << 1) | 1, 0, 1, 2, 3, 4},
	}
	for i := range ef.Header {
		ef.Header[i] = -1
	}
	ef.Header[abi.LevelUpvalues] = 4

	desc := onHeap(abi.ExitDescriptor{
		Kind:      uint32(abi.ExitDeopt),
		PC:        12,
		Depth:     0,
		Site:      3,
		Frame:     ef,
		Root:      1,
		LocalsReg: 4,
		StackReg:  5,
	})

	in := onHeap(abi.InWords{})
	var ctx abi.Context
	ctx.SetIns(in)
	ctx.CageBase = cageBase
	ctx.ObjCageBase = cageBase - uintptr(enc.TagObject<<3)
	ctx.ExitKind = abi.ExitTable
	ctx.ExitDesc = uintptr(unsafe.Pointer(desc))
	ctx.Regs[1] = 0x1234              // raw object Ref
	ctx.Regs[2] = uint64(^uint64(41)) // -42 (fits in 50-bit ShortBigInt)
	ctx.Regs[3] = uint64(1) << 62     // overflows 50-bit ShortBigInt
	ctx.Regs[4] = uint64(uintptr(unsafe.Pointer(&frame[0])))
	ctx.Regs[5] = uint64(uintptr(unsafe.Pointer(&frame[5])))

	var scratch ExitScratch
	var notes ExitNotes
	refs := scratch.Apply(&ctx, &notes)
	runtime.KeepAlive(desc)
	runtime.KeepAlive(cage)

	// Slot 0: boxed Object Ref.
	if want := enc.TagObject | 0x1234; frame[0] != want {
		t.Fatalf("slot 0: got %#x, want %#x", frame[0], want)
	}
	// Slot 1: -42 boxed as ShortBigInt.
	wantSmall, ok := enc.ShortBigIntValue(uint64(^uint64(41)), false)
	if !ok || frame[1] != wantSmall {
		t.Fatalf("slot 1: got %#x, want %#x", frame[1], wantSmall)
	}
	// Slot 2: overflowing uint64 BigInt -> Undefined in slot + recorded in notes.BigInts.
	if frame[2] != enc.Undefined {
		t.Fatalf("slot 2: got %#x, want Undefined %#x", frame[2], enc.Undefined)
	}
	if len(notes.BigInts) != 1 || notes.BigInts[0].At != unsafe.Pointer(&frame[2]) || notes.BigInts[0].Bits != uint64(1)<<62 || !notes.BigInts[0].Unsigned {
		t.Fatalf("notes.BigInts = %+v", notes.BigInts)
	}
	// Slot 3: read through ExitInCell via CageBase + Aux32.
	if frame[3] != wantCellVal {
		t.Fatalf("slot 3: got %#x, want %#x", frame[3], wantCellVal)
	}
	// Slot 4: VirtualWord recorded in notes.Virtual, Unnamed == 0.
	if frame[4] != abi.VirtualWord(10, 2) {
		t.Fatalf("slot 4: got %#x, want VirtualWord %#x", frame[4], abi.VirtualWord(10, 2))
	}
	if len(notes.Virtual) != 1 || notes.Virtual[0] != unsafe.Pointer(&frame[4]) || notes.Unnamed != 0 {
		t.Fatalf("notes = %+v", notes)
	}
	// Ref count: slot 0 (TagObject) + slot 3 (TagString) = 2.
	if refs != 2 {
		t.Fatalf("refs = %d, want 2", refs)
	}
	// HeaderKept: LevelUpvalues is a GoRef -> stored in Refs, not Nums.
	if in.Kept.Refs[abi.LevelUpvalues] != unsafe.Pointer(&upvals[0]) {
		t.Fatalf("Kept.Refs[LevelUpvalues] = %v, want %p", in.Kept.Refs[abi.LevelUpvalues], &upvals[0])
	}
}

// TestEngineHeapExpandCallAndGoCall verifies ExpandCall and ExpandGoCall
// under the 8-byte EngineHeap ABI, ensuring 8-byte slot stride is used and
// no 16-byte RefOffset is accessed.
func TestEngineHeapExpandCallAndGoCall(t *testing.T) {
	t.Parallel()
	enc := engineHeapTestEncoding()

	frame := onHeap([16]uint64{})
	for i := range frame {
		frame[i] = enc.Undefined
	}
	const wantObj = uint64(0xFFF9_0100_0000_0009)
	const wantStr = uint64(0xFFF9_0200_0000_000B)
	frame[5] = wantObj // operand 0 (CallRecord.At = 0)
	frame[7] = wantStr // keep slot 0 (KeepBase = 2 -> stack[2] = frame[7])

	ef := &abi.ExitFrame{
		Enc:         &enc,
		FrameLocals: 5,
		CallRegs:    5,
		Locals:      5,
		ThisSlot:    -1,
		KeepBase:    2,
	}
	for i := range ef.Header {
		ef.Header[i] = -1
	}

	callSt := onHeap(abi.CallState{
		PC:         7,
		Depth:      1,
		Site:       2,
		RecordSlot: abi.NoRecordSlot,
		Frame:      ef,
		Records: []abi.CallRecord{
			{Slot: 0, At: 0},
		},
	})

	in := onHeap(abi.InWords{})
	var ctx abi.Context
	ctx.SetIns(in)
	ctx.Locals = unsafe.Pointer(&frame[0])
	ctx.Stack = unsafe.Pointer(&frame[5])
	ctx.CallState = uintptr(unsafe.Pointer(callSt))

	ExpandCall(&ctx)
	runtime.KeepAlive(callSt)
	if ctx.Records != 1 || ctx.Record[0].Word != wantObj {
		t.Fatalf("ExpandCall: records=%d word=%#x", ctx.Records, ctx.Record[0].Word)
	}

	// Verify ExpandGoCall reads 8-byte frame word without touching RefOffset.
	goSt := onHeap(abi.GoCallState{
		Op:    1,
		Keep:  2,
		Enc:   &enc,
		Frame: ef,
		Args: []abi.GoCallArg{
			{Kind: abi.GoArgWord, At: abi.FrameOffset(0)},
			{Kind: abi.GoArgConst, Word: wantStr},
		},
	})
	ctx.GoState = uintptr(unsafe.Pointer(goSt))
	ExpandGoCall(&ctx)
	runtime.KeepAlive(goSt)
	runtime.KeepAlive(in)
	if ctx.GoArgs[0].Num != wantObj || ctx.GoArgs[0].Ref != 0 || ctx.GoArgs[1].Num != wantStr || ctx.GoArgs[1].Ref != 0 {
		t.Fatalf("ExpandGoCall: args=%+v", ctx.GoArgs[:2])
	}
}
