package jit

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
// pages executable, and marks them (ranPages).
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
		if perr := protectCode(pages, executable); err == nil {
			err = perr
		}
	}
	return err
}
