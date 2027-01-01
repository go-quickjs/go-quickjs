package jit

import (
	"errors"
	"os"
)

// An arena's calls of the system go through its arenaMem, so that a test
// can have them fail (arenaMem's fault). The wrappers are kept out of
// line, and in a file after exit.go: arena.go and coderange.go lie in the
// range of the layout lock's pad XJ, before ExpandGoCall, and an inlined
// check at each call had grown that range past the pad's room.

// A sysCall is a call of the system an arena makes on its chunks' pages.
type sysCall uint8

const (
	sysCommit      sysCall = iota // commitCode
	sysProtect                    // protectCode
	sysNoAccess                   // decommitCode's making the pages inaccessible, where that is a call of its own
	sysDiscard                    // decommitCode's giving the pages back
	sysPageDiscard                // discardCode: released pages of a chunk in use given back
	sysFlush                      // flushCode
	sysSyncFetch                  // syncThreads, with no pages
	sysExecutable                 // makeExecutable
)

// sysFault fails an arena's calls of the system, a test's (arenaMem's
// fault): asked before each call, with the pages it is made on, it has
// the call fail with its error, unmade, where it gives one -- but for a
// seal, protectCode's making pages executable, which is made all the same,
// so that a thread's window onto the code (writeWindows) closes: its
// pages are then sealed. A nil sysFault fails none.
type sysFault func(call sysCall, mem []byte) error

// at is f's error for call on mem.
func (f sysFault) at(call sysCall, mem []byte) error {
	if f == nil {
		return nil
	}
	return f(call, mem)
}

// commit is commitCode of mem, as m's fault has it.
//
//go:noinline
func (m *arenaMem) commit(mem []byte) error {
	if err := m.fault.at(sysCommit, mem); err != nil {
		return err
	}
	return commitCode(mem)
}

// decommit is decommitCode of mem, as m's fault has it.
//
//go:noinline
func (m *arenaMem) decommit(mem []byte) error { return decommitCode(mem, m.fault) }

// discard is discardCode of pages, as m's fault has it.
//
//go:noinline
func (m *arenaMem) discard(pages []byte) error {
	if err := m.fault.at(sysPageDiscard, pages); err != nil {
		return err
	}
	return discardCode(pages)
}

// flush is flushCode of code, as m's fault has it.
//
//go:noinline
func (m *arenaMem) flush(code []byte) error {
	if err := m.fault.at(sysFlush, code); err != nil {
		return err
	}
	if checksFetch {
		noteFlushed(code)
	}
	return flushCode(code)
}

// protect is protectCode of pages, as m's fault has it. It alone makes
// pages of a range executable, and marks them (ranPages): where code is
// written in a thread's window, those of pages that are not yet (openPages).
//
//go:noinline
func (m *arenaMem) protect(pages []byte, executable bool) error {
	err := m.fault.at(sysProtect, pages)
	if err == nil || executable {
		if syncsFetch && !writeWindows && executable {
			m.rangeOf(pages).mark(pages)
			if checksFetch {
				noteRan(pages)
			}
		}
		if writeWindows && executable {
			if perr := m.openPages(pages); err == nil {
				err = perr
			}
		}
		if perr := protectCode(pages, executable); err == nil {
			err = perr
		}
	}
	return err
}

// shut closes the window protect opened to write mem, which holds no code:
// it makes no page executable.
func (m *arenaMem) shut(mem []byte) error {
	err := m.fault.at(sysProtect, mem)
	if perr := protectCode(mem, true); err == nil {
		err = perr
	}
	return err
}

// openPages makes those of pages executable that are not yet, and marks
// them: in a range mapped executable, none. A run of them the system refuses
// stays as it was, and is not marked. The thread's window is open.
func (m *arenaMem) openPages(pages []byte) error {
	if checksFetch {
		noteRan(pages)
	}
	r := m.rangeOf(pages)
	if r.ran.all {
		return nil
	}
	page := os.Getpagesize()
	for from := 0; from < len(pages); {
		if !r.neverRan(pages[from:][:page]) {
			from += page
			continue
		}
		to := from + page
		for to < len(pages) && r.neverRan(pages[to:][:page]) {
			to += page
		}
		run := pages[from:to]
		if err := m.fault.at(sysExecutable, run); err != nil {
			return err
		}
		if err := makeExecutable(run); err != nil {
			return err
		}
		if m.wrong != wrongEntry {
			enterPages(run)
		}
		r.mark(run)
		from = to
	}
	return nil
}

// reserve is reserveCode of size bytes, and whether its pages may have been
// executable, at these addresses: a range reserved after one that held code
// was given back (rangesRan). Where code is written in a thread's window,
// such a range is executable whole, and so is every range where the system
// makes no page executable that was not mapped so (executableLater): all
// their code waits.
//
//go:noinline
func (m *arenaMem) reserve(size int) (mem []byte, ran bool, err error) {
	if writeWindows && (m.fault.at(sysExecutable, nil) != nil || !executableLater()) {
		mem, err = reserveExecutable(size)
		return mem, true, err
	}
	mem, err = reserveCode(size)
	if err != nil {
		return nil, false, err
	}
	// Read once the range is reserved: giveBack sets it before a range
	// whose addresses this one could have is given back.
	ran = syncsFetch && rangesRan.Load()
	if writeWindows && ran {
		if err := makeExecutable(mem); err != nil {
			return nil, false, errors.Join(err, releaseCode(mem))
		}
	}
	return mem, ran, nil
}
