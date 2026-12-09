//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package regexp

import "unsafe"

// NativeKind classifies how an ASCII match of a compiled pattern is
// dispatched from external native glue routines.
const (
	NativeKindCode        uint8 = iota // compiled pattern native code (ASCIICode / WideCode)
	NativeKindLitASCII                 // litOnly with ASCII bytes (non-sticky)
	NativeKindClassASCII               // classOnly with 128-bit ASCII bitmap
	NativeKindFoldASCII                // foldLit with ASCII lowercase bytes (non-sticky)
	NativeKindLitNonASCII              // litOnly with non-ASCII unit (always misses ASCII, non-sticky)
)

// NativeFast holds the immutable summary and compiled entry points of a
// pattern's core that native glue routines read without crossing into Go.
// Its pointer fields address immutable slices owned by core.prog.
type NativeFast struct {
	Flags       uint32
	GroupCount  int32
	Kind        uint8
	HasNamed    uint8
	HasReqLit   uint8 // 0=none, 1=ASCII required literal, 2=non-ASCII required literal
	Anchored    uint8 // 0=no, 1=anchored (no first), 2=anchored with ClassBits first set
	NeverFailsA uint8 // NeverFails(true)
	NeverFailsW uint8 // NeverFails(false)
	TrimTail    uint8 // 1 if trimTailOf(prog, sticky) matches (e.g. /^\s+|\s+$/g)
	TrimMin     uint8 // trimTail.min (0..255)

	// Literal bytes for NativeKindLitASCII / NativeKindFoldASCII, or
	// UTF-16 code units (*uint16) for NativeKindLitNonASCII.
	LitPtr         unsafe.Pointer
	LitLen         int64
	LitRare        int32
	ClassASCIIOnly uint8 // 1 if NativeKindClassASCII matches only units < 128 (non-unicode)
	_              [3]byte

	// Required literal bytes for HasReqLit == 1, or UTF-16 code units
	// (*uint16) for HasReqLit == 2.
	ReqLitPtr    unsafe.Pointer
	ReqLitLen    int64
	ReqLitRare   int32
	ReqLitMinOff int32

	// 128-bit ASCII character bitmap: prog.asciiClasses[0] for
	// NativeKindClassASCII, or prog.first.ascii for Anchored == 2.
	ClassBits [2]uint64
	// 128-bit ASCII bitmap for TrimTail == 1 (prog.asciiClasses[tail.cls]).
	TrimBits [2]uint64

	// Compiled pattern native code entry addresses and stack push bounds
	// (populated when nativeTick places code).
	ASCIICode    uintptr
	WideCode     uintptr
	ASCIIMaxPush int32
	WideMaxPush  int32
	Counters     int32
	EmptyChecks  int32

	// Prevent a compiler-generated equality function.
	_ [0]func()
}

// NativeFastOffset is the byte offset of core.fast from a core pointer
// (the pointer stored at offset 0 of a Regexp).
const NativeFastOffset = unsafe.Offsetof(core{}.fast)

// NativeAnnexOffset is the byte offset of core.annex from a core pointer.
const NativeAnnexOffset = unsafe.Offsetof(core{}.annex)

// NativeFast returns the pattern's read-only fast descriptor.
func (re *Regexp) NativeFast() *NativeFast { return &re.core.fast }

// setNativeCode publishes a placed pattern native code entry point on c.fast.
func (c *core) setNativeCode(wide bool, base uintptr, maxPush int32) {
	if wide {
		c.fast.WideCode = base
		c.fast.WideMaxPush = maxPush
	} else {
		c.fast.ASCIICode = base
		c.fast.ASCIIMaxPush = maxPush
	}
}

// initNativeFast populates c.fast from c.prog, c.flags, c.groupCount, and
// c.groupNames once when the pattern is compiled.
func (c *core) initNativeFast() {
	p := c.prog
	f := &c.fast
	f.Flags = uint32(c.flags)
	f.GroupCount = int32(c.groupCount)
	if len(c.groupNames) > 0 {
		f.HasNamed = 1
	}
	f.Counters = int32(p.counters)
	f.EmptyChecks = int32(p.emptyChecks)

	re := Regexp{core: c}
	if re.NeverFails(true) {
		f.NeverFailsA = 1
	}
	if re.NeverFails(false) {
		f.NeverFailsW = 1
	}

	switch {
	case p.classOnly:
		f.Kind = NativeKindClassASCII
		f.ClassBits = p.asciiClasses[0]
		if c.flags&(FlagUnicode|FlagUnicodeSets) == 0 && len(p.classes) > 0 && p.classes[0] != nil {
			cls := p.classes[0]
			if !cls.negated && !cls.wordComplement {
				asciiOnly := true
				for _, rg := range cls.ranges {
					if rg.hi >= 0x80 {
						asciiOnly = false
						break
					}
				}
				if asciiOnly {
					f.ClassASCIIOnly = 1
				}
			}
		}
	case p.litOnly != nil:
		if p.litOnly.isASCII {
			f.Kind = NativeKindLitASCII
			if len(p.litOnly.ascii) > 0 {
				f.LitPtr = unsafe.Pointer(unsafe.StringData(p.litOnly.ascii))
				f.LitLen = int64(len(p.litOnly.ascii))
				f.LitRare = int32(p.litOnly.rare)
			}
		} else {
			f.Kind = NativeKindLitNonASCII
			if len(p.litOnly.units) > 0 {
				f.LitPtr = unsafe.Pointer(unsafe.SliceData(p.litOnly.units))
				f.LitLen = int64(len(p.litOnly.units))
				f.LitRare = int32(p.litOnly.rare)
			}
		}
	case p.foldLit != nil && p.foldLit.isASCII && len(p.foldLit.ascii) > 0:
		f.Kind = NativeKindFoldASCII
		f.LitPtr = unsafe.Pointer(unsafe.StringData(p.foldLit.ascii))
		f.LitLen = int64(len(p.foldLit.ascii))
		f.LitRare = int32(p.foldLit.rare)
	default:
		f.Kind = NativeKindCode
	}

	if p.anchored {
		if p.first != nil && f.Kind != NativeKindClassASCII {
			f.Anchored = 2
			f.ClassBits = p.first.ascii
		} else {
			f.Anchored = 1
		}
	}

	if p.lit != nil {
		if p.lit.isASCII && len(p.lit.ascii) > 0 {
			f.HasReqLit = 1
			f.ReqLitPtr = unsafe.Pointer(unsafe.StringData(p.lit.ascii))
			f.ReqLitLen = int64(len(p.lit.ascii))
			f.ReqLitRare = int32(p.lit.rare)
			f.ReqLitMinOff = int32(p.lit.minOff)
		} else if !p.lit.isASCII && len(p.lit.units) > 0 {
			f.HasReqLit = 2
			f.ReqLitPtr = unsafe.Pointer(unsafe.SliceData(p.lit.units))
			f.ReqLitLen = int64(len(p.lit.units))
			f.ReqLitRare = int32(p.lit.rare)
			f.ReqLitMinOff = int32(p.lit.minOff)
		}
	}

	if tail := trimTailOf[struct{}](p, c.flags&FlagSticky != 0); tail.ok && tail.min >= 0 && tail.min <= 255 {
		f.TrimTail = 1
		f.TrimMin = uint8(tail.min)
		f.TrimBits = tail.classes[tail.cls]
	}
}
