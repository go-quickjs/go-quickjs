package vm

import (
	"slices"
	"testing"
)

func TestThrowKeepsStackAcrossCalls(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	src := "throw 7"
	for depth := 1; depth <= 6; depth++ {
		_, err := r.Run(compileForTest(t, src))
		th, ok := err.(*Thrown)
		if !ok || th.Value.Number() != 7 || th.Cause() != nil {
			t.Fatalf("depth %d: %v", depth, err)
		}
		stack := th.Stack()
		if len(stack) != depth {
			t.Fatalf("depth %d: %v", depth, stack)
		}
		_, err = r.Run(compileForTest(t, "throw 9"))
		if err == nil || th.Value.Number() != 7 || !slices.Equal(th.Stack(), stack) {
			t.Fatalf("depth %d: later throw changed the exception", depth)
		}
		src = "(function nested(){" + src + "})()"
	}
}

func TestDirectCatchKeepsEscapingThrow(t *testing.T) {
	t.Parallel()
	checkDirectCatch(t, newTestRuntime(t, Config{}))
}

func checkDirectCatch(t *testing.T, r *Runtime) {
	_, err := r.Run(compileForTest(t, `
 function raise(x) { with ({}) { throw x } }
 function exercise() {
   for (let i=0; i<1000; i++) {
     let x = {i}
     try { raise(x) } catch (e) {
       try { raise(i) } catch (n) { if (n !== i || e !== x) throw "wrong value" }
     }
   }
   raise(42)
 }
 exercise()`))
	th, ok := err.(*Thrown)
	if !ok || th.local || th.Value.Number() != 42 || len(th.Stack()) != 3 {
		t.Fatalf("escaping throw: %+v", err)
	}
	if r.caught == nil || !r.caught.Value.IsUndefined() {
		t.Fatal("handler did not return an empty wrapper")
	}
}

func TestDirectCatchAcrossHostCall(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	var kept *Thrown
	r.defMethod(r.global, "relay", 1, func(r *Runtime, _ Value, args []Value) (Value, error) {
		v, err := r.Call(args[0], Undefined, nil)
		kept, _ = err.(*Thrown)
		return v, err
	})
	_, err := r.Run(compileForTest(t, `
 function raise() { throw 17 }
 try { relay(raise) } catch (e) { if (e !== 17) throw e }
 for(let i=0;i<100;i++) { try { raise() } catch {} }
 `))
	if err != nil || kept == nil || kept.local || kept.Value.Number() != 17 || len(kept.Stack()) < 2 {
		t.Fatalf("host retained %+v, script returned %v", kept, err)
	}
}

func TestThrowToLocalHandler(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	v, err := r.Run(compileForTest(t, `
let value = {}, log = "";
try {
    try { throw value }
    finally { log += "f" }
} catch (e) {
    if (e === value) log += "c";
}
log === "fc"`))
	if err != nil || !v.IsBool() || !v.BoolValue() {
		t.Fatalf("local throw: %v, %v", v, err)
	}
	if r.caught != nil {
		t.Fatal("local throw borrowed a Thrown")
	}
}
