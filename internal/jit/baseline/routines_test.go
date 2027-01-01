//go:build amd64 || arm64

package baseline

import (
	"bytes"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/propread"
)

// fullTestLayout returns a Layout populated with realistic 8-byte engine-heap
// offsets for exercising BuildRoutines and full Compile on both amd64 and arm64.
func fullTestLayout() *Layout {
	l := &Layout{
		CtxIP: 0, CtxRegs: 8, CtxCodeBase: 16, CtxPlainTable: 24,
		CtxRoutines: 32, CtxTable: 40, CtxIC: 48, CtxBudget: 56,
		CtxTagBase: 64, CtxObjBits: 72, CtxStrBits: 80, CtxEmptyStr: 88,
		CtxCageBase: 96, CtxRememberObj: 112, CtxElemBarrier: 120,
		CtxUninit: 128, CtxSymBits: 136, CtxHeapBigBits: 144,
		CtxNF: 152, CtxCl: 160, CtxScratch: 168, CtxScrV0: 168,
		CtxBLX: 304, CtxNaN: 400, CtxTrue: 408, CtxFalse: 416,
		CtxUndef: 424, CtxNull: 432, CtxEpoch: 440, CtxSetterNext: 448,
		CtxTypedEpoch: 464, CtxRT: 472,
		CtxProtoStr: 480, CtxProtoNum: 488, CtxPrimProps: 496,
		CtxFuncType: 504, CtxProxyType: 512, CtxCallH: 520, CtxAfter: 528,
		CtxBLRet: 536, CtxBLNext: 544, CtxV0: 552,
		CtxRC: 568, CtxCC: 576, CtxFV: 584, CtxEpochNext: 592,
		CtxScrSite: 600, CtxScrMiss: 608, CtxHeapBase: 616, CtxHeapLen: 624, CtxAbsentObj: 632,

		FuncCaptures: 48, ShapeRecordID: 8, RtShapeTable: 40, RtRealm: 24,
		ObjHdrFlags: 1, ObjClass: 0, ObjFlags: 2, ObjShape: 4,
		ObjValp: 8, ObjValc: 12, ObjValn: 13,
		ArrElems: 16, ArrLen: 20, VAHdrSize: 16, VAAllocCap: 8, VAInitLen: 12,
		FuncExtern: 28, ObjExtData: 24, CellSlot: 4,
		ESData:        0,
		HeapRefPrefix: 0xfff9, HeapColorMask: 3, HeapFlagLogged: 4,
		HeapFlagHasExtern: 16, HeapFlagCarded: 64,
		KindFlatASCII: 64, KindFlatUTF8: 65,
		StrLen: 8, StrByteLen: 12, StrS: 16, StrUTF8Data: 24,
		ClassObject: 0, ClassArray: 1, ClassFunction: 2, ClassTyped: 24,
		ClassProxy: 25, ClassCursor: 26,
		TagBoolHi: 0xfff80003,
		TagObjHi:  0xfff90100, TagStrHi: 0xfff90200,
		TagSymHi: 0xfff90300, TagHeapBigHi: 0xfff90400,
		ShortBigHi: 0xfffc0000, ShortIntBase: 0xfffc000000000000,
		ShortBigBase: 0xfffc000000000000, ShortBigLowBits: 50,
		IterType: 0x112233445566, UninitWord: 0xfff8000400000000,
		AtomLength: 42, ItDone: 0, ItArr: 4, ItIdx: 8,
		FDElemOp: 8, FDBound: 9, ElemStrCharCodeAt: 1,

		CacheSize: 56, CacheShape: 0, CacheOwnShape: 8, CacheIdx: 16,
		CacheGetter: 20, CacheFills: 21, CacheCell: 24,
		CacheP1: 32, CacheP2: 36, CacheS1: 40, CacheS2: 48,
		CacheNext: 48, CachePoly: 48, PolyN: 0, PolyEntries: 8,
		CellValid: 8, ShapeIndex: 16, ShapeNum: 12, ShapeProto: 24,
		ShapeKeys: 32, ShapePristine: 40,
		FlagExtensible: 1, FlagHTMLDDA: 2, FlagHasData: 4, FlagShared: 8,
		FlagLengthWritable: 16, FlagPolyProto: 32, FlagSparse: 64,
		FlagExt: 128, FlagMapped: 256, LinearScanLimit: 16, MaxFills: 4,

		TData: 0, TLength: 8, TEpoch: 16, TKind: 24, TReadonly: 25,
		RealmShared: 16, SharedSize: 48, SharedShape: 0, SharedCell: 8,
		SharedP1: 16, SharedP2: 20, SharedS1: 24, SharedS2: 32,
		SharedKey: 40, SharedIdx: 44, SharedBits: 10,
		KeySize: 8, KeyKey: 0, KeyFlags: 4, KeyOdd: 0x3C, KeyDeleted: 0x10, KeyWritable: 1, KeyTaken: 0x40,
		IdxIndexKeys: 0, IdxRecent: 16, IdxSlots: 144,
		SlotHomeMul: 0x1234567, SlotHomeShift: 24, SlotEmpty: -1,
		RealmDeep: 24, DeepSize: 64, DeepKey: 0, DeepN: 4,
		DeepFrom: 8, DeepNext: 16, DeepUp: 24, DeepShapes: 40, DeepWaysLog: 2,
		PrimSize: 24, PrimKey: 0, PrimIdx: 4, PrimProto: 8, PrimShape: 16,
		KindString: 2, KindUndefined: 0, CmpTrue: uint8(bytecode.RCmpTrue),

		ElemWroteKind: 0x0F, ElemWroteSeveral: 0x40, ElemWroteTyped: 0x80,
		ElemArray: 1, ElemTyped: 2, ElemKeyString: 32,
		ElemKindShift: 2, ElemKindMask: 0x3C, ElemSeveral: 0x40, ElemKinded: 0x80,
		ElemF64: 0, ElemI32: 1, ElemU8: 2, ElemU8C: 3, ElemF32: 4, ElemU32: 5,
		ElemI16: 6, ElemU16: 7, ElemI8: 8, ElemBigI64: 9, ElemBigU64: 10, ElemF16: 11,

		UndefWord: 0xfff8000100000000, NullWord: 0xfff8000200000000,
		TrueWord: 0xfff8000300000001, FalseWord: 0xfff8000300000000,
		CanonNaN: 0x7ff8000000000000, HoleWord: 0xfff8000800000000,
		LatticeInt32: 1, LatticeNumber: 2, LatticeOther: 0x7C,
		LatticeBig64: 8, LatticeBigHeap: 16,
		ExitSlot: 8 * 256, PlainMegaSlot: 8 * 256,
		RCSiteName: 8, CCNames: 16, CCOps: 24, CCCounts: 32, CCConsts: 40,
		CCEpochs: 48, CCEdges: 56,
		OwnedCont: 0x7100000000, BLTable: 0x7200000000,
		BLBigFn: 0x7300000000, BLCompareFn: 0x7400000000, BLPropFn: 0x7500000000,
		Props: propread.Layout{
			CacheShape: 0, CacheP1: 32, CacheS1: 40, CacheP2: 36, CacheS2: 48, CacheIdx: 16,
			ObjShape: 4, ObjValp: 8, ObjValn: 13, ObjClass: 0, ObjFlags: 2,
			ShapeKeys: 32, ShapeIndex: 16, ShapeProto: 24, ShapeUnique: 41, ShapeLoose: 42, ShapePristine: 40,
			KeySize: 8, KeyKey: 0, KeyFlags: 4,
			IdxRecent: 16, IdxSlots: 144, RecentSize: 8, RecentKey: 0, RecentIdx: 4,
			SlotSize: 8, SlotKey: 0, SlotIdx: 4,
			SlotHomeMul: 0x1234567, SlotHomeShift: 24, SlotEmpty: -1,
			RealmGlobal: 8, CtxDictShape: 632, CtxScratchKey: 232,
			CtxCageBase: 96, CtxRT: 472, RtShapeTable: 40, ShapeRecordID: 8,
			VAHdrSize: 16, VAInitLen: 12,
			ClassObject: 0, PolyProto: 32, OddKey: 0x3C, Deleted: 0x10, Writable: 1, Taken: 0x40,
		},
	}
	for i := range 256 {
		l.Handler[i] = int32(8 * i)
		l.TypedHandler[i] = int32(8 * (300 + i))
	}
	for i := range l.Owned {
		l.Owned[i] = 0x7600000000 + uint64(i)*64
	}
	for i := range l.MegaEntry {
		l.MegaEntry[i] = 0x7700000000 + uint64(i)*64
	}
	return l
}

// TestBuildRoutines verifies that BuildRoutines and RoutinesRoom emit all
// shared baseline routines cleanly for the current target architecture
// (arm64 or amd64 via quickjs_blgen_amd64) under the 8-byte engine-heap layout.
func TestBuildRoutines(t *testing.T) {
	t.Parallel()
	l := fullTestLayout()
	r, err := BuildRoutines(l)
	if err != nil {
		t.Fatalf("BuildRoutines(%s): %v", Arch, err)
	}
	if len(r.Code) == 0 {
		t.Fatalf("BuildRoutines(%s): empty code", Arch)
	}
	if len(r.Off) != NumRoutines {
		t.Fatalf("BuildRoutines(%s): got %d offsets, want %d", Arch, len(r.Off), NumRoutines)
	}
	for i, off := range r.Off {
		if int(off) >= len(r.Code) {
			t.Errorf("routine %d offset %d past code len %d", i, off, len(r.Code))
		}
	}
	room, err := RoutinesRoom(l)
	if err != nil {
		t.Fatalf("RoutinesRoom(%s): %v", Arch, err)
	}
	t.Logf("BuildRoutines(%s): %d bytes, largest piece %+v (PieceRoom %+v)", Arch, len(r.Code), room, PieceRoom)
	limit := PieceRoom
	if room.Bytes > limit.Bytes || room.Labels > limit.Labels || room.Fixups > limit.Fixups {
		t.Errorf("RoutinesRoom(%s) %+v exceeds PieceRoom %+v", Arch, room, limit)
	}
}

// TestCompileStampsMatch compiles a broad sequence of register instructions
// exercising all stamped and engine-heap baseline templates (properties,
// methods, globals, upvalues, arrays, typed arrays, BigInts, equalities,
// truthiness, constants, owned calls, and typed-mode ops) both with stamps
// enabled and with NoStamps, verifying zero errors and identical code bytes.
func TestCompileStampsMatch(t *testing.T) {
	t.Parallel()
	l := fullTestLayout()
	for i := range l.Routines {
		l.Routines[i] = 0x7800000000 + uint64(i)*64
	}
	makeR := bytecode.MakeR
	code := []bytecode.RInstr{
		makeR(bytecode.RLoadConst, 0, 0, 0, 0),
		makeR(bytecode.RLoadConst, 0, 1, 2, 0),
		makeR(bytecode.RMove, 0, 2, 1, 0),
		makeR(bytecode.RMove, 0, 20, 21, 0),
		makeR(bytecode.RAdd, 0, 3, 1, 2),
		makeR(bytecode.RSub, 0, 4, 3, 1),
		makeR(bytecode.RMul, 0, 5, 4, 2),
		makeR(bytecode.RBitAnd, 0, 6, 5, 3),
		makeR(bytecode.RShl, 0, 7, 6, 1),
		makeR(bytecode.RGetProp, 0, 8, 1, 0),
		makeR(bytecode.RGetProp, 0, 9, 1, 1),
		makeR(bytecode.RGetProp, 0, 10, 1, 2),
		makeR(bytecode.RGetProp, 0, 11, 1, 3),
		makeR(bytecode.RGetProp, 0, 12, 1, 4),
		makeR(bytecode.RSetProp, 0, 1, 8, 0),
		makeR(bytecode.RSetProp, 0, 1, 9, 4),
		makeR(bytecode.RGetMethodW, 0, 13, 1, 0),
		makeR(bytecode.RGetMethodW, 0, 18, 1, 2),
		makeR(bytecode.RGetGlobal, 0, 15, 0, 0),
		makeR(bytecode.RGetGlobal, 0, 16, 0, 1),
		makeR(bytecode.RSetGlobal, 0, 15, 0, 0),
		makeR(bytecode.RGetUpval, 0, 17, 0, 0),
		makeR(bytecode.RGetUpval, 0, 18, 35, 0),
		makeR(bytecode.RSetUpval, 0, 17, 0, 0),
		makeR(bytecode.RGetIndex, 0, 19, 1, 2),
		makeR(bytecode.RSetIndex, 0, 1, 2, 19),
		makeR(bytecode.RGetLength, 0, 22, 1, 0),
		makeR(bytecode.RAddProp, 0, 1, 2, 0),
		makeR(bytecode.RAddIndex, 0, 1, 2, 3),
		makeR(bytecode.RJSEq, 0, 1, 2, 1),
		makeR(bytecode.RJEq, 0, 1, 2, 1),
		makeR(bytecode.RJmpT, 0, 1, 1, 0),
		makeR(bytecode.RJmpF, 0, 1, 1, 0),
		makeR(bytecode.RCharCodeAt, 3, 26, 1, 0),
		makeR(bytecode.RIterNext, 0, 27, 1, 1),
		makeR(bytecode.RJNull, 0, 1, 0, 1),
		makeR(bytecode.RJTypeof, uint8(bytecode.RCmpTrue)|1, 1, 0, 1),
		makeR(bytecode.RJTypeof, 3, 1, 0, 1),
		makeR(bytecode.RCallW, 0, 13, 13, 1),
		makeR(bytecode.RAdd, 0, 23, 24, 25), // BigInt lattice site
		makeR(bytecode.RRet, 0, 1, 0, 0),
	}
	lat := make([]uint8, len(code)+2)
	for i := range code {
		lat[i] = l.LatticeInt32 | l.LatticeNumber
	}
	// Mark last RAdd as BigInt-seen so BigInt template is compiled too.
	lat[len(code)-2] = l.LatticeBig64
	icKinds := []uint8{ICOwn, ICCell, ICProto1, ICProto2, ICDict}
	siteKeys := []uint32{10, 11, 12, 13, 14}
	for _, shared := range []bool{true, false} {
		tm := Template{
			Code: code, CodeAddr: 0x6200000000,
			Lattice: lat, LatticeAddr: 0x6300000000,
			ICAddr:  0x6500000000,
			ICSites: len(icKinds), ICKinds: icKinds, SiteKeys: siteKeys,
			Consts: 4, ConstsAddr: 0x6600000000,
			Epochs: 4, EpochsAddr: 0x6700000000,
			Counts: 4, CountsAddr: 0x6800000000,
			UsedAddr: 0x6100000000,
			Shared:   shared,
		}
		var c1, c2 Compiler
		defer c1.Release()
		defer c2.Release()
		if Arch == "arm64" {
			// On arm64, stamp slots are process-wide and recorded for the
			// first Layout that asks (arm64_stamps_test.go's stampLayout).
			c1.NoStamps()
		}
		c2.NoStamps()
		got, _, st1, err := c1.Compile(l, &tm)
		if err != nil {
			t.Fatalf("Compile(shared=%v, stamps=true): %v", shared, err)
		}
		want, _, st2, err := c2.Compile(l, &tm)
		if err != nil {
			t.Fatalf("Compile(shared=%v, stamps=false): %v", shared, err)
		}
		if st1.Owned == 0 || st1.Owned != st2.Owned {
			t.Fatalf("shared=%v: owned mismatch stamped=%d unstamped=%d", shared, st1.Owned, st2.Owned)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("shared=%v: stamped code (%d bytes) differs from unstamped (%d bytes)", shared, len(got), len(want))
		}
	}

	// Also exercise typed-mode compilation (asm.js/typed baseline templates).
	typedCode := []bytecode.RInstr{
		makeR(bytecode.TIConst, 0, 0, 42, 0),
		makeR(bytecode.TAdd, 0, 1, 0, 0),
		makeR(bytecode.TIBox, 0, 2, 1, 0),
		makeR(bytecode.TConvI, 0, 3, 2, 0),
		makeR(bytecode.TGGetI, 0, 4, 0, 0),
		makeR(bytecode.TGSetI, 0, 4, 0, 0),
		makeR(bytecode.RRet, 0, 2, 0, 0),
	}
	ttm := Template{
		Code: typedCode, CodeAddr: 0x6900000000,
		UsedAddr: 0x6B00000000,
		Typed:    true,
	}
	var tc Compiler
	defer tc.Release()
	b, _, st, err := tc.Compile(l, &ttm)
	if err != nil {
		t.Fatalf("typed Compile(%s): %v", Arch, err)
	}
	if len(b) == 0 || st.Owned < 6 {
		t.Fatalf("typed Compile(%s): len=%d owned=%d", Arch, len(b), st.Owned)
	}
}
