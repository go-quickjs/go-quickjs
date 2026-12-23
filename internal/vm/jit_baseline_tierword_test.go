//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// Every Go handler the package's tests run checks its frame's template
// first (checkedHandler).
func init() { checkTierWords = tierWordsHeld }

// tierWordsHeld panics where a word cc keeps for the entries of the handlers
// (jitBLOff, jitBLTypedOff), which name the table its frames dispatch
// through, says another tier than cc has: its map, which says whether it has
// baseline code, was written and the word was not. A word left at 0 would
// show in no answer, the template's frames kept from their baseline code.
// The typed map alone may be cleared without its word, by the typed
// baseline table's stub as it notes the template due (blTypedDueMap).
func tierWordsHeld(cc *closureCode) {
	off, typed := uintptr(0), uintptr(0)
	if cc.jitBLMap != 0 && nativeBaselineTable != 0 {
		off = nativeBaselineTable - nativeFeedback.addr
	}
	if cc.jitBLTypedMap != 0 && nativeTypedBaselineTable != 0 {
		typed = nativeTypedBaselineTable - nativeTyped.addr
	}
	if cc.jitBLOff != off {
		panic(fmt.Sprintf("vm: a template's table is %#x past the feedback table, and its tier's %#x (map %#x)", cc.jitBLOff, off, cc.jitBLMap))
	}
	if cc.jitBLTypedOff != typed && (cc.jitBLTypedMap != 0 || cc.jitBLTypedOff != nativeTypedBaselineTable-nativeTyped.addr) {
		panic(fmt.Sprintf("vm: a template's typed table is %#x past the typed one, and its tier's %#x (map %#x)", cc.jitBLTypedOff, typed, cc.jitBLTypedMap))
	}
}

// A template's word left behind by its tier, either way and of either kind
// of code, is found at the next Go handler a frame of its runs.
func TestTierWordsChecked(t *testing.T) {
	t.Parallel()
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	for _, c := range []struct {
		name  string
		first bool
		stale func(cc *closureCode)
		want  string
	}{
		{"not written as code is given", true, func(cc *closureCode) { cc.jitBLOff = 0 }, "a template's table is 0x0 past"},
		{"not cleared as code is dropped", true, func(cc *closureCode) { cc.jitBL, cc.jitBLMap, cc.jitBLEntry = nil, 0, 0 }, "its tier's 0x0 (map 0x0)"},
		{"typed, not written", false, func(cc *closureCode) { cc.jitBLTypedMap = blTypedDueMap }, "a template's typed table is 0x0 past"},
		{"as its tier has it", true, func(*closureCode) {}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			// f's frame dispatches by the word only while it has no
			// optimized code.
			jitDefaultsForTest(r)
			r.jitState().blFirst = c.first
			// f's for...in begins in a Go handler.
			run := func(src string) (msg string) {
				defer func() {
					if e := recover(); e != nil {
						msg = fmt.Sprint(e)
					}
				}()
				if _, err := r.Run(compileForTest(t, src)); err != nil {
					return err.Error()
				}
				return ""
			}
			if msg := run(`function f(o) { let s = 0; for (const k in o) s += o[k]; return s } const o = { a: 1, b: 2 }; f(o); f(o)`); msg != "" {
				t.Fatal(msg)
			}
			cc := r.global.getOwn(r.atoms.intern("f")).value().Object().fn().closure.closureCode
			if c.first && cc.jitBLMap == 0 {
				t.Fatal("f has no baseline code")
			}
			c.stale(cc)
			got := run("f(o)")
			if c.want == "" && got != "" || !strings.Contains(got, c.want) {
				t.Errorf("the check said %q, want %q", got, c.want)
			}
		})
	}
}
