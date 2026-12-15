//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"reflect"
	"unsafe"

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
		reflect.TypeFor[jitRxStrPool](),
		reflect.TypeFor[regexp.NativeCtx](),
		reflect.TypeFor[regexp.NativeFast](),
		reflect.TypeFor[regexpObject](),
		reflect.TypeFor[regexpData](),
		reflect.TypeFor[regexpAnnex](),
		reflect.TypeFor[groupsLayout](),
		reflect.TypeFor[Object](),
		reflect.TypeFor[objectExt](),
		reflect.TypeFor[arrayExt](),
		reflect.TypeFor[shape](),
		reflect.TypeFor[String](),
		reflect.TypeFor[Value](),
		reflect.TypeFor[legacyRegExpStatics](),
		reflect.TypeFor[execReuseTable](),
		reflect.TypeFor[execReuseEntry](),
		reflect.TypeFor[execReuseSite](),
		reflect.TypeFor[protoCell](),
		reflect.TypeFor[matchBlock[[1]Value, [1]String]](),
		reflect.TypeFor[rxArrBlock[[1]Value, [1]rxStrSlot]](),
	}
	for _, t := range types {
		name := t.Name()
		if name == "matchBlock[[1]github.com/go-quickjs/go-quickjs/internal/vm.Value,[1]github.com/go-quickjs/go-quickjs/internal/vm.String]" {
			name = "matchBlock1"
		} else if name == "rxArrBlock[[1]github.com/go-quickjs/go-quickjs/internal/vm.Value,[1]github.com/go-quickjs/go-quickjs/internal/vm.rxStrSlot]" {
			name = "rxArrBlock1"
		}
		sizes[name] = t.Size()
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

	// Verify matchBlock[[N]Value, [N]String].strs stride == N * sizeof(Value).
	inlineOff := unsafe.Offsetof(matchBlock[[1]Value, [1]String]{}.inline)
	valSize := unsafe.Sizeof(Value{})
	if unsafe.Offsetof(matchBlock[[1]Value, [1]String]{}.strs) != inlineOff+1*valSize ||
		unsafe.Offsetof(matchBlock[[2]Value, [2]String]{}.strs) != inlineOff+2*valSize ||
		unsafe.Offsetof(matchBlock[[3]Value, [3]String]{}.strs) != inlineOff+3*valSize ||
		unsafe.Offsetof(matchBlock[[4]Value, [4]String]{}.strs) != inlineOff+4*valSize {
		panic("RegExpLayout: matchBlock strs offset mismatch")
	}
	// Verify rxStrSlot has identical size and offset to String, and
	// rxArrBlock[[K]Value, [K]rxStrSlot].strs stride == K * sizeof(Value).
	if unsafe.Sizeof(rxStrSlot{}) != unsafe.Sizeof(String{}) || unsafe.Offsetof(rxStrSlot{}.String) != 0 {
		panic("RegExpLayout: rxStrSlot layout mismatch")
	}
	arrInlineOff := unsafe.Offsetof(rxArrBlock[[1]Value, [1]rxStrSlot]{}.inline)
	if unsafe.Offsetof(rxArrBlock[[1]Value, [1]rxStrSlot]{}.strs) != arrInlineOff+1*valSize ||
		unsafe.Offsetof(rxArrBlock[[2]Value, [2]rxStrSlot]{}.strs) != arrInlineOff+2*valSize ||
		unsafe.Offsetof(rxArrBlock[[3]Value, [3]rxStrSlot]{}.strs) != arrInlineOff+3*valSize ||
		unsafe.Offsetof(rxArrBlock[[4]Value, [4]rxStrSlot]{}.strs) != arrInlineOff+4*valSize ||
		unsafe.Offsetof(rxArrBlock[[5]Value, [5]rxStrSlot]{}.strs) != arrInlineOff+5*valSize ||
		unsafe.Offsetof(rxArrBlock[[6]Value, [6]rxStrSlot]{}.strs) != arrInlineOff+6*valSize ||
		unsafe.Offsetof(rxArrBlock[[7]Value, [7]rxStrSlot]{}.strs) != arrInlineOff+7*valSize ||
		unsafe.Offsetof(rxArrBlock[[8]Value, [8]rxStrSlot]{}.strs) != arrInlineOff+8*valSize {
		panic("RegExpLayout: rxArrBlock strs offset mismatch")
	}
	if unsafe.Offsetof(jitRegExpScratch{}.ctx) != 0 {
		panic("RegExpLayout: jitRegExpScratch.ctx must be at offset 0")
	}

	consts = map[string]uint64{
		"objectBits":         objectBits,
		"stringBits":         mathFloatBits(mkTag(KindString, 0)),
		"nullBits":           mathFloatBits(Null.num),
		"undefBits":          mathFloatBits(Undefined.num),
		"trueBits":           mathFloatBits(True.num),
		"falseBits":          mathFloatBits(False.num),
		"numberLimit":        abi.NumberLimit,
		"maxStringLength":    maxStringLength,
		"nativeFastOffset":   uint64(regexp.NativeFastOffset),
		"nativeAnnexOffset":  uint64(regexp.NativeAnnexOffset),
		"nativePoll":         uint64(regexp.NativePoll),
		"nativeFailed":       uint64(regexp.NativeFailed),
		"nativeMatched":      uint64(regexp.NativeMatched),
		"nativeLimit":        uint64(regexp.NativeLimit),
		"nativeGrow":         uint64(regexp.NativeGrow),
		"nativeLit":          uint64(regexp.NativeLit),
		"kindCode":           uint64(regexp.NativeKindCode),
		"kindLitASCII":       uint64(regexp.NativeKindLitASCII),
		"kindClassASCII":     uint64(regexp.NativeKindClassASCII),
		"kindFoldASCII":      uint64(regexp.NativeKindFoldASCII),
		"kindLitNonASCII":    uint64(regexp.NativeKindLitNonASCII),
		"flagGlobal":         uint64(regexp.FlagGlobal),
		"flagSticky":         uint64(regexp.FlagSticky),
		"flagUnicode":        uint64(regexp.FlagUnicode),
		"flagHasIndices":     uint64(regexp.FlagHasIndices),
		"flagUnicodeSets":    uint64(regexp.FlagUnicodeSets),
		"capMax":             jitRegExpCapMax,
		"poolMax":            jitRegExpPoolMax,
		"stackLen":           jitRegExpStackLen,
		"spansMax":           jitRxSpansMax,
		"spansShrink":        jitRxSpansShrink,
		"piecesMax":          jitRxPiecesMax,
		"strRoom0":           jitRxStrRoom0,
		"strRoom1":           jitRxStrRoom1,
		"strRoom2":           jitRxStrRoom2,
		"strRoom3":           jitRxStrRoom3,
		"strRoom4":           jitRxStrRoom4,
		"strRoom5":           jitRxStrRoom5,
		"strClasses":         jitRxStrClasses,
		"refillStr0":         jitRxRefillStr0,
		"arrPoolMax":         jitRxArrPoolMax,
		"refillArr0":         jitRxRefillArr0,
		"refillPrepReplace":  jitRxRefillPrepReplace,
		"refillPrepMatch":    jitRxRefillPrepMatch,
		"refillPrepSubj":     jitRxRefillPrepSubj,
		"refillPrepTv":       jitRxRefillPrepTv,
		"refillGrowSpans":    jitRxRefillGrowSpans,
		"refillGrowReplace":  jitRxRefillGrowReplace,
		"refillShrinkSpans":  jitRxRefillShrinkSpans,
		"refillMatchAlloc":   jitRxRefillMatchAlloc,
		"refillEmptyArr":     jitRxRefillEmptyArr,
		"refillGroupsLayout": jitRxRefillGroupsLayout,
		"refillGrpAlloc":     jitRxRefillGrpAlloc,
		"refillUTF16Slice":   jitRxRefillUTF16Slice,
		"refillPoll":         jitRxRefillPoll,
		"refillTick":         jitRxRefillTick,
		"flagHasInt":         jitRxFlagHasInt,
		"flagStopped":        jitRxFlagStopped,
		"groupsPoolMax":      jitRxGroupsPoolMax,
		"refillGrp0":         jitRxRefillGrp0,
		"matchBlockMax":      matchBlockMax,
		"reuseTableLen":      uint64(len(execReuseTable{}.e)),
		"poolCapacity":       abi.PoolCapacity,
		"offMatchFields":     uint64(unsafe.Offsetof(matchBlock[[1]Value, [1]String]{}.fields)),
		"offMatchInline":     uint64(inlineOff),
		"offArrInline":       uint64(arrInlineOff),
		"goOpArgcShift":      uint64(abi.GoOpArgcShift),
		"offContextGoArgs":   uint64(abi.OffGoArgs),
		"offContextStack":    uint64(abi.OffStack),
		"offContextHost":     uint64(abi.OffHost),
		"offContextLocals":   uint64(abi.OffLocals),
		"offContextStatus":   uint64(abi.OffGoStatus),
		"offContextConsts7":  uint64(unsafe.Offsetof(abi.Context{}.Consts) + 7*8),
	}
	return offsets, sizes, consts
}

func mathFloatBits(f float64) uint64 { return *(*uint64)(unsafe.Pointer(&f)) }
