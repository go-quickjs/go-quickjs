package heap

import (
	"slices"
	"sync"
	"unicode/utf8"
	"unsafe"
)

// String flags stored in byte 2 (Header.Aux16 low byte) of every string header.
const (
	StrFlagASCII     uint16 = 1 << 0
	StrFlagEndsHigh  uint16 = 1 << 1
	StrFlagStartsLow uint16 = 1 << 2
	StrFlagBuilding  uint16 = 1 << 3
	StrFlagPrefix    uint16 = 1 << 4
	StrFlagTailed    uint16 = 1 << 5
	StrFlagNearRead1 uint16 = 1 << 8
	StrFlagNearRead2 uint16 = 1 << 9
)

// typeofNames is what typeof answers, in the order the JIT's code has them in
// (ssa.TypeofUndefined and those after it).
var typeofNames = [...]string{
	"undefined", "object", "boolean", "number",
	"string", "symbol", "bigint", "function",
}

// Immortals holds the Refs of all process-wide immortal heap objects.
// On 64-bit targets every cage maps an identical read-only copy at
// ImmortalOffset, so these Refs are identical constants across all runtimes.
// On 32-bit targets one read-only mapping is shared across the process and
// these fields are populated once at first runtime creation.
type Immortals struct {
	EmptyString              Ref
	Chars                    [256]Ref
	Typeof                   [len(typeofNames)]Ref
	HostSlotSymbol           Ref
	HostModuleCompilerSymbol Ref
	AbsentHolder             Ref
}

var immortalState struct {
	once       sync.Once
	err        error
	image      []byte // template bytes for 64-bit cages
	commitSize uint64 // page-aligned size of the immortal mapping
	mem32      []byte // single process-wide read-only mapping on 32-bit
	refs       Immortals
}

func ensureImmortals() {
	if is64Bit == 1 {
		initImmortal64()
	} else {
		_ = initImmortal32()
	}
}

// ImmortalRefs returns the initialized immortal object Refs (identical across
// all runtimes on both 64-bit and 32-bit), which nobody writes: where they
// are, not a copy, which is a kilobyte.
func (h *Heap) ImmortalRefs() *Immortals {
	return &immortalState.refs
}

// isImmortal reports whether ref is of one of the process's immortal objects.
func isImmortal(ref Ref) bool {
	if is64Bit == 1 {
		return uint64(ref)<<refShift < HeapStartOffset
	}
	mem := immortalState.mem32
	return len(mem) != 0 && uintptr(ref)-sliceBase(mem) < uintptr(len(mem))
}

// immortalAt reports whether one of the process's immortal objects begins at
// ref.
func immortalAt(ref Ref) bool {
	if !isImmortal(ref) {
		return false
	}
	r := &immortalState.refs
	switch ref {
	case r.EmptyString, r.HostSlotSymbol, r.HostModuleCompilerSymbol, r.AbsentHolder:
		return true
	}
	return slices.Contains(r.Chars[:], ref) || slices.Contains(r.Typeof[:], ref)
}

// ImmortalEmptyString returns the process-wide immortal Ref for "".
func ImmortalEmptyString() Ref {
	ensureImmortals()
	return immortalState.refs.EmptyString
}

// ImmortalTypeof returns the process-wide immortal Ref for typeof result idx.
func ImmortalTypeof(idx int) Ref {
	ensureImmortals()
	return immortalState.refs.Typeof[idx]
}

// hashStringFNV1a computes a non-zero 32-bit FNV-1a hash for a string's bytes.
func hashStringFNV1a(b []byte) uint32 {
	var h uint32 = 2166136261
	for _, c := range b {
		h ^= uint32(c)
		h *= 16777619
	}
	if h == 0 {
		h = 1
	}
	return h
}

// buildImmortalImage writes all immortal objects into dst, computing internal
// Refs via refAt(offset).
func buildImmortalImage(dst []byte, refAt func(off uint64) Ref) (used uint64, refs Immortals) {
	var off uint64
	alloc := func(sz uint64) (Ref, unsafe.Pointer) {
		sz = alignUp64(sz, 8)
		r := refAt(off)
		p := unsafe.Pointer(&dst[off])
		off += sz
		return r, p
	}
	writeFlatASCII := func(s string) Ref {
		r, p := alloc(uint64(StringHdrSize) + uint64(len(s)))
		sh := (*StringHeader)(p)
		sh.Kind = KindFlatASCIIString
		sh.Flags = ColorImmortal | FlagLogged
		sh.Aux16 = StrFlagASCII
		sh.Aux32 = hashStringFNV1a([]byte(s))
		sh.Length = uint32(len(s))
		sh.ByteLen = uint32(len(s))
		if len(s) > 0 {
			copy(unsafe.Slice((*byte)(unsafe.Add(p, StringHdrSize)), len(s)), s)
		}
		return r
	}

	// 1. Empty string "".
	refs.EmptyString = writeFlatASCII("")

	// 2. 128 ASCII 1-character strings (0x00..0x7F).
	var b1 [1]byte
	for i := 0; i < 128; i++ {
		b1[0] = byte(i)
		refs.Chars[i] = writeFlatASCII(string(b1[:]))
	}

	// 3. 128 Latin-1 non-ASCII 1-character strings (0x80..0xFF), each with its
	// pre-built 1-unit UTF-16 RawArray.
	var utf8Buf [4]byte
	for i := 128; i < 256; i++ {
		n := utf8.EncodeRune(utf8Buf[:], rune(i))
		unitsRef, unitsPtr := alloc(uint64(RawArrayHdrSize) + 2)
		uh := (*RawArrayHeader)(unitsPtr)
		uh.Kind = KindRawArray
		uh.Flags = ColorImmortal | FlagLogged
		uh.ByteCap = 2
		uh.ByteLen = 2
		*(*uint16)(unsafe.Add(unitsPtr, RawArrayHdrSize)) = uint16(i)

		strRef, strPtr := alloc(uint64(FlatUTF8DataOffset) + uint64(n))
		sh := (*StringHeader)(strPtr)
		sh.Kind = KindFlatUTF8String
		sh.Flags = ColorImmortal | FlagLogged
		sh.Aux16 = 0
		sh.Aux32 = hashStringFNV1a(utf8Buf[:n])
		sh.Length = 1
		sh.ByteLen = uint32(n)
		*(*Ref)(unsafe.Add(strPtr, StringHdrSize)) = unitsRef
		copy(unsafe.Slice((*byte)(unsafe.Add(strPtr, FlatUTF8DataOffset)), n), utf8Buf[:n])
		refs.Chars[i] = strRef
	}

	// 4. 8 typeof strings.
	for i, name := range typeofNames {
		refs.Typeof[i] = writeFlatASCII(name)
	}

	// 5. Two process-wide symbols (hostSlotSymbol, hostModuleCompilerSymbol).
	writeSymbol := func(id uint32) Ref {
		r, p := alloc(16)
		hdr := (*Header)(p)
		hdr.Kind = KindSymbol
		hdr.Flags = ColorImmortal | FlagLogged
		hdr.Aux32 = id
		return r
	}
	refs.HostSlotSymbol = writeSymbol(1)
	refs.HostModuleCompilerSymbol = writeSymbol(2)

	// 6. absentHolder (empty immutable Object sentinel used by caches).
	absRef, absPtr := alloc(ObjectHdrSize)
	oh := (*ObjectHeader)(absPtr)
	oh.Kind = KindObject
	oh.Flags = ColorImmortal | FlagLogged
	oh.Vals = RefNull
	oh.InlineCap = 0
	oh.Valn = 0
	refs.AbsentHolder = absRef

	return off, refs
}

func initImmortal64() {
	immortalState.once.Do(func() {
		page := osPageSize
		if page < 4096 {
			page = 4096
		}
		// 32 KiB buffer holds the entire immortal image (< 12 KiB).
		buf := make([]byte, BlockSize)
		used, refs := buildImmortalImage(buf, func(off uint64) Ref {
			return Ref((ImmortalOffset + off) >> refShift)
		})
		commitSize := alignUp64(used, page)
		immortalState.image = buf[:used]
		immortalState.commitSize = commitSize
		immortalState.refs = refs
	})
}

func (c *cage) installImmortal64() error {
	initImmortal64()
	if immortalState.commitSize > HeapStartOffset-ImmortalOffset {
		return ErrMemoryLimit
	}
	dst := c.mem[ImmortalOffset : ImmortalOffset+immortalState.commitSize]
	if err := c.hooks.commit(dst); err != nil {
		return err
	}
	copy(dst, immortalState.image)
	if err := c.hooks.protectReadOnly(dst); err != nil {
		return err
	}
	return nil
}

func initImmortal32() error {
	immortalState.once.Do(func() {
		page := osPageSize
		if page < 4096 {
			page = 4096
		}
		size := alignUp64(BlockSize/2, page) // 16 KiB (or 1 OS page)
		// Never given back: a runtime whose host keeps its values has references there.
		mem, err := osMapChunk(size)
		if err != nil {
			immortalState.err = err
			return
		}
		base := sliceBase(mem)
		_, refs := buildImmortalImage(mem, func(off uint64) Ref {
			return Ref(base + uintptr(off))
		})
		if err := osProtectReadOnly(mem); err != nil {
			mem = nil
			osSystem.Give(base, size)
			immortalState.err = err
			return
		}
		immortalState.mem32 = mem
		immortalState.commitSize = size
		immortalState.refs = refs
	})
	return immortalState.err
}
