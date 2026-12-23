//go:build quickjs_verify

package mir

// verifyResults is set by the quickjs_verify build tag: after a
// construction or a super() native code makes, its code checks that the
// result is an object, and runs into a trap where it is not.
const verifyResults = true
