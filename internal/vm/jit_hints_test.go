//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"reflect"
	"testing"

	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
)

// TestJITHintsEachField holds what goes over a lowering's hints field by field
// to go over every field compile.Hints has: the comparison (jitHintsSame), the
// copy a compile in the background is given (jitRegHintsCopy), and the
// function's lowering, whose programs go once its hints are others
// (regLowering), a list of the same length but another place among them. A
// field added to Hints is asked here with no line of this test changed.
func TestJITHintsEachField(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	// Run once, for its register code, and never compiled.
	r.SetJITWarmUp(60000, 60000)
	jitRunForTest(t, r, `function f(n) { return n } f(1)`)
	cl := jitGlobalClosureForTest(r, "f")
	key, rc, s := r.jitRegKeyOf(cl), cl.reg.rc, r.jitState()
	fields := reflect.TypeFor[jitcompile.Hints]()
	for i := range fields.NumField() {
		name := fields.Field(i).Name
		// No hints, and two that this field alone tells apart.
		var none, a, b jitcompile.Hints
		switch x := reflect.ValueOf(&a).Elem().Field(i).Addr().Interface().(type) {
		case *bool:
			*x = true
		case *[]int32:
			*x = append(make([]int32, 0, 8), 3)
			*reflect.ValueOf(&b).Elem().Field(i).Addr().Interface().(*[]int32) = []int32{5}
		default:
			t.Fatalf("%s: a kind of field this test knows no value of", name)
		}
		if !jitHintsSame(&a, &a) || jitHintsSame(&none, &a) || jitHintsSame(&a, &none) || jitHintsSame(&a, &b) {
			t.Errorf("jitHintsSame does not compare %s", name)
		}
		if fields.Field(i).Type.Kind() != reflect.Slice {
			// KeepParams, the function's and no list learned.
			continue
		}
		s.regLearnedOf(key).regHints = a
		_, h, _ := r.jitRegHintsCopy(cl, rc)
		if !jitHintsSame(&h, &a) {
			t.Errorf("jitRegHintsCopy does not copy %s: %+v of %+v", name, h, a)
		}
		if got := reflect.ValueOf(h).Field(i); got.Cap() != got.Len() {
			t.Errorf("jitRegHintsCopy's %s has room for %d past its %d, which an append would write into the function's", name, got.Cap()-got.Len(), got.Len())
		}
		if _, err := r.jitRegLower(cl, rc, jitLowerSSA); err != nil {
			t.Fatal(err)
		}
		l := s.regLowered[key]
		if _, _, cached := r.jitRegHintsCopy(cl, rc); cached == nil || !l.done[jitLowerSSA] {
			t.Fatalf("%s: no lowering kept", name)
		}
		s.regLearnedOf(key).regHints = b
		if _, _, cached := r.jitRegHintsCopy(cl, rc); cached != nil {
			t.Errorf("a compile in the background is given a program lowered with other %s", name)
		}
		if s.regLowering(key); l.done[jitLowerSSA] {
			t.Errorf("a program lowered with other %s is kept", name)
		}
	}
}

// TestJITHintsInBackground holds a compile in the background to be lowered with
// all its function has learned, as one on the spot is: with the operators that
// met BigInts once it had been lowered -- a program of before read what they
// take for a number, failed at it and was compiled once more -- and with the
// calls of forEach and map its call caches hold, without which a function whose
// work is theirs is refused as one of host operations alone, and had no code.
func TestJITHintsInBackground(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.bgDone = true })
	for _, p := range []struct {
		name, src, call string
		want            float64
	}{
		{"an update of numbers, then of BigInts", `
			function f(o, v, n) { for (let i = 0; i < n; i++) o.k += v; return Number(o.k) }
			for (let i = 0; i < 40; i++) f({k: 0}, 1, 300)`, `f({k: 0n}, 1n, 300)`, 300},
		{"an addition of numbers, then of BigInts", `
			function f(o, v, n) { let s = v; for (let i = 0; i < n; i++) s = s + o.k; return Number(s) }
			for (let i = 0; i < 40; i++) f({k: 2}, 1, 300)`, `f({k: 2n}, 1n, 300)`, 601},
		{"BigInts where nothing had run", `
			function f(o, v, n, on) { let s = 0; for (let i = 0; i < n; i++) { s = (s + i) | 0; if (on) o.k += v } return s + Number(o.k) }
			for (let i = 0; i < 40; i++) f({k: 0n}, 1n, 300, false)`, `f({k: 0n}, 1n, 300, true)`, 44850 + 300},
		{"forEach", `
			const a = Array.from({length: 300}, (_, i) => i)
			let s = 0
			function f() { a.forEach(x => { s = (s + x) | 0 }); return a.length }
			for (let i = 0; i < 400; i++) f()`, `f()`, 300},
		{"map", `
			const a = Array.from({length: 300}, (_, i) => i)
			function f() { return a.map(x => x + 1) }
			for (let i = 0; i < 400; i++) f()`, `f()[299]`, 300},
	} {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			rs, spot := jitModeForTest(t, false, p.src, p.call, p.want)
			rb, bg := jitModeForTest(t, true, p.src, p.call, p.want)
			if jitClosureSSAForTest(rs, jitGlobalClosureForTest(rs, "f")) == nil {
				t.Error("no code on the spot: the program shows nothing")
			}
			if jitClosureSSAForTest(rb, jitGlobalClosureForTest(rb, "f")) == nil {
				t.Error("no code in the background")
			}
			if spot.exits != 0 || !reflect.DeepEqual(spot, bg) {
				t.Errorf("on the spot %+v, in the background %+v; want the same, and no exit", spot, bg)
			}
		})
	}
}
