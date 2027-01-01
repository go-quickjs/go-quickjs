//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"reflect"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/regexp"
)

// RegExpLayout is what internal/vm/internal/regexpgen reads of package vm's
// private layout to emit internal/vm/regexproutines' machine code: its
// helper's build (quickjs_nativelayout) for the files, and the package's
// test (TestRegExpRoutinesLinked) for what a binary's routines must be.
// Nothing else calls it.
func RegExpLayout() (offsets, sizes map[string]uintptr, consts map[string]uint64) {
	offsets, sizes = map[string]uintptr{}, map[string]uintptr{}
	types := []reflect.Type{
		reflect.TypeFor[abi.Context](),
		reflect.TypeFor[abi.GoCallState](),
		reflect.TypeFor[abi.GoArg](),
		reflect.TypeFor[abi.ObjectPool](),
		reflect.TypeFor[abi.Encoding](),
		reflect.TypeFor[Runtime](),
		reflect.TypeFor[Realm](),
		reflect.TypeFor[intrinsics](),
		reflect.TypeFor[jitState](),
		reflect.TypeFor[jitTestConfig](),
		reflect.TypeFor[jitLeafForm](),
		reflect.TypeFor[jitRegExpScratch](),
		reflect.TypeFor[jitRegExpRealm](),
		reflect.TypeFor[jitRxPiece](),
		reflect.TypeFor[regexp.NativeCtx](),
		reflect.TypeFor[regexp.NativeFast](),
		reflect.TypeFor[regexpData](),
		reflect.TypeFor[regexpAnnex](),
		reflect.TypeFor[groupsLayout](),
		reflect.TypeFor[Object](),
		reflect.TypeFor[heap.Header](),
		reflect.TypeFor[heap.ObjectHeader](),
		reflect.TypeFor[heap.ArrayHeader](),
		reflect.TypeFor[heap.ExoticHeader](),
		reflect.TypeFor[heap.ValueArrayHeader](),
		reflect.TypeFor[heap.RawArrayHeader](),
		reflect.TypeFor[heap.ExternSlot](),
		reflect.TypeFor[heap.StringHeader](),
		reflect.TypeFor[heap.ConsStringObj](),
		reflect.TypeFor[heap.SliceStringObj](),
		reflect.TypeFor[heap.ExternStringObj](),
		reflect.TypeFor[shape](),
		reflect.TypeFor[String](),
		reflect.TypeFor[Value](),
		reflect.TypeFor[legacyRegExpStatics](),
		reflect.TypeFor[execReuseTable](),
		reflect.TypeFor[execReuseEntry](),
		reflect.TypeFor[execReuseSite](),
		reflect.TypeFor[protoCell](),
	}
	for _, t := range types {
		name := t.Name()
		sizes[name] = t.Size()
		if t.Kind() != reflect.Struct {
			continue
		}
		depth := map[string]int{}
		for _, f := range reflect.VisibleFields(t) {
			off, in, direct := uintptr(0), t, true
			for _, i := range f.Index {
				if in.Kind() != reflect.Struct {
					direct = false
					break
				}
				off += in.Field(i).Offset
				in = in.Field(i).Type
			}
			key := name + "." + f.Name
			if !direct || f.Name == "_" {
				continue
			}
			if d, ok := depth[key]; ok && d <= len(f.Index) {
				continue
			}
			depth[key] = len(f.Index)
			offsets[key] = off
		}
	}

	if unsafe.Offsetof(jitRegExpScratch{}.ctx) != 0 {
		panic("RegExpLayout: jitRegExpScratch.ctx must be at offset 0")
	}

	consts = map[string]uint64{
		"objectBits":             heap.TagObject,
		"stringBits":             heap.TagString,
		"nullBits":               uint64(Null),
		"undefBits":              uint64(Undefined),
		"trueBits":               uint64(True),
		"falseBits":              uint64(False),
		"numberLimit":            abi.NumberLimit,
		"maxStringLength":        maxStringLength,
		"nativeFastOffset":       uint64(regexp.NativeFastOffset),
		"nativeAnnexOffset":      uint64(regexp.NativeAnnexOffset),
		"nativePoll":             uint64(regexp.NativePoll),
		"nativeFailed":           uint64(regexp.NativeFailed),
		"nativeMatched":          uint64(regexp.NativeMatched),
		"nativeLimit":            uint64(regexp.NativeLimit),
		"nativeGrow":             uint64(regexp.NativeGrow),
		"nativeLit":              uint64(regexp.NativeLit),
		"kindCode":               uint64(regexp.NativeKindCode),
		"kindLitASCII":           uint64(regexp.NativeKindLitASCII),
		"kindClassASCII":         uint64(regexp.NativeKindClassASCII),
		"kindFoldASCII":          uint64(regexp.NativeKindFoldASCII),
		"kindLitNonASCII":        uint64(regexp.NativeKindLitNonASCII),
		"flagGlobal":             uint64(regexp.FlagGlobal),
		"flagSticky":             uint64(regexp.FlagSticky),
		"flagUnicode":            uint64(regexp.FlagUnicode),
		"flagHasIndices":         uint64(regexp.FlagHasIndices),
		"flagUnicodeSets":        uint64(regexp.FlagUnicodeSets),
		"capMax":                 jitRegExpCapMax,
		"poolMax":                jitRegExpPoolMax,
		"stackLen":               jitRegExpStackLen,
		"spansMax":               jitRxSpansMax,
		"spansShrink":            jitRxSpansShrink,
		"piecesMax":              jitRxPiecesMax,
		"refillStrExact":         jitRxRefillStrExact,
		"arrPoolMax":             jitRxArrPoolMax,
		"refillArr0":             jitRxRefillArr0,
		"refillPrepReplace":      jitRxRefillPrepReplace,
		"refillPrepMatch":        jitRxRefillPrepMatch,
		"refillPrepSubj":         jitRxRefillPrepSubj,
		"refillPrepTv":           jitRxRefillPrepTv,
		"refillGrowSpans":        jitRxRefillGrowSpans,
		"refillGrowReplace":      jitRxRefillGrowReplace,
		"refillShrinkSpans":      jitRxRefillShrinkSpans,
		"refillListPool":         jitRxRefillListPool,
		"refillMatchAlloc":       jitRxRefillMatchAlloc,
		"refillEmptyArr":         jitRxRefillEmptyArr,
		"refillGroupsLayout":     jitRxRefillGroupsLayout,
		"refillGrpAlloc":         jitRxRefillGrpAlloc,
		"refillUTF16Slice":       jitRxRefillUTF16Slice,
		"refillPoll":             jitRxRefillPoll,
		"refillTick":             jitRxRefillTick,
		"flagHasInt":             jitRxFlagHasInt,
		"flagStopped":            jitRxFlagStopped,
		"groupsPoolMax":          jitRxGroupsPoolMax,
		"refillGrp0":             jitRxRefillGrp0,
		"matchBlockMax":          matchBlockMax,
		"reuseTableLen":          uint64(len(execReuseTable{}.e)),
		"poolCapacity":           abi.PoolCapacity,
		"offMatchFields":         uint64(heap.ArrayHdrSize),
		"offMatchInline":         uint64(heap.ValueArrayHdrSize),
		"offArrInline":           uint64(heap.ValueArrayHdrSize),
		"goOpArgcShift":          uint64(abi.GoOpArgcShift),
		"offContextGoArgs":       uint64(abi.OffGoArgs),
		"offContextStack":        uint64(abi.OffStack),
		"offContextHost":         uint64(abi.OffHost),
		"offContextLocals":       uint64(abi.OffLocals),
		"offContextStatus":       uint64(abi.OffGoStatus),
		"offContextConsts7":      uint64(unsafe.Offsetof(abi.Context{}.Consts) + 7*8),
		"heapColorMask":          uint64(heap.ColorMask),
		"heapFlagLogged":         uint64(heap.FlagLogged),
		"heapFlagCarded":         uint64(heap.FlagCarded),
		"heapKindFlatASCII":      uint64(heap.KindFlatASCIIString),
		"heapKindFlatUTF8":       uint64(heap.KindFlatUTF8String),
		"heapKindConsString":     uint64(heap.KindConsString),
		"heapKindThinString":     uint64(heap.KindThinString),
		"ClassRegExp":            uint64(ClassRegExp),
		"heapKindExternString":   uint64(heap.KindExternString),
		"heapKindSliceString":    uint64(heap.KindSliceString),
		"heapFlatASCIIHdr0":      uint64(heap.KindFlatASCIIString) | uint64(heap.ColorYoung|heap.FlagLogged)<<8 | uint64(heap.StrFlagASCII)<<16,
		"heapMaxImmixObj":        uint64(heap.MaxImmixObjSize),
		"heapStringHdrSize":      uint64(heap.StringHdrSize),
		"heapFlatUTF8DataOffset": uint64(heap.FlatUTF8DataOffset),
		"heapRawArrayHdrSize":    uint64(heap.RawArrayHdrSize),
		"heapValueArrayHdrSize":  uint64(heap.ValueArrayHdrSize),
		"strFlagASCII":           uint64(heap.StrFlagASCII),
		"strFlagEndsHigh":        uint64(heap.StrFlagEndsHigh),
		"strFlagStartsLow":       uint64(heap.StrFlagStartsLow),
	}
	return offsets, sizes, consts
}
