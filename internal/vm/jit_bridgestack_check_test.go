//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// Every test of the package runs with the bridge stack checked
// (jitBridgeStackCheck) where Go takes a level the bridge entered and as
// the runtime's turn ends: the stack holds an entry for each context a
// level the bridge entered runs in (its Native), in the contexts' order,
// each naming the level's window (its Base); the window's frame record is
// the handlers', not an optimized caller's (jitRegWalk finds none); the
// level's depth word, where its context holds the level's own words, has
// its low bit clear, as its code reads a native caller's; and the stack is
// empty as the turn ends, every level that ended -- returned, taken,
// thrown through, left by an interrupt -- having popped its entry.
func init() {
	jitBridgeStackCheck = func(r *Runtime, returned bool) {
		s := r.jit
		if s == nil {
			return
		}
		if !returned && r.jitTest.gcAtTake {
			runtime.GC()
		}
		var bases []int
		for _, c := range s.ssaCtxs {
			if c.Native != 0 {
				bases = append(bases, int(jitLevelOf(c).Base()))
			}
		}
		fail := func(why string) {
			got := make([]uint64, len(s.bridges))
			for i, b := range s.bridges {
				got[i] = b.base
			}
			panic(fmt.Sprintf("vm: the bridge stack %v, the bridged contexts' windows %v (returned %v): %s", got, bases, returned, why))
		}
		if len(bases) != len(s.bridges) {
			fail("not one entry for each level the bridge entered")
		}
		for i, b := range s.bridges {
			if int(b.base) != bases[i] {
				fail("an entry names another window")
			}
			if _, ok := r.jitRegWalk(int(b.base)); ok {
				fail("an entry's window has an optimized caller's record")
			}
		}
		for _, c := range s.ssaCtxs {
			if c.Native == 0 || c.CodeID() == 0 || jitLevelOf(c).Code()&abi.CodeKept != 0 {
				continue
			}
			if wb := int(jitLevelOf(c).Base()); wb >= 0 && wb < len(r.stack) && jitLevelOf(c).Locals() == unsafe.Pointer(&r.stack[wb]) {
				if r.jitHeaderWord(c, abi.LevelDepth)&1 != 0 {
					fail("a bridged level's depth word says Go entered it")
				}
			}
		}
		if returned && len(s.bridges) != 0 {
			fail("entries left as the turn ends")
		}
	}
}
