//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"testing"
	"unsafe"

	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// TestJITContextKeepsStringShape checks that the shape a context has of
// String.prototype, by whose address native code finds charCodeAt, lives as
// long as the context has it: a level's, whose call of Go changes
// String.prototype and enters native code past it, is the old one until the
// call returns. A shape made at its address would be taken for it.
func TestJITContextKeepsStringShape(t *testing.T) {
	// Serial: forces collections.
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	r.jitStress = jitStressConfig{}
	r.SetJITWarmUp(1, 1)
	looked := false
	r.objSetOwnRaw(r.global, r.atoms.intern("look"), Obj(r.newNativeFunc("look", 1, func(r *Runtime, _ Value, args []Value) (Value, error) {
		p := r.proto.str
		was := weak.Make(r.objShape(p))
		if _, err := r.Call(args[0], Undefined, nil); err != nil {
			return Undefined, err
		}
		if r.objShape(p) == was.Value() {
			return Undefined, nil // Not changed yet.
		}
		clear(r.primProps[:]) // An entry may have the shape too, until another is written over it.
		for range 2 {
			runtime.GC()
		}
		for _, c := range r.jit.ssaCtxs {
			if c.StringProto == uintptr(p) && c.StringShape != unsafe.Pointer(r.objShape(p)) {
				looked = true
				if was.Value() == nil {
					t.Error("a context has a shape of String.prototype that was collected")
				}
				break
			}
		}
		return Undefined, nil
	})), propDefault)
	v, err := r.Run(compileForTest(t, `
		String.prototype.gone = String.prototype.extra = 1;
		function code(s, n) { var t = 0; for (var i = 0; i < n; i++) t += s.charCodeAt(i); return t }
		function change() { delete String.prototype.extra; return code("abc", 3) }
		function f(s, n, z) { var t = 0; for (var i = 0; i < n; i++) t += s.charCodeAt(i); if (z) look(z); return t + s.charCodeAt(n) }
		function nothing() { return 1 }
		for (var k = 0; k < 40; k++) { code("abc", 3); f("abcd", 3, k & 1 ? nothing : null) }
		delete String.prototype.gone;
		"" + f("abcd", 3, change)`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "394" {
		t.Errorf("got %s, want 394", got)
	}
	if !looked {
		t.Error("no context had String.prototype's old layout past its change")
	}
}

// TestStringPrototypeKeepsItsPlaces checks that a name String.prototype had
// keeps its place in the table for good. Its layout is its own from when the
// realm is made, so that a deletion leaves the place empty, where one of the
// last name of a shared layout gives the place back (dropLast): deleted from
// the end down to charCodeAt, no name added after is where charCodeAt was.
func TestStringPrototypeKeepsItsPlaces(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	p, key := r.proto.str, r.atoms.intern("charCodeAt")
	if !r.objShape(p).unique || r.objShape(p).loose {
		t.Fatal("String.prototype's layout is not its own once the realm is made")
	}
	at, n := r.objFindOwn(p, key), int32(r.objValn(p))
	if at < 0 {
		t.Fatal("String.prototype has no charCodeAt")
	}
	v, err := r.Run(compileForTest(t, `
		var was = String.prototype.charCodeAt, keys = Reflect.ownKeys(String.prototype).filter(k => k !== "length");
		for (var i = keys.length; i-- > keys.indexOf("charCodeAt");) delete String.prototype[keys[i]];
		String.prototype.other = was;
		typeof "a".charCodeAt + " " + "a".other(0)`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "undefined 97" {
		t.Errorf("got %s, want undefined 97", got)
	}
	if r.objShape(p).keys[at].flags&propDeleted == 0 || r.objFindOwn(p, r.atoms.intern("other")) != n {
		t.Errorf("place %d of %d, charCodeAt's, holds %s; other is at %d", at, n, r.atoms.name(r.objShape(p).keys[at].key), r.objFindOwn(p, r.atoms.intern("other")))
	}
}
