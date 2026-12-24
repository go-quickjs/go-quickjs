//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64)) && !quickjs_nativelayout

package vm

import (
	"encoding/binary"
	"reflect"
	"runtime"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
)

// processAddresses are the process's own variables whose addresses native
// code and its contexts hold, by the field that has each, with what is
// done with it. Native code writes to none of them: a word every runtime's
// code writes is one cache line all their threads take from each other.
var processAddresses = map[string]string{
	"Encoding.UndefinedCell":    "read: an absent property's value",
	"Encoding.ShortBigHigh":     "an address BigInts' high bits are counted from, never followed",
	"Encoding.ShortBigWideHigh": "an address BigInts' high bits are counted from, never followed",
	"Encoding.WriteBarrier":     "read: the Go runtime's flag, which it alone writes, the world stopped",

	"Encoding.FuncData":    "compared: a type's word",
	"Encoding.MapIterData": "compared: a type's word",

	"nativeCtx.bigHigh":    "an address BigInts' high bits are counted from, never followed",
	"nativeCtx.bigHighX":   "an address BigInts' high bits are counted from, never followed",
	"nativeCtx.wb":         "read: the Go runtime's flag, which it alone writes, the world stopped",
	"nativeCtx.table":      "read: the handlers' addresses, read-only data",
	"nativeCtx.plainTable": "read: the handlers' addresses, read-only data",
	"nativeCtx.goTable":    "read: the exits' Go handlers",
	"nativeCtx.slowTable":  "read: the slow functions",
	"nativeCtx.disp":       "read: a dispatcher's description, by Go",
	"nativeCtx.emptyStr":   "stored as a value: the empty string",
	"nativeCtx.setterNext": "compared: a marker continuation",
	"nativeCtx.dictShape":  "compared: the shape of every dictionary object",
	"nativeCtx.funcType":   "compared: a type's word",
	"nativeCtx.proxyType":  "compared: a type's word",
	"nativeCtx.typedType":  "compared: a type's word",
	"nativeCtx.closureFn":  "read: a Go function's value",
	"nativeCtx.litFn":      "read: a Go function's value",
	"nativeCtx.builtinFn":  "read: a Go function's value",
	"nativeCtx.iterResFn":  "read: a Go function's value",
	"nativeCtx.callMissFn": "read: a Go function's value",
	"nativeCtx.jitCallFn":  "read: a Go function's value",
	"nativeCtx.newFn":      "read: a Go function's value",
	"nativeCtx.superFn":    "read: a Go function's value",
	"nativeCtx.applyFn":    "read: a Go function's value",
	"nativeCtx.reflectFn":  "read: a Go function's value",
}

// addressFields calls f with each word of v, a struct, that may be an
// address of the process's data or of its heap, and the field it is in: a
// pointer, or a number in the range of addresses that is no code's. The
// other numbers of these structs are offsets, far smaller, and values'
// bits, past it.
func addressFields(v reflect.Value, name string, f func(field string, a uint64)) {
	switch v.Kind() {
	case reflect.Struct:
		for i := range v.NumField() {
			sub := v.Type().Field(i)
			field := name
			if !sub.Anonymous {
				field += "." + sub.Name
			}
			addressFields(v.Field(i), field, f)
		}
	case reflect.Array:
		for i := range v.Len() {
			addressFields(v.Index(i), name, f)
		}
	case reflect.Pointer, reflect.UnsafePointer:
		if !v.IsNil() {
			f(name, uint64(v.Pointer()))
		}
	case reflect.Uintptr, reflect.Uint64:
		if a := v.Uint(); dataAddress(a) {
			f(name, a)
		}
	}
}

// dataAddress reports whether a may be the address of data: it is in the
// range of addresses, and no function's.
func dataAddress(a uint64) bool {
	return a >= 1<<22 && a < 1<<47 && runtime.FuncForPC(uintptr(a)) == nil
}

// staticAddress reports whether a is the address of data of the program's
// file, which lies in one piece, far from Go's heap.
func staticAddress(a uint64) bool {
	const span = 1 << 28
	return dataAddress(a) && a-uint64(uintptr(unsafe.Pointer(&jitUndefinedCell)))+span < 2*span
}

// TestNativeCodeWritesNoProcessWord holds the addresses of the process's
// variables that native code is given to processAddresses: those of the
// encoding the optimizing tier's code is made with; those the native
// contexts of two runtimes have in common; and, where code keeps its
// constants apart (amd64), those a program's code has.
// The code keeps no constant below 1<<32 apart, as every variable's
// address is in a linux/amd64 program at its usual place: there the
// constants are checked in a program placed elsewhere,
//
//	go test -tags quickjs_jit -buildmode=pie ./internal/vm -run '^TestNativeCodeWritesNoProcessWord$'
//
// TestBaselineTemplatesShareNoAddress is the baseline tier's, and
// TestAssemblyNamesNoVariable the handlers' and routines' own.
func TestNativeCodeWritesNoProcessWord(t *testing.T) {
	t.Parallel()
	known := map[uint64]bool{}
	seen := map[string]bool{}
	allow := func(field string, a uint64) {
		if processAddresses[field] == "" {
			t.Errorf("%s is the address of a variable of the process's, %#x: if native code writes there, every runtime's threads write one cache line; if it does not, list it in processAddresses", field, a)
		}
		known[a], seen[field] = true, true
	}
	addressFields(reflect.ValueOf(jitEncoding), "Encoding", func(field string, a uint64) {
		if staticAddress(a) {
			allow(field, a)
		}
	})

	var contexts [2]map[uint64]string
	var kept []any // what the addresses are of: none is used again
	for i := range contexts {
		contexts[i] = map[uint64]string{}
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		kept = append(kept, r)
		for _, ctx := range []*nativeCtx{r.newNativeCtx(&regState{r: r}), r.newNativeCtxTyped(&regState{r: r})} {
			addressFields(reflect.ValueOf(ctx).Elem(), "nativeCtx", func(field string, a uint64) {
				contexts[i][a] = field
			})
		}
	}
	for a, field := range contexts[0] {
		if contexts[1][a] != "" {
			allow(field, a)
		}
	}
	runtime.KeepAlive(kept)

	compiled, constants := 0, 0
	setTestSwitch(t, func(c *testConfig) {
		c.jit.codeHook = func(f JITFunction, text []byte, code *mir.Code) {
			compiled++
			if runtime.GOARCH != "amd64" {
				return
			}
			// Past the instructions, from a multiple of eight bytes on.
			for at := (code.Text + 7) &^ 7; at+8 <= len(text); at += 8 {
				constants++
				if a := binary.LittleEndian.Uint64(text[at:]); staticAddress(a) && !known[a] {
					t.Errorf("the code of %s has the address %#x of a variable of the process's, none of processAddresses'", f.Name, a)
				}
			}
		}
	})
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	if v, err := r.Run(compileForTest(t, nativeAddressesSource)); err != nil || v.Number() != 50 {
		t.Fatalf("%v, %v, want 50", v, err)
	}
	if compiled == 0 || runtime.GOARCH == "amd64" && constants == 0 {
		t.Fatalf("%d functions compiled with %d constants, want some", compiled, constants)
	}
	for field := range processAddresses {
		if !seen[field] {
			t.Errorf("processAddresses lists %s, which holds no address of the process's", field)
		}
	}
}

// nativeAddressesSource runs typed code and ordinary code that reads and
// writes properties, elements, BigInts and strings, calls and allocates.
const nativeAddressesSource = typedAndNotSource + `;
class P { constructor(x) { this.x = x; this.s = "s" + x } get y() { return this.x + 1 } }
function h(a, n) {
	var s = 0, b = 0n;
	for (var i = 0; i < n; i++) {
		var p = new P(i & 7);
		a[i & 15] = p;
		s += a[(i * 7) & 15] ? a[(i * 7) & 15].y : 0;
		b += BigInt(i & 3);
		if (p.none !== undefined || p.s.charAt(9) !== "") s = NaN;
	}
	return s + Number(b);
}
var first = h([], 20000), ok = 0;
for (var k = 0; k < 50; k++) ok += h([], 20000) === first;
same === 50 ? ok : -1`
