//go:build quickjs_wasm

package wasmjs_test

import (
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// A crash of a compiler of the JavaScript JIT's fails the test that closes
// the runtime it was noted in (hostaccess's JITCrashesFail).
//
// And an allocation in a runtime that nobody has panics (vm.HeapsShut).
func init() {
	hostaccess.Closing = hostaccess.JITCrashesFail
	vm.HeapsShut = true
}
