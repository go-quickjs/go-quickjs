//go:build gc && (amd64 || arm64)

package heap

// clearBelow writes zeros on the goroutine's stack from its caller's frame
// down to low, 64 KB at most, which is more than a built-in's calls take: what
// lies further down of a stack that once was deep need not be written for each
// collection, nor made resident where it never was. It is not to be
// interrupted, since the goroutine's stack may be moved then: in assembly the
// scheduler does not. Nor may the stack move between the read of low and the
// call, or low is another memory's: what ClearStack calls from the one to the
// end of the other has no room to ask for (NOSPLIT).
//
//go:noescape
func clearBelow(low uintptr)
