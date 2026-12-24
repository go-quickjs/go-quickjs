//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strconv"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// TestJITMoveWritten holds the check of a context moved aside
// (jitMoveRuns) to every word of it: poisoned, it is unwritten; any one
// byte of its words without pointers changed, or any one of its pointers
// set, is found, at its offset.
func TestJITMoveWritten(t *testing.T) {
	t.Parallel()
	c := new(abi.Context)
	for name, fresh := range map[string]func(){"poisoned": func() {}, "poisoned again": func() { *c = abi.Context{} }} {
		fresh()
		jitMovePoisonCtx(c)
		if why := jitMoveWritten(c); why != "" {
			t.Fatalf("%s: %s", name, why)
		}
	}
	n := 0
	for _, b := range jitContextLayout.bytes {
		for off := b[0]; off < b[0]+b[1]; off++ {
			p := (*byte)(unsafe.Add(unsafe.Pointer(c), off))
			was := *p
			*p ^= 1
			if why, want := jitMoveWritten(c), "written at offset "+strconv.Itoa(int(off)); why != want {
				t.Fatalf("a byte written at %d: %q", off, why)
			}
			*p = was
			n++
		}
	}
	x := new(byte)
	for _, off := range jitContextLayout.ptrs {
		p := (*unsafe.Pointer)(unsafe.Add(unsafe.Pointer(c), off))
		*p = unsafe.Pointer(x)
		if why, want := jitMoveWritten(c), "given a pointer at offset "+strconv.Itoa(int(off)); why != want {
			t.Fatalf("a pointer set at %d: %q", off, why)
		}
		*p = nil
	}
	if n < 1024 || len(jitContextLayout.ptrs) == 0 {
		t.Fatalf("%d bytes and %d pointers of a context: the layout holds too little", n, len(jitContextLayout.ptrs))
	}
	if why := jitMoveWritten(c); why != "" {
		t.Fatalf("mended: %s", why)
	}
}
