//go:build !quickjs_verify

package jit

// checksFetch is set by the quickjs_verify build tag (fetchcheck_on.go).
const checksFetch = false

func noteFlushed([]byte) {}

func noteRan([]byte) {}

func checkFresh(_, _ []byte) {}
