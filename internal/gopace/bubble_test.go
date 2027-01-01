package gopace

import (
	"testing"
	"testing/synctest"
)

// The goroutines of a bubble know that they are, and no others.
func TestInBubble(t *testing.T) {
	t.Parallel()
	if InBubble() {
		t.Error("a goroutine outside every bubble is told that it is in one")
	}
	synctest.Test(t, func(t *testing.T) {
		if !InBubble() {
			t.Error("a bubble's goroutine is not told")
		}
		within := make(chan bool)
		go func() { within <- InBubble() }()
		if !<-within {
			t.Error("a goroutine that a bubble's has started is not told")
		}
	})
	if InBubble() {
		t.Error("a goroutine whose bubble has ended is told that it is in one")
	}
}
