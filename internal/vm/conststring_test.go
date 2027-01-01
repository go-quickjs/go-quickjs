package vm

import "testing"

// TestConstStringShared pins string constants of one text as one string
// of the runtime's, which === then finds equal by identity: two functions'
// literals, and a script's run later, share it while it lives; one no
// constant holds any more is swept out of the table.
func TestConstStringShared(t *testing.T) {
	r := newTestRuntime(t, Config{})
	defer r.Close()
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	a, b := r.constString("forward"), r.constString("forward")
	r.heap.PinValue(Str(a).HeapValue())
	if a != b {
		t.Fatal("two constants of one text made two strings")
	}
	if c := r.constString("backward"); c == a || r.strGo(c) != "backward" {
		t.Fatal("a constant of another text shares its string")
	}
	for i := 0; i < 2000; i++ {
		r.constString("x" + string(rune('a'+i%26)) + string(rune('a'+i/26%26)) + string(rune('a'+i/676)))
		if i%500 == 0 {
			r.heap.CollectMajor()
		}
	}
	r.heap.CollectMajor()
	r.constString("last")
	if n := len(r.strConsts); n > 1500 {
		t.Errorf("%d strings kept of constants no value holds", n)
	}
}

// TestConstStringEmpty pins the empty string's constant, the runtime's
// one empty string (emptyString), static data, held weakly as any other
// constant's string -- Go 1.24's weak.Make faulted on a pointer to no
// heap object ("getWeakHandle on invalid pointer"), and the empty string
// was kept out of the table -- and a script's empty literals are it.
func TestConstStringEmpty(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	for range 2 {
		if s := r.constString(""); s != emptyString {
			t.Fatal("the empty constant is not the runtime's empty string")
		}
	}
	if p, ok := r.strConsts[""]; !ok || p != emptyString {
		t.Error("the empty string in the constants' table is not the runtime's empty string")
	}
	fn := compileForTest(t, `var a = "", b = ""; function f() { return "" } [a === b, f() === a, typeof f(), ("" + "x").length].join()`)
	v, err := r.Run(fn)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "true,true,string,1" {
		t.Errorf("got %s, want true,true,string,1", got)
	}
}
