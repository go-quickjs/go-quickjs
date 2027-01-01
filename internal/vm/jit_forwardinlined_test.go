//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// TestJITInlinedForwarderCalls runs functions that hand their arguments on,
// f.apply(x, arguments), called from a loop that inlines them, where what they
// hand them on to is a function of Go's, one of many, changed under the loop's
// code, a value that is no function, or one that throws: the answers are the
// interpreter's. The code makes no native call by the frame's arguments from an
// inlined frame, whose arguments are none of a context's; that such a call would
// find the frames it is made from the compiles' own check says (mir's
// checkWays).
func TestJITInlinedForwarderCalls(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const head = `
		function add(a, b) { return a + b + (this ? 1 : 0) }
		function mul(a, b) { let s = 0; for (let i = 0; i < 3; i++) s += a * b; return s }
		let out = 0, thrown = 0`
	for _, c := range []struct{ name, src string }{
		{"known", `
			function to() { return add.apply(this, arguments) }
			for (let i = 0; i < 20000; i++) out += to(i, 2)`},
		{"a built-in", `
			function to() { return Math.max.apply(null, arguments) }
			for (let i = 0; i < 20000; i++) out += to(i & 255, 7)`},
		{"changed", `
			let f = add
			function to() { return f.apply(this, arguments) }
			for (let i = 0; i < 40000; i++) { if (i == 20000) f = mul; if (i == 30000) f = Math.min; out += to(i, 2) }`},
		{"many", `
			const fs = [add, mul, (a, b) => a - b, (a, b) => a * 2 - b, (a, b) => b, Math.max, (a, b) => a & b]
			let k = 0
			function to() { return fs[k++ % fs.length].apply(this, arguments) }
			for (let i = 0; i < 40000; i++) out += to(i, 2)`},
		{"given", `
			function to(f) { return f.apply(this, arguments) }
			for (let i = 0; i < 20000; i++) out += to((f, b) => b + i, 2)`},
		{"given in a loop", `
			function to(f, n) { let s = 0; for (let i = 0; i < 3; i++) s += f.apply(this, arguments); return s }
			for (let i = 0; i < 20000; i++) out += to((f, b) => b + i, 2)`},
		{"throws", `
			function part(a, b) { if (a % 1000 == 999) throw a; return a + b }
			function to() { return part.apply(this, arguments) }
			for (let i = 0; i < 20000; i++) { try { out += to(i, 2) } catch (e) { thrown += e } }`},
		{"no function", `
			let f = add
			function to() { return f.apply(this, arguments) }
			for (let i = 0; i < 20010; i++) { if (i == 20000) f = { apply: 1 }; try { out += to(i, 2) } catch (e) { thrown += e instanceof TypeError } }`},
		{"another apply", `
			let f = add
			function to() { return f.apply(this, arguments) }
			for (let i = 0; i < 20010; i++) { if (i == 20000) f = { apply(x, a) { return a.length } }; out += to(i, 2) }`},
		{"constructs", `
			function klass() { return function () { this.init.apply(this, arguments) } }
			const A = klass(), B = klass()
			A.prototype.init = function (x, y) { this.x = x; this.y = y }
			B.prototype.init = function (x, y) { if (x % 1000 == 999) throw x; this.y = y; this.x = x + 1 }
			for (let i = 0; i < 40000; i++) { try { const o = i < 10000 || i & 1 ? new A(i, 2) : new B(i, 3); out += o.x * o.y } catch (e) { thrown += e } }`},
		{"constructs, the target changed", `
			function klass() { return function () { this.init.apply(this, arguments) } }
			const A = klass()
			let stacks = {}
			A.prototype.init = function first(x, y) { this.x = x; this.y = y }
			function make(i) { const k = i * 2; const o = new A(i, k); return o.x + o.y - k }
			for (let i = 0; i < 30000; i++) {
				if (i == 20000) A.prototype.init = function second(x, y) { this.x = x; this.y = y; if (x % 1000 == 999) stacks[new Error('at').stack] = 1 }
				if (i == 25000) A.prototype.init = { apply(o, a) { o.x = a[0]; o.y = a[1]; if (o.x % 1000 == 999) stacks[new Error('at').stack] = 1 } }
				if (i == 27000) A.prototype.init = [].push.bind([])
				if (i == 27010) break
				const got = make(i)
				if (got === got) out += got
			}
			thrown = Object.keys(stacks).join()`},
		{"two deep", `
			function inner() { return add.apply(this, arguments) }
			function to() { return inner.apply(this, arguments) }
			for (let i = 0; i < 20000; i++) out += to(i, 2)`},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			src := head + c.src + "\nout + ' ' + thrown"
			run := func(cfg Config) string {
				r := newTestRuntime(t, cfg)
				t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				return r.strGo(v.String())
			}
			if got, want := run(Config{JIT: true}), run(Config{}); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
}
