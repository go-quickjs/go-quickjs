//go:build !quickjs_jit || android || ios || !((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package jit

const supported = false

func executablePolicy() error { return ErrUnavailable }

func reserveCode(int) ([]byte, error) { return nil, ErrUnavailable }

func commitCode([]byte) error { return ErrUnavailable }

func decommitCode([]byte, sysFault) error { return nil }

func discardCode([]byte) error { return nil }

func undiscardCode([]byte) {}

func protectCode([]byte, bool) error { return ErrUnavailable }

func flushCode([]byte) error { return ErrUnavailable }

func releaseCode([]byte) error { return nil }

// syncsFetch is false: no code is placed in this build.
const syncsFetch = false

func fetchSyncReady() bool { return true }

func syncThreads() error { return ErrUnavailable }

// writeWindows is false: no code is written in this build.
const writeWindows = false

func reserveExecutable(int) ([]byte, error) { return nil, ErrUnavailable }
func makeExecutable([]byte) error           { return ErrUnavailable }
func enterPages([]byte)                     {}
func executableLater() bool                 { return false }

// chunkBytes is arena.go's, in a build that maps none.
const chunkBytes = 64 << 10

// prefaults is false: no code is placed in this build.
const prefaults = false
