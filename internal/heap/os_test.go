package heap

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// liveRoots has h keep what the slice it returns names.
func liveRoots(h *Heap) *[]Ref {
	roots := new([]Ref)
	h.TraceRoots = func(v *Visitor) {
		for _, r := range *roots {
			v.VisitRef(r)
		}
	}
	return roots
}

// TestLargeObjectSpansReadZero has a large object's memory, given back and
// taken again, hold nothing of what was there.
func TestLargeObjectSpansReadZero(t *testing.T) {
	t.Parallel()
	for _, refused := range []bool{false, true} {
		var hooks *ReserveHooks
		if refused {
			hooks = &ReserveHooks{Decommit: func([]byte) error { return errors.New("the pages stay") }}
		}
		h, err := New(Config{MinorTrigger: 32 << 20, Hooks: hooks})
		if err != nil {
			t.Fatal(err)
		}
		const size = 100000
		for i := range 20 {
			ref, err := h.AllocRawArray(size)
			if err != nil {
				t.Fatal(err)
			}
			e := h.youngLOS[len(h.youngLOS)-1]
			mem := memAt(h.cage.addrOf(e.ref), e.spanSize)[RawArrayHdrSize:]
			for k, b := range mem {
				if b != 0 {
					t.Fatalf("decommit refused %v: byte %d of large object %d (%#x) is %#x as it is made", refused, k, i, ref, b)
				}
				mem[k] = 0xa5
			}
			h.CollectMajor()
		}
		h.Close()
	}
}

// TestDecommitRefused has the blocks of a chunk whose pages the system does
// not take back handed out once each.
func TestDecommitRefused(t *testing.T) {
	t.Parallel()
	unfenced(t, "none of its chunks goes back whole")
	n := 0
	h, err := New(Config{MinorTrigger: 1 << 20, Hooks: &ReserveHooks{Decommit: func(mem []byte) error {
		if n++; n%3 != 0 {
			return errors.New("the pages stay")
		}
		return osDecommit(mem)
	}}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	roots := liveRoots(h)
	for round := range 4 {
		*roots = nil
		h.CollectMajor()
		h.CollectMinor()
		for i := range 20000 {
			ref, err := h.AllocRawArray(1000)
			if err != nil {
				t.Fatal(err)
			}
			*(*uint64)(h.cage.ptrAt(ref + RawArrayHdrSize>>refShift)) = uint64(round)<<32 | uint64(i)
			*roots = append(*roots, ref)
		}
		for i, ref := range *roots {
			if got, want := *(*uint64)(h.cage.ptrAt(ref + RawArrayHdrSize>>refShift)), uint64(round)<<32|uint64(i); got != want {
				t.Fatalf("round %d: object %d holds %#x, want %#x: its memory was handed out again", round, i, got, want)
			}
		}
		seen := map[*blockMeta]bool{}
		for _, blk := range h.freeBlocks {
			if seen[blk] {
				t.Fatalf("round %d: block %d is free twice", round, blk.idx)
			}
			seen[blk] = true
		}
	}
	if n == 0 && is64Bit == 1 { // a chunk is unmapped on 32 bits
		t.Fatal("no chunk was given back")
	}
}

// TestFreedSpansAreNoMappings has large objects freed between others alive
// leave the process as many mappings as it had.
func TestFreedSpansAreNoMappings(t *testing.T) {
	t.Parallel()
	unfenced(t, "each part that waits is a mapping of its own")
	if runtime.GOOS != "linux" || is64Bit == 0 {
		t.Skip("counts Linux's mappings of a cage")
	}
	h, err := New(Config{MinorTrigger: 32 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	roots := liveRoots(h)
	mappings := func() (n int) {
		f, err := os.Open("/proc/self/maps")
		if err != nil {
			t.Skip(err)
		}
		defer f.Close()
		for s := bufio.NewScanner(f); s.Scan(); {
			from, _, _ := strings.Cut(s.Text(), "-")
			if at, err := strconv.ParseUint(from, 16, 64); err == nil && at >= uint64(h.cage.baseAddr) && at < uint64(h.cage.baseAddr)+h.cage.reservedSize {
				n++
			}
		}
		return n
	}
	for i := range 4000 {
		ref, err := h.AllocRawArray(20000)
		if err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			*roots = append(*roots, ref)
		}
	}
	before := mappings()
	h.CollectMajor()
	if after := mappings(); after > before+4 {
		t.Errorf("2000 large objects freed between 2000 alive: %d mappings, %d before", after, before)
	}
}

// TestSmallAddressSpace has a heap leave Go room to allocate in where the
// process's address space is limited.
func TestSmallAddressSpace(t *testing.T) {
	t.Parallel()
	const child = "HEAP_TEST_SMALL_ADDRESS_SPACE"
	if os.Getenv(child) != "" {
		h, err := New(Config{})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		// Fails with a fatal error of Go's where there is no room.
		b := make([]byte, 700<<20)
		b[0] = 1
		runtime.KeepAlive(b)
		return
	}
	if runtime.GOOS != "linux" || is64Bit == 0 || raceEnabled || asanEnabled {
		t.Skip("limits a Linux process's address space, of which the race detector and the address sanitizer need more")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", `ulimit -v 3145728 && exec "$0" -test.run='^TestSmallAddressSpace$'`, exe)
	cmd.Env = append(os.Environ(), child+"=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("a heap and 700 MB of Go's in 3 GB: %v\n%.2000s", err, out)
	}
}
