//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// bigUpdateForms are updates of a property, an element or a local by one
// instruction, o an object, a an array, t a BigInt typed array, i the turn, v
// and x locals.
var bigUpdateForms = map[string]string{
	"prop":       "o.k += v",
	"prop inc":   "o.k++",
	"prop dec":   "--o.k",
	"prop value": "x = o.k += v",
	"prop old":   "x = o.k++",
	"index":      "a[i & 3] += v",
	"index inc":  "a[i & 3]++",
	"index k":    "a[1] += v",
	"index dec":  "a[1]--",
	"local inc":  "x++",
	"local old":  "o.k = x--",
	"local pre":  "o.k = ++x",
	"plain":      "o.k = o.k + v",
	"compare":    "x = o.k < v ? v : x; o.k += v",
}

// bigUpdateSource is a program whose loop makes form, and f, which gives it an
// object and an array of k and says what they and x are after.
func bigUpdateSource(form string) string {
	return `function loop(o, a, x, v, n) {
	for (let i = 0; i < n; i++) { ` + form + ` }
	return x
}
function f(k, v, n) {
	const o = { k }, a = [k, k, k, k], x = loop(o, a, k, v, n)
	return [o.k, ...a, x].map(String).join()
}`
}

// TestJITBigIntUpdates: an update of a BigInt by one instruction answers as the
// interpreter does, whatever its site met before: BigInts to either side of the
// ranges that a value, an int64 and a uint64 hold, numbers and strings first, or
// after, and what throws, a number added to a BigInt.
func TestJITBigIntUpdates(t *testing.T) {
	t.Parallel()
	for name, form := range bigUpdateForms {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			warm := []string{`f(0n, 3n, 100)`, `f(5, 3, 100)`, `f("5", "3", 3)`}
			edges := []string{
				`f(0n, 3n, 100)`, `f((1n << 49n) - 5n, 3n, 100)`, `f(-(1n << 49n) + 5n, -3n, 100)`,
				`f((1n << 63n) - 5n, 3n, 100)`, `f(-(1n << 63n) + 5n, -3n, 100)`, `f((1n << 64n) - 5n, 3n, 100)`, `f(1n << 90n, 3n, 100)`,
				`f(0n, -1n, 100)`, `f(1.5, 2, 100)`, `f("a", "b", 5)`, `f(undefined, 1, 5)`,
				`(() => { try { return f(1n, 1, 9) } catch (e) { return e.name + ": " + e.message } })()`,
				`(() => { try { return f(1, 1n, 9) } catch (e) { return e.name + ": " + e.message } })()`,
				`f(0n, 3n, 100)`,
			}
			for _, first := range warm {
				rts := jitAndPlain(t, bigUpdateSource(form))
				for range 40 {
					sameInBoth(t, rts, first)
				}
				for range 3 {
					for _, src := range edges {
						for range 12 {
							sameInBoth(t, rts, src)
						}
					}
				}
			}
		})
	}
}

// TestJITBigIntUpdatesOfOthers: the same of what is no plain property or array
// element: a getter and a setter, a BigInt typed array's elements, which wrap, an
// object's that a callee is given, inlined.
func TestJITBigIntUpdatesOfOthers(t *testing.T) {
	t.Parallel()
	for name, src := range map[string]string{
		"accessor": `const o = { h: 0n, n: 0, get k() { this.n++; return this.h }, set k(v) { this.h = v * 2n } }
			function f(v, n) { for (let i = 0; i < n; i++) { o.k += v; o.k++; if (i % 20 == 0) o.h = 0n } return o.h + ":" + o.n }`,
		"typed": `const s = new BigInt64Array(4), u = new BigUint64Array(4); s[1] = (1n << 63n) - 9n
			function f(v, n) { for (let i = 0; i < n; i++) { s[1] += v; s[i & 3]++; u[2] -= v; u[i & 3]--; } return s.join() + ":" + u.join() }`,
		"callee": `const o = { k: 0n }, p = { j: 1, k: 0n }
			function add(o, v) { o.k += v; return o.k++ }
			function f(v, n) { let s = 0n; for (let i = 0; i < n; i++) s ^= add(i & 1 ? o : p, v); return s + ":" + o.k + ":" + p.k }`,
		"prototype": `class P {}; P.prototype.k = 7n
			function f(v, n) { let s = 0n; for (let i = 0; i < n; i++) { const o = new P; o.k += v; s += o.k; o.k--; s += o.k } return String(s) }`,
		"none": `function f(v, n) { let s = ""; for (let i = 0; i < n; i++) { const o = {}; o.k++; s = String(o.k); o.k = v; o.k++; s += o.k } return s }`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rts := jitAndPlain(t, src)
			for range 60 {
				for _, v := range []string{"3n", "-1n", "1n << 48n"} {
					sameInBoth(t, rts, "f("+v+", 60)")
				}
			}
		})
	}
}

// TestJITBigIntUpdatesHold: a function whose updates have met BigInts is compiled
// for them at the first, its reads of values rather than of numbers: no guard
// fails, nothing is left to Go, and no site is generic. The read had been a
// number's, which failed at the first, and had the addition, of the same
// instruction, be a call of Go for good; a step had none but Go. Past 64 bits,
// where every operator is a call of Go, the code stays all the same: a step had
// left it at each turn.
func TestJITBigIntUpdatesHold(t *testing.T) {
	// Serial: it counts its runtime's exits, which a cycle of Go's may add to.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for name, form := range bigUpdateForms {
		t.Run(name+" past 64 bits", func(t *testing.T) {
			// Serial: see above.
			rts := jitAndPlain(t, bigUpdateSource(form))
			for range 60 {
				sameInBoth(t, rts, `f(1n << 70n, 3n, 50)`)
			}
			st := rts[0].RegNativeStats()
			for why, n := range st.Ended {
				if strings.Contains(why, " in loop") {
					t.Errorf("%s: %d times, want none", why, n)
				}
			}
			for op, n := range st.HostOps {
				switch op {
				case "add_prop", "add_prop_imm", "add_index", "add_index_imm", "add_index_k", "inc", "dec", "post_inc", "post_dec", "unary", "add":
					t.Errorf("%s: left to Go %d times, want none", op, n)
				}
			}
			if st.Entries == 0 {
				t.Error("nothing ran natively")
			}
		})
		t.Run(name, func(t *testing.T) {
			// Serial: see above.
			rts := jitAndPlain(t, bigUpdateSource(form))
			want := sameInBoth(t, rts, `f(0n, 3n, 50)`)
			for range 60 {
				if got := sameInBoth(t, rts, `f(0n, 3n, 50)`); got != want {
					t.Fatalf("%s, then %s", want, got)
				}
			}
			r := rts[0]
			cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern("loop")).value().Object()).closure
			re := r.jit.regCache[r.jitRegKeyOf(cl)]
			if re == nil || re.p == nil {
				t.Fatal("the loop has no code")
			}
			rf := r.jitRegFeedbackFor(cl, re.p)
			held := 0
			var generic []string
			for pc, in := range re.p.Code {
				if in.Op != ir.Binary && in.Op != ir.Update && in.Op != ir.Branch || !rf.BigInt(pc) {
					continue
				}
				if held++; rf.Generic(pc) {
					generic = append(generic, fmt.Sprint(pc))
				}
			}
			if held == 0 || len(generic) != 0 {
				t.Errorf("%d sites met BigInts; generic at %s", held, strings.Join(generic, ", "))
			}
			for why, n := range r.RegNativeStats().Ended {
				if strings.Contains(why, " in loop") {
					t.Errorf("%s: %d times, want none", why, n)
				}
			}
		})
	}
}

// TestJITBigIntUpdatesOfBoth: a site that is given numbers and BigInts in turn,
// or BigInts of both a sign and past the int64 range, is compiled a few times and
// then stands, generic: its function fails no guard more, and is compiled no more.
func TestJITBigIntUpdatesOfBoth(t *testing.T) {
	// Serial: it counts its runtime's compiles, which a cycle of Go's may add to.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for name, turns := range map[string][]string{
		"numbers and BigInts":  {`f(1, 2, 50)`, `f(1n, 2n, 50)`},
		"BigInts and numbers":  {`f(1n, 2n, 50)`, `f(1, 2, 50)`},
		"strings and BigInts":  {`f("1", "2", 4)`, `f(1n, 2n, 50)`},
		"a sign and uint64":    {`f(-900n, 2n, 50)`, `f(1n << 63n, 2n, 50)`},
		"int64 and past 2^64":  {`f(-900n, 2n, 50)`, `f(1n << 80n, 2n, 50)`},
		"past int64 and int64": {`f(1n << 63n, 2n, 50)`, `f(1n, 2n, 50)`},
	} {
		for form, src := range bigUpdateForms {
			t.Run(name+"/"+form, func(t *testing.T) {
				// Serial: see above.
				rts := jitAndPlain(t, bigUpdateSource(src))
				failed := func() (n uint64) {
					for why, k := range rts[0].RegNativeStats().Ended {
						if strings.HasPrefix(why, "guard failed") && strings.Contains(why, " in loop") {
							n += k
						}
					}
					return n
				}
				var guards, compiled uint64
				for n := range 400 {
					if n == 200 {
						guards, compiled = failed(), rts[0].JITStats().Compiled
					}
					sameInBoth(t, rts, turns[n%2])
				}
				if n := failed(); n != guards || n > 8 {
					t.Errorf("%d guards failed, %d of them in the second half, want none there, and 8 at most", n, n-guards)
				}
				if n := rts[0].JITStats().Compiled - compiled; n != 0 {
					t.Errorf("compiled %d times more in the second half", n)
				}
			})
		}
	}
}
