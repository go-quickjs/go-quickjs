//go:build quickjs_verify

package jit

// verifyTag is set by the quickjs_verify build tag, under which the
// compiler checks its passes and analyses against references it makes
// afresh on every compile.
const verifyTag = true
