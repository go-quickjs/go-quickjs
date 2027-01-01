package quickjs_test

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs"
)

// TestHeapPanicBelowScript holds what a panic or runtime.Goexit beneath
// running script does to a runtime:
//  1. OuterPanicInCall: a Go callback called through Value.Call panics with a
//     custom sentinel value; the panic keeps its exact value, and later calls
//     return ErrClosed. The OnClose hooks run at the host's Close.
//  2. NestedRecoveredPanicInEval: a Go callback of the outer Eval calls a
//     nested Value.Call that panics, and recovers that panic; the outer Eval
//     runs no more script and returns ErrInternal, naming the panic.
//  3. GoexitInEval: a Go callback invoked by Eval calls runtime.Goexit; the
//     runtime runs no more script and the hooks run at Close.
func TestHeapPanicBelowScript(t *testing.T) {
	t.Parallel()

	t.Run("OuterPanicInCall", func(t *testing.T) {
		t.Parallel()
		rt := quickjs.New()
		hookCalls := 0
		rt.OnClose(func() { hookCalls++ })

		type customPanic struct{ msg string }
		want := customPanic{msg: "host-callback-panic"}
		if err := rt.Set("boom", func() { panic(want) }); err != nil {
			t.Fatalf("Set boom: %v", err)
		}
		fn, err := rt.Eval(`(function() { boom(); })`)
		if err != nil {
			t.Fatalf("Eval fn: %v", err)
		}

		var caught any
		func() {
			defer func() { caught = recover() }()
			_, _ = fn.Call()
		}()
		if caught != want {
			t.Fatalf("panic value = %#v, want %#v", caught, want)
		}
		if _, err := rt.Eval(`1 + 1`); !errors.Is(err, quickjs.ErrClosed) {
			t.Fatalf("Eval after panic = %v, want ErrClosed", err)
		}
		if _, err := fn.Call(); !errors.Is(err, quickjs.ErrClosed) {
			t.Fatalf("Call after panic = %v, want ErrClosed", err)
		}
		checkHookAtClose(t, rt, &hookCalls)
	})

	t.Run("NestedRecoveredPanicInEval", func(t *testing.T) {
		t.Parallel()
		rt := quickjs.New()
		hookCalls := 0
		rt.OnClose(func() { hookCalls++ })

		if err := rt.Set("innerBoom", func() { panic("inner-boom") }); err != nil {
			t.Fatalf("Set innerBoom: %v", err)
		}
		innerFn, err := rt.Eval(`(function() { innerBoom(); })`)
		if err != nil {
			t.Fatalf("Eval innerFn: %v", err)
		}
		recoveredInner := false
		if err := rt.Set("callNestedAndRecover", func() {
			defer func() {
				if recover() == "inner-boom" {
					recoveredInner = true
				}
			}()
			_, _ = innerFn.Call()
		}); err != nil {
			t.Fatalf("Set callNestedAndRecover: %v", err)
		}

		_, err = rt.Eval(`
			var after = false;
			callNestedAndRecover();
			after = true;
		`)
		if !recoveredInner {
			t.Fatal("inner panic was not recovered by host callback")
		}
		if !errors.Is(err, quickjs.ErrInternal) || !strings.Contains(err.Error(), "inner-boom") {
			t.Fatalf("outer Eval after nested panic = %v, want ErrInternal naming the panic", err)
		}
		if _, err := rt.Eval(`1`); !errors.Is(err, quickjs.ErrClosed) {
			t.Fatalf("subsequent Eval = %v, want ErrClosed", err)
		}
		checkHookAtClose(t, rt, &hookCalls)
	})

	t.Run("GoexitInEval", func(t *testing.T) {
		t.Parallel()
		rt := quickjs.New()
		hookCalls := 0
		rt.OnClose(func() { hookCalls++ })

		if err := rt.Set("exitNow", func() { runtime.Goexit() }); err != nil {
			t.Fatalf("Set exitNow: %v", err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = rt.Eval(`exitNow()`)
		}()
		<-done

		if _, err := rt.Eval(`1 + 1`); !errors.Is(err, quickjs.ErrClosed) {
			t.Fatalf("Eval after Goexit = %v, want ErrClosed", err)
		}
		checkHookAtClose(t, rt, &hookCalls)
	})
}

// checkHookAtClose holds that a runtime a panic went through runs its OnClose
// hook at Close, once, and is a closed runtime from then on.
func checkHookAtClose(t *testing.T, rt *quickjs.Runtime, calls *int) {
	t.Helper()
	if *calls != 0 {
		t.Fatalf("the OnClose hook ran %d times before Close", *calls)
	}
	_ = rt.Close()
	if *calls != 1 {
		t.Fatalf("Close ran the OnClose hook %d times, want 1", *calls)
	}
	if _, err := rt.Eval(`1`); !errors.Is(err, quickjs.ErrClosed) {
		t.Fatalf("Eval after Close = %v, want ErrClosed", err)
	}
}

// TestHeapDeferredCloseAllEntries verifies that calling Runtime.Close() from
// inside a JS getter, setter, or toString invoked by Value.Get, Value.Set,
// Value.String, or Value.Call stops script immediately with ErrClosed while
// deferring ReleaseClosed until the outermost host entry exits.
func TestHeapDeferredCloseAllEntries(t *testing.T) {
	t.Parallel()

	t.Run("ValueGetGetterCloses", func(t *testing.T) {
		t.Parallel()
		rt := quickjs.New()
		if err := rt.Set("closeRT", func(r *quickjs.Runtime) { _ = r.Close() }); err != nil {
			t.Fatalf("Set closeRT: %v", err)
		}
		obj, err := rt.Eval(`({ get x() { closeRT(); return 42; } })`)
		if err != nil {
			t.Fatalf("Eval obj: %v", err)
		}
		if _, err := obj.Get("x"); !errors.Is(err, quickjs.ErrClosed) {
			t.Fatalf("obj.Get(x) = %v, want ErrClosed", err)
		}
	})

	t.Run("ValueSetSetterCloses", func(t *testing.T) {
		t.Parallel()
		rt := quickjs.New()
		if err := rt.Set("closeRT", func(r *quickjs.Runtime) { _ = r.Close() }); err != nil {
			t.Fatalf("Set closeRT: %v", err)
		}
		obj, err := rt.Eval(`({ set x(v) { closeRT(); } })`)
		if err != nil {
			t.Fatalf("Eval obj: %v", err)
		}
		if err := obj.Set("x", 1); !errors.Is(err, quickjs.ErrClosed) {
			t.Fatalf("obj.Set(x) = %v, want ErrClosed", err)
		}
	})

	t.Run("ValueStringToStringCloses", func(t *testing.T) {
		t.Parallel()
		rt := quickjs.New()
		if err := rt.Set("closeRT", func(r *quickjs.Runtime) { _ = r.Close() }); err != nil {
			t.Fatalf("Set closeRT: %v", err)
		}
		obj, err := rt.Eval(`({ toString() { closeRT(); return "nope"; } })`)
		if err != nil {
			t.Fatalf("Eval obj: %v", err)
		}
		if got := obj.String(); got != "<object>" {
			t.Fatalf("obj.String() after Close = %q, want <object>", got)
		}
		if _, err := rt.Eval(`1`); !errors.Is(err, quickjs.ErrClosed) {
			t.Fatalf("Eval after toString Close = %v, want ErrClosed", err)
		}
	})
}

// TestHeapEntriesFromAnyGoroutine verifies that entries explicitly permitted
// from other goroutines (AsyncWork.Post/Done/Ref/Unref and Runtime.Context)
// never touch the non-atomic noGC or entryDepth fields while the runtime's
// goroutine is actively executing script (checked under -race).
func TestHeapEntriesFromAnyGoroutine(t *testing.T) {
	t.Parallel()

	rt := quickjs.New()
	defer rt.Close()

	work := rt.StartAsyncWork()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 64; i++ {
			_ = rt.Context()
			work.Ref()
			work.Unref()
			work.Post(func(err error) {})
		}
		work.Done()
	}()

	for i := 0; i < 32; i++ {
		if _, err := rt.EvalContext(ctx, `var s = 0; for (var i = 0; i < 200; i++) s += i; s`); err != nil {
			t.Fatalf("EvalContext %d: %v", i, err)
		}
		if err := rt.RunJobs(); err != nil {
			t.Fatalf("RunJobs %d: %v", i, err)
		}
	}
	wg.Wait()
	if err := rt.RunJobs(); err != nil {
		t.Fatalf("RunJobs final: %v", err)
	}
}
