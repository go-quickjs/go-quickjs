//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// TestJITOperandOrder is TestOperandOrder in the JIT's tiers.
func TestJITOperandOrder(t *testing.T) {
	t.Parallel()
	jitScriptAnswers(t, "operand_order", "operandOrder()")
}

// scriptsJITMemory is the JIT's limit in jitScriptAnswers' runtimes: more than
// the code of any of the scripts takes, 260 MB of binding_copies'. At the
// default, with the clocks held, a script's first functions fill the limit with
// code that stays young, and most of the others run in no code of their own.
const scriptsJITMemory = 512 << 20

// jitScriptAnswers is scriptAnswers in the baseline tier and in the
// optimizing tier, compiling at the first call, the latter also with its
// code left part way and entered again.
func jitScriptAnswers(t *testing.T, name, call string) {
	for _, c := range underCheckptr([]struct {
		name     string
		baseline bool
		stress   jitStressConfig
	}{
		{name: "optimizing", stress: jitStressConfig{threshold: true}},
		{name: "baseline", baseline: true},
		{name: "deopt", stress: jitStressConfig{threshold: true, budget: 3, deopt: 7}},
	}, 2) {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			cfg := Config{JIT: true, JITMemoryLimit: scriptsJITMemory}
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

// TestJITFunctionPartsGivenLate is TestFunctionPartsGivenLate in the JIT's
// tiers.
func TestJITFunctionPartsGivenLate(t *testing.T) {
	t.Parallel()
	for _, baseline := range []bool{true, false} {
		t.Run(fmt.Sprintf("baseline tier %v", baseline), func(t *testing.T) {
			t.Parallel()
			functionPartsGivenLate(t, Config{JIT: true}.withNative(true), func(r *Runtime) {
				if baseline {
					r.SetJITBaselineFirst(true)
				} else {
					r.jitStress = jitStressConfig{threshold: true}
				}
			})
		})
	}
}

// TestJITBindingCopies is TestBindingCopies in the JIT's tiers.
func TestJITBindingCopies(t *testing.T) {
	t.Parallel()
	collectSeldom(t, 500)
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
