//go:build (amd64 && !quickjs_blgen_arm64) || quickjs_blgen_amd64

package baseline

import (
	"bytes"
	"math/rand"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

var stampLayoutAMD64 = &Layout{
	CacheSize: 56, CacheOwnShape: 8, CacheShape: 0, CacheGetter: 16, CacheCell: 24,
	CacheP1: 32, CacheP2: 36, CacheS1: 40, CacheS2: 48, CacheIdx: 16, CellValid: 8,
	ObjValp: 16, ObjShape: 8, ObjValn: 12, ObjClass: 4, ObjFlags: 6,
	ArrElems: 16, ArrLen: 20, VAHdrSize: 16, VAInitLen: 12, ShapeRecordID: 8,
	ClassArray: 1, FlagMapped: 2, FlagShared: 8, FlagExt: 4, HoleWord: 0xfff8000800000000,
	CtxObjBits: 40, CtxCageBase: 144, CtxCC: 48, CCCounts: 16, CCEpochs: 24, CCConsts: 32,
	CtxBLRet: 64, CtxBLNext: 72, CtxV0: 80, CtxTable: 96,
	CtxEpoch: 104, CtxFV: 120, CtxEpochNext: 136, CtxScratch: 128, FuncCaptures: 48, CtxCl: 112, ExitSlot: 256,
	CellSlot: 8, HeapRefPrefix: 0xfff9,
	TagStrHi: 0xfff90200, TagHeapBigHi: 0xfff90400,
	TrueWord: 0xfff8000300000001, FalseWord: 0xfff8000300000000,
	UndefWord: 0xfff8000100000000, NullWord: 0xfff8000200000000,
	ShortBigBase: 0xfffc000000000000, StrS: 16, KindString: 2,
}

type amd64StampCase struct {
	name  string
	seg   func(*Compiler, []int64, []Label)
	lo    []int64
	hi    []int64
	nlabs int
}

func TestAMD64StampsAsEmitted(t *testing.T) {
	t.Parallel()
	l := stampLayoutAMD64
	cases := []amd64StampCase{
		{"moveSlot88", (*Compiler).segMoveSlot, []int64{0, 0}, []int64{15, 15}, 0},
		{"moveSlot3232", (*Compiler).segMoveSlot, []int64{16, 16}, []int64{2046, 2046}, 0},
		{"getPropOwn8", func(c *Compiler, o []int64, lb []Label) { c.segGetPropKind(ICOwn, o, lb) }, []int64{0, 0, 0}, []int64{15, 15, 127}, 3},
		{"getPropOwn32", func(c *Compiler, o []int64, lb []Label) { c.segGetPropKind(ICOwn, o, lb) }, []int64{16, 16, 128}, []int64{2046, 2046, 1 << 20}, 3},
		{"getPropCell", func(c *Compiler, o []int64, lb []Label) { c.segGetPropKind(ICCell, o, lb) }, []int64{0, 16, 0}, []int64{15, 2046, 127}, 3},
		{"getPropProto1", func(c *Compiler, o []int64, lb []Label) { c.segGetPropKind(ICProto1, o, lb) }, []int64{16, 0, 128}, []int64{2046, 15, 1 << 20}, 3},
		{"getPropProto2", func(c *Compiler, o []int64, lb []Label) { c.segGetPropKind(ICProto2, o, lb) }, []int64{0, 0, 128}, []int64{15, 15, 1 << 20}, 3},
		{"getMethodOwn8", func(c *Compiler, o []int64, lb []Label) { c.segGetMethodKind(ICOwn, o, lb) }, []int64{0, 0, 0}, []int64{14, 15, 127}, 4},
		{"getMethodProto2_32", func(c *Compiler, o []int64, lb []Label) { c.segGetMethodKind(ICProto2, o, lb) }, []int64{16, 16, 128}, []int64{2045, 2046, 1 << 20}, 4},
		{"setPropOwn8", (*Compiler).segSetPropOwn, []int64{0, 0, 0}, []int64{15, 15, 127}, 6},
		{"setPropOwn32", (*Compiler).segSetPropOwn, []int64{16, 16, 128}, []int64{2046, 2046, 1 << 20}, 6},
		{"getUpval8", (*Compiler).segGetUpval, []int64{0, amd64UV8Lo}, []int64{15, amd64UV8Hi}, 1},
		{"getUpval32", (*Compiler).segGetUpval, []int64{16, amd64UV32Lo}, []int64{2046, amd64UV32Hi}, 1},
		{"getGlobal8", (*Compiler).segGetGlobal, []int64{0, 0, 0}, []int64{15, 0x7fffffffffff, 127}, 1},
		{"getGlobal32", (*Compiler).segGetGlobal, []int64{16, 0, 128}, []int64{2046, 0x7fffffffffff, 1 << 20}, 1},
		{"getGlobalSharedHeld8", (*Compiler).segGetGlobalSharedHeld, []int64{0, 0, 0}, []int64{15, 127, 127}, 1},
		{"getGlobalSharedHold32", (*Compiler).segGetGlobalSharedHold, []int64{16, 128, 128}, []int64{2046, 1 << 20, 1 << 20}, 1},
		{"getGlobalSharedDirect8", (*Compiler).segGetGlobalSharedDirect, []int64{0, 0, 128}, []int64{15, 127, 1 << 20}, 1},
		{"setGlobalSharedHeld8", (*Compiler).segSetGlobalSharedHeld, []int64{0, 0, 0}, []int64{15, 127, 127}, 3},
		{"setGlobalSharedHold32", (*Compiler).segSetGlobalSharedHold, []int64{16, 128, 128}, []int64{2046, 1 << 20, 1 << 20}, 3},
		{"setGlobalSharedDirect8", (*Compiler).segSetGlobalSharedDirect, []int64{0, 0, 128}, []int64{15, 127, 1 << 20}, 3},
		{"equalityStrict88Ctx8", func(c *Compiler, o []int64, lb []Label) { c.segEquality(false, 2, o, lb) }, []int64{0, 0, 0}, []int64{15, 15, 127}, 4},
		{"equalityLoose3232Ctx32", func(c *Compiler, o []int64, lb []Label) { c.segEquality(true, 3, o, lb) }, []int64{16, 16, 128}, []int64{2046, 2046, 1 << 20}, 4},
		{"getIndexArr", (*Compiler).segGetIndexArr, nil, nil, 2},
		{"setIndexArr", (*Compiler).segSetIndexArr, nil, nil, 3},
		{"truth8", (*Compiler).segTruth, []int64{0}, []int64{15}, 2},
		{"truth32", (*Compiler).segTruth, []int64{16}, []int64{2046}, 2},
		{"loadConstShared0_8", (*Compiler).segLoadConstShared0, []int64{0}, []int64{15}, 0},
		{"loadConstShared0_32", (*Compiler).segLoadConstShared0, []int64{16}, []int64{2046}, 0},
		{"loadConstSharedOff8", (*Compiler).segLoadConstSharedOff, []int64{0, 0}, []int64{15, 127}, 0},
		{"loadConstSharedOff32", (*Compiler).segLoadConstSharedOff, []int64{16, 128}, []int64{2046, 1 << 20}, 0},
		{"ownedCallPlain", (*Compiler).segOwnedCallPlain, []int64{0, 0, 0}, []int64{0x7fffffffffff, 0x7fffffffffff, 0x7fffffffffff}, 2},
		{"ownedCallCount", (*Compiler).segOwnedCallCount, []int64{0, 0, 0, 0}, []int64{0x7fffffffffff, 0x7fffffffffff, 0x7fffffffffff, 0x7fffffffffff}, 2},
		{"ownedCallCountShared8", (*Compiler).segOwnedCallCountShared, []int64{0, 0, 0, 0}, []int64{0x7fffffffffff, 0x7fffffffffff, 0x7fffffffffff, 127}, 2},
		{"ownedCallCountShared32", (*Compiler).segOwnedCallCountShared, []int64{0, 0, 0, 128}, []int64{0x7fffffffffff, 0x7fffffffffff, 0x7fffffffffff, 1 << 20}, 2},
		{"ownedCont8", (*Compiler).segOwnedCont, []int64{0}, []int64{15}, 4},
		{"ownedCont32", (*Compiler).segOwnedCont, []int64{16}, []int64{2046}, 4},
		{"primMethod0Ctx8", func(c *Compiler, o []int64, lb []Label) { c.segPrimMethod(2, o, lb) }, []int64{0, 0, 0}, []int64{0xffffffff, 0xffffffff, 127}, 5},
		{"primMethod1Ctx32", func(c *Compiler, o []int64, lb []Label) { c.segPrimMethod(3, o, lb) }, []int64{0, 1 << 32, 128}, []int64{0xffffffff, 0x000fffff000fffff, 1 << 20}, 5},
	}

	r := rand.New(rand.NewSource(1))
	for _, sc := range cases {
		var sl amd64StampSlot
		s := sl.get(l, sc.lo, sc.hi, sc.nlabs, sc.seg)
		if s == nil {
			t.Fatalf("%s: nil stamp", sc.name)
		}
		emit := func(stamped bool, ops []int64) []byte {
			c := &Compiler{l: l}
			c.a.Sized, c.a.KeepDisp = true, slotBases
			labels := make([]Label, sc.nlabs)
			for i := range labels {
				labels[i] = c.a.NewLabel()
			}
			if stamped {
				c.a.Stamp(s, ops, labels)
			} else {
				sc.seg(c, ops, labels)
			}
			for _, lb := range labels {
				if c.a.Offset(lb) < 0 {
					c.a.Bind(lb)
					c.a.Nop(1)
				}
			}
			b, err := c.a.Finish()
			if err != nil {
				t.Fatalf("%s: %v", sc.name, err)
			}
			return b
		}
		for i := range 200 {
			ops := make([]int64, len(sc.lo))
			for j := range sc.lo {
				lo, hi := sc.lo[j], sc.hi[j]
				switch i {
				case 0:
					ops[j] = lo
				case 1:
					ops[j] = hi
				default:
					ops[j] = lo + r.Int63n(hi-lo+1)
				}
			}
			want, got := emit(false, ops), emit(true, ops)
			if !bytes.Equal(got, want) {
				t.Fatalf("%s %v: stamp\n%x\nwant\n%x", sc.name, ops, got, want)
			}
		}
	}
}

// TestAMD64OwnedContNextBehind holds an owned call's continuation, its
// stamp's and emitted itself, to the same code where the next
// instruction's code, the sequence's last jump's target, lies behind it
// at every distance about a short jump's reach: the stamp's jump is a
// long one, and where the sequence's own would be short the stamp does
// not serve.
func TestAMD64OwnedContNextBehind(t *testing.T) {
	t.Parallel()
	l := *stampLayoutAMD64
	l.OwnedCont, l.BLTable = 0x12340000, 0x56780000
	for _, B := range []uint16{3, 100} {
		for d := 0; d <= 160; d++ {
			emit := func(stamps bool) []byte {
				c := &Compiler{l: &l, t: &Template{}}
				c.noStamps = !stamps
				c.reset(2)
				a := &c.a
				// pc 1's code, d bytes before the continuation.
				a.Bind(c.pcLabel(1))
				for range d {
					a.Nop(1)
				}
				k := coldItem{pc: 0, w: bytecode.MakeR(bytecode.RCallW, 0, 0, B, 0), l: labs(a.NewLabel())}
				c.layOwnedCont(&k)
				// The cold code, stubs and routines it asked for, laid
				// as a compile lays them.
				c.layCold()
				for i := range c.stubs {
					c.layStub(&c.stubs[i])
				}
				if c.objBarrier >= 0 || c.propBarrier >= 0 || c.elemBarrier >= 0 {
					c.layBarrier()
				}
				c.layRoutineJumps()
				labels, _ := a.Counts()
				for lb := range labels {
					if a.Offset(Label(lb)) < 0 {
						a.Bind(Label(lb))
						a.Nop(1)
					}
				}
				b, err := a.Finish()
				if err != nil {
					t.Fatalf("B %d, d %d: %v", B, d, err)
				}
				c.t = nil
				return bytes.Clone(b)
			}
			if got, want := emit(true), emit(false); !bytes.Equal(got, want) {
				t.Fatalf("B %d, next %d bytes behind: the stamp's code\n%x\nthe sequence's\n%x", B, d, got, want)
			}
		}
	}
}
