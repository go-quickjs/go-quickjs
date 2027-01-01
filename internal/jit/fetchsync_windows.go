//go:build quickjs_jit && amd64

package jit

// syncsFetch is false: amd64 keeps instruction fetch coherent itself. The
// checking builds do as if it did not, for what they check of the arenas.
const syncsFetch = checksFetch

func fetchSyncReady() bool { return true }

func syncThreads() error { return nil }
