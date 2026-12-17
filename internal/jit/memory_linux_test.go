//go:build quickjs_jit && !android && !ios && (amd64 || arm64)

package jit

import (
	"math"
	"os"
	"strconv"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"golang.org/x/sys/unix"
)

func mappingAt(t *testing.T, address uint64) string {
	t.Helper()
	maps, err := os.ReadFile("/proc/self/maps")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(maps), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		startText, endText, ok := strings.Cut(fields[0], "-")
		if !ok {
			t.Fatalf("invalid mapping: %s", line)
		}
		start, startErr := strconv.ParseUint(startText, 16, 64)
		end, endErr := strconv.ParseUint(endText, 16, 64)
		if startErr != nil || endErr != nil {
			t.Fatalf("invalid mapping: %s", line)
		}
		if address >= start && address < end {
			return fields[1]
		}
	}
	return ""
}

func TestLinuxExecutableProtectionAndRelease(t *testing.T) {
	t.Parallel()
	a := NewArena()
	loop, err := NewSSACode(a, valueCode(t, 42, 0))
	if err != nil {
		t.Fatal(err)
	}
	address := uint64(uintptr(unsafe.Pointer(&loop.code[0])))
	if permissions := mappingAt(t, address); permissions != "r-xp" {
		t.Fatalf("published code has permissions %q, want r-xp", permissions)
	}
	// No spares kept, so that the chunk let go of is kept as one.
	noSpares(t, a)
	if err := loop.Close(); err != nil {
		t.Fatal(err)
	}
	// Kept as a spare chunk of the arena's, writable and not
	// executable (coderange.go).
	if permissions := mappingAt(t, address); !spareAt(a, uintptr(address)) || permissions != "rw-p" {
		t.Fatalf("released code: %q, spare %v; want a spare chunk, rw-p", permissions, spareAt(a, uintptr(address)))
	}
}

// Code an arena packs into one chunk is executable and not writable; the
// chunk stays mapped while any of it is owned, and is let go of with the
// last, to the arena's spare chunks.
func TestLinuxArenaProtectionAndRelease(t *testing.T) {
	t.Parallel()
	a := NewArena()
	var codes []*SSACode
	for i := 0; i < 3; i++ {
		c, err := NewSSACode(a, valueCode(t, float64(i), 0))
		if err != nil {
			t.Fatal(err)
		}
		codes = append(codes, c)
	}
	if a.Chunks() != 1 {
		t.Fatalf("three functions in %d mappings", a.Chunks())
	}
	for i, c := range codes {
		for _, at := range []int{0, len(c.code) - 1} {
			if permissions := mappingAt(t, uint64(uintptr(unsafe.Pointer(&c.code[at])))); permissions != "r-xp" {
				t.Fatalf("code %d has permissions %q, want r-xp", i, permissions)
			}
		}
	}
	last := codes[2]
	address := uint64(uintptr(unsafe.Pointer(&last.code[0])))
	for _, c := range codes[:2] {
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	}
	var ctx abi.Context
	ctx.SetConsts(&testEncoding)
	if err := runFramed(last, 0, &ctx); err != nil || ctx.Ret != math.Float64bits(2) {
		t.Fatalf("code beside released code: %v, %v", ctx.Ret, err)
	}
	noSpares(t, a)
	if err := last.Close(); err != nil {
		t.Fatal(err)
	}
	// Kept as a spare chunk of the arena's, writable and not
	// executable (coderange.go).
	permissions := mappingAt(t, address)
	if spare := spareAt(a, uintptr(address)); !spare || permissions != "rw-p" || a.Chunks() != 0 {
		t.Fatalf("released arena: %q, spare %v, %d mappings; want a spare chunk, rw-p, none", permissions, spare, a.Chunks())
	}
}

// A page a release gave back (discardCode) is no longer resident, and its
// chunk is one mapping still, its protection as it was.
func TestLinuxDiscardedPages(t *testing.T) {
	t.Parallel()
	if releaseTraps {
		t.Skip("quickjs_verify fills released code with traps rather than give its pages back")
	}
	page := os.Getpagesize()
	if 6*page > chunkBytes {
		t.Skipf("%d-byte pages: a chunk of %d holds too few", page, chunkBytes)
	}
	a := NewArena()
	var codes []*RawCode
	for _, n := range []int{64, 3 * page, 64} {
		r, err := PlaceRaw(a, make([]byte, n))
		if err != nil {
			t.Fatal(err)
		}
		codes = append(codes, r)
	}
	at := alignUp(int(codes[1].Base()), page)
	if err := codes[1].Close(); err != nil {
		t.Fatal(err)
	}
	a.DiscardFreed()
	if a.Discarded() == 0 {
		t.Fatal("no page given back")
	}
	c := a.chunks[0]
	off := at - int(uintptr(unsafe.Pointer(unsafe.SliceData(c.mem))))
	vec := make([]byte, 1)
	if _, _, errno := unix.Syscall(unix.SYS_MINCORE, uintptr(unsafe.Pointer(&c.mem[off])), uintptr(page), uintptr(unsafe.Pointer(&vec[0]))); errno != 0 {
		t.Fatal(errno)
	}
	if vec[0]&1 != 0 {
		t.Fatalf("page %#x given back is resident still", at)
	}
	if permissions := mappingAt(t, uint64(at)); permissions != "r-xp" {
		t.Fatalf("page given back has permissions %q, want r-xp", permissions)
	}
	codes[0].Close()
	codes[2].Close()
}
