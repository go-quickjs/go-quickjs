//go:build quickjs_verify

package jit

import (
	"fmt"
	"os"
	"sync"
	"unsafe"
)

// checksFetch is set by the quickjs_verify build tag: every placing that
// goes without a synchronization of the threads (seal) is held against a
// record of its own, by address for the whole process, of the pages made
// executable and of the bytes flushed before they were. The tag also has
// the arenas do on amd64 what they do on arm64 (syncsFetch).
const checksFetch = true

// ranPage is what the record holds of a page: how often it was made
// executable, and the bytes of it, from lo to hi, flushed before the first
// time.
type ranPage struct{ times, lo, hi int }

var ranRecord struct {
	mu    sync.Mutex
	pages map[uintptr]*ranPage
}

// eachPage calls f for each page mem touches, with the bytes of it that are
// mem's.
func eachPage(mem []byte, f func(p *ranPage, base uintptr, lo, hi int)) {
	ranRecord.mu.Lock()
	defer ranRecord.mu.Unlock()
	if ranRecord.pages == nil {
		ranRecord.pages = map[uintptr]*ranPage{}
	}
	page := uintptr(os.Getpagesize())
	at := uintptr(unsafe.Pointer(unsafe.SliceData(mem)))
	end := at + uintptr(len(mem))
	for base := at &^ (page - 1); base < end; base += page {
		p := ranRecord.pages[base]
		if p == nil {
			p = &ranPage{}
			ranRecord.pages[base] = p
		}
		f(p, base, int(max(at, base)-base), int(min(end, base+page)-base))
	}
}

// noteFlushed records a flush of code.
func noteFlushed(code []byte) {
	eachPage(code, func(p *ranPage, _ uintptr, lo, hi int) {
		switch {
		case p.times > 0:
		case p.lo == p.hi:
			p.lo, p.hi = lo, hi
		case lo <= p.hi && hi >= p.lo:
			p.lo, p.hi = min(p.lo, lo), max(p.hi, hi)
		}
	})
}

// noteRan records that pages are made executable.
func noteRan(pages []byte) {
	eachPage(pages, func(p *ranPage, _ uintptr, _, _ int) { p.times++ })
}

// checkFresh panics unless pages, just sealed with code in them that waits
// for no synchronization, were never executable before, at their addresses,
// and code was flushed before they were.
func checkFresh(pages, code []byte) {
	eachPage(pages, func(p *ranPage, base uintptr, _, _ int) {
		if p.times != 1 {
			panic(fmt.Sprintf("jit: code placed with no synchronization in page %#x, made executable %d times", base, p.times))
		}
	})
	eachPage(code, func(p *ranPage, base uintptr, lo, hi int) {
		if lo < p.lo || hi > p.hi {
			panic(fmt.Sprintf("jit: code placed with no synchronization in page %#x, bytes %d to %d, of which %d to %d were flushed before it was sealed", base, lo, hi, p.lo, p.hi))
		}
	})
}
