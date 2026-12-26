//go:build quickjs_verify

package mir

// verifyResults is set by the quickjs_verify build tag: after a
// construction or a super() native code makes, its code checks that the
// result is an object, and runs into a trap where it is not.
const verifyResults = true

// verifyDescribed is set by the quickjs_verify build tag: a native call
// whose state describes the inlined frames it is made from (callState),
// of which Go makes frames that script may read while the call runs, is
// one FrameDescribed has, as what the code leaves unmade is made for those
// calls alone (ssa's shownValues and inlineCallState).
const verifyDescribed = true
