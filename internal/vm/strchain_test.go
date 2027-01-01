package vm

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestStringChain pins a + b + c joined in one concat once a string literal
// has made the additions concatenations: the conversions it makes, and
// when, are each addition's.
func TestStringChain(t *testing.T) {
	t.Parallel()
	const obj = `var log = []; var o = { valueOf() { log.push('v'); return 7 }, toString() { log.push('s'); return 'S' } }; function g() { log.push('g'); return 'G' }; `
	for _, tt := range []struct {
		name, src, want string
		concat          bool
	}{
		{name: "leaf", src: `function f(tag) { return 'String for key ' + tag + ' in leaf node' } f('k')`, want: "String for key k in leaf node", concat: true},
		{name: "order", src: obj + `function f() { return 'a' + o + g() + 'b' + '|' + log } f()`, want: "a7Gb|v,g", concat: true},
		{name: "prefix", src: obj + `function f() { return o + 'a' + g() + o + '|' + log } f()`, want: "7aG7|v,g,v", concat: true},
		{name: "numericPrefix", src: `function f(a, b) { return a + b + 'x' + a + b } f(1, 2)`, want: "3x12", concat: true},
		{name: "numbers", src: `function f(x) { return 'x' + 1 + 2.5 + x + 1e21 + 'y' } f(-0)`, want: "x12.501e+21y", concat: true},
		{name: "template", src: obj + "function f() { return `t${o}` + o + 'z' + '|' + log } f()", want: "tS7z|s,v", concat: true},
		{name: "empty", src: `function f(a, b) { return '' + a + b } f(1, 2)`, want: "12"},
		{name: "two", src: `function f(a) { return 'x' + a } f(1)`, want: "x1"},
		{name: "noLiteral", src: `function f(a, b, c) { return a + b + c } f(1, 2, '3')`, want: "33"},
		{name: "bigint", src: `function f(a) { return 'n' + a + 'm' } f(10n)`, want: "n10m", concat: true},
		{name: "symbol", src: `var log = ''; function f(a) { try { return 'a' + a + (log += 'b') } catch (e) { return e.name + log } } f(Symbol())`, want: "TypeError", concat: true},
		{name: "symbolAfter", src: `var log = ''; function f(a) { try { return 'a' + (log += 'b') + a } catch (e) { return e.name + log } } f(Symbol())`, want: "TypeErrorb", concat: true},
		{name: "long", src: `function f(x) { return 'a' + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + x + 'z' } f(1)`, want: "a" + strings.Repeat("1", 40) + "z", concat: true},
		{name: "wrap", src: `function f() { var s = 'x'; for (var i = 0; i < 2000; i++) s = '(' + s + ')'; return s.length + s.slice(1998, 2003) } f()`, want: "4001((x))", concat: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fn := compileForTest(t, tt.src)
			if got := hasOp(fn, "f", bytecode.RConcat); got != tt.concat {
				t.Errorf("f joins with concat: %v, want %v", got, tt.concat)
			}
			r := newTestRuntime(t, Config{})
			v, err := r.Run(fn)
			if err != nil {
				r.Close()
				t.Fatal(err)
			}
			got, err := r.ToString(v)
			if err != nil || r.strGo(got) != tt.want {
				t.Errorf("got %v, %v; want %s", got, err, tt.want)
			}
			r.Close()

		})
	}
}

// TestStringChainAllocs pins what a chain of strings costs: the string it
// makes, and no string between; and nothing, for a text the chain made
// before, which the runtime's memo of short joins hands back (concatMemo).
func TestStringChainAllocs(t *testing.T) {
	skipUnlessAllocsOrdinary(t)
	// Its heap collects only what it is due: a collection at a call allocates.
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{}}})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `function f(a, b) { return 'key ' + a + ' and ' + b + ' end' }; for (let i = 0; i < 10; i++) f('x', 'y'); f`))
	if err != nil {
		t.Fatal(err)
	}
	// What a Go slice holds no collection finds, and a call may make one.
	var roots []*heap.RootCell
	rooted := func(vs ...Value) []Value {
		for _, v := range vs {
			roots = append(roots, r.NewHostRoot(v))
		}
		return vs
	}
	defer func() { runtime.KeepAlive(roots) }()
	rooted(v)
	// Every run's text new: AllocsPerRun's runs and its warm-up one.
	var fresh [][]Value
	for i := range 101 {
		fresh = append(fresh, rooted(Str(r.newString(fmt.Sprint("x", i))), Str(r.newString("y"))))
	}
	next, at := 0, r.heap.TotalAllocatedBytes()
	if n := testing.AllocsPerRun(100, func() {
		if _, err := r.Call(v, Undefined, fresh[next]); err != nil {
			t.Fatal(err)
		}
		next++
	}); n != 0 {
		t.Errorf("%v allocations of Go's a call, want 0", n)
	}
	want := uint64(0)
	for i := range 101 {
		want += uint64(heap.StringHdrSize+len(fmt.Sprintf("key x%d and y end", i))+7) &^ 7
	}
	if n := r.heap.TotalAllocatedBytes() - at; n != want {
		t.Errorf("%d bytes of the engine's heap for 101 strings, want %d", n, want)
	}
	args := rooted(Str(r.newString("x")), Str(r.newString("y")))
	at = r.heap.TotalAllocatedBytes()
	if n := testing.AllocsPerRun(100, func() {
		if _, err := r.Call(v, Undefined, args); err != nil {
			t.Fatal(err)
		}
	}); n != 0 {
		t.Errorf("%v allocations a call of a text made before, want 0", n)
	}
	if n := r.heap.TotalAllocatedBytes() - at; n != 0 {
		t.Errorf("%d bytes of the engine's heap for a text made before, want 0", n)
	}
}

// hasOp reports whether the register code of the function name, somewhere
// in fn, has op.
func hasOp(fn *bytecode.Function, name string, op bytecode.ROp) bool {
	if fn.Name == name {
		if rc := fn.RegCode(); rc != nil {
			for _, w := range rc.Code {
				if w.Op() == op {
					return true
				}
			}
		}
		return false
	}
	for _, k := range fn.Pool() {
		if k.Fn != nil && hasOp(k.Fn, name, op) {
			return true
		}
	}
	return false
}
