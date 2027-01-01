package vm

import (
	"testing"
)

// TestHeapBorrowGoRequiresNoGC verifies that String.BorrowGo and
// String.BorrowUnits16 succeed inside a noGC critical section and panic when
// called with noGC == 0.
func TestHeapBorrowGoRequiresNoGC(t *testing.T) {
	t.Parallel()

	r := newTestRuntime(t, Config{})
	defer func() { r.Close(); r.ReleaseClosed() }()

	ascii := r.newString("hello_world")
	utf := r.newString("héllo😀")

	// Calling outside noGC must panic.
	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"BorrowGo", func() { _ = r.strBorrowGo(ascii) }},
		{"BorrowUnits16", func() { _ = r.strBorrowUnits16(utf) }},
	} {
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			tc.fn()
		}()
		if recovered == nil {
			t.Fatalf("%s with noGC==0 did not panic", tc.name)
		}
	}

	// Inside noGC, both return exact views.
	r.EnterNoGC()
	if got := r.strBorrowGo(ascii); got != "hello_world" {
		t.Fatalf("BorrowGo = %q, want hello_world", got)
	}
	if got := r.strBorrowUnits16(utf); len(got) != r.strLen(utf) {
		t.Fatalf("BorrowUnits16 len = %d, want %d", len(got), r.strLen(utf))
	}
	r.LeaveNoGC()
}

// TestHeapCopyGoSafeAcrossClose verifies that strCopyGo gives a copy of Go's
// own of a rope of ASCII and other text, which can be read after
// Runtime.Close().
func TestHeapCopyGoSafeAcrossClose(t *testing.T) {
	t.Parallel()

	r := newTestRuntime(t, Config{})
	v, err := r.Run(compileForTest(t, `("abc_" + "def_" + "ghi") + "😀"`))
	if err != nil {
		t.Fatal(err)
	}
	s := v.String()
	goCopy := r.strCopyGo(s)

	r.Close()
	r.ReleaseClosed()

	if goCopy != "abc_def_ghi😀" {
		t.Fatalf("CopyGo after Close = %q", goCopy)
	}
}
