//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// TestJITOperandOrder is TestOperandOrder in the JIT's tiers.
func TestJITOperandOrder(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "operand_order", "operandOrder()")
}

// jitScriptAnswers is scriptAnswers in the baseline tier and in the
// optimizing tier, compiling at the first call, the latter also with its
// code left part way and entered again.
func jitScriptAnswers(t *testing.T, name, call string) {
	for _, c := range []struct {
		name     string
		baseline bool
		stress   jitStressConfig
	}{
		{name: "baseline", baseline: true},
		{name: "optimizing", stress: jitStressConfig{threshold: true}},
		{name: "deopt", stress: jitStressConfig{threshold: true, budget: 3, deopt: 7}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			cfg := Config{JIT: true}
			if c.baseline {
				// Baseline code runs on the native handlers, which a
				// verifying build and QJS_NONATIVE leave off.
				cfg = cfg.withNative(true)
			}
			r := jitRuntimeForTest(t, cfg)
			r.jitStress = c.stress
			if c.baseline {
				r.SetJITBaselineFirst(true)
			}
			scriptAnswers(t, r, name, call, false)
			if s := r.JITStats(); s.Entries+s.Baseline == 0 {
				t.Error("nothing ran native code")
			} else {
				t.Logf("%d templates with baseline code, %d programs compiled, %d entries", s.Baseline, s.Compiled, s.Entries)
			}
		})
	}
}

// TestJITTurnBindings is TestTurnBindings in the JIT's tiers.
func TestJITTurnBindings(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "turn_bindings", "turnBindings()")
}

// TestJITEarlyResult is TestEarlyResult in the JIT's tiers.
func TestJITEarlyResult(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "early_result", "earlyResults()")
}

// TestJITClassOrder is TestClassOrder in the JIT's tiers.
func TestJITClassOrder(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "class_order", "classOrder()")
}

// TestJITBindingCopies is TestBindingCopies in the JIT's tiers.
//
// Its deopt run fills the JIT's budget with code that stays young (the
// test's clocks are held), and then takes one of two forms by a small
// difference in what it keeps. If a look at the cache once finds too
// little to reclaim, every later one is refused at the floor, and the run
// is quick. Otherwise each new function's state takes the room of the
// last one made, and each look lists all the cache holds to find it: four
// times as long. Its time says which form it took, not what a change did.
func TestJITBindingCopies(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "binding_copies", "bindingCopies()")
}

// TestJITClassCodeIsStrict is TestClassCodeIsStrict in the JIT's tiers.
func TestJITClassCodeIsStrict(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "class_strict", "classStrict()")
}

// TestJITDeadZoneReads is TestDeadZoneReads in the JIT's tiers.
func TestJITDeadZoneReads(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "dead_zone", "deadZones()")
}

// TestJITParameterPatternNames is TestParameterPatternNames in the JIT's
// tiers.
func TestJITParameterPatternNames(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "param_names", "paramNames()")
}

// TestJITSelfNameBehindWithAndEval is TestSelfNameBehindWithAndEval in the
// JIT's tiers.
func TestJITSelfNameBehindWithAndEval(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "self_name", "selfNames()")
}

// TestJITEvalDeclaresBesideBindings is TestEvalDeclaresBesideBindings in the
// JIT's tiers.
func TestJITEvalDeclaresBesideBindings(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "eval_names", "evalNames()")
}

// TestJITFieldWithoutValue is TestFieldWithoutValue in the JIT's tiers.
func TestJITFieldWithoutValue(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "bare_field", "bareFields()")
}

// TestJITSelfNameInParameters is TestSelfNameInParameters in the JIT's tiers.
func TestJITSelfNameInParameters(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "self_name_params", "ownNames()")
}

// TestJITFunctionNamedArguments is TestFunctionNamedArguments in the JIT's
// tiers.
func TestJITFunctionNamedArguments(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "args_function", "argsFunctions()")
}

// TestJITFunctionNamedAsMappedParameter is TestFunctionNamedAsMappedParameter
// in the JIT's tiers.
func TestJITFunctionNamedAsMappedParameter(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "args_param_function", "argsParamFunctions()")
}

// TestJITFinallyScope is TestFinallyScope in the JIT's tiers.
func TestJITFinallyScope(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "finally_scope", "finallyScopes()")
}

// TestJITDuplicateParameters is TestDuplicateParameters in the JIT's tiers.
func TestJITDuplicateParameters(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "duplicate_params", `errors().concat(log).join("\n")`)
}

// TestJITFunctionTexts is TestFunctionTexts in the JIT's tiers.
func TestJITFunctionTexts(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "function_texts", "functionTexts()")
}

// TestJITTryValue is TestTryValue in the
// JIT's tiers.
func TestJITTryValue(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "try_value", "tryValues()")
}

// TestJITEvalDeclaresOverFunctions is TestEvalDeclaresOverFunctions in the
// JIT's tiers.
func TestJITEvalDeclaresOverFunctions(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "eval_functions", "evalFunctions()")
}
