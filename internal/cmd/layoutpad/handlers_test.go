package main

import (
	"os"
	"testing"
)

// The sum is of where the handlers begin, however the head lines them up, and
// of nothing after it.
func TestHandlersSum(t *testing.T) {
	t.Parallel()
	const src = "// order:\n//\n//\t  416  nop\n//\t  432  move\n\nTEXT x\n//\t  448  add\n"
	sum := handlersSum(src)
	for _, c := range []struct {
		name, src string
		same      bool
	}{
		{"wider columns", "// order:\n//\n//\t   416  nop\n//\t   432  move\n\nTEXT x\n", true},
		{"a longer handler", "// order:\n//\n//\t  416  nop\n//\t  448  move\n\nTEXT x\n", false},
		{"another order", "// order:\n//\n//\t  416  move\n//\t  432  nop\n\nTEXT x\n", false},
	} {
		if got := handlersSum(c.src) == sum; got != c.same {
			t.Errorf("%s: the same sum %v, want %v", c.name, got, c.same)
		}
	}
}

// The recorded count names the handlers it is of.
func TestOpcacheRecordReads(t *testing.T) {
	// Serial: changes the process's directory.
	t.Chdir("../../..")
	if _, err := os.Stat(opcacheRel); err != nil {
		t.Fatal(err)
	}
	if _, err := handlersMoved(); err != nil {
		t.Fatal(err)
	}
}
