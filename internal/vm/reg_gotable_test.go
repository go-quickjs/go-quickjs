package vm

import "testing"

// regGoTableRuntime runs src as register code by the Go table's loop
// (QJS_NONATIVE) or the native handlers, and returns the runtime and its
// answer.
func regGoTableRuntime(t *testing.T, src string, native bool) (*Runtime, string) {
	t.Helper()
	fn := compileForTest(t, src)
	r := newTestRuntime(t, nativeConfig(native))
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	v, err := r.Run(fn)
	if err != nil {
		t.Fatalf("native %v: %v", native, err)
	}
	return r, r.strGo(v.String())
}

func regGlobalFn(t *testing.T, r *Runtime, name string) Value {
	t.Helper()
	v, err := r.getProp(r.global, r.atoms.intern(name), Obj(r.global))
	if err != nil || !v.IsObject() || r.objFn(v.Object()) == nil {
		t.Fatalf("%s = %v, %v", name, v, err)
	}
	return v
}

// TestRegGoTableLeafCallbackKept: a callback whose body is a leaf the
// frameless evaluator gives up on -- a sum of BigInts past a word -- is the built-in's
// kept callback in the Go table's loop once the evaluator has given up on
// it (pureMiss), rather than callDirect's at each call, which tried the
// evaluator and then entered a frame. Its answers are the same.
func TestRegGoTableLeafCallbackKept(t *testing.T) {
	t.Parallel()
	src := `
		var f = (acc, x) => acc + x
		var a = []
		for (var i = 0; i < 10; i++) a[i] = 2n ** 64n + BigInt(i) * 3n
		var s = 0n
		for (var j = 0; j < 100; j++) s += a.reduce(f, 0n) + [1n, 2n].reduce(f, 5n)
		String(s)`
	r, got := regGoTableRuntime(t, src, false)
	if want := "18446744073709551630300"; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	fv := regGlobalFn(t, r, "f")
	if m := r.objFn(fv.Object()).closure.pureMiss; m < pureMissLimit {
		t.Fatalf("pureMiss %d: the evaluator has not given up on the body", m)
	}
	cb := r.regCallbackOf(fv, Undefined)
	if cb == nil {
		t.Fatal("no kept callback for a leaf the evaluator gave up on, in the Go table")
	}
	cb.end()
}
