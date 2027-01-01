//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"reflect"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// StringLayout is what internal/vm/internal/stringgen reads of package vm's
// private layout to emit internal/vm/stringroutines' machine code: its
// helper's build (quickjs_nativelayout) for the files, and the package's
// test (TestStringRoutinesLinked) for what a binary's routines must be.
// Nothing else calls it.
func StringLayout() (offsets, sizes map[string]uintptr, consts map[string]uint64) {
	offsets, sizes = map[string]uintptr{}, map[string]uintptr{}
	types := []reflect.Type{
		reflect.TypeFor[abi.Context](),
		reflect.TypeFor[abi.Encoding](),
		reflect.TypeFor[abi.GoCallState](),
		reflect.TypeFor[abi.GoArg](),
		reflect.TypeFor[abi.ObjectPool](),
		reflect.TypeFor[Runtime](),
		reflect.TypeFor[jitState](),
		reflect.TypeFor[jitTestConfig](),
		reflect.TypeFor[jitStringScratch](),
		reflect.TypeFor[Object](),
		reflect.TypeFor[heap.Header](),
		reflect.TypeFor[heap.ObjectHeader](),
		reflect.TypeFor[heap.ArrayHeader](),
		reflect.TypeFor[heap.ExoticHeader](),
		reflect.TypeFor[heap.ValueArrayHeader](),
		reflect.TypeFor[heap.StringHeader](),
		reflect.TypeFor[heap.ConsStringObj](),
		reflect.TypeFor[heap.SliceStringObj](),
		reflect.TypeFor[heap.ExternStringObj](),
		reflect.TypeFor[String](),
		reflect.TypeFor[Value](),
		reflect.TypeFor[concatMemo](),
		reflect.TypeFor[joinRecent](),
		reflect.TypeFor[pairMemo](),
		reflect.TypeFor[pairRecent](),
		reflect.TypeFor[memoGate](),
		reflect.TypeFor[gcYieldState](),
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

	consts = map[string]uint64{
		"stringBits":        heap.TagString,
		"objectBits":        heap.TagObject,
		"undefBits":         uint64(Undefined),
		"nullBits":          uint64(Null),
		"numberLimit":       abi.NumberLimit,
		"classArray":        uint64(ClassArray),
		"objHasSparse":      uint64(objHasSparseElements),
		"objHasExt":         uint64(objHasExt),
		"offObjExt":         uint64(heap.ObjectHdrSize),
		"jitJoinMaxElems":   jitJoinMaxElems,
		"jitJoinMaxBytes":   jitJoinMaxBytes,
		"jitStrRefillJoin":  jitStrRefillJoinAlloc,
		"maxGoArgs":         abi.MaxGoArgs,
		"goOpArgcShift":     abi.GoOpArgcShift,
		"goOpIndexShift":    abi.GoOpIndexShift,
		"substringSlice":    abi.SubstringSlice,
		"substringSubstr":   abi.SubstringSubstr,
		"trueBits":          uint64(True),
		"falseBits":         uint64(False),
		"jitSearchIncludes": jitSearchStrings + 2,
		"indexOfMaxSubject": jitIndexOfMaxSubject,
		"goOpOwned":         abi.GoOpOwned,
		"goOpPrefix":        abi.GoOpPrefix,
		"maxStringLength":   maxStringLength,
		"ropeThreshold":     ropeThreshold,
		"strAppendRopes":    strAppendRopes,
		"strTailLongest":    strTailLongest,
		"strJITBuilderMark": strJITBuilderMark,
		"longJoinPart":      longJoinPart,
		"concatMemoSlots":   concatMemoSlots,
		"concatMemoJudged":  concatMemoJudged,
		"concatMemoOff":     concatMemoOff,
		"pairMemoBits":      pairMemoBits,
		"pairMemoWays":      pairMemoWays,
		"pairMemoAfter":     pairMemoAfter,
		"memoWindow":        memoWindow,
		"memoRate":          memoRate,
		"memoSkip":          memoSkip,
		"memoSalt":          memoSalt,
		"jitStrMaxRoom":     jitStrRoom5,
		"jitStrRefill0":     jitStrRefill0,
		"jitStrRefillRope":  jitStrRefillRope,
		"jitStrRefillSlice": jitStrRefillSlice,
		"jitStrRefillMemo":  jitStrRefillEnsureMemo,
		"jitStrDisableMemo": jitStrRefillDisableMemo,
		"jitStrRefillPair":  jitStrRefillPairMemo,
		"sizeString":        uint64(heap.StringHdrSize),
		"sizePairRecent":    uint64(unsafe.Sizeof(pairRecent{})),
		"offRuntimeYield":   uint64(unsafe.Offsetof(Runtime{}.gcYield) + unsafe.Offsetof(gcYieldState{}.wait)),
		"offRuntimeHook":    uint64(unsafe.Offsetof(Runtime{}.jitTest) + unsafe.Offsetof(jitTestConfig{}.goCallWork)),
		"offCtxMarking":     uint64(unsafe.Offsetof(abi.Context{}.Consts) + 7*8),
		"offMemoRecent":     uint64(unsafe.Offsetof(concatMemo{}.recent)),
		"offMemoRecentGate": uint64(unsafe.Offsetof(concatMemo{}.recentGate)),
		"offRecentRefs":     uint64(unsafe.Offsetof(joinRecent{}.refs)),
		"offRecentLens":     uint64(unsafe.Offsetof(joinRecent{}.lens)),
		"offRecentN":        uint64(unsafe.Offsetof(joinRecent{}.n)),
		"offRecentS":        uint64(unsafe.Offsetof(joinRecent{}.s)),
		"offPairGate":       uint64(unsafe.Offsetof(pairMemo{}.gate)),
		"offPairRecentGate": uint64(unsafe.Offsetof(pairMemo{}.recentGate)),
	}
	return offsets, sizes, consts
}
