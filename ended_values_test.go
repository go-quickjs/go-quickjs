package quickjs_test

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// endedKind is a value of each kind, with what it answers while it can be read (open), and once
// it was released or its runtime closed (ended): its Kind, whether it IsString, IsObject,
// IsArray and IsFunction, its Bool, String, Float and Int. A value that has no place in the heap
// has nothing that could end; what lay there is refused.
type endedKind struct {
	src, open, ended string
	inHeap           bool
}

var endedKinds = []endedKind{
	{`undefined`, `undefined 0000 false "undefined" NaN 0`, `undefined 0000 false "undefined" NaN 0`, false},
	{`null`, `null 0000 false "null" 0 0`, `null 0000 false "null" 0 0`, false},
	{`true`, `boolean 0000 true "true" 1 1`, `boolean 0000 true "true" 1 1`, false},
	{`-0`, `number 0000 false "0" -0 0`, `number 0000 false "0" -0 0`, false},
	{`1.5`, `number 0000 true "1.5" 1.5 1`, `number 0000 true "1.5" 1.5 1`, false},
	{`0n`, `bigint 0000 false "0" NaN 0`, `bigint 0000 false "0" NaN 0`, false},
	{`-5n`, `bigint 0000 true "-5" NaN 0`, `bigint 0000 true "-5" NaN 0`, false},
	{`""`, `string 1000 false "" 0 0`, `string 1000 false "<closed>" NaN 0`, true},
	{`"1" + made`, `string 1000 true "12" 12 12`, `string 1000 false "<closed>" NaN 0`, true},
	{`"ab".repeat(20) + made`, `string 1000 true "abababababababababababababababababababab2" NaN 0`, `string 1000 false "<closed>" NaN 0`, true},
	{`(1n << 90n) + BigInt(made)`, `bigint 0000 true "1237940039285380274899124226" NaN 0`, `bigint 0000 false "<closed>" NaN 0`, true},
	{`Symbol("s")`, `symbol 0000 true "<symbol>" NaN 0`, `symbol 0000 false "<closed>" NaN 0`, true},
	{`({a: 1, toString() { return "mine" }})`, `object 0100 true "mine" NaN 0`, `object 0100 false "<closed>" NaN 0`, true},
	{`[1]`, `array 0110 true "1" 1 1`, `object 0100 false "<closed>" NaN 0`, true},
	{`new Proxy([1], {})`, `array 0110 true "1" 1 1`, `object 0100 false "<closed>" NaN 0`, true},
	{`() => 1`, `function 0101 true "() => 1" NaN 0`, `object 0100 false "<closed>" NaN 0`, true},
	{`new TypeError("bad")`, `object 0100 true "TypeError: bad" NaN 0`, `object 0100 false "<closed>" NaN 0`, true},
}

func endedAnswer(v quickjs.Value) string {
	bits := ""
	for _, is := range []bool{v.IsString(), v.IsObject(), v.IsArray(), v.IsFunction()} {
		bits += map[bool]string{false: "0", true: "1"}[is]
	}
	return fmt.Sprintf("%s %s %t %q %v %d", v.Kind(), bits, v.Bool(), v.String(), v.Float(), v.Int())
}

// checkEnded holds what gives an error to ErrClosed, of v's methods and of its own runtime rt
// where it is handed v, and that of another, which refuses each Value of rt's; and what gives
// none to finding nothing.
func checkEnded(t *testing.T, how string, v quickjs.Value, rt, other *quickjs.Runtime) {
	t.Helper()
	errs := map[string]error{}
	_, errs["Get"] = v.Get("a")
	errs["Set"] = v.Set("b", 2)
	_, errs["Index"] = v.Index(0)
	_, errs["Equal"] = v.Equal(v)
	_, errs["Call"] = v.Call()
	_, errs["New"] = v.New()
	_, errs["Await"] = v.Await(nil)
	var into any
	errs["Decode"] = v.Decode(&into)
	errs["handed to Set"] = rt.Set("x", v)
	_, errs["handed to Encode"] = rt.Encode(v)
	_, errs["in a list handed to Encode"] = rt.Encode([]any{1, map[string]any{"a": v}})
	_, errs["handed to NewArray"] = rt.NewArray(1, v)
	errs["handed to Throw"] = rt.Throw(v)
	_, errs["handed to Serialize"] = rt.Serialize(v, nil)
	errs["handed to SetModuleValues"] = rt.SetModuleValues("m", map[string]quickjs.Value{"a": v})
	_, errs["handed to NewRealm"] = rt.NewRealm(quickjs.WithSandbox(v))
	errs["handed to Resolve"] = rt.NewPromise().Resolve(v)
	errs["handed to Reject"] = rt.NewPromise().Reject(v)
	rt.Set("give", func() quickjs.Value { return v })
	_, errs["a Go function's result"] = rt.Eval(`give()`)
	for name, err := range errs {
		if !errors.Is(err, quickjs.ErrClosed) {
			t.Errorf("%s: %s gives %v, want ErrClosed", how, name, err)
		}
	}
	if b, ok := v.Bytes(); v.Len() != 0 || v.Keys() != nil || b != nil || ok || into != nil || v.SetCloneBrand(quickjs.CloneHost) {
		t.Errorf("%s: it has a length of %d, the keys %q, the bytes %v and the Go value %v, or takes a brand", how, v.Len(), v.Keys(), b, into)
	}
	if rt.SetAsyncContext(v); !rt.AsyncContext().IsUndefined() && rt.AsyncContext() != (quickjs.Value{}) {
		t.Errorf("%s: it is its runtime's async context", how)
	}
	if text := fmt.Sprintf("%v %s", v, v); text != v.String()+" "+v.String() {
		t.Errorf("%s: fmt gives %q", how, text)
	}

	take, err := other.Eval(`(x) => x`)
	if err != nil {
		t.Fatal(err)
	}
	p := other.NewPromise()
	foreign := map[string]error{"Set": other.Set("x", v), "Throw": other.Throw(v), "Resolve": p.Resolve(v), "Reject": p.Reject(v)}
	_, foreign["Call"] = take.Call(v)
	_, foreign["Call's this"] = take.CallWithThis(v)
	_, foreign["Equal"] = take.Equal(v)
	for name, err := range foreign {
		if !errors.Is(err, quickjs.ErrForeignValue) && !(name == "Equal" && errors.Is(err, quickjs.ErrClosed)) {
			t.Errorf("%s: handed to another runtime's %s it gives %v, want ErrForeignValue", how, name, err)
		}
	}
	if other.SetAsyncContext(v); !other.AsyncContext().IsUndefined() {
		t.Errorf("%s: it is another runtime's async context", how)
	}
}

// endedValues makes of each kind two Values of one thing, and one of its equal made apart.
func endedValues(t *testing.T, rt *quickjs.Runtime) (vals [][3]quickjs.Value) {
	t.Helper()
	for _, k := range endedKinds {
		var of [3]quickjs.Value
		for i, src := range []string{"made = 2; x = (" + k.src + ")", "x", "(" + k.src + ")"} {
			v, err := rt.Eval(src)
			if err != nil {
				t.Fatalf("%s: %v", k.src, err)
			}
			of[i] = v
		}
		vals = append(vals, of)
	}
	return vals
}

func releaseAll(vals []quickjs.Value) {
	for _, v := range vals {
		v.Release()
	}
}

// breakHeap leaves rt's heap as a panic within a collection does.
func breakHeap(rt *quickjs.Runtime) {
	apitest.Heap(rt).TraceRoots = func(*heap.Visitor) { panic("a fault of the collector's") }
	defer func() { recover() }()
	rt.GC()
}

// TestEndedValues: a value that was released, by hand, with its scope, or with all else of its
// runtime, which the host closed or a panic broke, answers with what lies in the Value itself: what kind it
// is, and of an object not even which; and a number, a boolean, undefined, null and a BigInt
// of few bits whole. A copy of it says the same, on another goroutine too.
func TestEndedValues(t *testing.T) {
	t.Parallel()
	for _, w := range []struct {
		how    string
		closed bool // the runtime is
		twins  bool // two Values of one thing are equal yet
		scoped bool // they are of a scope, which ends after that
		end    func(rt *quickjs.Runtime, vals []quickjs.Value)
	}{
		{"released", false, false, false, func(rt *quickjs.Runtime, vals []quickjs.Value) { releaseAll(vals) }},
		{"closed", true, true, false, func(rt *quickjs.Runtime, vals []quickjs.Value) { rt.Close() }},
		{"closed by its script", true, true, false, func(rt *quickjs.Runtime, vals []quickjs.Value) {
			rt.Set("close", func() { rt.Close() })
			rt.Eval(`close()`)
		}},
		{"released, then closed", true, false, false, func(rt *quickjs.Runtime, vals []quickjs.Value) { releaseAll(vals); rt.Close() }},
		{"closed, then released", true, false, false, func(rt *quickjs.Runtime, vals []quickjs.Value) { rt.Close(); releaseAll(vals) }},
		{"broken", true, true, false, func(rt *quickjs.Runtime, vals []quickjs.Value) { breakHeap(rt); rt.Close() }},
		{"broken, released, then closed", true, false, false, func(rt *quickjs.Runtime, vals []quickjs.Value) { breakHeap(rt); releaseAll(vals); rt.Close() }},
		{"its scope ended", false, true, true, func(rt *quickjs.Runtime, vals []quickjs.Value) { releaseAll(vals) }},
		{"closed, then its scope ended", true, true, true, func(rt *quickjs.Runtime, vals []quickjs.Value) { rt.Close() }},
		{"broken, closed, then its scope ended", true, true, true, func(rt *quickjs.Runtime, vals []quickjs.Value) { breakHeap(rt); rt.Close() }},
	} {
		t.Run(w.how, func(t *testing.T) {
			t.Parallel()
			rt, other := quickjs.New(), quickjs.New()
			defer other.Close()
			vals := endedValues(t, rt)
			s := rt.NewScope()
			var all []quickjs.Value
			for i, k := range endedKinds {
				if w.scoped {
					for j, v := range vals[i] {
						vals[i][j] = s.Value(v)
					}
				}
				if got := endedAnswer(vals[i][0]); got != k.open {
					t.Errorf("%s, open: %s, want %s", k.src, got, k.open)
				}
				all = append(all, vals[i][:]...)
			}
			w.end(rt, all)
			s.Close()
			aside := make(chan []string)
			go func() {
				var got []string
				for _, of := range vals {
					got = append(got, endedAnswer(of[0]))
				}
				aside <- got
			}()
			for i, got := range <-aside {
				k, v := endedKinds[i], vals[i][0]
				if here := endedAnswer(v); got != k.ended || here != got {
					t.Errorf("%s: %s, and %s on another goroutine, want %s", k.src, here, got, k.ended)
				}
				if k.inHeap || w.closed {
					checkEnded(t, k.src, v, rt, other)
				}
				// Two made apart are told from each other, or cannot be told to be equal; of ""
				// there is one.
				twins, apart := !k.inHeap || w.twins, !k.inHeap || w.twins && k.src == `""`
				if copied := v; !v.StrictEqual(copied) || v.StrictEqual(vals[i][1]) != twins || v.StrictEqual(vals[i][2]) != apart {
					t.Errorf("%s: === its copy %t, another Value of it %t, and its equal made apart %t, want true, %t and %t",
						k.src, v.StrictEqual(copied), v.StrictEqual(vals[i][1]), v.StrictEqual(vals[i][2]), twins, apart)
				}
			}
			rt.Close()
		})
	}
}

// TestValuesOfADroppedRuntime: a runtime that the host drops and does not close is there as
// long as a Value of it, which answers as it did.
func TestValuesOfADroppedRuntime(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	vals := endedValues(t, quickjs.New())
	for range 2 {
		runtime.GC()
	}
	for i, k := range endedKinds {
		if got := endedAnswer(vals[i][0]); got != k.open {
			t.Errorf("%s: %s, want %s", k.src, got, k.open)
		}
	}
}

// TestBytesAreTheHosts: the bytes of a buffer that the host has taken are its own from then
// on, to read and to write, when the buffer is collected and when its runtime is closed; what a
// resize or a transfer left of them too.
func TestBytesAreTheHosts(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	rt := quickjs.New()
	defer rt.Close()
	type taken struct {
		src  string
		b    []byte
		want byte
	}
	var all []taken
	check := func(when string) {
		runtime.GC()
		for i := range all {
			k := &all[i]
			for at, b := range k.b {
				if b != k.want {
					t.Fatalf("%s, %s: byte %d is %d, want %d", k.src, when, at, b, k.want)
				}
				k.b[at]++
			}
			k.want++
		}
	}
	for i, src := range []string{
		`new ArrayBuffer(1)`, `new ArrayBuffer(64)`, `new ArrayBuffer(1 << 20)`,
		`new ArrayBuffer(64, {maxByteLength: 1 << 16})`,
		`new SharedArrayBuffer(64)`, `new SharedArrayBuffer(64, {maxByteLength: 1 << 16})`,
		`new ArrayBuffer(64).transfer(100)`, `new ArrayBuffer(64).transferToImmutable()`,
		`new Uint8Array(3)`, `new Float64Array([0, 0])`, `new DataView(new ArrayBuffer(64), 8, 16)`,
		`new Uint8Array(new SharedArrayBuffer(64), 8, 16)`, `Uint8Array.fromBase64("AAAA")`,
	} {
		v, err := rt.Eval(`b = ` + src)
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		b, ok := v.Bytes()
		if !ok || len(b) == 0 {
			t.Fatalf("%s: Bytes gives %d bytes, %t", src, len(b), ok)
		}
		for at := range b {
			b[at] = byte(i)
		}
		all = append(all, taken{src, b, byte(i)})
		if _, err := rt.Eval(`b.resizable && b.resize(1 << 16); b.growable && b.grow(1 << 16); b instanceof ArrayBuffer && !b.immutable && b.transfer(1); b = undefined`); err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		v.Release()
	}
	check("resized or moved")
	rt.GC()
	check("the buffer collected")
	rt.Close()
	check("the runtime closed")
}

// TestErrorsStayReadable: what a host got as an error of Go's has its text and its stack for
// good, once the runtime is closed or the value thrown released, also within another error,
// and whether or not it was asked before. The Value it has is as any other.
func TestErrorsStayReadable(t *testing.T) {
	t.Parallel()
	mine := errors.New("the host's own")
	throws := []struct{ src, text, stack, value string }{
		{`throw new TypeError("bad")`, "TypeError: bad", "TypeError: bad\n    at main.js:1:7", "<closed>"},
		{`throw new Error`, "Error", "Error\n    at main.js:1:7", "<closed>"},
		{`class E extends Error {}; E.prototype.name = "E"; throw new E("own")`, "E: own", "E: own\n    at main.js:1:57", "<closed>"},
		{`throw Object.assign(new Error("bad"), {stack: "mine"})`, "Error: bad", "mine", "<closed>"},
		{`throw Object.defineProperty(new Error, "message", {get() { throw 1 }})`, "<object>", "\n    at main.js:1:29", "<closed>"},
		{`throw {message: "no error"}`, "<object>", "<object>\n    at <main> (main.js:1:1)", "<closed>"},
		{`throw "text"`, "text", "text\n    at <main> (main.js:1:1)", "<closed>"},
		{`throw 1n << 90n`, "1237940039285380274899124224", "1237940039285380274899124224\n    at <main> (main.js:1:1)", "<closed>"},
		{`throw 7`, "7", "7\n    at <main> (main.js:1:1)", "7"},
		{`throw Symbol("s")`, "<symbol>", "<symbol>\n    at <main> (main.js:1:1)", "<closed>"},
		{`fail()`, "Error: the host's own", "Error: the host's own\n    at main.js:1:1", "<closed>"},
	}
	for _, end := range []string{"closed", "closed by its script", "released", "released and closed",
		"released with a scope", "released within a scope, closed", "released within a scope, ended, closed"} {
		for _, asked := range []bool{false, true} {
			rt := quickjs.New()
			rt.Set("fail", func() error { return mine })
			var errs []error
			var js []*quickjs.Error
			var scopes []*quickjs.Scope
			for i, e := range throws {
				_, err := rt.EvalFile("main.js", e.src)
				var own *quickjs.Error
				if !errors.As(err, &own) {
					t.Fatalf("%s: %v", e.src, err)
				}
				if asked {
					_, _ = own.Error(), own.Stack()
				}
				if i%2 == 0 {
					err = fmt.Errorf("the host's: %w", err)
				} else {
					err = errors.Join(errors.New("another"), err)
				}
				if errs, js = append(errs, err), append(js, own); strings.HasPrefix(end, "released") {
					if s := rt.NewScope(); strings.Contains(end, "scope") {
						// What the scope has of it goes on, and is another error from then on.
						in := s.Value(own.Value())
						own.Value().Release()
						if in.IsObject() {
							in.Set("message", "changed")
							in.Set("stack", "changed")
						}
						scopes = append(scopes, s)
					}
					own.Value().Release()
				}
			}
			check := func(when string) {
				for i, e := range throws {
					how := fmt.Sprintf("%s, %s%s, asked before %t", e.src, end, when, asked)
					within := "the host's: " + e.text
					if i%2 != 0 {
						within = "another\n" + e.text
					}
					if text, stack, value := js[i].Error(), js[i].Stack(), js[i].Value().String(); text != e.text || stack != e.stack || value != e.value || errs[i].Error() != within {
						t.Errorf("%s: %q, within another %q, with the stack %q and the value %q, want %q, %q, %q and %q", how, text, errs[i], stack, value, e.text, within, e.stack, e.value)
					}
					var own *quickjs.Error
					if is := errors.Is(errs[i], mine); !errors.As(errs[i], &own) || own != js[i] || is != (e.src == "fail()") {
						t.Errorf("%s: errors.As finds it: %t, and errors.Is the host's own: %t", how, own == js[i], is)
					}
				}
			}
			switch end {
			case "released with a scope", "released within a scope, ended, closed":
				check(", before it ends")
				for _, s := range scopes {
					s.Close()
				}
				rt.GC()
				check(", once it has ended")
			}
			switch end {
			case "closed by its script": // whose heap is there until it has returned
				rt.Set("close", func() { rt.Close(); check(", which runs yet") })
				rt.Eval(`close()`)
			case "closed", "released and closed", "released within a scope, closed", "released within a scope, ended, closed":
				rt.Close()
			}
			check("")
			rt.Close()
		}
	}
}

// TestErrorsOfABrokenHeap: a heap that a panic has broken is not read for an error's text, as its
// value is released or the runtime closed.
func TestErrorsOfABrokenHeap(t *testing.T) {
	t.Parallel()
	for _, release := range []bool{false, true} {
		rt := quickjs.New()
		var thrown []*quickjs.Error
		for _, src := range []string{`throw new TypeError("bad")`, `throw "text" + Math.PI`} {
			_, err := rt.Eval(src)
			var own *quickjs.Error
			if !errors.As(err, &own) {
				t.Fatalf("%s: %v", src, err)
			}
			thrown = append(thrown, own)
		}
		breakHeap(rt)
		for _, e := range thrown {
			if release {
				e.Value().Release()
			}
		}
		rt.Close()
		if a, b := thrown[0].Error(), thrown[1].Error(); a != "<object>" || b != "<string>" {
			t.Errorf("released %t: %q and %q, want <object> and <string>", release, a, b)
		}
	}
}
