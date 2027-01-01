package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// nativeRecord is what native compares of a line of v8bench's -jitcode.
type nativeRecord struct {
	Seq          int
	Name, Script string
	Line         int
	Arch         string
	Text         int
	Bytes        []byte
	Marks        json.RawMessage
	Listing      string
	Spills       int
	States       string
	// Data are the offsets of the call markers among the instructions
	// (mir.Code's Data).
	Data []int
	// Self is the VM's id of the code (mir.Code's Self), 0 in a file
	// written before it was recorded.
	Self uint64
}

// compareNative compares two -jitheld runs' files compile by compile, and
// says how many compiles were the same and where the first that was not
// parted. Their code is the same if it is the same but for addresses: the
// words amd64 loads an address from, and the moves arm64 builds one with,
// whose number varies with the address.
func compareNative(a, b string, w io.Writer, prep func(*nativeRecord)) (same bool, err error) {
	x, err := os.Open(a)
	if err != nil {
		return false, err
	}
	defer x.Close()
	y, err := os.Open(b)
	if err != nil {
		return false, err
	}
	defer y.Close()
	dx, dy := json.NewDecoder(bufio.NewReader(x)), json.NewDecoder(bufio.NewReader(y))
	var compiles, exact, addresses, moved, refused, code int
	for {
		var p, q nativeRecord
		ex, ey := dx.Decode(&p), dy.Decode(&q)
		if ex == io.EOF && ey == io.EOF {
			break
		}
		if ex == io.EOF || ey == io.EOF {
			fmt.Fprintf(w, "one run ends at %d compiles: the runs did not compile the same\n", compiles)
			return false, nil
		}
		if ex != nil {
			return false, fmt.Errorf("%s: %w", a, ex)
		}
		if ey != nil {
			return false, fmt.Errorf("%s: %w", b, ey)
		}
		if prep != nil {
			prep(&p)
			prep(&q)
		}
		compiles++
		code += len(p.Bytes)
		if len(p.Bytes) == 0 {
			refused++
		}
		if why := differs(&p, &q); why != "" {
			fmt.Fprintf(w, "compile %d, %s line %d of %s %s: %s\n", p.Seq, p.Name, p.Line, p.Script, p.Arch, why)
			fmt.Fprintf(w, "%d compiles the same before it\n", compiles-1)
			return false, nil
		}
		switch {
		case bytes.Equal(p.Bytes, q.Bytes):
			exact++
		case len(p.Bytes) == len(q.Bytes):
			addresses++
		default:
			moved++
		}
	}
	if compiles == 0 {
		return false, errNoCompile
	}
	fmt.Fprintf(w, "same code: %d compiles, %d bytes, %d exactly, %d but for addresses, %d but for arm64's length of them, %d with no code\n",
		compiles, code, exact, addresses, moved, refused)
	return true, nil
}

// errNoCompile is what two files with no compile in them compare as: runs without -jit, or
// that were cut off, have shown nothing of the code.
var errNoCompile = errors.New("neither file has a compile: nothing was compared")

// anyListed is how many of the compiles that differ native -any lists,
// the first so many met, or all of them where it is negative (-all).
var anyListed = 5

// compareNativeAnyOrder is compareNative for runs that made their compiles
// in different orders, as a program whose work depends on Math.random
// does: the nth compile of a function in one run is compared with the
// nth in the other, and a compile only one run made is counted.
func compareNativeAnyOrder(a, b string, w io.Writer, prep func(*nativeRecord)) (same bool, err error) {
	load := func(path string) (map[string][]nativeRecord, error) {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		m := map[string][]nativeRecord{}
		for d := json.NewDecoder(bufio.NewReader(f)); ; {
			var r nativeRecord
			if err := d.Decode(&r); err == io.EOF {
				return m, nil
			} else if err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
			if prep != nil {
				prep(&r)
			}
			k := fmt.Sprint(r.Arch, " ", r.Script, " ", r.Line, " ", r.Name)
			m[k] = append(m[k], r)
		}
	}
	x, err := load(a)
	if err != nil {
		return false, err
	}
	y, err := load(b)
	if err != nil {
		return false, err
	}
	if len(x) == 0 && len(y) == 0 {
		return false, errNoCompile
	}
	var equal, parted, alone int
	for k, l := range x {
		o := y[k]
		alone += max(len(l), len(o)) - min(len(l), len(o))
		for i := range min(len(l), len(o)) {
			if why := differs(&l[i], &o[i]); why != "" {
				parted++
				if anyListed < 0 || parted <= anyListed {
					fmt.Fprintf(w, "compile %d of %s: %s\n", i, k, why)
				}
				continue
			}
			equal++
		}
	}
	for k, o := range y {
		if _, ok := x[k]; !ok {
			alone += len(o)
		}
	}
	fmt.Fprintf(w, "%d compiles the same, %d not, %d made by one run alone\n", equal, parted, alone)
	return parted == 0 && alone == 0, nil
}

var hexNumber = regexp.MustCompile(`0x[0-9a-f]{6,}`)

// valueName is an SSA value's name in a listing or a mark: v and its ID.
var valueName = regexp.MustCompile(`\bv([0-9]+)\b`)

// renumber names r's SSA values, in its listing and its marks, by their
// rank among the IDs its listing names, so that two builds numbering the
// same values apart compare as the same -- one that numbers only the
// values Optimize leaves, densely in their order, against one that keeps
// every ID it made. A name the listing does not have becomes v? and its
// ID, which compares equal only to the same.
func renumber(r *nativeRecord) {
	var ids []int
	for _, m := range valueName.FindAllStringSubmatch(r.Listing, -1) {
		id, _ := strconv.Atoi(m[1])
		ids = append(ids, id)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	name := func(b []byte) []byte {
		id, _ := strconv.Atoi(string(b[1:]))
		if k, ok := slices.BinarySearch(ids, id); ok {
			return []byte("v" + strconv.Itoa(k))
		}
		return []byte("v?" + string(b[1:]))
	}
	r.Listing = string(valueName.ReplaceAllFunc([]byte(r.Listing), name))
	r.Marks = valueName.ReplaceAllFunc(r.Marks, name)
}

// differs says how two records of one compile differ, or nothing.
func differs(p, q *nativeRecord) string {
	if p.Name != q.Name || p.Line != q.Line || p.Script != q.Script || p.Arch != q.Arch {
		return fmt.Sprintf("the other run compiled %s %s line %d: the runs did not compile the same", q.Arch, q.Name, q.Line)
	}
	if p.Arch == "arm64" {
		// arm64's markers are compared by the item they are, not by
		// their offset, which the addresses' loads before them move
		// (a64Parse).
		if len(p.Data) != len(q.Data) {
			return fmt.Sprintf("%d call markers, against %d", len(p.Data), len(q.Data))
		}
	} else if !slices.Equal(p.Data, q.Data) {
		return "its call markers are laid elsewhere"
	}
	a, b, why := maskMarkers(p.Bytes, q.Bytes, p.Data, q.Data, p.Arch)
	if why != "" {
		return why
	}
	id := selfIDs(p.Self, q.Self)
	if p.Arch == "arm64" {
		if !a64SameItems(a, b, p.Text, q.Text, p.Data, q.Data) {
			return "its call markers are laid elsewhere"
		}
		// A different length, and every offset the description has, can
		// be the addresses' doing (a64Parse): the descriptions are compared
		// where each item is as long in both, whatever the code's length
		// -- loads of different lengths can add up to the same.
		if p.States != q.States && a64SameLayout(a, b, p.Text, q.Text) {
			return "what its calls and exits are described by differs"
		}
		if x, y := hexNumber.ReplaceAllString(p.Listing, "0x"), hexNumber.ReplaceAllString(q.Listing, "0x"); x != y {
			return "the SSA listing or error differs"
		}
		return differsARM64(a, b, p.Text, q.Text, id)
	}
	switch {
	case p.Text != q.Text:
		return fmt.Sprintf("%d bytes of instructions, against %d", p.Text, q.Text)
	case p.Spills != q.Spills:
		return fmt.Sprintf("%d values spilled, against %d", p.Spills, q.Spills)
	case !bytes.Equal(p.Marks, q.Marks):
		return "the marks differ"
	case p.States != q.States:
		return "what its calls and exits are described by differs"
	}
	if x, y := hexNumber.ReplaceAllString(p.Listing, "0x"), hexNumber.ReplaceAllString(q.Listing, "0x"); x != y {
		return "the SSA listing differs"
	}
	return differsAMD64(a, b, p.Text, id)
}

// maskMarkers is a and b, two builds' code with their call markers at
// offsets data (mir.Code's Data) -- and a linked marker's call's
// description, an address, before it -- with each made no-ops in both,
// once each marker names the same call in both: the code's id a marker
// holds is the runtime's, which numbers its codes as they come and go
// (abi.CallMarker), and is compared as the binary's statics are, not at
// all. The no-ops keep arm64's items whole (a64Parse). dataA and dataB are
// the markers' offsets in a and in b, the same on amd64, the same items on
// arm64 (a64SameItems).
func maskMarkers(a, b []byte, dataA, dataB []int, arch string) ([]byte, []byte, string) {
	if len(dataA) == 0 {
		return a, b, ""
	}
	a, b = slices.Clone(a), slices.Clone(b)
	for k, o := range dataA {
		u := dataB[k]
		if o < 0 || u < 0 || o+abi.CallMarkerSize > len(a) || u+abi.CallMarkerSize > len(b) {
			return nil, nil, fmt.Sprintf("a call marker at %d, past the code", o)
		}
		if slices.Contains(dataA, o+abi.CallLinkSize) != slices.Contains(dataB, u+abi.CallLinkSize) {
			return nil, nil, fmt.Sprintf("the call marker at %d is linked in one run alone", o)
		}
		if !slices.Contains(dataA, o+abi.CallLinkSize) {
			// A marker, not a linked marker's call's description, an
			// address, before it (abi.CallMarkerLinked).
			ma, mb := binary.LittleEndian.Uint64(a[o:]), binary.LittleEndian.Uint64(b[u:])
			_, i := abi.CallMarkerOf(ma)
			_, j := abi.CallMarkerOf(mb)
			if i != j || abi.CallMarkerHasLink(ma) != abi.CallMarkerHasLink(mb) {
				return nil, nil, fmt.Sprintf("the call marker at %d names call %d, against %d", o, i, j)
			}
		}
		for _, c := range [][]byte{a[o : o+abi.CallMarkerSize], b[u : u+abi.CallMarkerSize]} {
			if arch == "arm64" {
				binary.LittleEndian.PutUint32(c, 0xd503201f)
				binary.LittleEndian.PutUint32(c[4:], 0xd503201f)
			} else {
				for k := range c {
					c[k] = 0x90
				}
			}
		}
	}
	return a, b, ""
}

func isAddress(v uint64) bool { return v >= 1<<32 && v < 1<<47 }

// addresses reports whether u and v, which differ, may be the addresses of one
// thing in two runs: two of the machine's, or two values of one kind on the
// engine's heap (package heap's TagObject and the like), which are where the
// thing lies there and which a collection sooner or later puts elsewhere.
func addresses(u, v uint64) bool {
	return isAddress(u) && isAddress(v) || u>>48 == heap.HeapRefPrefix && u>>32 == v>>32
}

// statics reports whether u and v, which differ, may be one of the binary's
// statics' addresses in two builds: linux/amd64 loads a binary from
// 0x400000, below 1<<32, its statics -- an encoding's cells, the write
// barrier's flag -- where each build puts them, a few bytes or pages
// apart. The code loads such an address as a 32-bit immediate on amd64
// and in two moves on arm64, where an address past 1<<32 is a movabs's or
// takes three. Both from 1<<22 and less than 1<<20 apart: an integer
// constant of that range that a change moves further is still a
// difference.
func statics(u, v uint64) bool {
	low := func(x uint64) bool { return x >= 1<<22 && x < 1<<32 }
	return low(u) && low(v) && max(u, v)-min(u, v) < 1<<20
}

// differsAMD64 finds a difference that is not in a movabs's immediate, or a
// word of the code's constants, that may be an address, or in a mov of a
// 32-bit immediate that may be one of the binary's statics (statics). The
// constants are words at a multiple of 8 bytes from the code's start,
// after the instructions and the padding to there; code compiled before
// they were aligned so has them at a multiple of 8 from the instructions'
// end.
func differsAMD64(a, b []byte, text int, id func(u, v uint64) bool) string {
	if len(a) != len(b) {
		return fmt.Sprintf("%d bytes, against %d", len(a), len(b))
	}
	// imm32 reports whether the 4 bytes at o are an instruction's 32-bit
	// immediate that may be a static's address in each build: a mov's of a
	// register (B8+r; a byte before it that looks like REX.W's may be a
	// jump's offset, and a movabs of an address below 1<<32 is that
	// address in its low half), or a register's operation with one, a
	// compare or a mov (81 /r, C7 /0, a register's ModRM).
	imm32 := func(o int) bool {
		if o < 2 || o >= text || o+4 > len(a) {
			return false
		}
		mov := a[o-1]&^7 == 0xB8
		op := o >= 3 && (a[o-2] == 0x81 || a[o-2] == 0xC7 && a[o-1]&0x38 == 0) && a[o-1]&0xC0 == 0xC0
		if !mov && !op {
			return false
		}
		return statics(uint64(binary.LittleEndian.Uint32(a[o:])), uint64(binary.LittleEndian.Uint32(b[o:])))
	}
	word := func(o int) bool {
		if o+8 > len(a) || !addresses(binary.LittleEndian.Uint64(a[o:]), binary.LittleEndian.Uint64(b[o:])) {
			return false
		}
		if o >= text {
			return o%8 == 0 || (o-text)%8 == 0
		}
		return o >= 2 && a[o-2]&^1 == 0x48 && a[o-1]&^7 == 0xB8
	}
next:
	for i := 0; i < len(a); {
		if a[i] == b[i] {
			i++
			continue
		}
		for o := max(0, i-7); o <= i; o++ {
			if word(o) {
				i = o + 8
				continue next
			}
		}
		for o := max(0, i-3); o <= i; o++ {
			if imm32(o) {
				i = o + 4
				continue next
			}
		}
		// The code's id, an instruction's 32-bit immediate or a word,
		// marked as kept, a movabs's or a constant's.
		for o := max(0, i-7); o <= i && o+8 <= len(a); o++ {
			if id(binary.LittleEndian.Uint64(a[o:]), binary.LittleEndian.Uint64(b[o:])) {
				i = o + 8
				continue next
			}
		}
		for o := max(0, i-3); o <= i && o+4 <= len(a); o++ {
			if id(uint64(binary.LittleEndian.Uint32(a[o:])), uint64(binary.LittleEndian.Uint32(b[o:]))) {
				i = o + 4
				continue next
			}
		}
		return fmt.Sprintf("byte %d: %x, against %x", i, a[i:min(i+12, len(a))], b[i:min(i+12, len(b))])
	}
	return ""
}

// selfIDs reports whether u and v, which differ, are the two runs' ids of
// the code, x in one and y in the other (mir.Code's Self), as the code
// stores them where it names itself to Go: the id alone, or marked as kept
// (abi.CodeKept). The runtime numbers its codes as they come and go, so
// that two runs that compiled in different orders give one function's
// code different ids (native -any); it is compared as the markers' ids
// are, not at all. No id is known of a file written before Self was.
func selfIDs(x, y uint64) func(u, v uint64) bool {
	return func(u, v uint64) bool {
		if x == 0 || y == 0 || x == y {
			return false
		}
		return u == x && v == y || u == x|abi.CodeKept && v == y|abi.CodeKept
	}
}

// a64SameItems reports whether the call markers at dataA in a and at dataB
// in b, made no-ops (maskMarkers), are the same items of the two codes'
// instructions (a64Parse), wherever the loads of addresses before them,
// whose lengths go with the addresses, put them.
func a64SameItems(a, b []byte, text, textB int, dataA, dataB []int) bool {
	if len(dataA) == 0 {
		return true
	}
	if text > len(a) || textB > len(b) {
		return false
	}
	index := func(code []byte, data []int) []int {
		at, k, out := 0, 0, make([]int, 0, len(data))
		for _, it := range a64Parse(code) {
			for len(out) < len(data) && data[len(out)] == at {
				out = append(out, k)
			}
			at += it.size
			if !it.nop() {
				k++
			}
		}
		return out
	}
	x, y := index(a[:text], dataA), index(b[:textB], dataB)
	return len(x) == len(dataA) && slices.Equal(x, y)
}

// a64SameLayout reports whether a's and b's instructions are items of the
// same lengths, one by one, so that every offset into them is the same.
func a64SameLayout(a, b []byte, text, textB int) bool {
	if text != textB || text > len(a) || textB > len(b) {
		return false
	}
	x, y := a64Parse(a[:text]), a64Parse(b[:textB])
	if len(x) != len(y) {
		return false
	}
	for i := range x {
		if x[i].size != y[i].size {
			return false
		}
	}
	return true
}

// a64Item is an instruction of arm64's code, with a load of a constant, a
// movz or a movn and the movks after it, one item.
type a64Item struct {
	word  uint32 // the instruction, a branch's offset left out
	imm   uint64 // a load's constant
	load  bool
	refer bool // to is where it refers
	to    int  // a branch's target, by item, or past the code, by offset
	size  int  // the bytes it takes
}

// a64NOP is arm64's no-op, which alignments lay and the markers are made
// (maskMarkers).
const a64NOP = 0xd503201f

func (it a64Item) nop() bool { return !it.load && it.word == a64NOP }

// a64Code is a64Parse's items but the no-ops, each branch's target the
// item it reaches past any: code aligned at a loop or a routine takes as
// many no-ops as the addresses' loads before it leave it short, and the
// markers are no-ops in both.
func a64Code(code []byte) []a64Item {
	items := a64Parse(code)
	next := make([]int, len(items)+1)
	k := 0
	for i, it := range items {
		next[i] = k
		if !it.nop() {
			k++
		}
	}
	next[len(items)] = k
	out := make([]a64Item, 0, k)
	for _, it := range items {
		if it.nop() {
			continue
		}
		if it.refer && it.to > 0 && it.to < len(items) {
			it.to = next[it.to]
		}
		out = append(out, it)
	}
	return out
}

// a64Parse splits arm64's instructions into items. A load takes as many
// moves as the constant has halfwords that are not zero, so that code
// with an address in it differs in length with the address, and so do the
// branches over it: items are what can be compared.
func a64Parse(code []byte) []a64Item {
	var items []a64Item
	at := make(map[int]int, len(code)/4)
	var target []int // of each item, by byte
	for i := 0; i+4 <= len(code); {
		w := binary.LittleEndian.Uint32(code[i:])
		at[i] = len(items)
		it := a64Item{word: w, size: 4}
		if op := w >> 23 & 0xFF; op == 0xA5 || op == 0x25 { // movz, movn
			it.load, it.word = true, w&^0x1FFFE0&^(3<<21)
			it.imm = uint64(w>>5&0xFFFF) << (16 * (w >> 21 & 3))
			from := i
			for i += 4; i+4 <= len(code); i += 4 {
				k := binary.LittleEndian.Uint32(code[i:])
				if k>>23 != 0x1E5 || k&31 != w&31 {
					break
				}
				it.imm |= uint64(k>>5&0xFFFF) << (16 * (k >> 21 & 3))
			}
			it.size = i - from
			items, target = append(items, it), append(target, -1)
			continue
		}
		off, field, ok := a64Branch(w)
		t := -1
		if ok {
			t = i + off
			it.word = w &^ field
			it.refer = true
		}
		items, target = append(items, it), append(target, t)
		i += 4
	}
	for k, t := range target {
		if t >= 0 {
			to, ok := at[t]
			if !ok {
				to = -t
			}
			items[k].to = to
		}
	}
	return items
}

// a64Branch decodes a pc-relative instruction: its offset in bytes, and the
// bits of the word that hold it.
func a64Branch(w uint32) (off int, field uint32, ok bool) {
	sext := func(v uint32, bits int) int { return int(int32(v<<(32-bits)) >> (32 - bits)) }
	switch {
	case w&0x7C000000 == 0x14000000: // b, bl
		return sext(w&0x3FFFFFF, 26) * 4, 0x3FFFFFF, true
	case w&0xFF000010 == 0x54000000, w&0x7E000000 == 0x34000000, w&0x3B000000 == 0x18000000: // b.cond, cbz, cbnz, ldr literal
		return sext(w>>5&0x7FFFF, 19) * 4, 0x7FFFF << 5, true
	case w&0x7E000000 == 0x36000000: // tbz, tbnz
		return sext(w>>5&0x3FFF, 14) * 4, 0x3FFF << 5, true
	case w&0x9F000000 == 0x10000000: // adr
		return sext(w>>5&0x7FFFF, 19)<<2 | int(w>>29&3), 0x60FFFFE0, true
	}
	return 0, 0, false
}

// differsARM64 finds a difference between two arm64 codes that is not in
// a constant both load that may be an address, in how many moves it takes,
// or in the distances that makes.
func differsARM64(a, b []byte, text int, textB int, id func(u, v uint64) bool) string {
	x, y := a64Code(a[:text]), a64Code(b[:textB])
	if len(x) != len(y) {
		return fmt.Sprintf("%d instructions, against %d", len(x), len(y))
	}
	for i := range x {
		p, q := x[i], y[i]
		if p.word != q.word || p.load != q.load {
			return fmt.Sprintf("item %d: %08x, against %08x", i, p.word, q.word)
		}
		// A target past the code is an offset from the start of the code,
		// so one in the constants moves with the instructions.
		if p.refer && (p.to > 0) == (q.to > 0) && p.to > 0 && p.to != q.to {
			return fmt.Sprintf("item %d: a branch to item %d, against %d", i, p.to, q.to)
		}
		if p.load && p.imm != q.imm && !addresses(p.imm, q.imm) && !statics(p.imm, q.imm) && !id(p.imm, q.imm) {
			return fmt.Sprintf("item %d: loads %#x, against %#x", i, p.imm, q.imm)
		}
	}
	c, d := a[text:], b[textB:]
	if len(c) != len(d) {
		return fmt.Sprintf("%d bytes of constants, against %d", len(c), len(d))
	}
	for i := 0; i+8 <= len(c); i += 8 {
		u, v := binary.LittleEndian.Uint64(c[i:]), binary.LittleEndian.Uint64(d[i:])
		if u != v && !addresses(u, v) {
			return fmt.Sprintf("constant %d: %#x, against %#x", i, u, v)
		}
	}
	return ""
}
