package regcomp

import "github.com/go-quickjs/go-quickjs/internal/bytecode"

// ReachByLabels is rc's Reach as labels' table of its code answers it:
// the code's length less the instructions at its end that follow a ret, a
// ret_undef, a throw or a jmp and that no position of the table marks.
func ReachByLabels(rc *bytecode.RegCode) int {
	code := rc.Code
	n := len(code)
	if n < 2 {
		return n
	}
	at := labelsOf(code, rc.Handlers)
	for n > 1 && !at[n-1] {
		switch code[n-2].Op() {
		case bytecode.RRet, bytecode.RRetUndef, bytecode.RThrow, bytecode.RThrowRef, bytecode.RJmp:
			n--
			continue
		}
		break
	}
	return n
}

// CompileTries compiles fn's register code, which nothing has asked for
// yet, and returns it and how often it was made before every jump reached
// (generate).
func CompileTries(fn *bytecode.Function) (*bytecode.RegCode, int) {
	b := fn.Reg.Body()
	sc := getScratch()
	defer putScratch(sc)
	rc := b.Lazy.(*later).compileIn(fn, b, sc)
	return rc, sc.tries
}
