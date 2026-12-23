package bytecode

import "testing"

// Marks are read from and set in the operations that take them alone: X of
// any other says something else, an operator's number in RBin and RUnary.
func TestArithMarks(t *testing.T) {
	t.Parallel()
	for op := range ROpCount {
		w := MakeR(op, 0xff, 1, 2, 3)
		none := MakeR(op, RAddAppend, 1, 2, 3)
		if op == RAdd || op == RSub || op == RMul {
			if w.ArithMarks() != RArithFreshB|RArithFreshC|RArithOwnA || none.ArithMarks() != 0 {
				t.Errorf("%v: marks %d of X 255, %d of X 1", op, w.ArithMarks(), none.ArithMarks())
			}
			if got := none.WithArithMarks(RArithFreshC | RArithOwnA); got != MakeR(op, 13, 1, 2, 3) {
				t.Errorf("%v with marks 12: %x", op, uint64(got))
			}
		} else if w.ArithMarks() != 0 || none.WithArithMarks(0xff) != none {
			t.Errorf("%v takes marks", op)
		}
	}
}

// AddSubMulMarks gives an add's, a sub's and a mul's marks, and, in a
// quickjs_verify build, panics for any other operation.
func TestAddSubMulMarks(t *testing.T) {
	t.Parallel()
	for op := range ROpCount {
		w := MakeR(ROp(op), uint8(arithMarks), 1, 2, 3)
		got, panicked := ArithMarks(0), false
		func() {
			defer func() { panicked = recover() != nil }()
			got = w.AddSubMulMarks()
		}()
		switch {
		case markedArith(ROp(op)):
			if got != arithMarks || panicked {
				t.Errorf("%v: marks %d, panicked %v", ROp(op), got, panicked)
			}
		case panicked != verifyMarks:
			t.Errorf("%v: panicked %v, want %v", ROp(op), panicked, verifyMarks)
		}
	}
}
