package nativegen

import "math/bits"

// vm's constants that the handlers test values and states against, by
// vm's names and of vm's types, from vm's layout (loadConsts).

// Kind is a value's kind (vm's Kind), Class an object's class, objFlags
// an object's flags and elemType a typed array's element type.
type (
	Kind     uint8
	Class    uint8
	objFlags uint16
	elemType uint8
)

// A value's words and kinds (8-byte engine-heap NaN boxing).
var (
	tagBase, tagUndefined, tagNull, tagBool, tagUninit uint64
	tagDeletedKey, tagHole, heapRefPrefix              uint64
	objectBits, stringBits, symbolBits, heapBigBits    uint64
	accessorBits, shortBigBase, canonicalNaN           uint64
	mapDeleted, mapIterKeys                            uint64

	// Engine heap header flags & kinds.
	heapColorMask, heapColorYoung, heapFlagLogged, heapFlagCarded uint8
	heapFlagShared                                                uint8
	heapCellOpen                                                  uint16
	heapCardShift                                                 uint8
	heapValueArrayHdrSize, heapObjectHdrSize, heapArrayHdrSize    int32
	heapKindObject, heapKindArray, heapKindValueArray             uint8
	heapKindFlatASCII, heapKindFlatUTF8, heapKindConsString       uint8
	heapKindThinString, heapKindExternString, heapKindSliceString uint8
	heapFlatUTF8DataOffset, heapStringHdrSize                     int32
	strFlagASCII, strFlagBuilding                                 uint16

	KindUndefined, KindNull, KindBool, KindString, KindSymbol, KindObject, KindBigInt Kind
)

// Objects' classes and flags, and typed arrays' element types.
var (
	ClassObject, ClassArray, ClassFunction, ClassDate, ClassTypedArray, ClassCursor, ClassGenerator, ClassProxy, ClassRegExp Class

	objExtensible, objHasExt, objHasData, objHasSparseElements, objSharedElems,
	objPolyProto, objMappedArguments, objArrayLengthWritable, objHTMLDDA, objInlineProps, objElemsWatched objFlags

	shapeDropped               uint8
	maxBlockRoom, sharedGiveUp int32
	typeUndefined, typeObject, typeBoolean, typeNumber,
	typeString, typeSymbol, typeBigInt, typeFunction int32
	rCmpTrue int32

	elemInt8, elemUint8, elemUint8Clamped, elemInt16, elemUint16, elemInt32,
	elemUint32, elemFloat32, elemFloat64, elemBigInt64, elemBigUint64 elemType
)

// Calls, leaves and caches; and the bases of the Runtime's and a
// closureCode's fields the code reads relative to the context's rt and cc.
var (
	elemStrCharCodeAt, elemPush, elemPop int32
	// elemStrAt, elemStrCharAt and elemStrCodePointAt are the elemOps of
	// String.prototype's at, charAt and codePointAt, which with
	// charCodeAt's are four in a row (strIntrinsic).
	elemStrAt, elemStrCharAt, elemStrCodePointAt int32
	elemStrIndexOf, elemStrLastIndexOf           int32
	elemStrIncludes, elemStrStartsWith           int32
	elemStrEndsWith, elemRegExpTest              int32

	nativeFastOffset, rxFlagGlobal, rxFlagSticky int32
	rxKindCode, rxKindLitASCII, rxKindClassASCII int32
	rxKindFoldASCII, rxKindLitNonASCII           int32
	rLitTest, rLitCall, regexpLitCount           int32
	callOpStrUnit, callOpStrSearch               int32
	callOpRegExpTest, callOpStrSearchRe          int32
	callOpArrJoin                                int32

	regCallEnter, regCallThis, regCallObjThis, regCallOut, regCallLeaf, regLeafArg int32
	regCallNative, regCallConstruct, regCallThrough                                int32
	regLeafCode                                                                    int32
	regFrameCall, regFrameEnter, regFrameGenStep, regFrameConstruct, regFrameSuper int32

	// A generator's states.
	genSuspendedYield, genExecuting, genCompleted int32

	// frameBlockSize is how many Go frames a block of the runtime's has,
	// a power of two, and frameBlockShift its log (goFrame).
	frameBlockSize, frameBlockShift int32

	tailCallDepth, linearScanLimit int32
	// maxCacheFills is when a site gives up; fwdApply and fwdCall a
	// forwarder's kinds, and fwdWays its table of its method's reads
	// (vm's fwdSite).
	maxCacheFills, fwdApply, fwdCall, fwdWays int32
	// atomIndexTag bounds an index an atom holds (hasIndexQuick's).
	atomIndexTag int32
	// atomPrototype is the key prototype, and propOddKey the flags of a
	// property that is no plain data property: an accessor, a private
	// name, one deleted or not initialized yet.
	atomPrototype, propOddKey int32
	// propWritable is a writable property's flag, and propTaken that of one
	// whose writes are Go's (vm's propTaken); sharedCacheBits and
	// deepWaysLog size the realm's caches of the reads and the additions
	// of sites that have given up (vm's sharedProp, deepStore).
	propWritable, propTaken      int32
	sharedCacheBits, deepWaysLog uint8
	// propDeleted is a deleted property's flag; slotEmpty an index's
	// empty entry's position, and slotHomeMul and slotHomeShift what
	// makes a key's first entry in it (vm's slotTable).
	propDeleted, slotEmpty, slotHomeShift int32
	slotHomeMul                           uint64
	// atomLength is the key length (arrayLength), and siteOwnNames the mark
	// of a site that reads functions' names (vm's propCache.instanceProto).
	atomLength, siteOwnNames int32
	// siteDerived marks the slot of an instanceof site's constructor that
	// inherits Symbol.hasInstance from past its own prototype.
	siteDerived int32

	hasCacheBits uint8
	hasCacheMul  uint64
	// hasCacheWaysLog is log2 of hasCacheWays, the entries of a set.
	hasCacheWaysLog uint8
	hasCacheWays    int32
	// keySlotMul is keySet's multiplier, and intStringsLen how many
	// integers' strings the runtime keeps (intStrings).
	keySlotMul, intStringsLen uint64
	// keySetShift is how far keySet shifts the hash down to a set of
	// keyAtoms, keyWaysLog log2 of its keyWays entries, and
	// keyAddrShift how far it shifts a string's address down before it
	// multiplies it (keySet).
	keySetShift, keyWaysLog, keyAddrShift uint8

	rtBase, ccBase uint64
	appendLimit    uint64
	appendMax      uint64
)

// The call handler's scratch words (vm's nativeCtx.scratch).
var sE, sWin, sKind, sRC, sArgc, sBase, sTop, sNF, sSaved, sI, sEnd, sV0, sV1, sEnt, sKa, sThisRef, sNewTgt int

// loadConsts sets the constants from the layout being generated from.
func loadConsts() {
	k := lay.konst
	mapDeleted, mapIterKeys = k("mapDeleted"), k("mapIterKeys")
	tagBase, tagUndefined, tagNull = k("tagBase"), k("tagUndefined"), k("tagNull")
	tagBool, tagUninit = k("tagBool"), k("tagUninit")
	tagDeletedKey, tagHole, heapRefPrefix = k("tagDeletedKey"), k("tagHole"), k("heapRefPrefix")
	objectBits, stringBits, symbolBits = k("objectBits"), k("stringBits"), k("symbolBits")
	heapBigBits, accessorBits = k("heapBigBits"), k("accessorBits")
	shortBigBase, canonicalNaN = k("shortBigBase"), k("canonicalNaN")
	heapColorMask, heapColorYoung = uint8(k("heapColorMask")), uint8(k("heapColorYoung"))
	heapFlagLogged, heapFlagCarded = uint8(k("heapFlagLogged")), uint8(k("heapFlagCarded"))
	heapFlagShared = uint8(k("heapFlagShared"))
	heapCellOpen = uint16(k("heapCellOpen"))
	heapCardShift = uint8(k("heapCardShift"))
	heapValueArrayHdrSize = int32(k("heapValueArrayHdrSize"))
	heapObjectHdrSize = int32(k("heapObjectHdrSize"))
	heapArrayHdrSize = int32(k("heapArrayHdrSize"))
	heapKindObject, heapKindArray = uint8(k("heapKindObject")), uint8(k("heapKindArray"))
	heapKindValueArray = uint8(k("heapKindValueArray"))
	heapKindFlatASCII, heapKindFlatUTF8 = uint8(k("heapKindFlatASCII")), uint8(k("heapKindFlatUTF8"))
	heapKindConsString, heapKindThinString = uint8(k("heapKindConsString")), uint8(k("heapKindThinString"))
	heapKindExternString, heapKindSliceString = uint8(k("heapKindExternString")), uint8(k("heapKindSliceString"))
	heapFlatUTF8DataOffset = int32(k("heapFlatUTF8DataOffset"))
	heapStringHdrSize = int32(k("heapStringHdrSize"))
	strFlagASCII = uint16(k("strFlagASCII"))
	strFlagBuilding = uint16(k("strFlagBuilding"))
	for _, c := range []struct {
		p    *Kind
		name string
	}{{&KindUndefined, "KindUndefined"}, {&KindNull, "KindNull"}, {&KindBool, "KindBool"}, {&KindString, "KindString"},
		{&KindSymbol, "KindSymbol"}, {&KindObject, "KindObject"}, {&KindBigInt, "KindBigInt"}} {
		*c.p = Kind(k(c.name))
	}
	for _, c := range []struct {
		p    *Class
		name string
	}{{&ClassObject, "ClassObject"}, {&ClassArray, "ClassArray"}, {&ClassFunction, "ClassFunction"}, {&ClassDate, "ClassDate"}, {&ClassTypedArray, "ClassTypedArray"}, {&ClassCursor, "ClassCursor"},
		{&ClassGenerator, "ClassGenerator"}, {&ClassProxy, "ClassProxy"}, {&ClassRegExp, "ClassRegExp"}} {
		*c.p = Class(k(c.name))
	}
	for _, c := range []struct {
		p    *objFlags
		name string
	}{{&objExtensible, "objExtensible"}, {&objHasExt, "objHasExt"}, {&objHasData, "objHasData"},
		{&objHasSparseElements, "objHasSparseElements"}, {&objSharedElems, "objSharedElems"},
		{&objPolyProto, "objPolyProto"}, {&objMappedArguments, "objMappedArguments"},
		{&objArrayLengthWritable, "objArrayLengthWritable"}, {&objHTMLDDA, "objHTMLDDA"},
		{&objInlineProps, "objInlineProps"}, {&objElemsWatched, "objElemsWatched"}} {
		*c.p = objFlags(k(c.name))
	}
	shapeDropped = uint8(k("shapeDropped"))
	for _, c := range []struct {
		p    *elemType
		name string
	}{{&elemInt8, "elemInt8"}, {&elemUint8, "elemUint8"}, {&elemUint8Clamped, "elemUint8Clamped"},
		{&elemInt16, "elemInt16"}, {&elemUint16, "elemUint16"}, {&elemInt32, "elemInt32"}, {&elemUint32, "elemUint32"},
		{&elemFloat32, "elemFloat32"}, {&elemFloat64, "elemFloat64"}, {&elemBigInt64, "elemBigInt64"},
		{&elemBigUint64, "elemBigUint64"}} {
		*c.p = elemType(k(c.name))
	}
	for _, c := range []struct {
		p    *int32
		name string
	}{{&elemStrCharCodeAt, "elemStrCharCodeAt"}, {&elemPush, "elemPush"}, {&elemPop, "elemPop"},
		{&elemStrAt, "elemStrAt"}, {&elemStrCharAt, "elemStrCharAt"}, {&elemStrCodePointAt, "elemStrCodePointAt"},
		{&elemStrIndexOf, "elemStrIndexOf"}, {&elemStrLastIndexOf, "elemStrLastIndexOf"},
		{&elemStrIncludes, "elemStrIncludes"}, {&elemStrStartsWith, "elemStrStartsWith"},
		{&elemStrEndsWith, "elemStrEndsWith"}, {&elemRegExpTest, "elemRegExpTest"},
		{&nativeFastOffset, "nativeFastOffset"}, {&rxFlagGlobal, "flagGlobal"}, {&rxFlagSticky, "flagSticky"},
		{&rxKindCode, "kindCode"}, {&rxKindLitASCII, "kindLitASCII"}, {&rxKindClassASCII, "kindClassASCII"},
		{&rxKindFoldASCII, "kindFoldASCII"}, {&rxKindLitNonASCII, "kindLitNonASCII"},
		{&rLitTest, "rLitTest"}, {&rLitCall, "rLitCall"}, {&regexpLitCount, "regexpLitCount"},
		{&callOpStrUnit, "callOpStrUnit"}, {&callOpStrSearch, "callOpStrSearch"}, {&callOpRegExpTest, "callOpRegExpTest"},
		{&callOpStrSearchRe, "callOpStrSearchRe"}, {&callOpArrJoin, "callOpArrJoin"},
		{&regCallNative, "regCallNative"},
		{&regCallEnter, "regCallEnter"}, {&regCallThis, "regCallThis"}, {&regCallObjThis, "regCallObjThis"},
		{&regCallOut, "regCallOut"}, {&regCallLeaf, "regCallLeaf"}, {&regLeafArg, "regLeafArg"}, {&regLeafCode, "regLeafCode"},
		{&regFrameCall, "regFrameCall"}, {&regFrameEnter, "regFrameEnter"}, {&regFrameGenStep, "regFrameGenStep"}, {&regFrameConstruct, "regFrameConstruct"}, {&regFrameSuper, "regFrameSuper"}, {&regCallConstruct, "regCallConstruct"}, {&regCallThrough, "regCallThrough"},
		{&genSuspendedYield, "genSuspendedYield"}, {&genExecuting, "genExecuting"},
		{&genCompleted, "genCompleted"},
		{&tailCallDepth, "tailCallDepth"}, {&linearScanLimit, "linearScanLimit"}, {&frameBlockSize, "frameBlockSize"},
		{&maxCacheFills, "maxCacheFills"}, {&fwdApply, "fwdApply"}, {&fwdCall, "fwdCall"}, {&fwdWays, "fwdWays"},
		{&atomIndexTag, "atomIndexTag"}, {&atomPrototype, "atomPrototype"}, {&propOddKey, "propOddKey"},
		{&atomLength, "atomLength"}, {&siteOwnNames, "siteOwnNames"}, {&siteDerived, "siteDerived"}, {&propWritable, "propWritable"}, {&propTaken, "propTaken"},
		{&propDeleted, "propDeleted"}, {&slotEmpty, "slotEmpty"}, {&slotHomeShift, "slotHomeShift"},
		{&maxBlockRoom, "maxBlockRoom"}, {&sharedGiveUp, "sharedGiveUp"},
		{&typeUndefined, "typeUndefined"}, {&typeObject, "typeObject"}, {&typeBoolean, "typeBoolean"},
		{&typeNumber, "typeNumber"}, {&typeString, "typeString"}, {&typeSymbol, "typeSymbol"},
		{&typeBigInt, "typeBigInt"}, {&typeFunction, "typeFunction"}, {&rCmpTrue, "rCmpTrue"}} {
		*c.p = int32(k(c.name))
	}
	slotHomeMul = k("slotHomeMul")
	sharedCacheBits, deepWaysLog = uint8(k("sharedCacheBits")), uint8(k("deepWaysLog"))
	hasCacheBits, hasCacheMul = uint8(k("hasCacheBits")), k("hasCacheMul")
	hasCacheWaysLog = uint8(k("hasCacheWaysLog"))
	hasCacheWays = 1 << hasCacheWaysLog
	keySlotMul, intStringsLen = k("keySlotMul"), k("intStringsLen")
	keySetShift, keyWaysLog = uint8(k("keySetShift")), uint8(k("keyWaysLog"))
	keyAddrShift = uint8(k("keyAddrShift"))
	appendLimit = k("maxStringLength")
	appendMax = k("nativeAppendMax")
	frameBlockShift = int32(bits.TrailingZeros32(uint32(frameBlockSize)))
	rtBase, ccBase = k("rtBase"), k("ccBase")
	for _, c := range []struct {
		p    *int
		name string
	}{{&sE, "sE"}, {&sWin, "sWin"}, {&sKind, "sKind"}, {&sRC, "sRC"}, {&sArgc, "sArgc"}, {&sBase, "sBase"},
		{&sTop, "sTop"}, {&sNF, "sNF"}, {&sSaved, "sSaved"}, {&sI, "sI"}, {&sEnd, "sEnd"}, {&sV0, "sV0"},
		{&sV1, "sV1"}, {&sEnt, "sEnt"}, {&sKa, "sKa"}, {&sThisRef, "sThisRef"}, {&sNewTgt, "sNewTgt"}} {
		*c.p = int(k(c.name))
	}
}
