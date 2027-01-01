package compiler

import (
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

// keptSrc has a function of each kind that has tables of its own.
const keptSrc = `
var a = 1, re = /a+b/gi, big = 12345678901234567890n;
function sw(x) { switch (x) { case "one": return 1; case "two": return 2; case 3: return 3; case 4: return 4; case 5: return 5 } return typeof x }
function lits(x) { return [{a: x, b: [1, 2, 3], c: {d: "e"}}, {f: 1.5, g: "h"}, [1.25, 2.5]] }
function tries(f) { for (const k in f) { try { f[k]() } catch (e) { a = e } finally { a++ } } }
function tag(t) { return t.raw } function tagged(x) { return tag` + "`p${x}q\\u0041${a}`" + ` }
class A { #p = 1; x = 2; static s = 3; constructor(q, r) { this.q = q; this.r = r } get y() { return this.#p } m(...rest) { return rest.length } }
class B extends A { constructor() { super(...arguments); this.z = 1 } m(k) { return super.m(k, k) } }
function* gen(n) { for (let i = 0; i < n; i++) yield* [i, () => i] }
async function later({p, q = 2}, [r]) { await p; for await (const v of q) r(v) }
function outer(x) { let c = 0; function step() { c++ } return () => { step(); return function named() { return c + x } } }
function direct(s) { var here = 1; return eval(s) + here }
function forwards() { return this.init.apply(this, arguments) }
function long(o) { ` + "\x00" + ` }
`

// TestFunctionKept holds Kept to what a function takes, found by looking at
// each field of it: so that a table added to a Function or its register code is
// counted, or named here with why it is not.
func TestFunctionKept(t *testing.T) {
	t.Parallel()
	var long strings.Builder
	for i := range 300 {
		long.WriteString("o.p" + strings.Repeat("x", i%7) + " = o.q" + strings.Repeat("y", i%50) + " + 'text" + strings.Repeat("z", i) + "';")
	}
	src := strings.Replace(keptSrc, "\x00", long.String(), 1)
	for _, debug := range []bool{false, true} {
		prog, err := parser.Parse(src, parser.Options{})
		if err != nil {
			t.Fatal(err)
		}
		fn, err := Compile(prog, Options{Source: "test", Text: src, Debug: debug})
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		var each func(fn *bytecode.Function, compile bool)
		each = func(fn *bytecode.Function, compile bool) {
			n++
			if compile {
				fn.RegCode()
			}
			for range 2 { // what Kept remembers is what it found
				// The names of the script and of bindings the compiler makes
				// ("arguments") are texts of their own.
				if got, want := fn.Kept(), keptBytes(t, fn); got > want || want-got > 16 {
					t.Errorf("debug %v, compiled %v, %s: %d bytes, want %d", debug, compile, fn.Name, got, want)
				}
			}
			fn.EachKept(func(in *bytecode.Function) { each(in, compile) })
		}
		each(fn, false)
		each(fn, true)
		if n < 44 {
			t.Errorf("%d functions looked at, want 44", n)
		}
	}
}

// keptBytes is what fn takes by its fields, without what Kept says it leaves
// out: the functions in it, its text, what compiles it, and the runtime's form.
func keptBytes(t *testing.T, fn *bytecode.Function) (total uint64) {
	skip := map[reflect.Type]bool{
		reflect.TypeFor[*bytecode.Script](): true, reflect.TypeFor[*bytecode.Function](): true, reflect.TypeFor[*bytecode.Block](): true,
		reflect.TypeFor[bytecode.Lazy](): true, reflect.TypeFor[unsafe.Pointer](): true,
	}
	type part struct {
		at uintptr
		t  reflect.Type
	}
	seen := map[part]bool{}
	text := reflect.ValueOf(fn.Script).Elem().FieldByName("text").String()
	from := uintptr(unsafe.Pointer(unsafe.StringData(text)))
	strs := map[uintptr]int{}
	var look func(v reflect.Value)
	look = func(v reflect.Value) {
		if skip[v.Type()] {
			return
		}
		if v.Type() == reflect.TypeFor[atomic.Pointer[bytecode.Body]]() {
			v = reflect.NewAt(reflect.TypeFor[bytecode.Body](), v.Field(v.NumField()-1).UnsafePointer())
		}
		switch v.Kind() {
		case reflect.Pointer:
			if v.IsNil() || seen[part{v.Pointer(), v.Type()}] {
				return
			}
			seen[part{v.Pointer(), v.Type()}] = true
			total += uint64(v.Type().Elem().Size())
			look(v.Elem())
		case reflect.Struct:
			for i := range v.NumField() {
				look(v.Field(i))
			}
		case reflect.Array:
			for i := range v.Len() {
				look(v.Index(i))
			}
		case reflect.Slice:
			if v.Cap() == 0 || seen[part{v.Pointer(), v.Type()}] {
				return
			}
			seen[part{v.Pointer(), v.Type()}] = true
			total += uint64(v.Cap()) * uint64(v.Type().Elem().Size())
			for i := range v.Len() {
				look(v.Index(i))
			}
		case reflect.String:
			s := v.String()
			at := uintptr(unsafe.Pointer(unsafe.StringData(s)))
			if at-from >= uintptr(len(text)) && len(s) > strs[at] {
				total += uint64(len(s) - strs[at])
				strs[at] = len(s)
			}
		case reflect.Map, reflect.Interface, reflect.Func, reflect.Chan:
			t.Errorf("a %s in a Function, which Kept knows nothing of", v.Type())
		}
	}
	look(reflect.ValueOf(fn).Elem())
	return total + uint64(unsafe.Sizeof(*fn))
}
