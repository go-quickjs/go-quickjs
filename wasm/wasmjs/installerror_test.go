//go:build quickjs_wasm

package wasmjs_test

import (
	"errors"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/wasm/wasmjs"
)

// TestErrorOfAnInstallIsHeld installs the namespace where a script has had one of the
// globals throw that it is made with: what comes back is an *Error, whose value is
// there collections later.
func TestErrorOfAnInstallIsHeld(t *testing.T) {
	t.Parallel()
	for _, src := range []string{
		`Object.defineProperty(globalThis, "Proxy", { get() { throw { code: "c" + 7 } } })`,
		`Object.defineProperty(globalThis, "Object", { get() { throw { code: "c" + 7 } } })`,
		`Object.defineProperty(Object, "assign", { get() { throw { code: "c" + 7 } } })`,
	} {
		rt := quickjs.New()
		defer rt.Close()
		if _, err := rt.Eval(src); err != nil {
			t.Fatal(err)
		}
		apitest.Heap(rt).SetChecks(heap.Checks{Stress: heap.StressMajor, Poison: true})
		err := wasmjs.Install(rt)
		var js *quickjs.Error
		if !errors.As(err, &js) {
			t.Fatalf("%s: %T, which has no *Error", src, err)
		}
		if _, err := rt.Eval(`for (let i = 0; i < 9; i++) [{ i }, "s" + i]`); err != nil {
			t.Fatal(err)
		}
		if code, err := js.Value().Get("code"); err != nil || code.String() != "c7" {
			t.Errorf("%s: the value's code is %v, %v", src, code, err)
		}
	}
}
