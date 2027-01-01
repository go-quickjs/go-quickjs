//go:build !quickjs_verify

package mir

// verifyResults is set by the quickjs_verify build tag
// (resultverify_on.go).
const verifyResults = false

// verifyPools is set by the quickjs_verify build tag
// (resultverify_on.go).
const verifyPools = false

// verifyDescribed is set by the quickjs_verify build tag
// (resultverify_on.go).
const verifyDescribed = false

// verifyStored is set by the quickjs_verify build tag
// (resultverify_on.go).
const verifyStored = false
