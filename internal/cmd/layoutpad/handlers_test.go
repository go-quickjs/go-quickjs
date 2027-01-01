package main

import (
	"os"
	"strings"
	"testing"
)

// The sum is of where the handlers begin, however the head lines them up, and
// of nothing after it.
func TestHandlersSum(t *testing.T) {
	t.Parallel()
	const src = "// x is the interpreter's native handlers, 464\n// order:\n//\n//\t  416  nop\n//\t  432  move\n\nTEXT x\n//\t  448  add\n"
	sum, err := handlersSum(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, src string
		same      bool
	}{
		{"longer after the last", "// x is the interpreter's native handlers, 480\n// order:\n//\n//\t  416  nop\n//\t  432  move\n\nTEXT x\n", false},
		{"wider columns", "// x is the interpreter's native handlers, 464\n// order:\n//\n//\t   416  nop\n//\t   432  move\n\nTEXT x\n", true},
		{"lines ended as on Windows", strings.ReplaceAll(src, "\n", "\r\n"), true},
		{"a longer handler", "// order:\n//\n//\t  416  nop\n//\t  448  move\n\nTEXT x\n", false},
		{"another order", "// order:\n//\n//\t  416  move\n//\t  432  nop\n\nTEXT x\n", false},
	} {
		if got, err := handlersSum(c.src); err != nil || (got == sum) != c.same {
			t.Errorf("%s: %s and %s, %v, want the same sum %v", c.name, sum, got, err, c.same)
		}
	}
	if got, err := handlersSum("// x is the native handlers\n//\t none\n\nTEXT x\n//\t  416  nop\n"); err == nil {
		t.Errorf("a head that names no handlers has the sum %s", got)
	}
}

// The generated file has the sum that is recorded, with either end of its lines.
func TestHandlersSumOfTheFile(t *testing.T) {
	t.Parallel()
	read := func(name string) string {
		b, err := os.ReadFile("../../../" + name)
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(b), "\r\n", "\n")
	}
	src, count := read(handlersRel), read(opcacheRel)
	for _, end := range []string{"\n", "\r\n"} {
		if sum, err := handlersSum(strings.ReplaceAll(src, "\n", end)); err != nil || !strings.Contains(count, "\nhandlers "+sum+"\n") {
			t.Errorf("lines ended by %q: the sum %q, %v, is not the recorded one", end, sum, err)
		}
	}
}

// The recorded count of the op cache's sets is of amd64's handlers as they are,
// and no loop of theirs fills one: such a loop is decoded on every turn, and one
// was 18 % slower than its base for it, with fewer instructions.
func TestOpCacheCounted(t *testing.T) {
	// Serial: changes the process's directory.
	t.Chdir("../../..")
	if says, err := handlersMoved(); err != nil {
		t.Fatal(err)
	} else if says != "" {
		t.Error(says)
	}
}

// What the test above fails of.
func TestOpCacheCountSays(t *testing.T) {
	t.Parallel()
	const head = "# a comment\n# of handlers\nhandlers 12ab\nloops of the handlers alone 3, "
	const inGo = "loops with Go code 2, 1 with a full set\nstring_trim 62:9\n"
	for _, c := range []struct{ name, count, sum, want string }{
		{"as counted", head + "0 with a full set\n" + inGo, "12ab", ""},
		{"as counted, on Windows", strings.ReplaceAll(head+"0 with a full set\n"+inGo, "\n", "\r\n"), "12ab", ""},
		{"moved", head + "0 with a full set\n" + inGo, "12ac", "have moved"},
		{"a full set", head + "1 with a full set\nupvalue_sum 13:8\n" + inGo, "12ab", "upvalue_sum 13:8"},
	} {
		got, err := countSays(c.count, c.sum)
		if err != nil || (got == "") != (c.want == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, %v, want %q in it", c.name, got, err, c.want)
		}
	}
	if _, err := countSays("# nothing\n", "12ab"); err == nil {
		t.Error("a count of no handlers is taken")
	}
}
