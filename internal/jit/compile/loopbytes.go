package compile

import "github.com/go-quickjs/go-quickjs/internal/bytecode"

// RegBytes is, by register pc of rc, the bytes of V8's bytecode estimated
// for rc's instructions before it, operation by operation as InlineSize
// counts the whole, and the whole past the last (ir.Program's Bytes): a
// loop's size, its header's instruction to its back edge's, is the
// difference of two, in the unit Maglev's loop peeling bounds a loop by
// (the builder's peel.go).
func RegBytes(rc *bytecode.RegCode) []int32 {
	if rc == nil {
		return nil
	}
	at := make([]int32, len(rc.Code)+1)
	n := 0
	for pc, w := range rc.Code {
		at[pc] = int32(n)
		op := w.Op()
		if rc.Typed && op.Typed() {
			n += typedBytes(op)
			continue
		}
		n += inlineBytes(op)
	}
	at[len(rc.Code)] = int32(n)
	return at
}
