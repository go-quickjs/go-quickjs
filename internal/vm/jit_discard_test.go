//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"os"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit"
)

// The flush's look gives back to the system the pages of the runtime's
// arena that releases since its last left with no code
// (jit.Arena.DiscardFreed); a release does not.
func TestJITFlushDiscardsFreedPages(t *testing.T) {
	t.Parallel()
	if verifyShapes {
		t.Skip("quickjs_verify fills released code with traps rather than give its pages back")
	}
	page := os.Getpagesize()
	setEpoch := jitFlushForTest(t)
	r := jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, `1`)); err != nil {
		t.Fatal(err)
	}
	s := r.jitState()
	var codes []*jit.RawCode
	for _, n := range []int{64, 3 * page, 64} {
		c, err := jit.PlaceRaw(s.arena, make([]byte, n))
		if err != nil {
			t.Skipf("no executable memory: %v", err)
		}
		codes = append(codes, c)
	}
	defer codes[0].Close()
	defer codes[2].Close()
	before := s.arena.Discarded()
	if err := codes[1].Close(); err != nil {
		t.Fatal(err)
	}
	if got := s.arena.Discarded(); got != before {
		t.Fatalf("%d bytes given back at the release, %d before", got, before)
	}
	setEpoch(1000 + 2*jitFlushAge)
	s.flush()
	if got := s.arena.Discarded(); got < before+2*page {
		t.Fatalf("%d bytes given back at the look, %d before; want at least %d more", got, before, 2*page)
	}
}
