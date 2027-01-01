//go:build ppc64 || ppc64le

package heap

// frameSpare: the 32 bytes at the bottom of a frame but the word a call's
// return address is in.
const frameSpare = 3
