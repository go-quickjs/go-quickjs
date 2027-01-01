package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// What has compared nothing is no proof of the same: a directory with no script, two
// empty dumps and two files of runs that compiled nothing are errors, not "the same".
func TestNothingCompared(t *testing.T) {
	t.Parallel()
	dir := write(t, "a.txt", "no script")
	if err := dumpAll(io.Discard, io.Discard, []string{dir}, options{modes: "script"}); err == nil {
		t.Error("a directory with no script is dumped")
	}
	file := func(text string) string {
		p := filepath.Join(t.TempDir(), "f")
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	const line = "root/a.js\t0123456789abcdef\t6\t0\t0\n"
	if same, err := diffFiles(file(line), file(line), io.Discard); err != nil || !same {
		t.Errorf("a dump and itself: %v, %v", same, err)
	}
	if same, err := diffFiles(file(""), file(""), io.Discard); err == nil || same {
		t.Errorf("two empty dumps: %v, %v", same, err)
	}
	const compiled = `{"Name":"f","Arch":"amd64","Text":1,"Bytes":"ww=="}` + "\n"
	for _, compare := range []func(a, b string, w io.Writer, prep func(*nativeRecord)) (bool, error){compareNative, compareNativeAnyOrder} {
		if same, err := compare(file(compiled), file(compiled), io.Discard, nil); err != nil || !same {
			t.Errorf("a compile and itself: %v, %v", same, err)
		}
		if same, err := compare(file(""), file(""), io.Discard, nil); !errors.Is(err, errNoCompile) || same {
			t.Errorf("two runs with no compile: %v, %v", same, err)
		}
		if same, err := compare(file(compiled), file(""), io.Discard, nil); err != nil || same {
			t.Errorf("a compile and none: %v, %v", same, err)
		}
	}
}

// A compile that panics is a fault whether the base's does so too or not: a dump's counts
// say how many did.
func TestPanickedCompilesAreCounted(t *testing.T) {
	t.Parallel()
	if n := panicked([]byte("root/a.js\t0123456789abcdef\t6\t0\t0\nroot/b.js\t0123456789abcdef\t3\t1\t2\nroot/c.js\t0123456789abcdef\t5\t0\t1\n")); n != 3 {
		t.Errorf("%d compiles panicked, want 3", n)
	}
	var out bytes.Buffer
	if err := dumpAll(&out, io.Discard, []string{write(t, "a.js", script)}, options{modes: "script,strict"}); err != nil {
		t.Fatal(err)
	}
	if n := panicked(out.Bytes()); n != 0 {
		t.Errorf("%d compiles panicked of a script in order:\n%s", n, &out)
	}
}
