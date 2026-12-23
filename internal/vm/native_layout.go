//go:build quickjs_nativelayout

package vm

import (
	"math"
	"reflect"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/regexp"
)

// NativeLayout is what the native handlers' generator
// (internal/vm/internal/nativegen) reads of the package's private layout,
// as plain numbers by name: offsets, each field's by "Type.field" (a
// promoted field's too), sizes by type, and the constants the handlers
// test values and states against. Its helper (nativegen/cmd/layout),
// built with the quickjs_nativelayout tag that alone builds this file,
// prints them for the generator, which never imports the package.
//
// It builds on every architecture, with the types it reads
// (native_ctx.go), so that the helper runs on any host: Go lays
// these structs out alike on every 64-bit one, so a 64-bit host's layout
// is amd64's and arm64's (nativegen.ReadLayout). What a host cannot give
// is a build's whose files its own GOOS and GOARCH leave out: the JIT's,
// whose fields the Runtime has only where the JIT is built, which
// jitBuilt says.
// slotEmptyPos is slotEmpty as a slotEntry's position, whose 32 bits the
// layout gives.
var slotEmptyPos int32 = slotEmpty

// nativeLayoutJIT are the JIT's types the generator reads, in a build with
// it (native_layout_jit.go): the bridge's (jit_bridge.go); and
// nativeLayoutJITConsts its constants: the baseline tier's ring's.
var (
	nativeLayoutJIT       []reflect.Type
	nativeLayoutJITConsts map[string]uint64
)

func NativeLayout() (offsets, sizes map[string]uintptr, consts map[string]uint64) {
	offsets, sizes = map[string]uintptr{}, map[string]uintptr{}
	for _, t := range append([]reflect.Type{
		reflect.TypeFor[nativeCtx](),
		reflect.TypeFor[nativeTypedCtx](),
		reflect.TypeFor[nativeTable](),
		reflect.TypeFor[Runtime](),
		reflect.TypeFor[regState](),
		reflect.TypeFor[regCode](),
		reflect.TypeFor[fwdArg](),
		reflect.TypeFor[initCache](),
		reflect.TypeFor[bigSeenMarks](),
		reflect.TypeFor[regTypedCode](),
		reflect.TypeFor[regCallCache](),
		reflect.TypeFor[frame](),
		reflect.TypeFor[thisBinding](),
		reflect.TypeFor[closure](),
		reflect.TypeFor[closureCode](),
		reflect.TypeFor[funcData](),
		reflect.TypeFor[Object](),
		reflect.TypeFor[objectExt](),
		reflect.TypeFor[shape](),
		reflect.TypeFor[propIndex](),
		reflect.TypeFor[propCache](),
		reflect.TypeFor[propPoly](),
		reflect.TypeFor[protoCell](),
		reflect.TypeFor[primEntry](),
		reflect.TypeFor[hasEntry](),
		reflect.TypeFor[String](),
		reflect.TypeFor[strTail](),
		reflect.TypeFor[typedArrayData](),
		reflect.TypeFor[iterObject](),
		reflect.TypeFor[iterState](),
		reflect.TypeFor[mapIterData](),
		reflect.TypeFor[mapCursor](),
		reflect.TypeFor[jsMap](),
		reflect.TypeFor[mapEntry](),
		reflect.TypeFor[forInObject](),
		reflect.TypeFor[forInState](),
		reflect.TypeFor[ordElems](),
		reflect.TypeFor[keyAtom](),
		reflect.TypeFor[Symbol](),
		reflect.TypeFor[propKey](),
		reflect.TypeFor[generatorObject](),
		reflect.TypeFor[generator](),
		reflect.TypeFor[Realm](),
		reflect.TypeFor[upvalue](),
		reflect.TypeFor[regSwitchTable](),
		reflect.TypeFor[bytecode.SwitchCase](),
		reflect.TypeFor[bytecode.Function](),
		reflect.TypeFor[sharedEntry](),
		reflect.TypeFor[deepAdd](),
		reflect.TypeFor[slotTable](),
		reflect.TypeFor[slotEntry](),
		reflect.TypeFor[recentKey](),
		reflect.TypeFor[regexpObject](),
		reflect.TypeFor[regexpData](),
		reflect.TypeFor[regexp.NativeFast](),
		reflect.TypeFor[legacyRegExpStatics](),
		reflect.TypeFor[intrinsics](),
		reflect.TypeFor[regexpLiteral](),
		reflect.TypeFor[bytecode.RegCode](),
		reflect.TypeFor[bytecode.Constant](),
	}, nativeLayoutJIT...) {
		sizes[t.Name()] = t.Size()
		depth := map[string]int{}
		for _, f := range reflect.VisibleFields(t) {
			// A field reached through a pointer has no offset in t.
			off, in, direct := uintptr(0), t, true
			for _, i := range f.Index {
				if in.Kind() != reflect.Struct {
					direct = false
					break
				}
				off += in.Field(i).Offset
				in = in.Field(i).Type
			}
			name := t.Name() + "." + f.Name
			if !direct || f.Name == "_" {
				continue
			}
			if d, ok := depth[name]; ok && d <= len(f.Index) {
				continue
			}
			depth[name] = len(f.Index)
			offsets[name] = off
		}
	}
	consts = map[string]uint64{
		// jitBuilt says the build has the JIT, whose fields the Runtime
		// and a closure's code have in it alone.
		"jitBuilt":    0,
		"mapDeleted":  math.Float64bits(deletedKey.num),
		"mapIterKeys": uint64(mapIterKeys),

		"rtBase": uint64(rtBase),
		"ccBase": uint64(ccBase),

		"tagBase":         tagBase,
		"shortIntBase":    shortIntBase,
		"shortBigBase":    shortBigBase,
		"shortBigLowBits": shortBigLowBits,
		"heapBigBits":     heapBigBits,

		"maxStringLength": maxStringLength,
		"nativeAppendMax": nativeAppendMax,

		"KindUndefined": uint64(KindUndefined),
		"KindNull":      uint64(KindNull),
		"KindBool":      uint64(KindBool),
		"KindString":    uint64(KindString),
		"KindSymbol":    uint64(KindSymbol),
		"KindObject":    uint64(KindObject),
		"KindBigInt":    uint64(KindBigInt),

		"ClassObject":     uint64(ClassObject),
		"ClassArray":      uint64(ClassArray),
		"ClassDate":       uint64(ClassDate),
		"ClassTypedArray": uint64(ClassTypedArray),
		"ClassCursor":     uint64(ClassCursor),
		"ClassGenerator":  uint64(ClassGenerator),

		"genSuspendedYield": uint64(genSuspendedYield),
		"genExecuting":      uint64(genExecuting),
		"genCompleted":      uint64(genCompleted),
		"regFrameGenStep":   uint64(regFrameGenStep),
		"regFrameConstruct": uint64(regFrameConstruct),
		"regFrameSuper":     uint64(regFrameSuper),

		"objExtensible":          uint64(objExtensible),
		"objHasExt":              uint64(objHasExt),
		"objHasData":             uint64(objHasData),
		"objHasSparseElements":   uint64(objHasSparseElements),
		"objSharedElems":         uint64(objSharedElems),
		"objPolyProto":           uint64(objPolyProto),
		"objMappedArguments":     uint64(objMappedArguments),
		"objArrayLengthWritable": uint64(objArrayLengthWritable),
		"objHTMLDDA":             uint64(objHTMLDDA),

		"elemInt8":         uint64(elemInt8),
		"elemUint8":        uint64(elemUint8),
		"elemUint8Clamped": uint64(elemUint8Clamped),
		"elemInt16":        uint64(elemInt16),
		"elemUint16":       uint64(elemUint16),
		"elemInt32":        uint64(elemInt32),
		"elemUint32":       uint64(elemUint32),
		"elemFloat32":      uint64(elemFloat32),
		"elemFloat64":      uint64(elemFloat64),
		"elemBigInt64":     uint64(elemBigInt64),
		"elemBigUint64":    uint64(elemBigUint64),

		"elemStrCharCodeAt":  uint64(elemStrCharCodeAt),
		"elemStrAt":          uint64(elemStrAt),
		"elemStrCharAt":      uint64(elemStrCharAt),
		"elemStrCodePointAt": uint64(elemStrCodePointAt),
		"elemStrIndexOf":     uint64(elemStrIndexOf),
		"elemStrLastIndexOf": uint64(elemStrLastIndexOf),
		"elemStrIncludes":    uint64(elemStrIncludes),
		"elemStrStartsWith":  uint64(elemStrStartsWith),
		"elemStrEndsWith":    uint64(elemStrEndsWith),
		"elemRegExpTest":     uint64(elemRegExpTest),
		"callOpStrUnit":      callOpStrUnit,
		"callOpStrSearch":    callOpStrSearch,
		"callOpRegExpTest":   callOpRegExpTest,
		"callOpStrSearchRe":  callOpStrSearchRegExp,
		"callOpArrJoin":      callOpArrJoin,
		"elemPop":            uint64(elemPop),
		"elemPush":           uint64(elemPush),

		"nativeFastOffset": uint64(regexp.NativeFastOffset),
		"flagGlobal":       uint64(regexp.FlagGlobal),
		"flagSticky":       uint64(regexp.FlagSticky),
		"kindCode":         uint64(regexp.NativeKindCode),
		"kindLitASCII":     uint64(regexp.NativeKindLitASCII),
		"kindClassASCII":   uint64(regexp.NativeKindClassASCII),
		"kindFoldASCII":    uint64(regexp.NativeKindFoldASCII),
		"kindLitNonASCII":  uint64(regexp.NativeKindLitNonASCII),
		"rLitTest":         uint64(bytecode.RLitTest),
		"rLitCall":         uint64(bytecode.RLitCall),
		"regexpLitCount":   uint64(regexpLitCount),

		"regCallEnter":     uint64(regCallEnter),
		"regCallThis":      uint64(regCallThis),
		"regCallObjThis":   uint64(regCallObjThis),
		"regCallNative":    uint64(regCallNative),
		"regCallConstruct": uint64(regCallConstruct),
		"regCallThrough":   uint64(regCallThrough),
		"regCallOut":       uint64(regCallOut),
		"regCallLeaf":      uint64(regCallLeaf),
		"regLeafArg":       uint64(regLeafArg),
		"regLeafCode":      uint64(regLeafCode),
		"regFrameCall":     uint64(regFrameCall),
		"regFrameEnter":    uint64(regFrameEnter),

		"frameBlockSize":  frameBlockSize,
		"tailCallDepth":   uint64(tailCallDepth),
		"linearScanLimit": uint64(linearScanLimit),
		"maxCacheFills":   uint64(maxCacheFills),
		"fwdApply":        uint64(fwdApply),
		"fwdCall":         uint64(fwdCall),
		"fwdWays":         uint64(fwdWays),
		"atomIndexTag":    uint64(atomIndexTag),
		"atomPrototype":   uint64(atomPrototype),
		"atomLength":      uint64(atomLength),
		"propOddKey":      uint64(propAccessor | propPrivate | propDeleted | propUninit),
		"propWritable":    uint64(propWritable),
		"propDeleted":     uint64(propDeleted),
		"slotEmpty":       uint64(uint32(slotEmptyPos)),
		"slotHomeMul":     uint64(slotHomeMul),
		"slotHomeShift":   uint64(slotHomeShift),
		"sharedCacheBits": uint64(sharedCacheBits),
		"deepWaysLog":     uint64(deepWaysLog),
		"ClassProxy":      uint64(ClassProxy),
		"ClassFunction":   uint64(ClassFunction),
		"siteOwnNames":    uint64(siteOwnNames),
		"ClassRegExp":     uint64(ClassRegExp),
		"hasCacheBits":    uint64(hasCacheBits),
		"hasCacheMul":     uint64(hasCacheMul),
		"hasCacheWaysLog": uint64(hasCacheWaysLog),
		"keySlotMul":      keySlotMul,
		"keySetShift":     keySetShift,
		"keyWaysLog":      keyWaysLog,
		"keyAddrShift":    keyAddrShift,
		"intStringsLen":   uint64(len(Runtime{}.intStrings)),

		"sE":     sE,
		"sWin":   sWin,
		"sKind":  sKind,
		"sRC":    sRC,
		"sArgc":  sArgc,
		"sBase":  sBase,
		"sTop":   sTop,
		"sNF":    sNF,
		"sSaved": sSaved,
		"sI":     sI,
		"sEnd":   sEnd,
		"sV0":    sV0,
		"sV1":    sV1,
		"sEnt":   sEnt,
		"sKa":    sKa,
	}
	if jitBuilt {
		consts["jitBuilt"] = 1
	}
	for k, v := range nativeLayoutJITConsts {
		consts[k] = v
	}
	return offsets, sizes, consts
}
