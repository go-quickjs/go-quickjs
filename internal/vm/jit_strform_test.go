//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// stringFormForTest is text in r as a string of the form of that name: flat; a
// rope, not flattened (cons) or flattened (thin); bytes that Go holds (extern);
// or part of a flat string (slice) or of one that Go holds (sliceExtern), which
// begins past its parent's beginning, by bytes and by units, the parent being
// ASCII where text is (cut, cutExtern) or not.
func stringFormForTest(t *testing.T, r *Runtime, form, text string) String {
	t.Helper()
	must := func(ref heap.Ref, err error) heap.Ref {
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	extern := func(text string) String {
		n, _, _ := r.heap.StringMeta(heap.Ref(r.newString(text)))
		ref := must(r.heap.AllocExternString(text, n))
		if strings.IndexFunc(text, func(c rune) bool { return c >= 0x80 }) < 0 {
			r.heap.Header(ref).Aux16 |= heap.StrFlagASCII
		}
		return String(ref)
	}
	slice := func(parent String, before string) String {
		n, b, flags := r.heap.StringMeta(heap.Ref(r.newString(text)))
		units, bytes, _ := r.heap.StringMeta(heap.Ref(r.newString(before)))
		return String(must(r.heap.AllocSliceString(heap.Ref(parent), bytes, b, units, n, flags)))
	}
	cons := func() String {
		half := len(text) / 2
		for half < len(text) && text[half]&0xc0 == 0x80 {
			half++
		}
		n, b, flags := r.heap.StringMeta(heap.Ref(r.newString(text)))
		left := r.newString(text[:half])
		return String(must(r.heap.AllocConsStringFlags(heap.Ref(left), heap.Ref(r.newString(text[half:])), n, b, flags)))
	}
	var s String
	kind := heap.KindFlatASCIIString
	switch form {
	case "flat":
		s, kind = r.newString(text), 0
	case "cons":
		s, kind = cons(), heap.KindConsString
	case "thin":
		s, kind = cons(), heap.KindThinString
		must(r.heap.FlattenString(heap.Ref(s)))
	case "extern":
		s, kind = extern(text), heap.KindExternString
	case "slice":
		s, kind = slice(r.newString("é1"+text+"é"), "é1"), heap.KindSliceString
	case "sliceExtern":
		s, kind = slice(extern("é1"+text+"é"), "é1"), heap.KindSliceString
	case "cut":
		s, kind = slice(r.newString("01"+text+"2"), "01"), heap.KindSliceString
	case "cutExtern":
		s, kind = slice(extern("01"+text+"2"), "01"), heap.KindSliceString
	default:
		t.Fatalf("no form %q", form)
	}
	if got := r.heap.Header(heap.Ref(s)).Kind; kind != 0 && got != kind && len(text) >= 64 {
		t.Fatalf("the form %s of %q has kind %d, want %d", form, text, got, kind)
	}
	return s
}

// TestJITStringForms: what the code does with a string is the same whatever its
// form, and of a string whose text lies in one place it reads the units with no
// call of Go. Each site meets the forms one after another.
func TestJITStringForms(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	long := strings.Repeat("0a1b2c3d4e5f6g7h", 6)
	texts := map[string]string{
		"ascii": long, "wide": strings.Repeat("aé界\U0001f600z", 20), "threes": strings.Repeat("界\u0800\uffff", 30),
		"word": "needle", "number": "12345", "short": "é界",
	}
	const setup = `
		function code(s) { let h = 0; for (let i = 0; i < s.length; i++) h = (h * 31 + s.charCodeAt(i)) | 0; return h }
		function chars(s) { let h = 0; for (let i = 0; i < s.length; i++) { const c = s[i]; if (c === "a") h += 100; h += c.length } return h }
		function points(s) { let h = 0; for (let i = 0; i < s.length; i++) h = (h * 31 + s.codePointAt(i)) | 0; return h }
		function parts(s) { let h = 0; for (let i = 0; i < s.length; i++) if (s.charAt(i) === s.at(i) && s.at(i) === s.substring(i, i + 1)) h++; return h }
		function same(s, t) { let h = 0; for (let i = 0; i < 30; i++) if (s === t) h++; return h }
		function word(s) { let h = 0; for (let i = 0; i < 30; i++) if (s === "needle") h++; return h }
		function plus(s) { let h = ""; for (let i = 0; i < 9; i++) h = i + s; return h + ("<" + s).length }
		function num(s) { let h = 0; for (let i = 0; i < 30; i++) h += (s | 0) + +s; return "" + h }
		function cuts(s) { let h = ""; for (let i = 0; i < 40; i++) h += s.slice(i, i + 9) + s.substring(i, i + 1) + s.substr(1, 70).length + s.slice(-i).length + s.substring(0); return h }
		function pieces(s) { let h = 0; for (let i = 0; i < 30; i++) h += s.slice(i, i + 9).length + s.substring(i, i + 1).length + s.substr(1, 70).length + s.substring(0).length; return h }
		function finds(s) { let h = 0; for (let i = 0; i < 30; i++) h = h * 3 + s.indexOf("5f6") + s.indexOf("zz") + (s.includes("7h") ? 1 : 0) | 0; return h }
		function found(s) { let h = 0; for (let i = 0; i < 30; i++) h = h * 3 + "xx1234560a1b2c3d".indexOf(s) | 0; return h }
		const names = ["ascii", "wide", "threes", "word", "number", "short"], kinds = ["flat", "cons", "thin", "extern", "slice", "sliceExtern", "cut", "cutExtern"];
		function all() {
			const out = [];
			for (const n of names) for (const k of kinds) {
				const s = form(k, n);
				out.push([n, k, code(form(k, n)), chars(form(k, n)), points(form(k, n)), parts(form(k, n)), word(form(k, n)), plus(form(k, n)), num(form(k, n)),
					cuts(form(k, n)), pieces(form(k, n)), finds(form(k, n)), found(form(k, n)),
					kinds.map(o => same(form(o, n), s)).join("")].join());
			}
			return out.join(";");
		}
	`
	r := jitAgreesForTestMade(t, Config{}, jitStressConfig{}, func(r *Runtime) {
		f := r.NewFunction("form", 2, func(r *Runtime, _ Value, args []Value) (Value, error) {
			return Str(stringFormForTest(t, r, r.strGo(args[0].String()), texts[r.strGo(args[1].String())])), nil
		})
		if err := r.SetProp(Obj(r.Global()), r.Intern("form"), f); err != nil {
			t.Fatal(err)
		}
	}, setup, "all()", "all()", "all()", "all()", "all()", "all()")
	for _, fn := range []string{"code", "chars", "points", "parts", "same", "word", "plus", "num", "cuts", "pieces", "finds", "found"} {
		if !jitHasCompiled(r, fn) {
			t.Errorf("%s was not compiled", fn)
		}
	}
	for name := range texts {
		if name == "short" {
			continue // Go finds a unit near an end of the text itself, and makes none
		}
		for _, form := range []string{"flat", "thin", "extern", "slice", "sliceExtern"} {
			s := Str(stringFormForTest(t, r, form, texts[name]))
			for _, fn := range []string{"code", "chars"} {
				f, _ := r.GetProp(Obj(r.Global()), r.Intern(fn))
				if _, err := r.Call(f, Undefined, []Value{s}); err != nil {
					t.Fatal(err)
				}
				before := r.jit.goStubCharCode
				if _, err := r.Call(f, Undefined, []Value{s}); err != nil {
					t.Fatal(err)
				}
				if n := r.jit.goStubCharCode - before; n != 0 {
					t.Errorf("%s of a string of %s, %s, called Go %d times for its units", fn, name, form, n)
				}
			}
		}
	}
	// The routines' cuts and searches of an ASCII string whose text lies in one
	// place, all native.
	for _, form := range []string{"flat", "thin", "extern", "cut", "cutExtern"} {
		s := Str(stringFormForTest(t, r, form, long))
		for _, fn := range []string{"pieces", "finds"} {
			const want = 90 // the cuts of one character are the compiler's own
			f, _ := r.GetProp(Obj(r.Global()), r.Intern(fn))
			before := r.jit.strNative
			if _, err := r.Call(f, Undefined, []Value{s}); err != nil {
				t.Fatal(err)
			}
			if n := uint64(r.jit.strNative - before); n < want {
				t.Errorf("%s of a string, %s: %d of %d calls stayed in native code", fn, form, n, want)
			}
		}
	}
}
