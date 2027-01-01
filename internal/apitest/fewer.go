package apitest

import "os"

// Forced reports whether the process's runtimes collect at so many safepoints
// (QJS_GC_STRESS). A collection reads all that is alive, so that what makes n things
// there takes a time that grows with n's square, and a test of seconds comes to hours: it
// asks Fewer for a smaller n, or CollectSeldom where n is what the test is about.
func Forced() bool { return os.Getenv("QJS_GC_STRESS") != "" }

// Fewer is how long a test's queue, array or row of rounds is: n, or forced where the
// safepoints collect (Forced). What is checked is the same for both.
func Fewer(n, forced int) int {
	if Forced() {
		return forced
	}
	return n
}

// CollectSeldom has rt, a quickjs.Runtime, collect at each every-th safepoint and no
// more, where the safepoints collect (Forced): in the kind and with the checks it has,
// and as it does already where that is as seldom.
func CollectSeldom(rt any, every int) {
	if !Forced() {
		return
	}
	h := Heap(rt)
	if c := h.Checks(); c.Every < every {
		c.Every = every
		h.SetChecks(c)
	}
}
