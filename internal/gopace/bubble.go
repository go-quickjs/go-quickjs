package gopace

import "time"

// InBubble reports whether the caller's goroutine is one of a testing/synctest bubble. Such
// a goroutine is not to do the process's work: the goroutines and timers it starts and the
// channels it makes are the bubble's, whose time stands still once its test has returned,
// and Go ends the process where a goroutine of another place stops such a timer or sends on
// such a channel. Go has no function that says so. A bubble's clock has no monotonic
// reading, and every other has one, but on a machine whose clock stands outside the years
// 1885 to 2157: that is taken for a bubble, and what it goes without is the looks at
// runtimes at rest and at a process that stands still. No answer depends on it.
func InBubble() bool {
	t := time.Now()
	return t == t.Round(0)
}
