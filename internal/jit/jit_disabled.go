//go:build !quickjs_jit || android || ios || !((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package jit

const supported = false

func executablePolicy() error { return ErrUnavailable }

func mapCode(int) ([]byte, error) { return nil, ErrUnavailable }

func protectCode([]byte, bool) error { return ErrUnavailable }

func flushCode([]byte) error { return ErrUnavailable }

func unmapCode([]byte) error { return nil }

// writeWindows is false: no code is written in this build.
const writeWindows = false

// chunkBytes is arena.go's, in a build that maps none.
const chunkBytes = 64 << 10

// prefaults is false: no code is placed in this build.
const prefaults = false
