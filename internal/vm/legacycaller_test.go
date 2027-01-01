package vm

import (
	"fmt"
	"testing"
)

// TestCallerMadeWhenAsked pins what a sloppy function's own caller costs in
// standards mode: nothing until caller itself is asked about or the
// function's keys are listed. Reading, defining or describing its name and
// length leaves caller out of the table and the prototype unbuilt; asking
// about caller puts it in without building the prototype; and the realm's
// functions share one getter and one setter.
func TestCallerMadeWhenAsked(t *testing.T) {
	t.Parallel()
	src := `
		function f() {}
		function g() {}
		function h() {}
		f.name; f.length;
		Object.defineProperty(f, "name", {value: "renamed"});
		Object.getOwnPropertyDescriptor(f, "length");
		f.hasOwnProperty("name");
		g.caller;
		Reflect.ownKeys(h);
		[f, g, h]`
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	fns := r.objElems(v.Object())
	f, g, h := fns[0].Object(), fns[1].Object(), fns[2].Object()
	if fd := r.objFn(f); fd.callerMade || !fd.protoPending {
		t.Errorf("f: callerMade %v, protoPending %v after its name and length; want false, true",
			fd.callerMade, fd.protoPending)
	}
	if fd := r.objFn(g); !fd.callerMade || !fd.protoPending {
		t.Errorf("g: callerMade %v, protoPending %v after its caller; want true, true",
			fd.callerMade, fd.protoPending)
	}
	if fd := r.objFn(h); !fd.callerMade {
		t.Errorf("h: caller not made by listing its keys")
	}
	gc, hc := r.objGetOwn(g, atomCaller), r.objGetOwn(h, atomCaller)
	if !gc.ok() || !hc.ok() {
		t.Fatalf("caller in the tables: g %v, h %v", gc.ok(), hc.ok())
	}
	ga, ha := gc.getterSetter(), hc.getterSetter()
	if r.accessorGetter(ga) != r.accessorGetter(ha) || r.accessorSetter(ga) != r.accessorSetter(ha) || r.accessorGetter(ga) == 0 || r.accessorSetter(ga) == 0 {
		t.Errorf("the realm's functions do not share caller's getter and setter")
	}
}

// legacyHintForms are operators and comparisons that convert an object by a
// sloppy function, with what its f.arguments is there under WithNodeQuirks:
// the hint Symbol.toPrimitive is given, and nothing for valueOf and
// toString.
var legacyHintForms = []struct{ name, src, want string }{
	{"hintAdd", "hinted + 1", "1:default"},
	{"hintLess", "hinted < 1 ? 1 : 2", "1:number"},
	{"hintNegate", "-hinted", "1:number"},
	{"hintEqual", "hinted == 1 ? 1 : 2", "1:default"},
	{"hintLessValue", "hinted < 1", "1:number"},
	{"hintLoop", "(() => { for (var i = 0; i < hinted; i++); })()", "1:number"},
	{"hintSecond", "2 - hinted", "1:number"},
	{"hintInherited", "heir + 1", "1:default"},
	{"valueAdd", "valued + 1", "0:undefined"},
	{"valueLess", "valued < 1 ? 1 : 2", "0:undefined"},
	{"valueNegate", "-valued", "0:undefined"},
	{"textAdd", "texted + 1", "0:undefined"},
	{"textLess", "texted < 1 ? 1 : 2", "0:undefined"},
	{"textNegate", "-texted", "0:undefined"},
	{"valueThenHint", "valued - hinted", "1:number"},
	{"hintThenValue", "hinted - valued", "0:undefined"},
}

// legacyHintForTest runs the form src of legacyHintForms runs times in r and
// gives the answers it had, in the order they came, each once: one alone
// where the form's compiled code answers as the interpreter does.
func legacyHintForTest(t *testing.T, r *Runtime, src string, runs int) string {
	t.Helper()
	v, err := r.Run(compileForTest(t, fmt.Sprintf(`
		var last, seen = []
		function method(h) { last = method.arguments.length + ':' + method.arguments[0]; return 1 }
		var hinted = { [Symbol.toPrimitive]: method }, heir = Object.create(hinted), valued = { valueOf: method }, texted = { toString: method }
		function form() { return %s }
		for (var i = 0; i < %d; i++) { last = ''; form(); if (seen.indexOf(last) < 0) seen.push(last) }
		seen.join()`, src, runs)))
	if err != nil {
		t.Fatal(err)
	}
	return r.StrCopyGo(v.String())
}

// TestLegacyArgumentsOfConversions holds f.arguments of a function an
// operator converts its operand by to legacyHintForms.
func TestLegacyArgumentsOfConversions(t *testing.T) {
	t.Parallel()
	for _, c := range legacyHintForms {
		if got := legacyHintForTest(t, newTestRuntime(t, Config{NodeQuirks: true}), c.src, 3); got != c.want {
			t.Errorf("%s: %s: %s, want %s", c.name, c.src, got, c.want)
		}
	}
}
