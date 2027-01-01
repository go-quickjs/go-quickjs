//go:build amd64 || arm64

package vm

import "testing"

func TestNativeCtorPrototypeSlot(t *testing.T) {
	nativeCounting(t)
	r := newTestRuntime(t, Config{})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	v, err := r.Run(compileForTest(t, `
function Pair(a, b) { this.a = a; this.b = b }
Pair.extra = 1;
function make() { return new Pair(1, 2) }
for (var i = 0; i < 100; i++) make();
Pair`))
	if err != nil {
		t.Fatal(err)
	}
	// Keep a cache across these turns: the runtime releases its call-site
	// caches at each turn's end.
	e := &regCallCache{callee: v.Object(), kind: regCallConstruct}
	calleeFn := r.objFn(e.callee)
	if obj := r.regCtorThis(nil, e, calleeFn); obj == 0 {
		t.Fatal("settled constructor was not allocated")
	} else if root := calleeFn.ctorShape(); r.objShape(obj) != root || !root.tracked() ||
		!calleeFn.closure.sharedProtos || r.objValc(obj) != uint32(root.slack) {
		t.Fatal("settled constructor did not use its tracked root and room")
	}
	if e.protoShape == nil || e.protoShape != r.objShape(e.callee) {
		t.Fatal("constructor's prototype slot was not cached")
	}
	if got := r.objShape(e.callee).keys[int(e.protoIdx)].key; got != atomPrototype {
		t.Fatalf("cached key %d, want prototype", got)
	}
	oldShape := r.objShape(e.callee)
	for _, marking := range []bool{false, true} {
		nativeMarking(t, marking)
		if _, err := r.Run(compileForTest(t, `Pair.prototype = { tag: 7 }`)); err != nil {
			t.Fatal(err)
		}
		if obj := r.regCtorThis(nil, e, r.objFn(e.callee)); obj != 0 {
			t.Fatal("new prototype bypassed slack tracking")
		}
		v, err = r.Run(compileForTest(t, `
var p = Pair.prototype;
var x; for (var i = 0; i < 20; i++) x = make();
[Object.getPrototypeOf(x) === p, x.a, x.b].join()`))
		if err != nil || r.strGo(v.String()) != "true,1,2" {
			t.Fatalf("marking %v: %v, %v", marking, v, err)
		}
		if r.objShape(e.callee) != oldShape {
			t.Fatal("assigning prototype changed the constructor's shape")
		}
		obj := r.regCtorThis(nil, e, r.objFn(e.callee))
		if obj == 0 || r.objProto(obj) != r.objVals(e.callee)[int(e.protoIdx)].Object() {
			t.Fatal("cached slot did not read the new prototype")
		}
	}
	v, err = r.Run(compileForTest(t, `
delete Pair.extra; Pair.another = 2;
Pair.prototype = 3;
var x = make();
var bare = Object.getPrototypeOf(x) === Object.prototype;
Pair.prototype = { set a(v) { this.seen = v * 3 } };
var y = make();
[bare, y.seen, y.b, Object.hasOwn(y, "a")].join()`))
	if err != nil || r.strGo(v.String()) != "true,3,2,false" {
		t.Fatalf("changed shape and prototype: %v, %v", v, err)
	}
	r.regCtorThis(nil, e, r.objFn(e.callee))
	if e.protoShape != r.objShape(e.callee) || r.objShape(e.callee) == oldShape {
		t.Fatal("changed constructor shape did not refresh the slot")
	}
}
