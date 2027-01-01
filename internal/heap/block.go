package heap

import (
	"math/bits"
	"unsafe"
)

const (
	// BlockHeaderSize is the fixed header reserved at offset 0 of every 32 KiB
	// Immix block (256-byte line-mark bytemap + metadata, padded to 512 bytes).
	BlockHeaderSize = 512

	// MaxBlockPayload is the maximum usable contiguous payload in a fresh 32 KiB
	// Immix block after the 512-byte header (252 lines of 128 B = 32,256 B).
	MaxBlockPayload = BlockSize - BlockHeaderSize

	// A block is marked by lines of 128 bytes; the first ones are its header's.
	LineShift     = 7
	LineSize      = 1 << LineShift
	LinesPerBlock = BlockSize / LineSize // 256
	firstLine     = BlockHeaderSize / LineSize
)

type blockState uint8

const (
	blockFree blockState = iota
	blockRecyclable
	blockFull
)

// blockHeader sits at offset 0 of every 32 KiB-aligned Immix block (512 bytes,
// zero Go pointers). addr &^ BlockMask yields *blockHeader in one instruction.
type blockHeader struct {
	_         [0]func()
	lineMarks [LinesPerBlock]byte // offset 0..255: 1 byte per line
	_         uint32
	usedLines uint16 // offset 260..261
	state     uint8  // offset 262
	_pad      [BlockHeaderSize - LinesPerBlock - 7]byte
}

var _ [BlockHeaderSize]byte = [unsafe.Sizeof(blockHeader{})]byte{}

// hole represents a contiguous run of unmarked lines inside a recyclable block.
type hole struct {
	start uintptr // absolute address
	end   uintptr // absolute exclusive end address
}

// blockMeta is the Go-side bookkeeping for one 32 KiB Immix block.
type blockMeta struct {
	chunk       *cageChunk
	idx         uint32
	baseAddr    uintptr // of which ptr and hdr are made: no pointer into it is kept
	state       blockState
	markedLines int
	usedSinceGC bool
	inOverflow  bool
	fenced      bool // it is free, and unreadable (fences)
	given       bool // it is free, and its pages have gone back to the system (GiveFree)
	holes       []hole
	holeBuf     [8]hole
}

// ptr is where the block's memory begins, made of its address by the load of a pointer.
func (b *blockMeta) ptr() unsafe.Pointer { return *(*unsafe.Pointer)(unsafe.Pointer(&b.baseAddr)) }

func (b *blockMeta) hdr() *blockHeader { return (*blockHeader)(b.ptr()) }

func (b *blockMeta) clearLineMarks() {
	clear(b.hdr().lineMarks[:])
	b.hdr().usedLines = 0
}

// nextLine is the first line from l on whose bit in used is set, or, with flip
// all ones, is not: past the last word's if there is none.
func nextLine(used *[LinesPerBlock/64 + 1]uint64, l int, flip uint64) int {
	i := l >> 6
	w := (used[i] ^ flip) &^ (1<<(l&63) - 1)
	for w == 0 {
		if i++; i == len(used) {
			return i << 6
		}
		w = used[i] ^ flip
	}
	return i<<6 + bits.TrailingZeros64(w)
}

// sweepLines scans the block's line-mark bytemap and rebuilds its free holes.
// Returns (markedLines, totalFreeBytes). If poison is true, overwrites every
// unmarked line with poisonWord.
func (b *blockMeta) sweepLines(poison bool) (markedLines int, freeBytes uint64) {
	if cap(b.holes) == 0 {
		b.holes = b.holeBuf[:0]
	} else {
		b.holes = b.holes[:0]
	}

	inHole := false
	holeStartLine := 0
	marks := &b.hdr().lineMarks

	// The exact sweep of a heap that poisons nothing goes by a bit for each line:
	// most of the blocks that a minor collection sweeps have been filled in the
	// holes they had, and are marked in patches of a few lines.
	if !poison {
		var used [LinesPerBlock/64 + 1]uint64
		for l := 0; l < LinesPerBlock; l += 8 {
			w := *(*uint64)(unsafe.Pointer(&marks[l]))
			if BigEndian {
				w = bits.ReverseBytes64(w)
			}
			used[l>>6] |= w & 0x0101010101010101 * 0x0102040810204080 >> 56 << (l & 63) // a marked line's byte has bit 0
		}
		used[0] |= 1<<firstLine - 1
		used[LinesPerBlock>>6] = ^uint64(0)
		free := 0
		for l := firstLine; ; {
			from := nextLine(&used, l, ^uint64(0))
			if from >= LinesPerBlock {
				break
			}
			l = min(nextLine(&used, from, 0), LinesPerBlock)
			b.holes = append(b.holes, hole{start: b.baseAddr + uintptr(from)*LineSize, end: b.baseAddr + uintptr(l)*LineSize})
			free += l - from
		}
		markedLines = LinesPerBlock - firstLine - free
		b.hdr().usedLines = uint16(markedLines)
		switch {
		case markedLines == 0:
			b.state = blockFree
		case len(b.holes) > 0:
			b.state = blockRecyclable
		default:
			b.state = blockFull
		}
		b.hdr().state = uint8(b.state)
		return markedLines, uint64(free) * LineSize
	}

	for l := firstLine; l < LinesPerBlock; l++ {
		if marks[l] != 0 {
			markedLines++
			if inHole {
				// Close hole ending at line l.
				start := b.baseAddr + uintptr(holeStartLine)*LineSize
				end := b.baseAddr + uintptr(l)*LineSize
				b.holes = append(b.holes, hole{start: start, end: end})
				freeBytes += uint64(end - start)
				inHole = false
			}
			continue
		}
		if poison {
			poisonRegion(unsafe.Add(b.ptr(), uintptr(l)*LineSize), LineSize)
		}
		if !inHole {
			inHole = true
			holeStartLine = l
		}
	}
	if inHole {
		start := b.baseAddr + uintptr(holeStartLine)*LineSize
		end := b.baseAddr + uintptr(LinesPerBlock)*LineSize
		b.holes = append(b.holes, hole{start: start, end: end})
		freeBytes += uint64(end - start)
	}

	b.hdr().usedLines = uint16(markedLines)
	switch {
	case markedLines == 0:
		b.state = blockFree
	case len(b.holes) > 0:
		b.state = blockRecyclable
	default:
		b.state = blockFull
	}
	b.hdr().state = uint8(b.state)
	return markedLines, freeBytes
}

// Poison fills swept holes when Stress or Poison is enabled. Read as a header
// its second byte (0xB0) has bits 0..1 == 0 (ColorYoung), so that poisoned
// memory never forges an old or immortal mark color, and its first one is no
// kind of string. Which bytes of the word those are is the machine's byte order.
const (
	poisonLittle uint64 = 0xDEAD_B00F_DEAD_B00F
	poisonBig    uint64 = 0xDEB0_0FAD_DEB0_0FAD
)

func poisonWord() uint64 {
	if BigEndian {
		return poisonBig
	}
	return poisonLittle
}

func poisonRegion(ptr unsafe.Pointer, n uintptr) {
	words := unsafe.Slice((*uint64)(ptr), n/8)
	for i := range words {
		words[i] = poisonWord()
	}
}

func zeroRegion(ptr unsafe.Pointer, n uintptr) {
	clear(unsafe.Slice((*byte)(ptr), n))
}
