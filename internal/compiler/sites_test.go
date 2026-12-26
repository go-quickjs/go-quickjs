package compiler

import (
	"runtime"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/compiler/regcomp"
)

// siteOf is the cache site instruction pc of rc names, by its 16-bit
// operand or in its Aux, and the operation that has it; ok is false for an
// instruction of none.
func siteOf(rc *bytecode.RegCode, pc int) (site uint32, op bytecode.ROp, ok bool) {
	w := rc.Code[pc]
	switch op = w.Op(); op {
	case bytecode.RGetPropNext:
		// get_prop, followed by another.
		return uint32(w.C()), bytecode.RGetProp, true
	case bytecode.RGetGlobalInstanceOf:
		// get_global, followed by instanceof.
		return uint32(w.C()), bytecode.RGetGlobal, true
	case bytecode.RGetProp, bytecode.RGetMethod, bytecode.RGetMethodW, bytecode.RSetProp, bytecode.RAddProp, bytecode.RAddPropI,
		bytecode.RCharCodeAt, bytecode.RGetGlobal, bytecode.RSetGlobal, bytecode.RCheckGlobalRef,
		bytecode.RNewObject, bytecode.RNewObjectLit, bytecode.RNewArrayK:
		return uint32(w.C()), op, true
	case bytecode.RGetPrivate, bytecode.RSetPrivate:
		return rc.Aux[pc] >> 16, op, true
	case bytecode.RPrivateIn, bytecode.RInstanceOf, bytecode.RSetIndex, bytecode.RDefineIndex:
		return rc.Aux[pc], op, true
	}
	return 0, 0, false
}

// Where a function has more cache sites than 16 bits number and its
// instructions share them, no two operations have one: what one leaves in
// a site's entry the other need not be allowed.
func TestSharedSitesAreOneOperations(t *testing.T) {
	t.Parallel()
	const uses = `
		o.a; o.a = 1; o.a += 1; o.a++; o.a += v; o.a(); (0, o).a(); o.b.a.b; o.charCodeAt(v); o.charCodeAt; o.charCodeAt(1);
		o.charCodeAt += v; a; a = 1; a = f(); a(); a instanceof f; o[v] = 1; o instanceof f; #a in o; o.#a; o.#a = 1; o.#a(); o.#a++;
		({}); ({ a: 1 }); ({ a: 1, b: 2 }); [1, 2]; ({ [v]: 1 }); ({ a: 1, a() {} });`
	for _, c := range []struct {
		name, src string
		shares    bool
	}{
		{"each its own", uses + uses, false},
		{"shared", strings.Repeat("o.a;", 66000) + uses + uses, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fn := regFunctions(t, "class C { #a; big(o, f, v) {"+c.src+"} }")["big"]
			if fn == nil || fn.RegCode() == nil {
				t.Fatal("big has no register code")
			}
			rc := fn.RegCode()
			ops := map[uint32]bytecode.ROp{}
			seen := map[bytecode.ROp]bool{}
			shares := false
			for pc := range rc.Code {
				s, op, ok := siteOf(rc, pc)
				if !ok {
					continue
				}
				seen[op] = true
				if s == 0 || int(s) >= len(rc.SiteName) {
					t.Fatalf("%s at %d has site %d of %d", op, pc, s, len(rc.SiteName)-1)
				}
				was, dup := ops[s]
				if dup && was != op {
					t.Errorf("site %d is %s's and %s's", s, was, op)
				}
				shares = shares || dup
				ops[s] = op
			}
			if shares != c.shares {
				t.Errorf("instructions share a site: %v, want %v", shares, c.shares)
			}
			for _, op := range []bytecode.ROp{
				bytecode.RGetProp, bytecode.RGetMethodW, bytecode.RSetProp, bytecode.RAddProp, bytecode.RAddPropI,
				bytecode.RCharCodeAt, bytecode.RGetGlobal, bytecode.RSetGlobal, bytecode.RCheckGlobalRef, bytecode.RNewObject, bytecode.RNewObjectLit,
				bytecode.RNewArrayK, bytecode.RGetPrivate, bytecode.RSetPrivate, bytecode.RPrivateIn, bytecode.RInstanceOf, bytecode.RSetIndex, bytecode.RDefineIndex,
			} {
				if !seen[op] {
					t.Errorf("no %s", op)
				}
			}
		})
	}
}

// An object literal's keys go to the heap only where its function shares
// sites: compiling a function of 2,000 literals makes about as many
// allocations as one of 1,000, not one or more a literal more.
func TestObjectLiteralKeysStayOnTheStack(t *testing.T) {
	// Serial: counts allocations.
	compile := func(n int) uint64 {
		least := uint64(1<<64 - 1)
		for range 3 {
			src := "function f(a) { let o;" + strings.Repeat("o = {x: a, y: 1};", n) + " return o }"
			fn, warm := regFunctions(t, src)["f"], regFunctions(t, src)["f"]
			// No freezing beside the count, and the compiler's scratch,
			// which the collection let go of, made again.
			regcomp.AwaitFreezing()
			warm.RegCode()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			rc := fn.RegCode()
			runtime.ReadMemStats(&after)
			if rc == nil {
				t.Fatalf("%d literals: no register code", n)
			}
			least = min(least, after.Mallocs-before.Mallocs)
		}
		return least
	}
	n1000, n2000 := compile(1000), compile(2000)
	t.Logf("a function of 1,000 literals: %d allocations; of 2,000: %d", n1000, n2000)
	if n2000 > n1000+100 {
		t.Errorf("a function of 2,000 literals makes %d allocations, of 1,000 %d", n2000, n1000)
	}
}
