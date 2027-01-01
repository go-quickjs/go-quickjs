//go:build quickjs_verify

package vm

import (
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// regTableAsMade is regTable before the verifier's checks were put before
// its handlers, and before stacktop_check_test.go's.
func regTableAsMade() [256]regHandler { return regTableUnverified }

// verifyPanics runs f and returns what it panicked with, or "".
func verifyPanics(f func()) (msg string) {
	defer func() {
		if p := recover(); p != nil {
			msg, _ = p.(string)
		}
	}()
	f()
	return ""
}

// The check of the dead zone's marker stops an instruction that reads it
// from any register the instruction reads as a script's value, and only
// there: what copies or tests a binding, and an array literal's holes, may
// read it.
func TestVerifyNoMarkerRead(t *testing.T) {
	t.Parallel()
	const a, b, c, x = 20, 40, 60, 3
	regs := new([1 << 16]Value)
	st := &regState{c: &regCode{rc: &bytecode.RegCode{}}}
	reads := func(w bytecode.RInstr) (at []int) {
		for r := range 80 {
			regs[r] = uninitialized
			if verifyPanics(func() { verifyNoMarkerRead(regs, w, 0, st) }) != "" {
				at = append(at, r)
			}
			regs[r] = Undefined
		}
		return at
	}
	for _, tc := range []struct {
		w    bytecode.RInstr
		want []int
	}{
		{bytecode.MakeR(bytecode.RMove, 0, a, b, 0), nil},
		{bytecode.MakeR(bytecode.RCheckRef, 0, a, 0, 0), nil},
		{bytecode.MakeR(bytecode.RNewArray, 0, a, b, 3), nil},
		{bytecode.MakeR(bytecode.RRet, 0, a, 0, 0), []int{a}},
		{bytecode.MakeR(bytecode.RThrow, 0, a, 0, 0), []int{a}},
		{bytecode.MakeR(bytecode.RArrayPush, 0, a, b, 0), []int{a}},
		{bytecode.MakeR(bytecode.RGetProp, 0, a, b, 0), []int{b}},
		{bytecode.MakeR(bytecode.RSetProp, 0, a, b, 0), []int{a, b}},
		{bytecode.MakeR(bytecode.RSetIndex, 0, a, b, c), []int{a, b, c}},
		{bytecode.MakeR(bytecode.RAdd, 0, a, b, c), []int{b, c}},
		{bytecode.MakeR(bytecode.RConcat, 0, a, b, 3), []int{b, b + 1, b + 2}},
		{bytecode.MakeR(bytecode.RNewObjectLit, x, a, b, 0), []int{b, b + 1, b + 2}},
		{bytecode.MakeR(bytecode.RCallW, x, a, b, 0), []int{a, a + 2, a + 3, a + 4}},
		{bytecode.MakeR(bytecode.RCallMW, x, a, b, 0), []int{a, a + 1, a + 2, a + 3, a + 4}},
		{bytecode.MakeR(bytecode.RNewW, x, a, b, 0), []int{a, a + 2, a + 3, a + 4}},
		{bytecode.MakeR(bytecode.RSuperCall, 0, a, 2, c), []int{c, c + 1}},
		{bytecode.MakeR(bytecode.RCallSpread, 0, a, b, 0), []int{a, a + 1, a + 2}},
		{bytecode.MakeR(bytecode.RDirectEval, 0, a, b, 1), []int{a, a + 1, a + 2}},
	} {
		got := reads(tc.w)
		same := len(got) == len(tc.want)
		for i := range got {
			same = same && got[i] == tc.want[i]
		}
		if !same {
			t.Errorf("%s: the marker stops it in registers %v, want %v", tc.w.Op(), got, tc.want)
		}
	}
	// A call that makes its first argument, a RegExp literal, does not read
	// that register; the call after it, of no mark, does.
	st.c.rc.Marks = []uint8{bytecode.RMarkLitArg}
	call := bytecode.MakeR(bytecode.RCallMW, x, a, b, 0)
	if got, want := reads(call), []int{a, a + 1, a + 3, a + 4}; !slices.Equal(got, want) {
		t.Errorf("a call that makes its first argument: the marker stops it in registers %v, want %v", got, want)
	}
	st.c.rc.Marks = []uint8{bytecode.RMarkDead}
	if got, want := reads(call), []int{a, a + 1, a + 2, a + 3, a + 4}; !slices.Equal(got, want) {
		t.Errorf("a call of another mark: the marker stops it in registers %v, want %v", got, want)
	}
}

// A call of a native function with the marker as this or as an argument
// stops too, whatever made the call.
func TestVerifyNoMarkerArgs(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	fn := r.NewFunction("host", 0, func(*Runtime, Value, []Value) (Value, error) { return Undefined, nil })
	for _, tc := range []struct {
		name string
		this Value
		args []Value
		want string
	}{
		{"none", Undefined, []Value{Undefined}, ""},
		{"this", uninitialized, nil, "as this"},
		{"an argument", Undefined, []Value{Undefined, uninitialized}, "as argument 1"},
	} {
		msg := verifyPanics(func() {
			if _, err := r.Call(fn, tc.this, tc.args); err != nil {
				t.Errorf("%s: %v", tc.name, err)
			}
		})
		if (msg == "") != (tc.want == "") || !strings.Contains(msg, tc.want) {
			t.Errorf("%s: panicked with %q, want %q", tc.name, msg, tc.want)
		}
	}
}
