//go:build quickjs_verify

package jit

import "os"

// releaseTraps is set by the quickjs_verify build tag: a release in a chunk
// still in use keeps the released range for traps (chunk's traps) rather
// than giving its pages back (discardFreed), and the next placing fills it
// with the architecture's trap (fillReleased). A stale jump into released
// code then faults at once, where without the tag it runs whatever the
// range holds: the old code, or on linux the zeros of a page given back,
// which amd64 runs as instructions.
const releaseTraps = true

// fillReleased fills with traps the ranges released in a's chunks since the
// last placing (chunk's traps), through their pages made writable and
// sealed again, as a placing writes code. It runs where a placing does, at
// its start, under the same rule: none of the arena's code runs in those
// pages then. a.mem.mu is held.
func (a *Arena) fillReleased() {
	page := os.Getpagesize()
	for _, c := range a.chunks {
		for _, s := range c.traps {
			pages := c.mem[s.off/page*page : min(alignUp(s.off+s.n, page), len(c.mem))]
			if a.mem.protect(pages, false) != nil {
				continue
			}
			trapFill(c.mem[s.off : s.off+s.n])
			if a.mem.protect(pages, true) == nil {
				_ = flushCode(c.mem[s.off : s.off+s.n])
			}
		}
		c.traps = c.traps[:0]
	}
}
