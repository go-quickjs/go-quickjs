package gopace

import (
	"sync/atomic"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/spanclock"
)

// Locker is a lock that can be tried.
type Locker interface {
	TryLock() bool
	Unlock()
}

// lockedMost is how long Unlocked tries, 0 where it does not look.
var lockedMost atomic.Int64

// CheckLocks has Unlocked try for most before it takes a lock for its caller's, or not look
// for 0, and returns what it was. It is for the tests of packages in which a cycle may be
// run (Run): nothing else tells whose a lock is, and one that another goroutine has is let
// go of sooner or later, which only a test can wait for.
func CheckLocks(most time.Duration) (was time.Duration) {
	return time.Duration(lockedMost.Swap(int64(most)))
}

// ChecksLocks reports whether Unlocked looks.
func ChecksLocks() bool { return lockedMost.Load() != 0 }

// Unlocked panics, in a test (CheckLocks), where the caller has l. A cycle of Go's that is
// run under a lock has all who want it wait for as long.
func Unlocked(name string, l Locker) {
	most := time.Duration(lockedMost.Load())
	if most == 0 {
		return
	}
	for start := spanclock.Now(); !l.TryLock(); time.Sleep(20 * time.Microsecond) {
		if spanclock.Now()-start > most {
			panic("gopace: a cycle of Go's may have to be run here, and " + name + " is locked")
		}
	}
	l.Unlock()
}
