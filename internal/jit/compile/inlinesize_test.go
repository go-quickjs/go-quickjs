package compile

import (
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// InlineabilityOf refuses, of a function's register code alone, what is
// too long to inline, has exception handlers, is a derived constructor,
// or has a loop and is longer than a callee with a loop may be; a short
// loop, and code its start does not reach, refuse nothing.
func TestInlineabilityOf(t *testing.T) {
	const maxSize, maxLoop = 460, 62
	long := "function long(o) {\n" + strings.Repeat("\to.a = o.b + o.c * o.d - o.e;\n", 40) + "\treturn o.a;\n}\n"
	fns := regCompiled(t, long+`
function small(x) { return x + 1 }
function handlers(f) { try { return f() } catch (e) { return 0 } }
class A { constructor() { this.a = 1 } }
class B extends A { constructor() { super(); this.b = 2 } }
function shortLoop(xs) { let s = 0; for (let i = 0; i < xs.length; i++) s += xs[i]; return s }
function longLoop(xs) {
	let s = 0;
	for (let i = 0; i < xs.length; i++) s = (s + xs[i] * 3 + (xs[i] >> 1) - (s & 7) + i + xs[i] * xs[i] + (s >>> 3)) | 0;
	return s + xs.length * 2 + (s & 255);
}
function longNoLoop(o) { o.a = o.b + o.c * o.d - o.e; o.f = o.g + o.h * o.i - o.j; o.k = o.l + o.m * o.n - o.p; return o.a + o.f + o.k + o.q * o.r - o.s }
`)
	for name, want := range map[string]ir.Inlineability{
		"long":       ir.TooLarge,
		"small":      ir.Inlineable,
		"handlers":   ir.HasHandlers,
		"A":          ir.Inlineable,
		"B":          ir.DerivedConstructor,
		"shortLoop":  ir.Inlineable,
		"longLoop":   ir.LoopTooLarge,
		"longNoLoop": ir.Inlineable,
	} {
		fn := fns[name]
		if fn == nil {
			t.Fatalf("no function %s", name)
		}
		rc := fn.RegCode()
		size := InlineSize(rc)
		switch name {
		case "shortLoop":
			if size > maxLoop {
				t.Fatalf("shortLoop is %d bytes, past %d", size, maxLoop)
			}
		case "longLoop", "longNoLoop":
			if size <= maxLoop || size > maxSize {
				t.Fatalf("%s is %d bytes, not within (%d, %d]", name, size, maxLoop, maxSize)
			}
		}
		if got := InlineabilityOf(rc, fn, maxSize, maxLoop); got != want {
			t.Errorf("%s (%d bytes): %d, want %d", name, size, got, want)
		}
	}
}
