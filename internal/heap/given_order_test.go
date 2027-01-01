//go:build (linux || windows) && 386

package heap

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"unsafe"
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
	h, err := New(Config{})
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
