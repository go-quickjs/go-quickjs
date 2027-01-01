//go:build quickjs_verify

package mir

// verifyResults is set by the quickjs_verify build tag: after a
// construction or a super() native code makes, its code checks that the
// result is an object, and runs into a trap where it is not; and at each
// call and each entry of a call in tail position, that the context gives no
// new.target (verifyNoNewTarget).
const verifyResults = true

// verifyPools is set by the quickjs_verify build tag: before a construction
// native code makes gives an object of a runtime's pools of blank ones its
// layout (constructRoot), its code checks that the pool still holds the
// object its count names, and runs into a trap where it does not.
const verifyPools = true

// verifyDescribed is set by the quickjs_verify build tag: a native call
// whose state describes the inlined frames it is made from (callState),
// of which Go makes frames that script may read while the call runs, is
// one FrameDescribed has, as what the code leaves unmade is made for those
// calls alone (ssa's shownValues and inlineCallState).
const verifyDescribed = true

// verifyStored is set by the quickjs_verify build tag: a poll's state
// marks the frame's registers that the code writes (pollState), as the
// code's own stores have them, and Go panics where it would make one a
// value's source (jit.Rehome).
const verifyStored = true
