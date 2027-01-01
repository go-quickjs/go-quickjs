//go:build quickjs_jit && !android && !ios && (((linux || windows) && amd64) || ((darwin || linux) && arm64))

package jit

import (
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unsafe"
)

// faultAt is native code that reads the word at address, which is below 1<<16. On
// amd64 it does so only where the goroutine's stack has the room its context's first
// word asks (faultRoom), and writes in the second how much it has.
func faultAt(address int) []byte {
	if runtime.GOARCH == "arm64" {
		// MOVZ X9, #address; LDR X9, [X9]; RET
		code := binary.LittleEndian.AppendUint32(nil, 0xd2800009|uint32(address)<<5)
		code = binary.LittleEndian.AppendUint32(code, 0xf9400129)
		return binary.LittleEndian.AppendUint32(code, 0xd65f03c0)
	}
	// MOVQ SP, AX; SUBQ (R14), AX -- the stack's end, g's first word;
	// MOVQ AX, 8(DI); CMPQ AX, (DI); JCC 1(PC); RET
	code := []byte{0x48, 0x89, 0xe0, 0x49, 0x2b, 0x06, 0x48, 0x89, 0x47, 0x08, 0x48, 0x3b, 0x07, 0x73, 0x01, 0xc3}
	// MOVL $address, AX; MOVQ (AX), AX; RET
	return append(binary.LittleEndian.AppendUint32(append(code, 0xb8), uint32(address)), 0x48, 0x8b, 0x00, 0xc3)
}

// runFault runs code, a faultAt's, where the stack has room for need bytes, and
// returns the error of the panic that it ends in; or none, and the room there is.
func runFault(code *RawCode, need uint64) (room uint64, err error) {
	var ctx [64]uint64
	defer func() {
		room = ctx[1]
		err, _ = recover().(error)
	}()
	ctx[0] = need
	code.Enter(unsafe.Pointer(&ctx))
	return
}

// makeRoom has the goroutine's stack grow, for what it calls next: the test's
// processes run no collection, which could shrink it again.
//
//go:noinline
func makeRoom() byte {
	var room [64 << 10]byte
	for i := 0; i < len(room); i += 1 << 10 {
		room[i] = byte(i >> 10)
	}
	return room[len(os.Args)<<10]
}

// atDepth calls f with n frames more of the goroutine's stack in use.
//
//go:noinline
func atDepth(n int, f func()) byte {
	var room [64]byte
	room[n&63] = byte(n)
	if n == 0 {
		f()
	} else {
		room[1] = atDepth(n-1, f)
	}
	return room[n&63] + room[1]
}

// A fault near address zero in native code is a panic of the Go code that entered
// it, on every system, and one anywhere else ends the process: the ErrInternal of
// package quickjs says so. On Windows it is one where the goroutine's stack has room
// for the state that the system writes there, whatever its size on the CPU -- the
// cases of "state" ask for the 11 KB of one with AMX on any -- and the process ends
// where it has none ("short"). Each case has a process of its own, which it may end.
func TestFaultInNativeCode(t *testing.T) {
	const child = "QJS_TEST_NATIVEFAULT"
	if mode := os.Getenv(child); mode != "" {
		faultChild(t, mode)
		return
	}
	t.Parallel()
	type faultCase struct {
		mode, state string
		ends        bool
	}
	cases := []faultCase{{mode: "4096", ends: true}, {mode: "65528", ends: true}}
	for _, mode := range []string{"16", "4088", "depths", "many", "again"} {
		cases = append(cases, faultCase{mode: mode})
		if runtime.GOOS == "windows" {
			cases = append(cases, faultCase{mode: mode, state: "11600"})
		}
	}
	if runtime.GOOS == "windows" {
		cases = append(cases, faultCase{mode: "short", ends: true})
	}
	for _, c := range cases {
		name := c.mode
		if c.state != "" {
			name += "/state"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command(os.Args[0], "-test.run=^TestFaultInNativeCode$", "-test.v")
			cmd.Env = append(os.Environ(), child+"="+c.mode, "GOGC=off")
			if c.state != "" {
				cmd.Env = append(cmd.Env, child+"_STATE="+c.state)
			}
			out, err := cmd.CombinedOutput()
			if c.ends {
				if exit := (*exec.ExitError)(nil); !errors.As(err, &exit) || strings.Contains(string(out), "a panic was recovered") {
					t.Fatalf("the process goes on after a fault at %s: %v\n%s", c.mode, err, out)
				}
				return
			}
			if err != nil || !strings.Contains(string(out), "a panic was recovered") {
				t.Fatalf("%v\n%s", err, out)
			}
		})
	}
}

func faultChild(t *testing.T, mode string) {
	need := faultRoom(t)
	// try reports whether the stack had room for the fault.
	try := func(a *Arena, address int) bool {
		code, err := PlaceRaw(a, faultAt(address))
		if err != nil {
			t.Error(err)
			return true
		}
		room, err := runFault(code, need)
		if err := code.Close(); err != nil {
			t.Error(err)
		}
		if err == nil && room < need {
			return false
		}
		if fault := (runtime.Error)(nil); !errors.As(err, &fault) || !strings.Contains(err.Error(), "nil pointer dereference") {
			t.Errorf("a fault at %d with %d bytes of the stack free: %v", address, room, err)
		}
		return true
	}
	fault := func(a *Arena, address int) {
		makeRoom()
		if !try(a, address) {
			t.Errorf("a stack grown for it has no room for the %d bytes of a fault", need)
		}
	}
	switch mode {
	case "depths":
		// The stack of a new goroutine is small, and the system writes the
		// processor's state on it: the code is entered at every depth of it, and
		// faults wherever there is room for that.
		a, short := NewArena(), 0
		for n := range 200 {
			done := make(chan struct{})
			go func() {
				defer close(done)
				atDepth(n, func() {
					if !try(a, 16) {
						short++
					}
				})
			}()
			<-done
		}
		t.Logf("%d bytes for a fault, for which %d of 200 depths have no room", need, short)
		if short == 200 {
			t.Error("no depth has room for a fault")
		}
	case "short":
		code, err := PlaceRaw(NewArena(), faultShort())
		if err != nil {
			t.Fatal(err)
		}
		runFault(code, 0)
		t.Log("a panic was recovered")
	case "many":
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				for range 20 {
					fault(NewArena(), 16)
				}
			})
		}
		wg.Wait()
	case "again":
		// In a range given back and reserved again, and beside others.
		for range 4 {
			as := []*Arena{NewArena(), NewArena(), NewArena()}
			for _, a := range as {
				fault(a, 16)
			}
			for _, a := range as {
				a.ReleaseEmpty()
			}
		}
	default:
		address, err := strconv.Atoi(mode)
		if err != nil {
			t.Fatal(err)
		}
		fault(NewArena(), address)
	}
	// The program's own fault is what it was.
	func() {
		defer func() {
			if _, ok := recover().(runtime.Error); !ok {
				t.Error("a nil dereference of Go code is no error of the runtime's")
			}
		}()
		var p *[2]int
		if len(os.Args) < 0 {
			p = new([2]int)
		}
		t.Log(p[1])
	}()
	if !t.Failed() {
		t.Log("a panic was recovered")
	}
}
