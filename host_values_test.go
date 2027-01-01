package quickjs_test

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
)

// describe is what a host sees of a read.
func describe(v quickjs.Value, err error) string {
	if err != nil {
		var js *quickjs.Error
		if errors.As(err, &js) {
			return "throws " + js.Error()
		}
		return "fails " + err.Error()
	}
	if v.Kind() == quickjs.KindNumber && v.Float() == 0 {
		return fmt.Sprint("number 0 ", math.Signbit(v.Float()))
	}
	return fmt.Sprint(v.Kind(), " ", v.String())
}

func evalIn(tb testing.TB, rt *quickjs.Runtime, src string) quickjs.Value {
	tb.Helper()
	v, err := rt.Eval(src)
	if err != nil {
		tb.Fatalf("%.200s: %v", src, err)
	}
	return v
}

// TestHostReadsAreAScripts: Get, Index and Len give what the script's own read of the
// same property gives, whether the read is one that takes no entry (vm's ReadProp) or
// one that runs script, makes an object or asks a class; and the second is as the first,
// which may have been the one to find the name.
func TestHostReadsAreAScripts(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, src, keys string }{
		{"plain", `({a:1, b:-0, c:NaN, d:true, e:null, f:undefined, s:'text', o:{x:1}, 5:7, '-1':8, '':9})`, "a b c d e f s o 5 -1 none toString __proto__ constructor "},
		{"deleted", `(()=>{const o={a:1,b:2,c:3}; delete o.b; return o})()`, "a b c"},
		{"proto", `Object.create(Object.create(Object.create({top:8}, {up:{value:4}, g:{get(){return this.own}}})), {own:{value:5}})`, "top up g own none"},
		{"noProto", `Object.assign(Object.create(null), {a:1})`, "a toString"},
		{"getter", `({n:0, get a(){return ++this.n}, set w(v){}})`, "a a a n w"},
		{"thrower", `({get a(){throw new RangeError('no')}})`, "a"},
		{"many", `(()=>{const o={}; for(let i=0;i<300;i++)o['k'+i]=i; return o})()`, "k0 k17 k299 k300"},
		{"array", `[1, 2.5, 'x', {}, undefined, null]`, "0 1 2 3 4 5 6 length 01 -0 1.5 push"},
		{"holes", `(()=>{const a=[1,,3]; Object.setPrototypeOf(a, {1:9, length:7}); return a})()`, "0 1 2 3 length"},
		{"sparse", `(()=>{const a=[]; a[4000000]=6; a.x=1; return a})()`, "0 4000000 4000001 length x"},
		{"longArray", `(()=>{const a=[1]; a.length=4294967295; return a})()`, "0 4294967294 length"},
		{"arrayGetter", `Object.defineProperty([1,2,3], 1, {get(){return 'got'}})`, "0 1 2 length"},
		{"arrayClass", `new (class extends Array{get length2(){return this.length}})(1,2,3)`, "0 3 length length2"},
		{"records", `(()=>{const o={}; for(let i=0;i<40;i++)o[i]=i*2; return o})()`, "0 39 40"},
		{"typed", `new Int16Array([5,-6])`, "0 1 2 -0 1.5 length byteLength"},
		{"floats", `new Float64Array([0.5,NaN])`, "0 1 2 length"},
		{"stringObject", `new String('añ𝒳')`, "0 1 2 3 4 length"},
		{"mapped", `(function(a,b){a=9; return arguments})(1,2,3)`, "0 1 2 3 length"},
		{"strictArguments", `(function(){'use strict'; return arguments})(1,2)`, "0 1 2 length"},
		{"function", `(function f(a,b){})`, "name length prototype none"},
		{"class", `(class C{static #p=1; static s=2; static get g(){return this.#p}})`, "name length s g #p prototype"},
		{"instance", `new (class{#p=1; q=2; get r(){return this.#p}})`, "q r #p p"},
		{"proxy", `new Proxy({a:1}, {get(t,k){return k==='length'?3:'trap '+String(k)}})`, "a none"},
		{"underProxy", `Object.create(new Proxy({}, {get(t,k){return k==='length'?3:'up '+String(k)}}), {a:{value:1}})`, "a none"},
		{"date", `new Date(5)`, "none constructor"},
		{"map", `new Map([[1,2]])`, "size none"},
		{"regexp", `/a/g`, "lastIndex source"},
		{"frozen", `Object.freeze({a:1})`, "a"},
		{"kinds", `({a:2n**70n, b:1n, y:Symbol.iterator})`, "a b y"},
		{"error", `new TypeError('m')`, "message name none"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			host, script := quickjs.New(), quickjs.New()
			defer host.Close()
			defer script.Close()
			o, read := evalIn(t, host, c.src), evalIn(t, script, "const o="+c.src+"; k=>o[k]")
			for range 2 {
				for _, key := range strings.Split(c.keys, " ") {
					want := describe(read.Call(key))
					if got := describe(o.Get(key)); got != want {
						t.Errorf("Get(%q) is %s, the script's read %s", key, got, want)
					}
					var i int
					if _, err := fmt.Sscan(key, &i); err == nil && fmt.Sprint(i) == key {
						want := describe(read.Call(key))
						if got := describe(o.Index(i)); got != want {
							t.Errorf("Index(%d) is %s, the script's read %s", i, got, want)
						}
					}
				}
				n, err := read.Call("length")
				if err != nil {
					t.Fatal(err)
				}
				want := 0
				if f := n.Float(); f == f {
					want = int(f)
				}
				if got := o.Len(); got != want {
					t.Errorf("Len is %d, the script's length %d", got, want)
				}
			}
		})
	}
}

// TestHostReadsOfGlobals: a script's var is the global object's, its let and const are
// not, before and after code runs.
func TestHostReadsOfGlobals(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	evalIn(t, rt, `var v = 1; let l = 2; const c = 3; class K {}; function f() {} ; globalThis.p = 4`)
	for range 2 {
		for _, c := range []struct{ name, want string }{
			{"v", "number 1"}, {"l", "undefined undefined"}, {"c", "undefined undefined"},
			{"K", "undefined undefined"}, {"p", "number 4"}, {"NaN", "number NaN"}, {"none", "undefined undefined"},
		} {
			if got := describe(rt.Get(c.name)); got != c.want {
				t.Errorf("Get(%q) is %s, want %s", c.name, got, c.want)
			}
		}
		if err := errors.Join(rt.Set("v", 1), rt.Set("p", 4)); err != nil {
			t.Fatal(err)
		}
	}
	// Set defines, as it always has, beside a let of the name.
	if err := rt.Set("l", 9); err != nil {
		t.Fatal(err)
	}
	if got := evalIn(t, rt, `l + ' ' + globalThis.l`).String(); got != "2 9" {
		t.Errorf("a let and a global Set of its name are %q, want \"2 9\"", got)
	}
}

// TestHostWritesAreAScripts: Set, and the global one, of a value that is no object, does
// what the script's assignment does and what a definition does, whether it is a store
// alone or runs a setter.
func TestHostWritesAreAScripts(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	for _, c := range []struct{ src, key, show, want, err string }{
		{`({a:1,b:2})`, "a", "JSON.stringify(o)", `{"a":7,"b":2}`, ""},
		{`({a:1})`, "n", "JSON.stringify(o)", `{"a":1,"n":7}`, ""},
		{`({a:{}})`, "a", "JSON.stringify(o)", `{"a":7}`, ""},
		{`Object.create({a:1})`, "a", "JSON.stringify(o)+Object.getPrototypeOf(o).a", `{"a":7}1`, ""},
		{`[1,2]`, "0", "JSON.stringify(o)", `[7,2]`, ""},
		{`[1,2]`, "length", "JSON.stringify(o)", `[1,2,null,null,null,null,null]`, ""},
		{`({s:0, set a(v){this.s=v+1}})`, "a", "o.s", `8`, ""},
		{`Object.create({set a(v){this.s=v}})`, "a", "JSON.stringify(o)", `{"s":7}`, ""},
		{`Object.freeze({a:1})`, "a", "o.a", `1`, "TypeError"},
		{`Object.preventExtensions({b:1})`, "a", "o.a", `undefined`, "TypeError"},
		{`Object.defineProperty({}, 'a', {value:1})`, "a", "o.a", `1`, "TypeError"},
		{`Object.create(Object.freeze({a:1}))`, "a", "o.a", `1`, "TypeError"},
		{`Object.defineProperty({}, 'a', {get(){return 3}})`, "a", "o.a", `3`, "TypeError"},
		{`(globalThis.log=[], new Proxy({a:1}, {set(t,k,v){log.push(k,v); return true}}))`, "a", "log.join()", `a,7`, ""},
		{`new Uint8Array(2)`, "1", "o.join()", `0,7`, ""},
		{`(function(a){return Object.assign(()=>a, {args:arguments})})(1).args`, "0", "o[0]", `7`, ""},
		{`(class{static a=1})`, "a", "o.a", `7`, ""},
	} {
		o := evalIn(t, rt, c.src)
		err := o.Set(c.key, 7)
		if (c.err == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s: Set %s: %v, want %q", c.src, c.key, err, c.err)
		}
		show := evalIn(t, rt, `o=>String(`+c.show+`)`)
		if v, err := show.Call(o); err != nil || v.String() != c.want {
			t.Errorf("%s after Set %s: %s, %v, want %s", c.src, c.key, v, err, c.want)
		}
	}
	for _, v := range []any{nil, true, false, 1, math.Copysign(0, -1), math.NaN(), int64(1) << 60, uint8(9), float32(0.5)} {
		o, made := evalIn(t, rt, `({a:1})`), evalIn(t, rt, `({})`)
		if err := errors.Join(o.Set("a", v), made.Set("b", v)); err != nil {
			t.Fatal(err)
		}
		if got, want := describe(o.Get("a")), describe(made.Get("b")); got != want {
			t.Errorf("Set %v over a value gives %s, as a new property %s", v, got, want)
		}
	}
	evalIn(t, rt, `Object.defineProperty(globalThis, 'plain', {value:1, writable:true, configurable:true, enumerable:false})`)
	if err := rt.Set("plain", 5); err != nil {
		t.Fatal(err)
	}
	if got := evalIn(t, rt, `plain + ' ' + Object.keys(globalThis).includes('plain')`).String(); got != "5 true" {
		t.Errorf("a global defined over a hidden one is %q, want \"5 true\"", got)
	}
}

// TestHostWritesBreakConstants: code compiled for a value that a property has had all
// along sees the one a host sets, whether after the code has run or in a function that
// its loop calls, whose native frame is under way then.
func TestHostWritesBreakConstants(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, make, read string }{
		{"var", `var x = 1`, `x`},
		{"global", `globalThis.x = 1`, `x`},
		{"field", `const x = {f: 1}; x`, `x.f`},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			rt := quickjs.New(jitOnTheSpot...)
			defer rt.Close()
			made := evalIn(t, rt, c.make)
			to := 0
			set := func() error {
				if to == 0 {
					return nil
				}
				if c.name == "field" {
					return made.Set("f", to)
				}
				return rt.Set("x", to)
			}
			if err := rt.Set("host", set); err != nil {
				t.Fatal(err)
			}
			evalIn(t, rt, `function read(at) { let s = 0; for (let i = 0; i < 20000; i++) { if (i === at) host(); s += `+c.read+` } return s }
				for (let i = 0; i < 60; i++) read(100 + i)`)
			if hostaccess.VM(rt).JITStats().Compiled == 0 {
				t.Skip("no JIT here")
			}
			to = 11
			if got := evalIn(t, rt, `read(5000)`).Int(); got != 5000+15000*11 {
				t.Errorf("a loop that calls the host to set what it adds gives %d, want %d", got, 5000+15000*11)
			}
			to = 0
			evalIn(t, rt, `for (let i = 0; i < 60; i++) read(100 + i)`)
			to = 2
			if err := set(); err != nil {
				t.Fatal(err)
			}
			if got := evalIn(t, rt, `read(-1)`).Int(); got != 40000 {
				t.Errorf("a loop after the host set what it adds gives %d, want 40000", got)
			}
		})
	}
}

// TestHostNamesAfterASweep: a name the host has used, whose atom was swept and its number
// given to another name, is still that name.
func TestHostNamesAfterASweep(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	for round := range 5 {
		o := evalIn(t, rt, `({})`)
		name := func(i int) string { return fmt.Sprint("swept", round, "_", i) }
		for i := range 40 {
			if err := o.Set(name(i), i); err != nil {
				t.Fatal(err)
			}
			if v, err := o.Get(name(i)); err != nil || v.Int() != i {
				t.Fatal(v, err)
			}
		}
		// The names go, and others are given their numbers.
		o.Release()
		apitest.Heap(rt).CollectMajor()
		others := evalIn(t, rt, fmt.Sprintf(`(()=>{const o = {}; for (let i = 0; i < 100; i++) o['other%d_' + i] = -1; return o})()`, round))
		for i := range 40 {
			if v, err := others.Get(name(i)); err != nil || !v.IsUndefined() {
				t.Fatalf("round %d: others has a %s: %v, %v", round, name(i), v, err)
			}
		}
	}
}

// TestHostNamesKeepNothing: what a host's name was cut from is not kept for the name.
func TestHostNamesKeepNothing(t *testing.T) {
	// Serial: forces collections, and waits for what they find.
	rt := quickjs.New()
	defer rt.Close()
	o := evalIn(t, rt, `({first:1, second:2})`)
	gone := make(chan bool, 1)
	func() {
		body := make([]byte, 1<<20)
		copy(body, "first second")
		runtime.AddCleanup(&body[0], func(c chan bool) { c <- true }, gone)
		text := unsafe.String(&body[0], len(body))
		for _, n := range []string{text[:5], text[6:12]} {
			if v, err := o.Get(n); err != nil || v.Int() == 0 {
				t.Fatal(v, err)
			}
			if err := o.Set(n, 3); err != nil {
				t.Fatal(err)
			}
		}
	}()
	for range 100 {
		runtime.GC()
		select {
		case <-gone:
			return
		default:
			runtime.Gosched()
		}
	}
	t.Error("a megabyte that two names were cut from is kept")
}

// TestHostReadsWithin: a read made by a Go function the script calls, on its goroutine
// and on another, and of a runtime closed since.
func TestHostReadsWithin(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	o := evalIn(t, rt, `({a:5, l:[1,2]})`)
	look := func() string {
		a, err := o.Get("a")
		if err != nil {
			return err.Error()
		}
		return fmt.Sprint(a.Int(), o.Set("a", a.Int()+1), o.Len())
	}
	shut := func() string { rt.Close(); return look() }
	elsewhere := func() (s string) {
		done := make(chan bool)
		go func() { defer close(done); s = look() }()
		<-done
		return s
	}
	if err := errors.Join(rt.Set("look", look), rt.Set("elsewhere", elsewhere), rt.Set("shut", shut)); err != nil {
		t.Fatal(err)
	}
	if v, err := rt.Eval(`look() + '|' + elsewhere() + '|' + look()`); err != nil || v.String() != "5 <nil> 0|6 <nil> 0|7 <nil> 0" {
		t.Fatalf("reads within a call: %v, %v", v, err)
	}
	if _, err := rt.Eval(`shut()`); !errors.Is(err, quickjs.ErrClosed) {
		t.Fatalf("a script that closed its runtime ends with %v", err)
	}
	if s := look(); s != quickjs.ErrClosed.Error() {
		t.Errorf("a read of a closed runtime: %s", s)
	}
	if _, err := o.Index(0); !errors.Is(err, quickjs.ErrClosed) {
		t.Errorf("an index of a closed runtime: %v", err)
	}
	if err := o.Set("a", 1); !errors.Is(err, quickjs.ErrClosed) {
		t.Errorf("a write to a closed runtime: %v", err)
	}
	if n := o.Len(); n != 0 {
		t.Errorf("a length of a closed runtime: %d", n)
	}
}

// TestCallArgumentsStayInPlace: a call's arguments are read where the host's values are
// pinned, which other calls made meanwhile pin more on.
func TestCallArgumentsStayInPlace(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	sum := evalIn(t, rt, `(...a)=>a.reduce((x,y)=>x+y,0)`)
	depth := 0
	if err := rt.Set("again", func() (int, error) {
		if depth++; depth > 6 {
			return 0, nil
		}
		args := make([]any, 200*depth)
		for i := range args {
			args[i] = 1
		}
		v, err := sum.Call(args...)
		if err != nil || v.Int() != len(args) {
			return 0, fmt.Errorf("the sum of %d ones is %v, %w", len(args), v, err)
		}
		most, err := rt.Eval(`Math.max`)
		if err != nil {
			return 0, err
		}
		obj, err := rt.Eval(`({valueOf(){again(); return 3}})`)
		if err != nil {
			return 0, err
		}
		if v, err = most.Call(1, obj, obj, "4", 2); err != nil || v.Int() != 4 {
			return 0, fmt.Errorf("the most of five is %v, %w", v, err)
		}
		return depth, nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ fn, want string }{
		{`(function(a,b,c){ again(); return [a, b.k, c, arguments.length, arguments[3], arguments[1]===b].join() })`, "1,2,three,4,4.5,true"},
		{`Array.of`, "1,[object Object],three,4.5"},
		{`(a,b,c,...r)=>{ again(); return [a,b.k,c,...r].join() }`, "1,2,three,4.5"},
		{`((a,b,c,d)=>{ again(); return [a,b.k,c,d].join() }).bind(null)`, "1,2,three,4.5"},
		{`new Proxy((a,b,c,d)=>{ again(); return [a,b.k,c,d].join() }, {})`, "1,2,three,4.5"},
	} {
		depth = 0
		if v, err := evalIn(t, rt, c.fn).Call(1, evalIn(t, rt, `({k:2})`), "three", 4.5); err != nil || v.String() != c.want {
			t.Errorf("%s: %v, %v, want %s", c.fn, v, err, c.want)
		}
	}
	depth = 0
	v, err := evalIn(t, rt, `(class { constructor(a, b) { again(); this.s = a + b } })`).New(20, 3)
	if err != nil {
		t.Fatal(err)
	}
	if s, err := v.Get("s"); err != nil || s.Int() != 23 {
		t.Errorf("the object made has %v, %v, want 23", s, err)
	}
}

// hostOp is a call of the host's that hands out no object, with how many objects it may
// make on Go's heap.
type hostOp struct {
	name   string
	allocs float64
	run    func(i int)
}

func hostOps(tb testing.TB, rt *quickjs.Runtime) []hostOp {
	no := func(err error) {
		if err != nil {
			tb.Fatal(err)
		}
	}
	ok := func(_ quickjs.Value, err error) { no(err) }
	evalIn(tb, rt, `var n = 1`)
	obj, arr, buf := evalIn(tb, rt, `({n:1, m:2})`), evalIn(tb, rt, `[1,2,3,4]`), evalIn(tb, rt, `new Uint8Array(100)`)
	none, id, add := evalIn(tb, rt, `(()=>1)`), evalIn(tb, rt, `(x=>x)`), evalIn(tb, rt, `((o,n)=>o.n+n)`)
	return []hostOp{
		{"GetNumber", 0, func(int) { ok(obj.Get("n")) }},
		{"SetNumber", 0, func(int) { no(obj.Set("m", 3)) }},
		{"IndexNumber", 0, func(i int) { ok(arr.Index(i & 3)) }},
		{"Len", 0, func(int) { arr.Len() }},
		{"Kind", 0, func(int) { arr.Kind() }},
		{"Bytes", 0, func(int) { buf.Bytes() }},
		{"GlobalGetNumber", 0, func(int) { ok(rt.Get("n")) }},
		{"GlobalSetNumber", 0, func(int) { no(rt.Set("n", 2)) }},
		{"CallNoArguments", 0, func(int) { ok(none.Call()) }},
		{"CallNumber", 0, func(int) { ok(id.Call(1)) }},
		{"CallObjectAndNumber", 1, func(int) { ok(add.Call(obj, 2)) }}, // the object, as an any
		{"RunJobs", 0, func(int) { no(rt.RunJobs()) }},
	}
}

var hostSink uint64

// checksPointers reports whether the tests are built with -d=checkptr, which has a variable
// that an unsafe.Pointer refers to on Go's heap. It counts the process's allocations.
func checksPointers() bool {
	// Go's alone: it asks where the compiler puts a variable, and no runtime is made.
	return testing.AllocsPerRun(10, func() {
		var x [2]uint64
		hostSink = *(*uint64)(unsafe.Pointer(&x))
	}) != 0
}

// TestHostCallsAllocateNothing: the host's calls that hand out no object make nothing on
// Go's heap, nor on the engine's.
func TestHostCallsAllocateNothing(t *testing.T) {
	// Serial: counts the process's allocations (testing.AllocsPerRun).
	if checksPointers() {
		t.Skip("checkptr's instrumentation has variables on the heap")
	}
	rt := quickjs.New()
	defer rt.Close()
	apitest.Heap(rt).SetChecks(heap.Checks{}) // a collection at every step has work of its own on Go's heap
	apitest.Heap(rt).SetSteps(heap.StepMode{})
	for _, op := range hostOps(t, rt) {
		i := 0
		at := apitest.Heap(rt).TotalAllocatedBytes()
		n := testing.AllocsPerRun(500, func() { op.run(i); i++ })
		engine := (apitest.Heap(rt).TotalAllocatedBytes() - at) / 501
		if n > op.allocs || engine != 0 {
			t.Errorf("%s makes %v objects on Go's heap, want %v, and %d bytes on the engine's, want none", op.name, n, op.allocs, engine)
		}
	}
}

// BenchmarkHost is what each of the host's calls costs by itself.
func BenchmarkHost(b *testing.B) {
	for _, jit := range []bool{false, true} {
		var opts []quickjs.Option
		mode := "interpreted"
		if jit {
			mode, opts = "jit", append(opts, quickjs.WithJIT())
		}
		rt := quickjs.New(opts...)
		defer rt.Close()
		for _, op := range hostOps(b, rt) {
			b.Run(mode+"/"+op.name, func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; b.Loop(); i++ {
					op.run(i)
				}
			})
		}
	}
}

// TestArgumentsAreMadeOnce counts what a call of a Go function from a script makes on Go's
// heap: of an argument that is a Value as much as of a float64, and its root if what it
// names is in the engine's heap.
func TestArgumentsAreMadeOnce(t *testing.T) {
	// Serial: counts the process's allocations (testing.AllocsPerRun).
	if checksPointers() {
		t.Skip("checkptr's instrumentation has variables on the heap")
	}
	rt := quickjs.New()
	defer rt.Close()
	apitest.Heap(rt).SetChecks(heap.Checks{}) // a collection at every step has work of its own on Go's heap
	apitest.Heap(rt).SetSteps(heap.StepMode{})
	const calls = 100
	// Go's alone: what a call hands over is made there, and the scripts make nothing.
	made := func(fn any, args string) float64 {
		if err := rt.Set("f", fn); err != nil {
			t.Fatal(err)
		}
		run := mustEval(t, rt, `((g, o) => n => { for (let i = 0; i < n; i++) g(`+args+`) })(f, {})`)
		of := func(n int) float64 {
			return testing.AllocsPerRun(20, func() {
				if _, err := run.Call(n); err != nil {
					t.Fatal(err)
				}
			})
		}
		return math.Round((of(2*calls) - of(calls)) / calls) // the roots' table grows now and then
	}
	for _, c := range []struct {
		name        string
		fn, numbers any
		args        string
		roots       float64
	}{
		{"a number", func(quickjs.Value) {}, func(float64) {}, "1", 0},
		{"an object", func(quickjs.Value) {}, func(float64) {}, "o", 1},
		{"two numbers", func(a, b quickjs.Value) {}, func(a, b float64) {}, "1, 2", 0},
		{"an object and two numbers", func(a, b, c quickjs.Value) {}, func(a, b, c float64) {}, "o, 1, 2", 1},
		{"a number and an object of the rest", func(...quickjs.Value) {}, func(...float64) {}, "1, o", 1},
	} {
		want := made(c.numbers, strings.ReplaceAll(c.args, "o", "3")) + c.roots
		if n := made(c.fn, c.args); n != want {
			t.Errorf("a call with %s makes %v objects on Go's heap, want %v", c.name, n, want)
		}
	}
}
