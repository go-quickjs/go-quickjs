package quickjs_test

import "testing"

// TestFunctionExpressionOwnName calls function expressions that read their
// own name, with each statement their body may have beside the read: only a
// binding of that name in the function's own scope shadows it.
func TestFunctionExpressionOwnName(t *testing.T) {
	t.Parallel()
	evalCases(t, []struct{ src, want string }{
		{`(function run() { class A {} return typeof run })()`, "function"},
		{`(function run() { { class A {} } return typeof run })()`, "function"},
		{`(function run() { class A {} const f = () => run; return typeof f() })()`, "function"},
		{`(function run(n) { class A {} return n ? run(n - 1) : "done" })(2)`, "done"},
		{`(function* run() { class A {} yield typeof run })().next().value`, "function"},
		{`(function run() { let {a} = {a: 1}; return typeof run + a })()`, "function1"},
		{`(function run() { var [a] = [1]; return typeof run + a })()`, "function1"},
		{`(function run(n) { const [a] = [n - 1]; return n ? run(a) : "done" })(3)`, "done"},
		{`(function run() { { var {a} = {a: 1} } return typeof run + a })()`, "function1"},
		{`(function run() { for (var [a] of [[1]]); return typeof run + a })()`, "function1"},
		{`(function run() { for (var {length} in {ab: 1}); return typeof run + length })()`, "function2"},
		{`(function run() { debugger; return typeof run })()`, "function"},
		{`(function run(q) { "use strict"; { function run() {} } return run.length })(1)`, "1"},
		{`(function run() { class A {} return eval("typeof run") })()`, "function"},
		{`(function run() { class A {} run = 1; return typeof run })()`, "function"},
		{`(function run(f = () => run) { var run = 3; class A {} return typeof f() + run })()`, "function3"},
		// What shadows the name, for the whole body or a block of it.
		{`(function run(q) { { function run() {} } return run.length })(1)`, "0"},
		{`(function run() { var {run} = {run: 5}; return run })()`, "5"},
		{`(function run() { class run { static x = 6 } return run.x })()`, "6"},
		{`(function run() { { class run { static x = 6 } } return typeof run + run.x })()`, "functionundefined"},
		{`(function run() { { let run; if (run !== undefined) return "bound" } return typeof run })()`, "function"},
		{`(function run(run) { class A {} return run })(7)`, "7"},
	})
}
