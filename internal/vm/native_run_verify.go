//go:build quickjs_verify && (amd64 || arm64)

package vm

import "os"

// QJS_NONATIVE=0 has the runtimes of a build with the quickjs_verify tag
// run the native handlers, which regNativeDefault leaves to the Go table's
// loop there.
func init() {
	if os.Getenv("QJS_NONATIVE") == "0" {
		regNativeDefault = true
	}
}
