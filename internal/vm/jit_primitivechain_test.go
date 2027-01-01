//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// TestJITVerifyPrimitiveChain holds jitVerifyPrimitiveChain to the chain
// a read of a number's hasOwnProperty takes, Number.prototype then
// Object.prototype, each holder by the shape it has: the chain as
// primitiveSiteOf makes it passes, and each way of naming it wrongly --
// a holder by a shape it has not, a link to an object the shape does not
// name, the read's shape not its last holder's -- panics in the
// verifier's build.
func TestJITVerifyPrimitiveChain(t *testing.T) {
	t.Parallel()
	if !verifyShapes {
		t.Skip("the check is the verifier's build's (quickjs_verify)")
	}
	r := newTestRuntime(t, Config{JIT: true})
	defer r.Close()
	num, obj, arr := r.proto.number, r.proto.object, r.proto.array
	for _, p := range []Object{num, obj, arr} {
		r.ensureProtoShape(p)
	}
	at := func(p unsafe.Pointer) uintptr { return uintptr(p) }
	holder := func(o Object) ssa.Holder {
		return ssa.Holder{Object: uintptr(o), Shape: at(unsafe.Pointer(r.objShape(o)))}
	}
	good := func() ssa.PropertySite {
		s := ssa.PropertySite{Key: uint32(r.atoms.intern("hasOwnProperty")), Shape: at(unsafe.Pointer(r.objShape(obj))), Primitive: ssa.PrimitiveNumber}
		s.Holders[0], s.Holders[1] = holder(num), holder(obj)
		return s
	}
	panics := func(s ssa.PropertySite) (msg any) {
		defer func() { msg = recover() }()
		r.jitVerifyPrimitiveChain(&s)
		return nil
	}
	if msg := panics(good()); msg != nil {
		t.Fatalf("the chain primitiveSiteOf makes: %v", msg)
	}
	wrongShape := good()
	wrongShape.Holders[0].Shape = at(unsafe.Pointer(r.objShape(arr)))
	wrongLink := good()
	wrongLink.Holders[1], wrongLink.Shape = holder(arr), at(unsafe.Pointer(r.objShape(arr)))
	wrongRead := good()
	wrongRead.Shape = at(unsafe.Pointer(r.objShape(num)))
	for name, s := range map[string]ssa.PropertySite{"a holder's shape": wrongShape, "a link": wrongLink, "the read's shape": wrongRead} {
		if panics(s) == nil {
			t.Errorf("%s named wrongly: no panic", name)
		}
	}
	// Reads off each kind's prototypes, compiled under stress, pass the
	// check where primitiveSiteOf makes their sites.
	jitDifferential(t, `function f(n) { let s = 0; for (let i = 0; i < n; i++) {
		s += (i).hasOwnProperty('x') ? 1 : 2; s += (1n).hasOwnProperty('y') ? 1 : 3; s += true.hasOwnProperty('z') ? 1 : 4
		s += 'ab'.hasOwnProperty('w') ? 1 : 5; s += (i).toFixed(1).length } return s }
	f(200) + ',' + f(50)`)
}
