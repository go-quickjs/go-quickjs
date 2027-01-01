package jit

import (
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"unsafe"
)

// Instruction fetch on the other cores. A flush (flushCode) makes every
// core's caches right for code just written, and drops what the flushing
// core has fetched ahead. An instruction another core has fetched already
// it does not reach: on arm64 that core may run it, any number of times,
// until it has a context synchronization event (ARM DDI 0487, N.a,
// B2.7.4.2). So code is published -- its address stored where any thread
// may load it -- only once
//
//  1. it is written,
//  2. it is flushed, and
//  3. either no core can hold an instruction fetched from its pages, or
//     every thread of the process has had such an event since the flush.
//
// The first half of 3 is the arena's to know (seal): pages never
// executable, at addresses never executable before in a range given back,
// flushed before they are made so. A core does not fetch from memory it may
// not execute, not even speculatively (D8.4.4). The second is syncFetch's,
// one call of the system for all the code flushed before it began.
//
// The placings return their code as flushed, which carries what 3 still
// asks, and run alone gives the code out of it, and panics where that was
// not done.
//
// This file is after exit.go for the layout lock, as memory_fault.go is.

// fetchSyncs counts the synchronizations of the process's threads begun and
// finished. One whose number is above begun as a flush ended has reached
// every thread since that flush.
var fetchSyncs struct {
	mu    sync.Mutex
	begun atomic.Uint64
	done  atomic.Uint64
	_     [5]uint64 // 64 bytes in all: less moves the runtime's own variables in their lines (the layout lock)
}

// flushed is code written and flushed, in an arena's memory, that may not
// be fetched yet: only once the synchronization numbered at, or a later
// one, has finished. 0 is none.
type flushed[T any] struct {
	code T
	at   uint64
}

// run is f's code, for its maker to publish. It panics where the threads
// were not synchronized since f was flushed: code published without that
// runs wrongly on some core, some day, and says nothing.
func (f flushed[T]) run() T {
	if f.at > fetchSyncs.done.Load() {
		panic("jit: code published before the process's threads were synchronized with its flush")
	}
	return f.code
}

// syncFetch has every thread of the process synchronized since the flush
// that at was taken after. Those waiting at once are served by one call:
// each takes the lock in turn, and finds that one begun after its flush has
// finished. It is called without the arena's lock.
func (m *arenaMem) syncFetch(at uint64) error {
	if at <= fetchSyncs.done.Load() {
		return nil
	}
	if err := m.fault.at(sysSyncFetch, nil); err != nil {
		return err
	}
	fetchSyncs.mu.Lock()
	defer fetchSyncs.mu.Unlock()
	if at <= fetchSyncs.done.Load() {
		return nil
	}
	n := fetchSyncs.begun.Add(1)
	if err := syncThreads(); err != nil {
		return err
	}
	fetchSyncs.done.Store(n)
	return nil
}

// synchronize has every thread of the process synchronized since codes,
// just placed, were flushed, where they wait for that (at, flushed's). If
// the system fails, it gives codes back.
func (a *Arena) synchronize(at uint64, codes ...[]byte) error {
	err := a.mem.syncFetch(at)
	if err != nil {
		for _, code := range codes {
			_ = a.release(code)
		}
	}
	return err
}

// ranPages says which of a range's pages have been executable since the
// range was reserved, or may have been before it, at the same addresses.
// arenaMem's protect marks them, which alone makes pages executable.
type ranPages struct {
	// all says every page may have been: the range was reserved after one
	// that held code was given back, whose addresses it may have.
	all bool
	// bits is a bit a page, made at the first marked.
	bits []uint64
}

// rangesRan says a range that held code has been given back, by any arena:
// the system may hand its addresses out again, and a core may hold
// instructions it fetched there. Unmapping does not drop them: it ends the
// translations, and what was fetched by them stays fetched.
var rangesRan atomic.Bool

// mark says pages, r's, are made executable.
func (r *codeRange) mark(pages []byte) {
	if r.ran.all {
		return
	}
	page := os.Getpagesize()
	if r.ran.bits == nil {
		r.ran.bits = make([]uint64, (len(r.mem)/page+63)/64)
	}
	from := int(uintptr(unsafe.Pointer(unsafe.SliceData(pages)))-r.base) / page
	for p := from; p < from+alignUp(len(pages), page)/page; p++ {
		r.ran.bits[p/64] |= 1 << (p % 64)
	}
}

// neverRan says no page of pages, r's, has been executable.
func (r *codeRange) neverRan(pages []byte) bool {
	if r.ran.all || r.ran.bits == nil {
		return !r.ran.all
	}
	page := os.Getpagesize()
	from := int(uintptr(unsafe.Pointer(unsafe.SliceData(pages)))-r.base) / page
	for p := from; p < from+alignUp(len(pages), page)/page; p++ {
		if r.ran.bits[p/64]&(1<<(p%64)) != 0 {
			return false
		}
	}
	return true
}

// rangeOf is the range pages lie in.
func (m *arenaMem) rangeOf(pages []byte) *codeRange {
	at := uintptr(unsafe.Pointer(unsafe.SliceData(pages)))
	for _, r := range m.rangesOf() {
		if at-r.base < uintptr(len(r.mem)) {
			return r
		}
	}
	panic("jit: pages not in their arena's ranges")
}

// seal ends the writing of code, in pages made writable for it: it flushes
// code and makes pages executable, and returns the synchronization the code
// must wait for (flushed's at). The flush comes first, so that no core
// fetches from pages new to it before their caches are right -- but where
// code is written in a thread's window (writeWindows), in pages of which one
// is executable already, which every other thread may fetch from all along:
// there the window is closed first, and the code waits. The arena's lock is
// held.
//
//go:noinline
func (m *arenaMem) seal(pages, code []byte) (at uint64, err error) {
	fresh := syncsFetch && m.rangeOf(pages).neverRan(pages)
	if checksFetch && (m.wrong == wrongFresh || m.wrong == wrongOrder) {
		// A test's: what checkFresh is there to catch.
		fresh = true
	}
	if writeWindows && !fresh {
		if err := m.protect(pages, true); err != nil {
			return 0, err
		}
		if err := m.flush(code); err != nil {
			return 0, err
		}
		return fetchSyncs.begun.Load() + 1, nil
	}
	if checksFetch && m.wrong == wrongOrder {
		if err := errors.Join(m.protect(pages, true), m.flush(code)); err != nil {
			return 0, err
		}
	} else {
		if err := m.flush(code); err != nil {
			return 0, err
		}
		if err := m.protect(pages, true); err != nil {
			return 0, err
		}
	}
	if !syncsFetch {
		return 0, nil
	}
	if fresh {
		if checksFetch {
			checkFresh(pages, code)
		}
		return 0, nil
	}
	return fetchSyncs.begun.Load() + 1, nil
}

// The mistakes a test has an arena's seal make (arenaMem's wrong), in the
// builds that check (checksFetch).
const (
	wrongFresh = 1 + iota // pages that ran before taken for fresh ones
	wrongOrder            // pages sealed before their code is flushed
	wrongEntry            // pages just made executable left for the first access to enter (enterPages)
)

// avoids says code had better not go in pages, r's, if others are to be had:
// they have been executable, so that the code would wait for the threads,
// and that wait is long: always where the threads are stopped one by one
// (writeWindows: darwin's syncThreads), elsewhere only while the system is
// not ready yet to synchronize them (fetchSyncReady, which it asks to be),
// milliseconds, the program with it. Pages that never were are used first
// meanwhile, by a placing that joins a page (placeFrom) and by one that
// takes a chunk (takeChunks). The arena's lock is held.
func (m *arenaMem) avoids(r *codeRange, pages []byte) bool {
	return syncsFetch && !r.neverRan(pages) && (writeWindows || !fetchSyncReady() || m.unready)
}

// freshRun is the first k free chunks one after another that never ran
// code, and their range, or nil.
func (m *arenaMem) freshRun(k int) (*codeRange, int) {
	for _, r := range m.rangesOf() {
		run := 0
		for i, s := range r.state {
			if s != chunkFree || !r.neverRan(r.chunk(i, 1)) {
				run = 0
			} else if run++; run == k {
				return r, i - k + 1
			}
		}
	}
	return nil, 0
}

// placeFrom is where in c a placing may begin, past the used bytes handed
// out: there, or, where it had better not (avoids), at the next page, if that
// one never was executable. The rest of the page is then left unused; where
// all code in pages that ran waits, not only code placed before the system is
// ready, only while no more is left than leavesRest says. The arena's lock is
// held.
func (a *Arena) placeFrom(c *chunk, used int) int {
	if !syncsFetch {
		return used
	}
	page := os.Getpagesize()
	if used%page == 0 {
		return used
	}
	next := alignUp(used, page)
	if writeWindows && !a.mem.unready && !a.leavesRest(next-used) {
		return used
	}
	r := a.mem.rangeOf(c.mem)
	if !a.mem.avoids(r, c.mem[used/page*page:][:page]) {
		return used
	}
	if next < len(c.mem) && !r.neverRan(c.mem[next:][:page]) {
		return used
	}
	return next
}

// restShare bounds what an arena's placings leave unused for their code to
// wait for no thread: a part of what its chunks have handed out.
const restShare = 4

// leavesRest says a placing may leave rest bytes more of a page unused: no
// more than a restShare'th of the arena's pages is then.
func (a *Arena) leavesRest(rest int) bool {
	page := os.Getpagesize()
	used := 0
	for _, c := range a.chunks {
		used += alignUp(c.used, page)
		rest += c.left
		for _, s := range c.free {
			rest += s.n
		}
	}
	return rest <= used/restShare
}
