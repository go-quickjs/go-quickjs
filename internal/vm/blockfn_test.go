package vm

import "testing"

// TestBlockFunctionNamedAsParameter holds a function of a block named as a
// parameter to its block: it makes no var of the body's, so what a closure of
// the parameter list sees by the name is what the body does.
func TestBlockFunctionNamedAsParameter(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ src, want string }{
		{"(function (b, a = () => { b = 4 }) { { function b() {} } a(); return b })(1)", "4"},
		{"(function (b, a = () => b) { { function b() {} } b = 5; return a() })(1)", "5"},
		{"(function (b, a = () => b) { b = 5; { function b() {} } return a() })(1)", "5"},
		{"(function (b, a = () => b) { if (true) function b() {} b = 5; return a() })(1)", "5"},
		{"(function (b, a = () => b) { switch (1) { case 1: function b() {} } b = 5; return a() })(1)", "5"},
		{"((b, a = () => b) => { { function b() {} } b = 5; return a() })(1)", "5"},
		{"(function (a = () => typeof arguments) { { function arguments() {} } arguments = 5; return a() })()", "number"},
		// A var of the body's is a binding of its own beside the function.
		{"(function (b, a = () => b) { { function b() {} } var b; b = 5; return a() })(1)", "1"},
		{"(function (b, a = () => b) { { function b() {} } function b() {} b = 5; return a() })(1)", "1"},
		{"(function (c, a = () => typeof b) { var r = typeof b; { function b() {} } return [r, typeof b, a()] })(1)", "undefined,function,undefined"},
	} {
		for _, native := range []bool{true, false} {
			r := newTestRuntime(t, Config{}.withNative(native))
			v, err := r.Run(compileForTest(t, "'' + "+tt.src))
			if err != nil {
				t.Fatalf("%s: %v", tt.src, err)
			}
			if got := r.strGo(v.String()); got != tt.want {
				t.Errorf("%s: got %s, want %s", tt.src, got, tt.want)
			}
			r.Close()
		}
	}
}

// TestFunctionNamedArguments runs testdata/args_function.js: a function named
// arguments that the body declares is what the body's uses of the name mean,
// an element, its length and what apply is given among them, beside any
// parameter list. TestJITFunctionNamedArguments runs it in the JIT's tiers.
func TestFunctionNamedArguments(t *testing.T) {
	t.Parallel()
	interpreterAnswers(t, "args_function", "argsFunctions()")
}

// TestFunctionNamedAsMappedParameter runs testdata/args_param_function.js: a
// function that a sloppy body declares by the name of a plain parameter is
// the parameter's value, and the arguments object's index shows it.
// TestJITFunctionNamedAsMappedParameter runs it in the JIT's tiers.
func TestFunctionNamedAsMappedParameter(t *testing.T) {
	t.Parallel()
	interpreterAnswers(t, "args_param_function", "argsParamFunctions()")
}

// TestStaticBlockFunctionAndVar holds that a function at the top level of a
// class's static block and a var of its name are one binding, as in a
// function's body.
func TestStaticBlockFunctionAndVar(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ src, want string }{
		{"function g() { return 1 } var g; r = g()", "1"},
		{"var g = 2; function g() {} r = g", "2"},
		{"r = typeof g; var g = 3; function g() {}", "function"},
		{"async function g() {} var g = 4; r = g", "4"},
		{"function* g() {} { var g = 5 } r = g", "5"},
		{"for (var g of [6]); function g() {} r = g", "6"},
		{"function g() { return 7 } eval('var g = 8'); r = g()", "7"}, // strict code: the eval's own var
		{"function g() { return 9 } { let g = 1 } r = g()", "9"},
	} {
		for _, native := range []bool{true, false} {
			r := newTestRuntime(t, Config{}.withNative(native))
			r.SetEvaluator(captureEvaluator)
			v, err := r.Run(compileForTest(t, "var r; class C { static { "+tt.src+" } } '' + r"))
			if err != nil {
				t.Fatalf("%s: %v", tt.src, err)
			}
			if got := r.strGo(v.String()); got != tt.want {
				t.Errorf("%s: got %s, want %s", tt.src, got, tt.want)
			}
			r.Close()
		}
	}
}
