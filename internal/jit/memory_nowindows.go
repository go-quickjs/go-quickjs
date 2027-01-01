//go:build quickjs_jit && !android && !ios && (((linux || windows) && amd64) || (linux && arm64))

package jit

import "errors"

// writeWindows is false: code is written by pages made writable
// (protectCode), and pages as mapped are writable already.
const writeWindows = false

// chunkBytes is an arena's chunk (arena.go): four of Windows' allocation
// granules, so that a baseline batch's code, some 50 to 150 KB, is mostly
// in one chunk -- a seal and a flush of the instruction cache for it, not
// one for each chunk it crosses -- and a suite maps a quarter of the
// chunks. V8-like: V8's pages, its code space's among them, are 256 KB.
// At 64 KB the baseline tier's placing had been 0.063 to 0.095 µs an
// instruction of its first runs, at 256 KB 0.043 to 0.058.
const chunkBytes = 256 << 10

// reserveExecutable, makeExecutable, enterPages and executableLater are for
// write windows alone.
func reserveExecutable(int) ([]byte, error) { return nil, errNoWindows }
func makeExecutable([]byte) error           { return errNoWindows }
func enterPages([]byte)                     {}
func executableLater() bool                 { return false }

var errNoWindows = errors.New("jit: no write windows")
