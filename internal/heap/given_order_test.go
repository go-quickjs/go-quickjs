//go:build (linux || windows) && 386

package heap

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// TestGoHasNoAddressBeforeTheMarkIsOver: addresses go back once no mark of Go's can meet a
// pointer into them any more. So while the mark runs that ran as they were given, Go's own
// heap is not to come to them.
//
// A process of its own gives back a large object while Go marks, and has Go's heap ask the
// system for more, which it finds either there or in one other place. It says which it was;
// that Go's heap has the object's addresses is the fault, whatever comes of it: the pointer
// that the mark has noted may meet an object of Go's that is alive, or a span that is
// marked as a whole, and the process live on. Where it did not come to that, the order was
// not reached and is tried again.
func TestGoHasNoAddressBeforeTheMarkIsOver(t *testing.T) {
	// Serial: runs cycles of Go's collector, if in a process of its own, and takes 4 CPUs.
	const child = "HEAP_TEST_ADDRESS_ORDER"
	if os.Getenv(child) != "" {
		fmt.Println("order:", addressOrder(t))
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for range 10 {
		cmd := exec.Command(exe, "-test.v", "-test.run=^TestGoHasNoAddressBeforeTheMarkIsOver$")
		cmd.Env = append(os.Environ(), child+"=1", "GOGC=off", "GOMAXPROCS=4", "GOMEMLIMIT=off")
		b, err := cmd.CombinedOutput()
		out := string(b)
		_, said, reached := strings.Cut(out, "order: ")
		switch {
		case err == nil && strings.HasPrefix(said, "elsewhere"):
			t.Logf("%s", out)
			return
		case err == nil && strings.HasPrefix(said, "not reached"),
			// Go, with nearly every address taken, had none for its own heap or a thread's stack.
			err != nil && !reached && (strings.Contains(out, "out of memory") || strings.Contains(out, "failed to create new OS thread")):
			t.Logf("not reached: %v\n%.1500s", err, out)
		default:
			t.Fatalf("%v\n%.4000s", err, out)
		}
	}
	t.Fatal("the order was reached in none of ten tries: the test shows nothing")
}

// addressOrder has the order come, and is what came of it.
func addressOrder(t *testing.T) string {
	const mb = 1 << 20
	const size, hole = 10 * mb, 12 * mb
	text := strings.Repeat("x", size)
	// What the mark is long at: one list, whose nodes it comes to one after the other.
	type node struct {
		next *node
		_    [3]uintptr
	}
	var list *node
	for range 6 << 20 {
		list = &node{next: list}
	}
	defer runtime.KeepAlive(list)
	// What Go has reserved as it began is used up.
	var used [][]byte
	for range 72 {
		used = append(used, make([]byte, 8*mb))
	}
	defer runtime.KeepAlive(used)
	// A MapChunk of the test's, or the object is refused, which leaves Go no room (leavesRoom).
	h, err := New(Config{Hooks: &ReserveHooks{MapChunk: osMapChunk}})
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.KeepAlive(h)
	h.CollectMajor()

	// No address is free but in two holes, each where Go's heap may begin an arena. The
	// object goes to the one the system comes to first, and leaves less there than an arena
	// takes: so does Go's heap, once the object's addresses are free again.
	var holes [2]uintptr
	for i := range holes {
		mem, err := osReserve(hole + 8*mb)
		if err != nil {
			t.Fatal(err)
		}
		at := (sliceBase(mem) + 4*mb) &^ (4*mb - 1)
		releaseAt(t, sliceBase(mem), hole+8*mb)
		reserveAt(t, at-mb, mb)
		reserveAt(t, at, hole)
		reserveAt(t, at+hole, mb)
		holes[i] = at
	}
	first, other := max(holes[0], holes[1]), min(holes[0], holes[1])
	if runtime.GOOS == "windows" {
		first, other = other, first
	}
	for n := uint64(256 * mb); n >= mb; {
		if _, err := osReserve(n); err != nil {
			n /= 2
		}
	}
	releaseAt(t, first, hole)
	s, err := h.AllocFlatASCIIString(text)
	if err != nil {
		t.Fatal(err)
	}
	object := uintptr(h.cage.ptrAt(s))
	if object-first >= hole {
		return "not reached: the object is in neither hole"
	}

	over := make(chan bool)
	go func() { runtime.GC(); close(over) }()
	for !goMarks.enabled {
		runtime.Gosched()
	}
	h.CollectMajor()
	releaseAt(t, other, hole)
	if n := h.MemoryStats().LargeObjectBytes; n != 0 {
		return "not reached: the object lives"
	}
	said := "not reached: Go's heap asked for no addresses before the mark was over"
	for goMarks.enabled {
		at := uintptr(unsafe.Pointer(newBlock())) // which lives to the mark's end
		marks := goMarks.enabled
		if marks && at-object < size {
			fmt.Printf("order: Go's heap has %#x of the object that was given back at %#x, and the mark still runs\n", at, object)
			os.Exit(3)
		}
		if at-other < hole {
			switch waiting := h.cage.owner.set.sys.Waiting(); {
			case !marks:
			case waiting < size:
				said = "not reached: the object's addresses are free, and Go's heap went elsewhere"
			default:
				said = fmt.Sprintf("elsewhere: Go's heap has %#x while the mark runs, and %d MB wait at %#x", at, waiting/mb, object)
			}
			break
		}
	}
	<-over
	runtime.GC()
	return said
}

// TestGoIsLeftRoom: a mapping that the system has the addresses for, but that would leave
// Go no 64 MB of them in one piece, is refused as one it has none for: a heap is not made,
// one that is there says its limit is reached and stands, and Go, which would end the
// process, has room for its own heap and for threads. So is a large piece of Go's memory
// that the heap's owner asks for (MakeForGo). As the addresses are free again all go on.
func TestGoIsLeftRoom(t *testing.T) {
	// Serial: runs cycles of Go's collector, if in a process of its own.
	const child = "HEAP_TEST_ROOM_FOR_GO"
	if os.Getenv(child) == "" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(exe, "-test.v", "-test.run=^TestGoIsLeftRoom$")
		cmd.Env = append(os.Environ(), child+"=1", "GOGC=100", "GOMAXPROCS=4", "GOMEMLIMIT=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%.4000s", err, out)
		}
		return
	}
	const mb = 1 << 20
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	liveRoots(h)
	// All pieces of 64 MB are taken, and of the last one all but 16 MB amid it, which have room for a heap.
	var taken []uintptr
	for {
		mem, err := osReserve(roomForGo)
		if err != nil {
			break
		}
		taken = append(taken, sliceBase(mem))
	}
	last := taken[len(taken)-1]
	releaseAt(t, last, roomForGo)
	reserveAt(t, last, 40*mb)
	reserveAt(t, last+56*mb, 8*mb)
	has := func(n uint64) bool {
		mem, err := osReserve(n)
		if err != nil {
			return false
		}
		if err := osRelease(sliceBase(mem), n); err != nil {
			t.Fatal(err)
		}
		return true
	}
	if !has(16*mb) || has(roomForGo) {
		t.Fatalf("the system has room for 16 MB: %v, for 64: %v; want the first alone", has(16*mb), has(roomForGo))
	}

	if other, err := New(Config{}); err == nil {
		other.Close()
		t.Error("a heap is made")
	}
	if _, err := h.AllocRawArray(1 << 17); !errors.Is(err, ErrMemoryLimit) || h.Refusal() == nil {
		t.Errorf("a large object: %v, as the system said %v; want %v and why", err, h.Refusal(), ErrMemoryLimit)
	}
	if MakeForGo[[mb]byte](h, 0, 8, true) != nil || h.Refusal() == nil {
		t.Errorf("Go has 8 MB of the 16, or nobody says why not: %v", h.Refusal())
	}
	h.VerifyHeap()
	started := make(chan bool)
	for range 8 {
		go func() { runtime.LockOSThread(); started <- true }() // a thread each
	}
	for range 8 {
		<-started
	}
	kept := make([]byte, 4*mb)
	runtime.GC()
	runtime.KeepAlive(kept)

	for _, base := range taken[:2] {
		releaseAt(t, base, roomForGo)
	}
	other, err := New(Config{})
	if err != nil {
		t.Fatalf("with 128 MB more: %v", err)
	}
	other.Close()
	if _, err := h.AllocRawArray(1 << 17); err != nil {
		t.Errorf("a large object, with 128 MB more: %v", err)
	}
	made := 0
	for _, n := range []int{32, 512, 1 << 20} {
		made += cap(MakeForGo[[mb]byte](h, 0, n, true))
	}
	if made != 32 {
		t.Errorf("of 32 MB, 512 MB and more than there are addresses, %d MB are allocated with 128 free; want the first alone", made)
	}
}

// TestHeapsLookForRoomInTurn: one piece of 64 MB is all that is left for Go, and enough for
// however many heaps map memory elsewhere at once: none takes the piece for missing as
// another looks at it, which would have it refused, and a cycle of Go's run for nothing.
func TestHeapsLookForRoomInTurn(t *testing.T) {
	// Serial: takes the process's addresses, if in a process of its own.
	const child = "HEAP_TEST_LOOK_FOR_ROOM"
	if os.Getenv(child) == "" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(exe, "-test.v", "-test.run=^TestHeapsLookForRoomInTurn$")
		cmd.Env = append(os.Environ(), child+"=1", "GOGC=off", "GOMAXPROCS=4", "GOMEMLIMIT=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%.4000s", err, out)
		}
		return
	}
	const mb = 1 << 20
	heaps := make([]*Heap, 4)
	for i := range heaps {
		h, err := New(Config{})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		heaps[i] = h
	}
	var taken []uintptr
	for {
		mem, err := osReserve(roomForGo)
		if err != nil {
			break
		}
		taken = append(taken, sliceBase(mem))
	}
	// The system looks for room from one end: small mappings go to the first piece, and the
	// last stays whole.
	first, last := taken[0], taken[len(taken)-1]
	releaseAt(t, first, roomForGo)
	reserveAt(t, first+32*mb, 32*mb)
	releaseAt(t, last, roomForGo)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	var all sync.WaitGroup
	for _, h := range heaps {
		all.Go(func() {
			for i := range 2000 {
				_, e, taken, err := h.cage.newMapping(mb, h.cage.hooks.mapChunk)
				if err != nil {
					t.Errorf("mapping %d: %v", i, err)
					return
				}
				if err := osRelease(e.base, e.size); err != nil || taken {
					t.Errorf("mapping %d: %v, one that waited %v", i, err, taken)
					return
				}
			}
		})
	}
	all.Wait()
	if runtime.ReadMemStats(&after); after.NumGC != before.NumGC {
		t.Errorf("%d cycles of Go's were run for room that was there", after.NumGC-before.NumGC)
	}
}

// newBlock is a block of Go's heap that has pointers.
//
//go:noinline
func newBlock() *[8 << 10]*int { return new([8 << 10]*int) }

// goMarks is set while Go marks.
//
//go:linkname goMarks runtime.writeBarrier
var goMarks struct {
	enabled bool
	_       [3]byte
	_       uint64
}

// The pace is told so, as package vm tells it in a program: of a cycle that marks as another
// is told of the end is told too, which a test may wait for.
func init() { gopace.Marks = func() bool { return goMarks.enabled } }
