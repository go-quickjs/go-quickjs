package compile

import (
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// The tables give each opcode, all 256 values, the rules' estimate
// (inlineBytes, typedBytes), in ordinary and in typed code: RegBytes'
// running sum and InlineSize over code of each opcode once are the
// rules' sums, which an estimate past a byte's 255 would not be.
func TestRegByteSizes(t *testing.T) {
	for _, typed := range []bool{false, true} {
		rc := &bytecode.RegCode{Typed: typed}
		want := 0
		for i := range 256 {
			op := bytecode.ROp(i)
			rc.Code = append(rc.Code, bytecode.RInstr(op))
		}
		at := RegBytes(rc)
		for pc, w := range rc.Code {
			if int(at[pc]) != want {
				t.Fatalf("typed %v, PC %d: %d bytes, want %d", typed, pc, at[pc], want)
			}
			n := inlineBytes(w.Op())
			if typed && w.Op().Typed() {
				n = typedBytes(w.Op())
			}
			want += n
		}
		if got := InlineSize(rc); got != want || int(at[len(rc.Code)]) != want {
			t.Fatalf("typed %v: size %d, final offset %d; want %d", typed, got, at[len(rc.Code)], want)
		}
	}
}

// BenchmarkInlineSize is InlineSize over code of 1,024 instructions.
func BenchmarkInlineSize(b *testing.B) {
	for _, typed := range []bool{false, true} {
		b.Run(map[bool]string{false: "plain", true: "typed"}[typed], func(b *testing.B) {
			rc := &bytecode.RegCode{Typed: typed}
			for range 4 {
				for i := range 256 {
					rc.Code = append(rc.Code, bytecode.RInstr(bytecode.ROp(i)))
				}
			}
			want := InlineSize(rc)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if InlineSize(rc) != want {
					b.Fatal("size changed")
				}
			}
		})
	}
}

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
