package regexp

import "unsafe"

// AskRoom has every match of the pattern and of its clones ask room before the
// choice points or the capture writes it works with grow to so many bytes, and
// end with the error that room returns. The pattern is one runtime's, as the
// matcher that it lends is: not one marked Concurrent.
func (re *Regexp) AskRoom(room func(bytes int64) error) { re.prog.room = room }

// asksRoomFrom is how large a stack is to become for its room to be asked for,
// in bytes. Most matches need no more than that, and so ask nothing. What a
// pattern keeps of smaller ones is a few kilobytes, which Footprint counts: a
// script that makes many patterns allocates for them, and its heap is looked at
// again for that.
const asksRoomFrom = 8 << 10

// keepsStack is how large a stack a pattern keeps for its next match, in bytes.
// A larger one goes when its match ends. It stands for half a million choice
// points or capture writes, each a step of that match at the least.
const keepsStack = 16 << 20

// frameBytes and writeBytes are what a choice point and a capture write take.
const (
	frameBytes = int64(unsafe.Sizeof(frame{}))
	writeBytes = int64(unsafe.Sizeof(capWrite{}))
)

// grownBytes is what a full stack of n elements of size bytes takes once it
// has grown, as append grows it: by a quarter and some, twofold while it is
// small.
func grownBytes(n int, size int64) int64 {
	return (int64(n) + min(int64(n), int64(n)/4+192)) * size
}
