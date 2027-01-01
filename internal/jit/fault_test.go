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

// faultAt is native code that reads the word at address, which is below 1<<16.
func faultAt(address int) []byte {
	if runtime.GOARCH == "arm64" {
		// MOVZ X9, #address; LDR X9, [X9]; RET
		code := binary.LittleEndian.AppendUint32(nil, 0xd2800009|uint32(address)<<5)
		code = binary.LittleEndian.AppendUint32(code, 0xf9400129)
		return binary.LittleEndian.AppendUint32(code, 0xd65f03c0)
	}
	// MOVL $address, AX; MOVQ (AX), AX; RET
	return append(binary.LittleEndian.AppendUint32([]byte{0xb8}, uint32(address)), 0x48, 0x8b, 0x00, 0xc3)
}

// runFault runs code and returns the error of the panic that it ends in.
func runFault(code *RawCode) (err error) {
	defer func() { err, _ = recover().(error) }()
	var ctx [64]uint64
	code.Enter(unsafe.Pointer(&ctx))
	return nil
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
// package quickjs says so. On Windows one ends it too where the goroutine's stack has
// no room for the state that the system writes there ("short"). Each case has a
// process of its own, which it may end.
func TestFaultInNativeCode(t *testing.T) {
	const child = "QJS_TEST_NATIVEFAULT"
	if mode := os.Getenv(child); mode != "" {
		faultChild(t, mode)
		return
	}
	t.Parallel()
	if amxEnabled(t) {
		// Go leaves the system 4 KB of a stack for an exception's state on Windows, and
		// ends a process whose state goes past the stack's end. To take out once the
		// lowest Go this module builds with sizes that room by the CPU.
		t.Skip("the CPU has AMX, whose 11 KB of state a small stack has no room for on Windows: golang/go#81238")
	}
	type faultCase struct {
		mode string
		ends bool
	}
	cases := []faultCase{{"16", false}, {"4088", false}, {"depths", false}, {"many", false}, {"again", false}, {"4096", true}, {"65528", true}}
	if runtime.GOOS == "windows" {
		cases = append(cases, faultCase{"short", true})
	}
	for _, c := range cases {
		t.Run(c.mode, func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command(os.Args[0], "-test.run=^TestFaultInNativeCode$", "-test.v")
			cmd.Env = append(os.Environ(), child+"="+c.mode)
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
	fault := func(a *Arena, address int) {
		code, err := PlaceRaw(a, faultAt(address))
		if err != nil {
			t.Error(err)
			return
		}
		err = runFault(code)
		if fault := (runtime.Error)(nil); !errors.As(err, &fault) || !strings.Contains(err.Error(), "nil pointer dereference") {
			t.Errorf("a fault at %d: %v", address, err)
		}
		if err := code.Close(); err != nil {
			t.Error(err)
		}
	}
	switch mode {
	case "depths":
		// The stack of a new goroutine is small, and the system writes the
		// processor's state on it: the code is entered at every depth of it.
		a := NewArena()
		for n := range 200 {
			done := make(chan struct{})
			go func() {
				defer close(done)
				atDepth(n, func() { fault(a, 16) })
			}()
			<-done
		}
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
	case "short":
		code, err := PlaceRaw(NewArena(), faultShort())
		if err != nil {
			t.Fatal(err)
		}
		_ = runFault(code)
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
