//go:build (arm64 && !quickjs_blgen_amd64) || quickjs_blgen_arm64

package baseline

import (
	"bytes"
	"math/rand"
	"strings"
	"testing"

	a64 "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// stampLayout is a layout of plausible offsets for the stamps' tests,
// whose code is compared and never run.
var stampLayout = &Layout{
	CacheSize: 48, CacheOwnShape: 8, CacheShape: 0, CacheGetter: 16, CacheCell: 24,
	CacheP1: 32, CacheP2: 36, CacheS1: 40, CacheS2: 48, CacheIdx: 16, CellValid: 8,
	ObjValp: 16, ObjShape: 8, ObjValn: 12, ObjClass: 4, ObjFlags: 6,
	ArrElems: 16, ArrLen: 20, VAHdrSize: 16, VAInitLen: 12, ShapeRecordID: 8,
	FlagMapped: 2, FlagShared: 8, FlagExt: 4, HoleWord: 0xfff8000800000000,
	CtxObjBits: 40, CtxCageBase: 144, CtxCC: 48, CCCounts: 16, CCEpochs: 24, CCConsts: 32,
	CtxBLRet: 64, CtxBLNext: 72, CtxV0: 80,
	CtxEpoch: 104, CtxCl: 112, CtxFV: 120, CtxEpochNext: 136, FuncCaptures: 48,
	CellSlot: 8, HeapRefPrefix: 0xfff9,
	TagStrHi: 0xfff90200, TagHeapBigHi: 0xfff90400,
	TrueWord: 0xfff8000300000001, FalseWord: 0xfff8000300000000,
	UndefWord: 0xfff8000100000000, NullWord: 0xfff8000200000000,
	ShortBigBase: 0xfffc000000000000, StrS: 16, KindString: 2,
}

// stampCase is a stamped sequence and its operands' bounds, of its forms.
type stampCase struct {
	name  string
	slot  *stampSlot
	seg   func(*Compiler, []int64, []Label)
	ops0  []int64
	max   []int64
	nlabs int
}

func stampCases(l *Layout) []stampCase {
	maxC := int64(4095 / int(l.CacheSize))
	c1, _ := arm64IC1Base(l)
	// The form's last site: its entry's offset below 65536 (arm64ICForm).
	top := int64(65535 / int(l.CacheSize))
	return []stampCase{
		{"getPropOwn", &getPropStamps[0][0], (*Compiler).segGetPropOwn, nil, []int64{4095, 4095, maxC}, 3},
		{"getPropOwn1", &getPropStamps[0][1], (*Compiler).segGetPropOwn, []int64{0, 0, c1}, []int64{4095, 4095, top}, 3},
		{"getPropCell", &getPropStamps[1][0], (*Compiler).segGetPropCell, nil, []int64{4095, 4095, maxC}, 3},
		{"getPropProto1", &getPropStamps[2][0], (*Compiler).segGetPropProto1, nil, []int64{4095, 4095, maxC}, 3},
		{"getMethodOwn", &getMethodStamps[0][0], (*Compiler).segGetMethodOwn, nil, []int64{4094, 4095, maxC}, 4},
		{"getMethodCell", &getMethodStamps[1][0], (*Compiler).segGetMethodCell, nil, []int64{4094, 4095, maxC}, 4},
		{"getMethodProto1", &getMethodStamps[2][0], (*Compiler).segGetMethodProto1, nil, []int64{4094, 4095, maxC}, 4},
		{"setPropOwn", &setPropOwnStamps[0], (*Compiler).segSetPropOwn, nil, []int64{4095, 4095, maxC}, 6},
		{"setPropOwn1", &setPropOwnStamps[1], (*Compiler).segSetPropOwn, []int64{0, 0, c1}, []int64{4095, 4095, top}, 6},
		{"moveSlot", &moveSlotStamp, (*Compiler).segMoveSlot, nil, []int64{4095, 4095}, 0},
		{"ownedCallCount", &ownedCallCntStamp, (*Compiler).segOwnedCallCount, []int64{8}, []int64{4088}, 2},
		{"ownedCallPlain", &ownedCallPlainSt, (*Compiler).segOwnedCallPlain, nil, nil, 2},
		{"ownedContBody", &ownedContBodyStamp, (*Compiler).segOwnedContBody, nil, []int64{4095}, 1},
		{"setIndexArr", &setIndexArrStamp, (*Compiler).segSetIndexArr, nil, nil, 3},
		{"getUpval", &getUpvalStamp, (*Compiler).segGetUpval, nil, []int64{4095, int64(l.arm64Upvals()) - 1}, 1},
		{"getGlobalHeld", &getGlobalStamps[0][0], (*Compiler).segGetGlobalSharedHeld, nil, []int64{4095, maxC}, 1},
		{"getGlobalHeld1", &getGlobalStamps[0][1], (*Compiler).segGetGlobalSharedHeld, []int64{0, c1}, []int64{4095, top}, 1},
		{"getGlobalHold", &getGlobalStamps[1][0], (*Compiler).segGetGlobalSharedHold, nil, []int64{4095, maxC}, 1},
		{"getGlobalDirect", &getGlobalStamps[2][0], (*Compiler).segGetGlobalSharedDirect, nil, []int64{4095, maxC}, 1},
		{"setGlobalHeld", &setGlobalStamps[0][0], (*Compiler).segSetGlobalSharedHeld, nil, []int64{4095, maxC}, 3},
		{"setGlobalHeld1", &setGlobalStamps[0][1], (*Compiler).segSetGlobalSharedHeld, []int64{0, c1}, []int64{4095, top}, 3},
		{"setGlobalHold", &setGlobalStamps[1][0], (*Compiler).segSetGlobalSharedHold, nil, []int64{4095, maxC}, 3},
		{"setGlobalDirect", &setGlobalStamps[2][0], (*Compiler).segSetGlobalSharedDirect, nil, []int64{4095, maxC}, 3},
		{"getPropCell1", &getPropStamps[1][1], (*Compiler).segGetPropCell, []int64{0, 0, c1}, []int64{4095, 4095, top}, 3},
		{"getMethodOwn1", &getMethodStamps[0][1], (*Compiler).segGetMethodOwn, []int64{0, 0, c1}, []int64{4094, 4095, top}, 4},
		{"getGlobalHold1", &getGlobalStamps[1][1], (*Compiler).segGetGlobalSharedHold, []int64{0, c1}, []int64{4095, top}, 1},
		{"getGlobalDirect1", &getGlobalStamps[2][1], (*Compiler).segGetGlobalSharedDirect, []int64{0, c1}, []int64{4095, top}, 1},
		{"setGlobalHold1", &setGlobalStamps[1][1], (*Compiler).segSetGlobalSharedHold, []int64{0, c1}, []int64{4095, top}, 3},
		{"setGlobalDirect1", &setGlobalStamps[2][1], (*Compiler).segSetGlobalSharedDirect, []int64{0, c1}, []int64{4095, top}, 3},
		{"equalityStrict", &equalityStamps[0], (*Compiler).segEqualityStrict, nil, []int64{4095, 4095}, 4},
		{"equalityLoose", &equalityStamps[1], (*Compiler).segEqualityLoose, nil, []int64{4095, 4095}, 4},
		{"truth", &truthStamp, (*Compiler).segTruth, nil, []int64{4095}, 2},
		{"loadConst0", &loadConst0Stamp, (*Compiler).segLoadConstShared0, nil, []int64{4095}, 0},
		{"loadConstOff", &loadConstOffStamp, (*Compiler).segLoadConstSharedOff, loadConstOffOps0[:], []int64{4095, 511}, 0},
	}
}

// TestStampsAsEmitted holds each stamp, copied with operands of its forms,
// to the code its sequence emits with them: the same words, branches and
// labels, the code finished with its labels bound after it.
func TestStampsAsEmitted(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(1))
	for _, unpooled := range []bool{true, false} {
		for _, sc := range stampCases(stampLayout) {
			emit := func(stamped bool, ops []int64) []byte {
				c := &Compiler{l: stampLayout}
				c.a.Unpooled = unpooled
				labels := make([]Label, sc.nlabs)
				for i := range labels {
					labels[i] = c.a.NewLabel()
				}
				// A label bound before the sequence, branched back to.
				if len(labels) > 0 && sc.name != "ownedContBody" {
					c.a.Bind(labels[0])
					c.a.Word(0xD503201F)
				}
				if stamped {
					var s *a64.Stamp
					if sc.ops0 != nil {
						s = c.stampOfAt(sc.slot, sc.seg, sc.ops0, labels)
					} else {
						s = c.stampOf(sc.slot, sc.seg, len(ops), labels)
					}
					if s == nil {
						t.Fatalf("%s (unpooled=%v): no stamp", sc.name, unpooled)
					}
					c.a.Stamp(s, ops, labels)
				} else {
					sc.seg(c, ops, labels)
				}
				for _, l := range labels {
					if c.a.Offset(l) < 0 {
						c.a.Bind(l)
						c.a.Word(0xD503201F)
					}
				}
				b, err := c.a.Finish()
				if err != nil {
					t.Fatalf("%s (unpooled=%v): %v", sc.name, unpooled, err)
				}
				return b
			}
			iters := 2000
			if !unpooled {
				iters = 200
			}
			for i := range iters {
				ops := make([]int64, len(sc.max))
				for j, m := range sc.max {
					lo := int64(0)
					if j < len(sc.ops0) {
						lo = sc.ops0[j]
					}
					switch i {
					case 0:
						ops[j] = lo
					case 1:
						ops[j] = m
					default:
						ops[j] = lo + r.Int63n(m-lo+1)
					}
				}
				if ic1 := sc.ops0 != nil && strings.HasSuffix(sc.name, "1"); ic1 && arm64ICForm(stampLayout, int(ops[len(ops)-1])) != 1 {
					// A site of IC form 1's range whose entry's offset is a
					// multiple of 4,096, which the form leaves out.
					continue
				}
				want, got := emit(false, ops), emit(true, ops)
				if !bytes.Equal(got, want) {
					t.Fatalf("%s (unpooled=%v) %v: the stamp's code\n%x\nthe sequence's\n%x", sc.name, unpooled, ops, got, want)
				}
			}
		}
	}
}
