package stdlib_test

import "github.com/go-quickjs/go-quickjs/internal/hostaccess"

// A crash of a compiler of the JIT's fails the test that closes the
// runtime it was noted in (hostaccess's JITCrashesFail).
func init() { hostaccess.Closing = hostaccess.JITCrashesFail }
