//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// A register a call writes, which held a string before it: s = "abc",
// then s = h(). The lowering's string facts (stringConcats) kept s a
// string past the call, whose result register code writes to s's own
// register, and dropped `${s}`'s conversion as a string's: with the JIT
// the template gave the number 123 rather than "123", and a construction
// the object itself.
func TestJITCallResultDropsStringFact(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	cases := []struct{ name, assign, want string }{
		{"call", `s = h()`, "123"},
		{"method", `s = o.m()`, "456"},
		{"new", `s = new C()`, "C!"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true})
			t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
			src := `
				function h() { return 123 }
				const o = { m() { return 456 } }
				function C() {}
				C.prototype.toString = function () { return 'C!' }
				function f() { var s = "abc"; ` + c.assign + `; return ` + "`${s}`" + ` }
				let bad = 0, last
				for (let i = 0; i < 200000; i++) { last = f(); if (typeof last !== 'string') bad++ }
				bad + ' ' + typeof last + ' ' + last`
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			if got, want := r.strGo(v.String()), "0 string "+c.want; got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
}
