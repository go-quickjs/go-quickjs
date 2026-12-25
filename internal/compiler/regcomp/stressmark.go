package regcomp

import (
	"os"
	"strconv"
	"strings"
)

// StressMark is the K of QJS_JIT_STRESS's mark=K, read once, nil without it:
// about one function in K is compiled with a debug instruction at each of
// its statements, a debugger or not, which Go runs and the JIT compiles no
// function with. Such a function is the handlers' to run under the native
// code that calls it, and comes to Go on its way, so that the JIT's switch
// break=N has a place to break the callers' code at (package vm's
// jitBreaks) where the function itself would never have gone to Go.
// It is a pointer for where the linker puts it (package vm's jitBreakAll).
var StressMark = func() *uint32 {
	for _, item := range strings.Split(os.Getenv("QJS_JIT_STRESS"), ",") {
		if name, v, _ := strings.Cut(strings.TrimSpace(item), "="); name == "mark" {
			k, _ := strconv.ParseUint(v, 10, 16)
			if k := uint32(k); k != 0 {
				return &k
			}
		}
	}
	return nil
}()
