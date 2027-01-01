//go:build quickjs_jit && !android && !ios

package jit

import "sync"

// executablePolicy asks once whether the system synchronizes the
// instruction fetch of a process's threads (membarrierRefusal). Code goes in
// pages that ran code before, which it cannot without that: where the system
// refuses, no native code is placed at all, and the interpreter runs
// everything. This is the one place that says so.
//
// Linux has no policy of its own to ask about code mapped read and write,
// then read and execute (memory_unix.go).
var executablePolicy = sync.OnceValue(func() error {
	return membarrierRefusal(membarrier(membarrierQuery))
})
