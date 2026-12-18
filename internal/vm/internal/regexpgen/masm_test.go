package regexpgen

import (
	"bytes"
	"testing"
)

// TestFallThroughPadding checks that a loop head the code before runs into
// is padded with NOPs alone, which each entry runs, and one after a jump
// as the assembler pads where no path enters.
func TestFallThroughPadding(t *testing.T) {
	t.Parallel()
	for lead := range 64 {
		m := newMasm("amd64")
		for range lead {
			m.MovImm(r0, 1)
		}
		ran := m.NewLabel()
		m.Align(64)
		m.Bind(ran)
		m.OpImm(aluSub, r0, 1, true)
		m.Jcc(condNE, ran)
		after := m.NewLabel()
		m.Jmp(after)
		m.Align(64)
		m.Bind(after)
		m.MovImm(r1, 2)
		code, err := m.Finish()
		if err != nil {
			t.Fatal(err)
		}
		head, next := m.Offset(ran), m.Offset(after)
		if head%64 != 0 || next%64 != 0 {
			t.Fatalf("lead %d: loop at %d, code after the jump at %d: not multiples of 64", lead, head, next)
		}
		// The leading moves' encoding has no 0xEB: one is a short jump.
		if bytes.IndexByte(code[:head], 0xEB) >= 0 {
			t.Errorf("lead %d: the padding run into has a jump: % x", lead, code[:head])
		}
	}
}
