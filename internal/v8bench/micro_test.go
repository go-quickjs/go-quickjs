package v8bench

import (
	"encoding/json"
	"fmt"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
)

func TestLeafMissMicrobenchmark(t *testing.T) {
	rt := quickjs.New()
	defer rt.Close()
	v, err := rt.Eval("var global_res;\n" + microbenchExtra + "\nclosure_leaf_miss(100) + ':' + global_res")
	if err != nil || v.String() != "100:4950" {
		t.Fatalf("got %v, %v", v, err)
	}
}

// TestArgumentsAndCellsMicrobenchmarks checks args_read's,
// closure_cells_ten's, closure_kept_cells', rest_param's and
// arguments_object's results, Node's.
func TestArgumentsAndCellsMicrobenchmarks(t *testing.T) {
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var global_res;\n" + microbenchExtra); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"args_read": "2048", "closure_cells_ten": "2372608", "closure_kept_cells": "4225024", "rest_param": "2108416", "arguments_object": "2100224"} {
		v, err := rt.Eval(name + "(2048), global_res")
		if err != nil || v.String() != want {
			t.Errorf("%s: got %v, %v, want %s", name, v, err, want)
		}
	}
}

// TestGeneratorMicrobenchmarks checks the results of the rows that leave a
// generator before its end, Node's, and that it was closed at each turn.
func TestGeneratorMicrobenchmarks(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var global_res;\n" + microbenchExtra); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Eval(`var closed = 0, plain = extra_count_gen;
extra_count_gen = function* (n) { try { yield* plain(n); } finally { closed++; } };`); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"generator_pattern": "3:18:3", "generator_break": "3:9:3"} {
		v, err := rt.Eval(`closed = 0, ` + name + `(3) + ":" + global_res + ":" + closed`)
		if err != nil || v.String() != want {
			t.Errorf("%s: got %v, %v, want %s", name, v, err, want)
		}
	}
}

func TestTailCallbackMicrobenchmarks(t *testing.T) {
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var global_res;\n" + microbenchExtra); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"array_map_tail", "array_map_call", "array_map_tail_args"} {
		v, err := rt.Eval(name + `(2) + ':' + global_res.length + ':' + global_res[99].type + ':' + global_res[99].props.entry.id + ':' + global_res[99].key`)
		if err != nil || v.String() != "200:100:row:99:99" {
			t.Fatalf("%s: got %v, %v", name, v, err)
		}
	}
	v, err := rt.Eval(`global_res[99].props.count`)
	if err != nil || v.String() != "3" {
		t.Fatalf("callback arguments length: got %v, %v", v, err)
	}
}

func TestStringSwitchMicrobenchmarks(t *testing.T) {
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var global_res;\n" + microbenchExtra); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		sum  int
	}{
		{"string_switch_first", 9},
		{"string_switch_last", 144},
		{"string_switch_miss", 0},
		{"string_switch_mixed", 51},
		{"string_switch_built", 51},
		{"string_switch_small", 13},
		{"string_switch_large", 207},
		{"string_switch_prefix", 87},
		{"string_switch_long", 70},
		{"string_switch_typeof", 25},
		{"string_switch_nonstring", 0},
		{"string_switch_nonliteral", 46},
		{"number_switch", 53},
		{"typeof_test", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, err := rt.Eval(fmt.Sprintf("%s(9) + ':' + global_res", tc.name))
			want := fmt.Sprintf("9:%d", tc.sum)
			if err != nil || v.String() != want {
				t.Fatalf("got %v, %v; want %q", v, err, want)
			}
		})
	}
}

func TestAllocationMicrobenchmarks(t *testing.T) {
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var global_res;\n" + microbenchExtra); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ src, want string }{
		{`object_literal_fixed(9) + ':' + JSON.stringify(global_res)`, `9:{"a":8,"b":9,"c":"key","d":true,"e":null,"f":8,"g":false,"h":"end"}`},
		{`array_push_large(1) + ':' + global_res`, "8192:16383"},
		{`upvalue_string_append(1025) + ':' + global_res`, "2048:12282"},
		{`array_index_append(2) + ':' + global_res`, "16384:16384"},
		{`array_push_28k(27668) + ':' + global_res`, "27668:27668"},
		{`array_push_1m(1000000) + ':' + global_res`, "1000000:1000000"},
		{`array_push_varying(33) + ':' + global_res`, "190:33"},
		{`array_literal_empty(9) + ':' + global_res`, "9:0"},
		{`append_read_each(1024) + ':' + global_res`, "1024:1574400"},
		{`append_pair_read(2048) + ':' + global_res`, "2048:3148800"},
		{`upvalue_short_append(2) + ':' + global_res`, "2:142"},
		{`upvalue_two_appends(2) + ':' + global_res`, "2:148"},
		{`upvalue_sum(9) + ':' + global_res`, "9:28"},
		{`template_row(2) + ':' + global_res`, "2:118"},
		{`template_list(64) + ':' + global_res`, "64:2303"},
		{`template_escaped(64) + ':' + global_res`, "64:2687"},
		{`template_numbers(64) + ':' + global_res`, "64:182"},
		{`local_append_once(2) + ':' + global_res`, "2:144"},
		{`local_append_read(1024) + ':' + global_res`, "1024:1574400"},
		{`local_append_keep(1024) + ':' + global_res`, "1024:1574400"},
		{`append_keep_each(1024) + ':' + global_res`, "1024:1574400"},
		{`for_in_break(9) + ':' + global_res`, "9:9"},
		{`for_in_nested(9) + ':' + global_res`, "144:144"},
		{`for_of_nested(1) + ':' + global_res`, "10000:495000"},
		{`for_of_nested_pairs(2) + ':' + global_res`, "400:200"},
		{`for_of_nested_ones(2) + ':' + global_res`, "200:0"},
		{`index_table_read(47) + ':' + global_res`, "47:78"},
		{`index_proto_read(9) + ':' + global_res`, "9:18"},
		{`index_write(32) + ':' + global_res`, "32:30"},
		{`index_write_dense(32) + ':' + global_res`, "32:30"},
		{`index_for_in(3) + ':' + global_res`, "24:24"},
		{`index_keys(3) + ':' + global_res`, "3:24"},
		{`short_array_at(3) + ':' + global_res`, "3:9"},
		{`short_array_includes(3) + ':' + global_res`, "3:3"},
		{`short_array_indexOf(3) + ':' + global_res`, "3:9"},
		{`short_array_slice(3) + ':' + global_res`, "3:12"},
		{`short_array_copyWithin(3) + ':' + global_res`, "3:15"},
		{`short_object_keys(3) + ':' + global_res`, "3:6"},
		{`short_array_some(3) + ':' + global_res`, "3:3"},
		{`short_array_reduce(3) + ':' + global_res`, "3:72"},
		{`escape_accumulate(3) + ':' + global_res`, "300:15876"},
		{`escape_accumulate_long(3) + ':' + global_res`, "300:15876"},
		{`escape_join(9) + ':' + global_res`, "9:36"},
		{`escape_rare(1025) + ':' + global_res`, "1025:529408"},
	} {
		v, err := rt.Eval(tc.src)
		if err != nil || v.String() != tc.want {
			t.Fatalf("%s = %v, %v; want %q", tc.src, v, err, tc.want)
		}
	}
}

func TestHTMLEscapeMicrobenchmarks(t *testing.T) {
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var global_res;\n" + microbenchExtra); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ src, want string }{
		{`extra_html_escape("")`, ""},
		{`extra_html_escape("plain text")`, "plain text"},
		{`extra_html_escape("Tom & Jerry")`, "Tom &amp; Jerry"},
		{`extra_html_escape('<a title="x">\'sale\'</a>')`, "&lt;a title=&quot;x&quot;&gt;&#x27;sale&#x27;&lt;/a&gt;"},
		{`extra_html_escape('"\'&<>')`, "&quot;&#x27;&amp;&lt;&gt;"},
		{`extra_html_escape("<tail")`, "&lt;tail"},
		{`extra_html_escape("head>")`, "head&gt;"},
		{`extra_html_escape("\ud83d\ude00 & \u00e9")`, "\U0001f600 &amp; \u00e9"},
		{`extra_html_escape(42)`, "42"},
		{`extra_html_escape(true)`, "true"},
		{`extra_html_escape(42n)`, "42"},
		{`extra_html_escape(null)`, "null"},
		{`extra_html_escape(undefined)`, "undefined"},
		{`html_escape_plain(9) + ':' + global_res`, "9:91"},
		{`html_escape_entities(9) + ':' + global_res`, "9:339"},
		{`html_escape_mixed(9) + ':' + global_res`, "9:107"},
	} {
		t.Run(tc.src, func(t *testing.T) {
			v, err := rt.Eval(tc.src)
			if err != nil || v.String() != tc.want {
				t.Fatalf("got %v, %v; want %q", v, err, tc.want)
			}
		})
	}
}

func TestHasOwnAndPushMicrobenchmarks(t *testing.T) {
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var global_res;\n" + microbenchExtra); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ src, want string }{
		{`has_own_call_hit(9) + ':' + global_res`, "9:9"},
		{`has_own_call_miss(9) + ':' + global_res`, "9:0"},
		{`has_own_call_for_in(9) + ':' + global_res`, "36:36"},
		{`has_own_method_hit(9) + ':' + global_res`, "9:9"},
	} {
		t.Run(tc.src, func(t *testing.T) {
			v, err := rt.Eval(tc.src)
			if err != nil || v.String() != tc.want {
				t.Fatalf("got %v, %v; want %q", v, err, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		name  string
		parts []string
	}{
		{"array_push_args2", []string{"disabled", `=""`}},
		{"array_push_args3", []string{" ", "disabled", `=""`}},
		{"array_push_args3_single", []string{" ", "disabled", `=""`}},
		{"array_push_args5", []string{" ", "data-id", `="`, "42", `"`}},
		{"array_push_args5_single", []string{" ", "data-id", `="`, "42", `"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var parts []string
			for i := 0; i < 1024; i++ {
				parts = append(parts, tc.parts...)
			}
			encoded, err := json.Marshal(parts)
			if err != nil {
				t.Fatal(err)
			}
			src := tc.name + "(2) + ':' + global_res.length + ':' + JSON.stringify(global_res)"
			want := fmt.Sprintf("2048:%d:%s", len(parts), encoded)
			v, err := rt.Eval(src)
			if err != nil || v.String() != want {
				t.Fatalf("got %v, %v; want %q", v, err, want)
			}
		})
	}
}

// Functions' names and lengths, and the makings beside them: each test's
// sum, as Node gives it.
func TestFunctionNameMicrobenchmarks(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var global_res;\n" + microbenchExtra); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ expr, want string }{
		{"func_name(16) + ':' + global_res", "16:176"},
		{"func_name_kinds(16) + ':' + global_res", "16:68"},
		{"func_name_own(16) + ':' + global_res", "16:148"},
		{"func_name_inherited(16) + ':' + global_res", "16:160"},
		{"func_length(16) + ':' + global_res", "16:32"},
		{"func_length_kinds(16) + ':' + global_res", "16:20"},
		{"func_length_own(16) + ':' + global_res", "16:48"},
		{"func_length_inherited(16) + ':' + global_res", "16:32"},
		{"class_make_name(16) + ':' + global_res", "16:16"},
		{"class_make(16) + ':' + typeof global_res + global_res.length", "16:function0"},
		{"arrow_make(16) + ':' + typeof global_res + global_res.length", "16:function1"},
		{"method_make(16) + ':' + global_res.m()", "16:16"},
	} {
		v, err := rt.Eval(tc.expr)
		if err != nil || v.String() != tc.want {
			t.Errorf("%s: got %v, %v; want %q", tc.expr, v, err, tc.want)
		}
	}
}

// Objects made on prototypes made and dropped with them, on one they share,
// classes and subclasses made by each call, scopes as objects, and one
// constructor for alternating new.targets: each test's sum, as Node gives it.
func TestPrototypeMicrobenchmarks(t *testing.T) {
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var global_res;\n" + microbenchExtra); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		sum  int
	}{
		{"object_create_fresh", 45},
		{"object_create_shared", 45},
		{"proto_literal_fresh", 45},
		{"set_proto_fresh", 45},
		{"class_factory", 36},
		{"subclass_fresh", 45},
		{"scope_chain", 81},
		{"construct_new_target", 45},
		{"ctor_fresh_fn", 45},
		{"ctor_fresh_class", 45},
		{"ctor_fresh_fields", 27},
		{"ctor_fresh_captured", 36},
		{"ctor_fresh_derived", 45},
		{"ctor_live2", 45},
		{"ctor_live8", 45},
		{"subclass_live2", 45},
		{"subclass_mixin2", 99},
		{"new_target_plain", 45},
		{"new_target_called", 45},
		{"new_target_abstract", 45},
		{"subclass_error", 36},
		{"subclass_array", 36},
		{"subclass_map", 36},
		{"new_map_in_call", 36},
		{"literal_sites_read", 36},
		{"literal_sites_branch", 36},
		{"literal_sites_spill", 36},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, err := rt.Eval(fmt.Sprintf("%s(9) + ':' + global_res", tc.name))
			want := fmt.Sprintf("9:%d", tc.sum)
			if err != nil || v.String() != want {
				t.Fatalf("got %v, %v; want %q", v, err, want)
			}
		})
	}
}

func TestCarriedMicrobenchmarks(t *testing.T) {
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var global_res;\n" + microbenchExtra); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		n    int
		ops  int
		sum  int
	}{
		{"carried_short", 3, 300, 900},
		{"carried_long", 1, 20000, 60000},
		{"carried_fresh", 3, 60000, 180000},
		{"carried_exit_3000", 3, 9000, 27000},
		{"carried_exit_500", 3, 1500, 4500},
		{"carried_exit_100", 3, 300, 900},
		{"carried_exit_20", 3, 60, 180},
		{"carried_exit_7", 3, 21, 63},
		{"carried_exit_mixed", 3, 1500, 4500},
		{"carried_exit_loops", 3, 14400, 15228},
		{"carried_every_2", 3, 3000, 9000},
		{"carried_every_8", 3, 3000, 9000},
		{"carried_phases", 3, 15000, 30000},
		{"carried_stored", 3, 3000, 3000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, err := rt.Eval(fmt.Sprintf("%s(%d) + ':' + global_res", tc.name, tc.n))
			want := fmt.Sprintf("%d:%d", tc.ops, tc.sum)
			if err != nil || v.String() != want {
				t.Fatalf("got %v, %v; want %q", v, err, want)
			}
		})
	}
}

// TestAsmMicrobenchmarks pins the asm.js module's kernels and call_cross
// to what QuickJS and Node compute for them, whichever form runs them.
func TestAsmMicrobenchmarks(t *testing.T) {
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var global_res;\n" + microbenchExtra); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		res  string
	}{
		{"asm_adler", "961802452"},
		{"asm_crc32", "-1170694714"},
		{"asm_copy", "480901226"},
		{"asm_fnv", "-792937590"},
		{"asm_fnv8", "-181127168"},
		{"asm_dot", "180534272"},
		{"asm_fib", "2585"},
		{"asm_call_leaf", "4190208"},
		{"asm_switch", "-516120"},
		{"asm_table", "1550913536"},
		{"call_cross", "33550336"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, err := rt.Eval(fmt.Sprintf("%s(8192) + ':' + global_res", tc.name))
			want := "8192:" + tc.res
			if err != nil || v.String() != want {
				t.Fatalf("got %v, %v; want %q", v, err, want)
			}
		})
	}
}

func TestCharCodeMicrobenchmarks(t *testing.T) {
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var global_res;\n" + microbenchExtra); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"string_charcode_local", "string_charcode_update", "string_charcode_add"} {
		v, err := rt.Eval(name + "(32) + ':' + global_res")
		if err != nil || v.String() != "32:3344" {
			t.Fatalf("%s: got %v, %v; want 32:3344", name, v, err)
		}
	}
	for _, name := range []string{"string_charcode_custom", "string_charcode_override"} {
		v, err := rt.Eval(name + "(32) + ':' + global_res")
		if err != nil || v.String() != "32:272" {
			t.Fatalf("%s: got %v, %v; want 32:272", name, v, err)
		}
	}
	v, err := rt.Eval(`"a".charCodeAt(0)`)
	if err != nil || v.String() != "97" {
		t.Fatalf("charCodeAt was not restored: got %v, %v; want 97", v, err)
	}
}

// The codePointAt, at and charAt rows give Node's answers.
func TestStringUnitMicrobenchmarks(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var global_res;\n" + microbenchExtra); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, res string }{
		{"string_codepoint_local", "3344"},
		{"string_codepoint_update", "3344"},
		{"string_codepoint_pairs", "1151170"},
		{"string_at_local", "2"},
		{"string_at_negative", "2"},
		{"string_charat_local", "2"},
		{"string_charat_latin1", "2"},
		{"string_trim_varied", "144"},
		{"string_to_int_varied", "-8225439636"},
		{"int_to_string_cached", "128"},
		{"int_to_string_uncached", "128"},
		{"int_to_string_distinct", "1680"},
	} {
		v, err := rt.Eval(tc.name + "(32) + ':' + global_res")
		if want := "32:" + tc.res; err != nil || v.String() != want {
			t.Fatalf("%s: got %v, %v; want %q", tc.name, v, err, want)
		}
	}
	v, err := rt.Eval("int_concat_affix(32) + ':' + global_res")
	if err != nil || v.String() != "64:3289" {
		t.Fatalf("integer affixes: got %v, %v", v, err)
	}
}

func TestPrependReadMicrobenchmark(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var global_res;\n" + microbenchExtra); err != nil {
		t.Fatal(err)
	}
	v, err := rt.Eval("string_prepend_read(12) + ':' + global_res")
	if err != nil || v.String() != "1536:1002" {
		t.Fatalf("prepend and read: got %v, %v", v, err)
	}
}

// The rows of arrays an allocation made, an array given, and an Array's
// constant indexes give Node's answers.
func TestElementAliasMicrobenchmarks(t *testing.T) {
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var global_res;\n" + microbenchExtra); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, res string }{
		{"array_fresh_pair", "2464"},
		{"array_fresh_param", "480"},
		{"array_const_index", "944"},
	} {
		v, err := rt.Eval(tc.name + "(32) + ':' + global_res")
		if want := "32:" + tc.res; err != nil || v.String() != want {
			t.Fatalf("%s: got %v, %v; want %q", tc.name, v, err, want)
		}
	}
}

func TestMapLookupMicrobenchmarks(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var global_res;\n" + microbenchExtra); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, want string }{
		{"map_has_int", "2050:1026"},
		{"map_has_int_random", "2050:1041"},
		{"map_get_int_random", "2050:543555"},
		{"map_has_mixed_random", "2050:1041"},
		{"map_get_mixed_random", "2050:543555"},
	} {
		v, err := rt.Eval(tc.name + "(2050) + ':' + global_res")
		if err != nil || v.String() != tc.want {
			t.Fatalf("%s: got %v, %v, want %s", tc.name, v, err, tc.want)
		}
	}
}

func TestArraySliceNumericMicrobenchmarks(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var global_res;\n" + microbenchExtra); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, want string }{
		{"array_slice_fractional", "2000:1000:0:1.5:999.5"},
		{"array_slice_above_int32", "2000:1000:0:2147483649:2147484647"},
	} {
		v, err := rt.Eval("[" + tc.name + "(2), global_res.length, global_res[0], global_res[1], global_res[999]].join(':')")
		if err != nil || v.String() != tc.want {
			t.Fatalf("%s: got %v, %v", tc.name, v, err)
		}
	}
}

func TestArraySliceObjectMicrobenchmarks(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var global_res;\n" + microbenchExtra); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"array_slice_to_object", "array_slice_objects"} {
		v, err := rt.Eval(name + "(1025) + ':' + global_res")
		if err != nil || v.String() != "1049600:15378" {
			t.Fatalf("%s: got %v, %v", name, v, err)
		}
	}
}

func TestArrayCall64Microbenchmarks(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	v, err := rt.Eval("var global_res;\n" + microbenchExtra + `
		extra_sum3 = function () { return arguments.length + arguments[63] };
		[spread_call_64(2), global_res, spread_call_64_helper(2), global_res, apply_call_64(2), global_res].join(":")`)
	if err != nil || v.String() != "2:256:2:256:2:256" {
		t.Fatalf("64-argument calls: got %v, %v", v, err)
	}
}

func TestBoundedBigIntReads(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	v, err := rt.Eval("var global_res;\n" + microbenchExtra + "\ntyped_i64_read_bounded(37) + ':' + global_res")
	if err != nil || v.String() != "370:-37" {
		t.Fatalf("bounded BigInt reads: got %v, %v", v, err)
	}
}

func TestUnicodePaddingMicrobenchmark(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	v, err := rt.Eval("var global_res;\n" + microbenchExtra + "\n[string_pad_unicode_prefix(2), global_res, string_pad_surrogate_joins(2), global_res].join(':')")
	if err != nil || v.String() != "2:112189:2:369213" {
		t.Fatalf("Unicode padding: got %v, %v", v, err)
	}
}

func TestIntegerMapInsertionMicrobenchmarks(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	v, err := rt.Eval("var global_res;\n" + microbenchExtra + `
		[map_insert_int(2), global_res.size, global_res.get(999),
		 map_has_int_sequential(3)].join(":")`)
	if err != nil || v.String() != "2000:1000:999:3000" {
		t.Fatalf("integer Map workloads: got %v, %v", v, err)
	}
}

func TestMapFromEntriesMicrobenchmark(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	v, err := rt.Eval("var global_res;\n" + microbenchExtra + "\nmap_from_entries(257) + ':' + global_res")
	if err != nil || v.String() != "65792:98689" {
		t.Fatalf("Map from entries: got %v, %v", v, err)
	}
}

func TestMapFromEntriesDuplicatesMicrobenchmark(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	v, err := rt.Eval("var global_res;\n" + microbenchExtra + "\nmap_from_entries_duplicates(4) + ':' + global_res")
	// The four lookups return the final values 253 through 256, each plus the map size.
	if err != nil || v.String() != "1024:1034" {
		t.Fatalf("Map from duplicate entries: got %v, %v", v, err)
	}
}

func TestSetFromValuesMicrobenchmark(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	v, err := rt.Eval("var global_res;\n" + microbenchExtra + "\nset_from_values(257) + ':' + global_res")
	if err != nil || v.String() != "65792:49537" {
		t.Fatalf("Set from values: got %v, %v", v, err)
	}
}

func TestSetFromValuesDuplicatesMicrobenchmark(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	v, err := rt.Eval("var global_res;\n" + microbenchExtra + "\nset_from_values_duplicates(8) + ':' + global_res")
	if err != nil || v.String() != "2048:36" {
		t.Fatalf("Set from duplicate values: got %v, %v", v, err)
	}
}

func TestWeakMapDeleteLiveMicrobenchmark(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	v, err := rt.Eval("var global_res;\n" + microbenchExtra + "\nweak_map_delete_live(3) + ':' + global_res")
	if err != nil || v.String() != "3000:3000" {
		t.Fatalf("WeakMap live deletion: got %v, %v", v, err)
	}
}

// The rows of sites that met numbers or BigInts of the int64 range alone
// meeting others, of sums and comparisons that met other values meeting
// numbers alone, and of operators and comparisons by each way an object
// converts, give Node's answers.
func TestStaleSiteMicrobenchmarks(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var global_res;\n" + microbenchExtra); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, res string }{
		{"stale_site_strings", "ab72016"},
		{"stale_site_objects", "10"},
		{"stale_site_bigints", "5070602400912917605986812821504"},
		{"stale_numbers_strings", "8"},
		{"stale_numbers_strings_late", "8"},
		{"stale_numbers_strings_shared", "8"},
		{"stale_compares_string", "32"},
		{"stale_compares_object", "32"},
		{"stale_compares_bigint", "32"},
		{"stale_compares_bigint_shared", "32"},
		{"stale_numbers_objects", "-220"},
		{"relational_objects", "268"},
		{"operator_valueof_stores", "-16:32"},
		{"operator_to_primitive", "16"},
		{"operator_to_string", "abc96"},
		{"operator_dates", "592053"},
		{"operator_step_objects", "224:32"},
		{"relational_to_primitive", "52"},
		{"relational_to_string", "48"},
		{"relational_dates", "48"},
	} {
		v, err := rt.Eval(tc.name + "(32) + ':' + global_res")
		if want := "32:" + tc.res; err != nil || v.String() != want {
			t.Fatalf("%s: got %v, %v; want %q", tc.name, v, err, want)
		}
	}
}

func TestPermutedCollectionMicrobenchmarks(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	v, err := rt.Eval("var global_res;\n" + microbenchExtra + `
		[set_from_values_permuted(257), global_res,
		 map_from_entries_permuted(257), global_res].join(":")
	`)
	if err != nil || v.String() != "65792:49537:65792:98689" {
		t.Fatalf("permuted collections: got %v, %v", v, err)
	}
}

// TestArrayElementMicrobenchmarks checks the results of the tests of arrays
// of doubles, of arrays that hold more than numbers and of arrays of doubles
// a string is stored in, Node's: a hole read is NaN to arithmetic and
// undefined to anything else, and no sum has the string in it.
func TestArrayElementMicrobenchmarks(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var global_res;\n" + microbenchExtra); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ src, want string }{
		{`array_f64_read(3) + ':' + global_res`, "300:7450"},
		{`array_f64_read_up(2) + ':' + global_res`, "200:7450"},
		{`array_f64_read_down(2) + ':' + global_res`, "200:7450"},
		{`array_f64_read_holes(2) + ':' + global_res`, "200:13014"},
		{`array_f64_write(2) + ':' + global_res`, "20:0.1"},
		{`array_f64_write_up(2) + ':' + global_res`, "20:0.1"},
		{`array_f64_write_down(2) + ':' + global_res`, "20:0.1"},
		{`array_f64_write_holes(2) + ':' + global_res`, "20:0.1"},
		{`array_f64_copy(2) + ':' + [global_res.length, global_res[6], global_res[7], global_res.at(-1)]`, "200:100,9.25,10.75,148.75"},
		{`array_f64_copy_up(2) + ':' + [global_res.length, global_res[6], global_res[7], global_res.at(-1)]`, "200:100,9.25,10.75,148.75"},
		{`array_f64_copy_down(2) + ':' + [global_res.length, global_res[6], global_res[7], global_res.at(-1)]`, "200:100,9.25,10.75,148.75"},
		{`array_f64_copy_holes(2) + ':' + [global_res.length, global_res[6], global_res[7], global_res.at(-1)]`, "200:100,9.25,,148.75"},
		{`array_f64_keep_up(2) + ':' + global_res`, "200:148.75"},
		{`array_f64_defined_down(2) + ':' + global_res`, "200:7450"},
		{`array_f64_update(2) + ':' + global_res`, "20:13.85"},
		{`array_f64_axpy(2) + ':' + global_res`, "200:148.75000029749998"},
		{`array_f64_grid(2) + ':' + global_res`, "512:24.455624999999998"},
		{`array_f64_matmul(2) + ':' + global_res`, "1024:473"},
		{`array_f64_push_sum(2) + ':' + global_res`, "4000:199000"},
		{`array_f64_preset_sum(2) + ':' + global_res`, "4000:199000"},
		{`array_store_objects(17) + ':' + global_res`, "34:15"},
		{`array_store_objects_up(17) + ':' + global_res`, "34:15"},
		{`array_store_objects_down(17) + ':' + global_res`, "34:15"},
		{`array_store_objects_holes(17) + ':' + global_res`, "34:15"},
		{`array_store_booleans(17) + ':' + global_res`, "850:0"},
		{`array_preset_objects(17) + ':' + global_res`, "68:17"},
		{`array_store_number_over(17) + ':' + global_res`, "34:8"},
		{`array_mixed_write(17) + ':' + global_res`, "17:65"},
		{`array_mixed_typeof(17) + ':' + global_res`, "17:76.75"},
		{`array_holes_read(17) + ':' + global_res`, "17:74.75"},
		{`array_late_string_once(4) + ':' + global_res`, "400:9900"},
		{`array_late_string_fresh(2) + ':' + global_res`, "1024:16128"},
		{`array_late_string_fresh_up(2) + ':' + global_res`, "1024:16128"},
		{`array_late_string_fresh_down(2) + ':' + global_res`, "1024:16128"},
		{`array_late_string_fresh_holes(2) + ':' + global_res`, "1024:27776"},
		{`array_late_string_copy(2) + ':' + [global_res.length, global_res[6], global_res[7], global_res.at(-1)]`, "1024:64,3,3.5,31.5"},
		{`array_late_string_live(2) + ':' + global_res`, "128:2016"},
	} {
		v, err := rt.Eval(tc.src)
		if err != nil || v.String() != tc.want {
			t.Errorf("%s = %v, %v; want %q", tc.src, v, err, tc.want)
		}
	}
}

// TestIntegerMicrobenchmarks checks the results of the tests of integers as
// doubles or int32s, Node's: the last product is -0.
func TestIntegerMicrobenchmarks(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var global_res;\n" + microbenchExtra); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ src, want string }{
		{`int_sums_bounded(1000) + ':' + global_res`, "1000:254727"},
		{`int_across_call(1000) + ':' + global_res`, "1000:5000"},
		{`int_spilled(7) + ':' + global_res`, "7:428"},
		{`int_div_fraction(10) + ':' + global_res`, "10:15"},
		{`int_mul_negative_zero(8) + ':' + global_res`, "8:-60:-Infinity"},
	} {
		v, err := rt.Eval(tc.src)
		if err != nil || v.String() != tc.want {
			t.Errorf("%s = %v, %v; want %q", tc.src, v, err, tc.want)
		}
	}
}

// TestMathOrFunctionMicrobenchmarks checks the results of the tests of
// calls that a function and one of Math's take in turn, Node's.
func TestMathOrFunctionMicrobenchmarks(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var global_res;\n" + microbenchExtra); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ src, want string }{
		{`math_or_function(24) + ':' + global_res`, "24:150"},
		{`math_or_function_spread(24) + ':' + global_res`, "24:108"},
		{`math_or_function_string(24) + ':' + global_res`, "24:3930"},
		{`math_number_or_string(24) + ':' + global_res`, "24:1819"},
	} {
		v, err := rt.Eval(tc.src)
		if err != nil || v.String() != tc.want {
			t.Errorf("%s = %v, %v; want %q", tc.src, v, err, tc.want)
		}
	}
}

// TestStorePastLimitMicrobenchmarks checks the results of the tests of
// stores that a prototype's setter or read-only property ends, Node's.
func TestStorePastLimitMicrobenchmarks(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var global_res;\n" + microbenchExtra); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ src, want string }{
		{`mega_add_setter(24) + ':' + global_res`, "24:84"},
		{`mega_add_readonly(24) + ':' + global_res`, "24:72"},
	} {
		v, err := rt.Eval(tc.src)
		if err != nil || v.String() != tc.want {
			t.Errorf("%s = %v, %v; want %q", tc.src, v, err, tc.want)
		}
	}
}

// TestArraySpreadHolesMicrobenchmark checks the result of the test of a
// spread of holes, Node's.
func TestArraySpreadHolesMicrobenchmark(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var global_res;\n" + microbenchExtra); err != nil {
		t.Fatal(err)
	}
	v, err := rt.Eval(`array_spread_holes(3) + ':' + global_res + ':' + Object.keys(global_res).length`)
	if err != nil || v.String() != "3:2,1,,3,4,,6,7,8:9" {
		t.Fatalf("got %v, %v", v, err)
	}
}

// TestSpreadCallMicrobenchmarks checks the results of the tests of calls
// that spread what a function is given, Node's, and that the one that
// replaces the arrays' iterator puts it back.
func TestSpreadCallMicrobenchmarks(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval("var global_res;\n" + microbenchExtra); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ src, want string }{
		{`spread_call_given(9) + ':' + global_res`, "9:54"},
		{`spread_call_lengths(9) + ':' + global_res`, "9:18"},
		{`spread_call_targets(8) + ':' + global_res`, "8:8"},
		{`spread_call_builtin(8) + ':' + global_res`, "8:24"},
		{`spread_call_hole(8) + ':' + global_res`, "8:24"},
		{`spread_call_set(8) + ':' + global_res`, "8:24"},
		{`spread_call_100(8) + ':' + global_res`, "8:800"},
		{`spread_call_or_set(8) + ':' + global_res`, "8:48"},
		{`spread_call_seldom_set(1001) + ':' + global_res`, "1001:6006"},
		{`spread_call_then_set(24) + ':' + global_res`, "24:144"},
		{`spread_call_iterator(8) + ':' + global_res + ':' + (Array.prototype[Symbol.iterator] === Array.prototype.values)`, "8:24:true"},
	} {
		v, err := rt.Eval(tc.src)
		if err != nil || v.String() != tc.want {
			t.Errorf("%s = %v, %v; want %q", tc.src, v, err, tc.want)
		}
	}
}
