package v8bench

import "github.com/go-quickjs/go-quickjs/internal/hostaccess"

// A crash of a compiler of the JIT's fails the test that closes the
// runtime it was noted in (hostaccess's JITCrashesFail): the suites' runs
// with the JIT pass all the same, a crashed compile refused.
func init() { hostaccess.Closing = hostaccess.JITCrashesFail }
