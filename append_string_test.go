package quickjs_test

import (
	"bytes"
	"context"
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
)

// appended are values of each kind, and strings in each of the forms that the heap has for
// them. Each is made anew for each reading: a read may leave a string in another form.
var appended = []string{
	"undefined", "null", "true", "false", "0", "-0", "42", "-1.5", "1e21", "5e-324", "NaN", "-Infinity",
	"5n", "-(2n ** 200n)", "2n ** 63n",
	`""`, `"a"`, `"1234567"`, `"12345678"`, `"123456789"`, `"é"`, `"一二"`, `"\u{1f600}"`,
	`"a\ud800b"`, `"\udc00"`, `"ab".repeat(5000)`, `"é一\u{1f600}".repeat(2000)`,
	// Cut from others.
	`("0123456789".repeat(40)).slice(3, 300)`, `("é一b".repeat(200)).substring(5, 401)`,
	// Joined: of long and of short pieces, to the left and to the right, and half a pair to
	// the other half.
	`"x".repeat(100) + "y".repeat(100)`,
	`(() => { let s = ""; for (let i = 0; i < 2000; i++) s += i; return s })()`,
	`(() => { let s = ""; for (let i = 0; i < 300; i++) s += "é" + i + "一".repeat(i % 20); return s })()`,
	`(() => { let s = ""; for (let i = 0; i < 300; i++) s = i + "-" + s; return s })()`,
	`(() => { let a = "l".repeat(40), b = "r".repeat(50); for (let i = 0; i < 6; i++) { a = a + b; b = b + a } return a + b })()`,
	`(() => { let a = "l".repeat(40) + "\ud83d", b = "\ude00" + "r".repeat(40); return a + b + "\ud83d" + a + "\ude00" })()`,
	// Converted by script.
	`[1, [2, 3], "é"]`, `({})`, `(function f() { return 1 })`,
	`({ toString() { return "x".repeat(60) + this.n }, n: 7 })`, `({ toString: undefined, valueOf() { return 12 } })`,
}

// opened is a runtime that is closed as the test ends.
func opened(t *testing.T) *quickjs.Runtime {
	rt := quickjs.New()
	t.Cleanup(func() { rt.Close() })
	return rt
}

// TestAppendString: the text is String's byte for byte, after what the buffer has, and
// nothing else of the buffer is written.
func TestAppendString(t *testing.T) {
	t.Parallel()
	for name, rt := range map[string]*quickjs.Runtime{"": opened(t), " as each safepoint collects": newStressed(t)} {
		for _, src := range appended {
			want := mustEval(t, rt, src).String()
			const head = "head"
			for _, room := range []int{0, len(want) - 1, len(want), len(want) + 1, len(want) + 20} {
				if room < 0 {
					continue
				}
				whole := bytes.Repeat([]byte{0xff}, len(head)+room)
				copy(whole, head)
				got, err := mustEval(t, rt, src).AppendString(whole[:len(head)])
				if err != nil || string(got) != head+want {
					t.Fatalf("%s%s with room for %d of %d bytes: %.80q, %v, want %.80q", src, name, room, len(want), got, err, head+want)
				}
				if in := &got[0] == &whole[0]; in != (room >= len(want)) {
					t.Errorf("%s%s with room for %d of %d bytes: in the buffer: %v", src, name, room, len(want), in)
				}
				after := whole[len(head):]
				if room >= len(want) {
					after = after[len(want):]
				}
				if string(whole[:len(head)]) != head || len(bytes.Trim(after, "\xff")) != 0 {
					t.Errorf("%s%s with room for %d of %d bytes: the buffer has %.80q", src, name, room, len(want), whole)
				}
			}
			if got, err := mustEval(t, rt, src).AppendString(nil); err != nil || string(got) != want {
				t.Errorf("%s%s to none: %.80q, %v, want %.80q", src, name, got, err, want)
			}
		}
	}
}

// keepsBuffer calls AppendString, which is to fail, and returns its error.
func keepsBuffer(t *testing.T, what string, v quickjs.Value) error {
	t.Helper()
	whole := []byte("head and more")
	got, err := v.AppendString(whole[:4])
	if err == nil || len(got) != 4 || &got[0] != &whole[0] || string(whole) != "head and more" {
		t.Errorf("%s: %q, %v, the buffer %q, want an error and the buffer as it was", what, got, err, whole)
	}
	return err
}

// TestAppendStringErrors: where String has a placeholder there is an error, and the buffer
// is as it was.
func TestAppendStringErrors(t *testing.T) {
	t.Parallel()
	rt := opened(t)
	for _, c := range []struct{ src, want string }{
		{`Symbol("s")`, "TypeError: cannot convert a symbol to a string"},
		{`({ toString() { throw new RangeError("no") } })`, "RangeError: no"},
		{`({ toString() { return {} }, valueOf() { return {} } })`, "TypeError: cannot convert an object to a primitive value"},
		{`Object.create(null)`, "TypeError: cannot convert an object to a primitive value"},
	} {
		v := mustEval(t, rt, c.src)
		var thrown *quickjs.Error
		if err := keepsBuffer(t, c.src, v); !errors.As(err, &thrown) || err.Error() != c.want {
			t.Errorf("%s: %v, want the exception %s", c.src, err, c.want)
		}
		if s := v.String(); s != "<"+v.Kind().String()+">" {
			t.Errorf("%s: String is %q", c.src, s)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	var inner error
	f := mustEval(t, rt, `(f, o) => f(o)`)
	_, _ = f.CallContext(ctx, func(o quickjs.Value) { cancel(); inner = keepsBuffer(t, "stopped", o) },
		mustEval(t, rt, `({ toString() { for (;;); } })`))
	if !errors.Is(inner, context.Canceled) {
		t.Errorf("stopped: %v, want %v", inner, context.Canceled)
	}
	limited := quickjs.New(quickjs.WithMemoryLimit(32 << 20))
	defer limited.Close()
	v := mustEval(t, limited, `({ toString() { for (const a = [];;) a.push(new Array(1e4).fill(0)) } })`)
	if err := keepsBuffer(t, "at the memory's limit", v); !errors.Is(err, quickjs.ErrMemoryLimit) {
		t.Errorf("at the memory's limit: %v, want %v", err, quickjs.ErrMemoryLimit)
	}
	full := opened(t)
	if err := full.Set("exhaust", func() {
		h := hostaccess.VM(full).Heap()
		_, _ = h.AllocValueArray(heap.KindValueArray, h.MaxElems()+1) // more than any storage holds
	}); err != nil {
		t.Fatal(err)
	}
	v = mustEval(t, full, `({ toString() { exhaust() } })`)
	if err := keepsBuffer(t, "with no memory at all", v); !errors.Is(err, quickjs.ErrMemoryLimit) {
		t.Errorf("with no memory at all: %v, want %v", err, quickjs.ErrMemoryLimit)
	}
}

// TestAppendStringOfTheClosed: what lies in the heap is refused, as String refuses it, and
// what lies in the Value has its text.
func TestAppendStringOfTheClosed(t *testing.T) {
	t.Parallel()
	lies := []string{"undefined", "null", "true", "1.5", "-0", "12n"}
	const symbol = `Symbol("s")`
	heaped := []string{`"text"`, `"x".repeat(100) + "y".repeat(100)`, symbol, `({})`, "2n ** 200n"}
	rt := quickjs.New()
	s := rt.NewScope()
	values := map[string]quickjs.Value{}
	for _, src := range append(heaped, lies...) {
		values[src] = mustEval(t, rt, src)
		released, scoped := mustEval(t, rt, src), s.Value(values[src])
		released.Release()
		values["released "+src], values["scoped "+src] = released, scoped
	}
	s.Close()
	check := func(how, src string, refused bool) {
		v := values[how+src]
		if refused {
			if err := keepsBuffer(t, how+src, v); !errors.Is(err, quickjs.ErrClosed) || v.String() != "<closed>" {
				t.Errorf("%s%s: %v and %q, want ErrClosed", how, src, err, v)
			}
		} else if got, err := v.AppendString(nil); err != nil || string(got) != v.String() || string(got) == "<closed>" {
			t.Errorf("%s%s: %q, %v, want %q", how, src, got, err, v)
		}
	}
	for _, closed := range []bool{false, true} {
		if closed {
			rt.Close()
		}
		for _, how := range []string{"", "released ", "scoped "} {
			for _, src := range heaped {
				if closed || how != "" || src != symbol { // which has no text at all
					check(how, src, closed || how != "")
				}
			}
			for _, src := range lies {
				check(how, src, false)
			}
		}
	}
	if got, err := (quickjs.Value{}).AppendString([]byte("a")); err != nil || string(got) != "a0" {
		t.Errorf("the zero Value: %q, %v", got, err)
	}

	for _, src := range []string{`({ toString() { close(); return "text" } })`, `({ toString: close })`} {
		rt := quickjs.New()
		if err := rt.Set("close", func() string { rt.Close(); return "text" }); err != nil {
			t.Fatal(err)
		}
		if err := keepsBuffer(t, src, mustEval(t, rt, src)); !errors.Is(err, quickjs.ErrClosed) {
			t.Errorf("%s: %v, want ErrClosed", src, err)
		}
		if !hostaccess.VM(rt).HeapClosed() {
			t.Errorf("%s: the heap is open still", src)
		}
	}
}

// TestAppendStringAfterTheConversion: a script that writes into the buffer as the value is
// converted has done so before the text is appended.
func TestAppendStringAfterTheConversion(t *testing.T) {
	t.Parallel()
	rt := opened(t)
	whole, ok := mustEval(t, rt, `globalThis.u = new Uint8Array(8).fill(46)`).Bytes()
	if !ok {
		t.Fatal("no bytes")
	}
	got, err := mustEval(t, rt, `({ toString() { u.fill(45); return "abc" } })`).AppendString(whole[:2])
	if err != nil || string(got) != "--abc" || string(whole) != "--abc---" {
		t.Errorf("%q, %v, and the buffer %q", got, err, whole)
	}
}

// TestValueIsNoTextMarshaler: encoding/json and log/slog do not take a Value for text.
func TestValueIsNoTextMarshaler(t *testing.T) {
	t.Parallel()
	rt := opened(t)
	for _, v := range []quickjs.Value{{}, mustEval(t, rt, `"text"`), mustEval(t, rt, `({ a: 1 })`)} {
		for _, p := range []any{v, &v} {
			if _, ok := p.(encoding.TextAppender); ok {
				t.Errorf("%T is an encoding.TextAppender", p)
			}
			if _, ok := p.(encoding.TextMarshaler); ok {
				t.Errorf("%T is an encoding.TextMarshaler", p)
			}
		}
		if got, err := json.Marshal(v); err != nil || string(got) != "{}" {
			t.Errorf("json.Marshal gives %s, %v, want {}", got, err)
		}
		var b strings.Builder
		log := slog.New(slog.NewTextHandler(&b, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key != "v" {
				return slog.Attr{}
			}
			return a
		}}))
		log.Info("", "v", v)
		want := "v=" + v.String()
		if strings.Contains(want, " ") {
			want = fmt.Sprintf("v=%q", v.String())
		}
		if got := strings.TrimSpace(b.String()); got != want {
			t.Errorf("slog writes %s, want %s", got, want)
		}
	}
}

// TestAppendStringAllocatesNothing: a string for which there is room takes nothing of Go's
// heap, flat, of 16-bit units, cut or joined.
func TestAppendStringAllocatesNothing(t *testing.T) {
	// Serial: counts the process's allocations (testing.AllocsPerRun).
	if checksPointers() {
		t.Skip("checkptr's instrumentation has variables on the heap")
	}
	rt := opened(t)
	buf := make([]byte, 0, 1<<16)
	for _, src := range []string{
		`"a"`, `"ab".repeat(5000)`, `"é一".repeat(2000)`, `("0123456789".repeat(40)).slice(3, 300)`, `"x".repeat(100) + "y".repeat(100)`,
		`(() => { let s = ""; for (let i = 0; i < 2000; i++) s += i; return s })()`, "42", "true",
	} {
		v := mustEval(t, rt, src)
		var err error
		// Go's alone: nothing is made on the engine's heap, which the walk only reads.
		if n := testing.AllocsPerRun(100, func() { _, err = v.AppendString(buf) }); err != nil || n != 0 && !apitest.Forced() {
			t.Errorf("%s: %v allocations, %v, want none", src, n, err)
		}
	}
}
