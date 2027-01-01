//go:build !quickjs_jit || quickjs_nativelayout || !(amd64 || arm64)

package baselineroutines

// size is 0: no routines in this build.
const size = 0

// Sum is 0: of no layout.
const Sum = 0

var off [0]uint32

func codeAddr() uintptr { return 0 }
