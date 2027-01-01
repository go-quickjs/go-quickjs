package vm

import "testing"

// TestClassOrder runs testdata/class_order.js: a class's elements' computed
// keys are evaluated and converted in the order they are written, fields'
// and methods' alike, and find the class's name in its dead zone.
// TestJITClassOrder runs it in the JIT's tiers.
func TestClassOrder(t *testing.T) {
	t.Parallel()
	interpreterAnswers(t, "class_order", "classOrder()")
}

// TestClassHeritageBeforeKeys holds ClassDefinitionEvaluation to what it
// does with a heritage before it evaluates an element's key: it is a
// constructor or null, and its prototype is read.
func TestClassHeritageBeforeKeys(t *testing.T) {
	t.Parallel()
	const run = `var steps = []; function step(v) { steps.push(v); return v }
		function tried(f) { steps = []; try { f() } catch (e) { steps.push(e.name) } return steps.join() }`
	for _, tt := range []struct{ src, want string }{
		{"class X extends 5 { [step('field')] = 1 }", "TypeError"},
		{"class X extends 5 { [step('method')]() {} }", "TypeError"},
		{"const F = function() {}.bind(); F.prototype = 5; class X extends F { static [step('field')] = 1 }", "TypeError"},
		{"const F = new Proxy(function() {}, { get(t, k) { return step(k), t[k] } }); class X extends F { [step('field')] = 1; [step('method')]() {} }", "prototype,field,method"},
	} {
		for _, native := range []bool{true, false} {
			r := newTestRuntime(t, Config{}.withNative(native))
			v, err := r.Run(compileForTest(t, run+"; tried(function() { "+tt.src+" })"))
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
