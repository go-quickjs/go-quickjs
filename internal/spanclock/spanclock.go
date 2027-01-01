// Package spanclock is a monotonic clock that resolves spans of
// microseconds on every system: what a cost of tens of microseconds, or a
// benchmark's run of a few milliseconds, is measured by. Go's own clock on
// Windows is the interrupt time, which moves only at the system timer's
// tick, every 0.5 ms or, while no program asks for more, every 15.6 ms: a
// span shorter than that reads as none in most of its measures, and the
// next as a tick. There the clock reads the performance counter, as
// QuickJS's os.now and Node's performance.now do, which moves every 100
// ns; elsewhere it is Go's own, which resolves such spans.
package spanclock

import "time"

// Coarse is the time from some moment of the process's by Go's own clock. It
// is for what is asked often and goes in steps far longer than 16 ms, as long
// as that clock may stand still on Windows: there it costs a few loads, and
// Now a call of the system.
func Coarse() time.Duration { return time.Since(coarseStart) }

// coarseStart is the moment Coarse counts from.
var coarseStart = time.Now()
