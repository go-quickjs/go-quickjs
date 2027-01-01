//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

// stringAddSetup has additions of each kind native code makes where the
// sum is short (mir's stringAddCall): a string and a string, a constant
// and a string or a number, a string or a number and a constant, of
// strings and numbers a test picks (f(i)).
const stringAddSetup = `
	function sum(t) { return t.length * 100 + t.charCodeAt(0) + t.charCodeAt(t.length - 1) }
	function both(n, f, g) { let s = 0; for (let i = 0; i < n; i++) s += sum(f(i) + g(i)); return s }
	function pre(n, f) { let s = 0; for (let i = 0; i < n; i++) s += sum("k" + f(i)); return s }
	function post(n, f) { let s = 0; for (let i = 0; i < n; i++) s += sum(f(i) + "!"); return s }
	function texts(n, f, g) { let out = ''; for (let i = 0; i < n; i++) out += '|' + (f(i) + g(i)); return out }
	const words = ['', 'a', 'ab', 'abcdefg', 'abcdefgh', 'abcdefghijklmno', 'abcdefghijklmnop', 'abcdefghijklmnopq', 'é', 'éé', '\ud800', '\udc00', 'x\ud83d', '\ude00y', '日本語']
	const nums = [0, 7, -7, 1023, 1024, 99999, -99999, 2**31 - 1, -(2**31), 2**31, -0, 1.5, NaN, Infinity, 2**53, 1e21]
	const word = i => words[i % words.length], word2 = i => words[(i * 7 + 3) % words.length]
	const num = i => nums[i % nums.length]
	const small = i => i & 1023, distinct = i => 100000 + i
	const short = i => 'ab' + (i & 7), short2 = i => 'xyz'.slice(i % 3)
	let rope = 'r'; for (let i = 0; i < 6; i++) rope = rope + rope + 'abcdefghijklmnopqrstuvwxyz'
	const ropes = i => i & 1 ? rope : 'ab'`

// A short string's sum is native code's -- two flat strings, a string and
// an int32 -- the interpreter's answer for every operand, the collector
// idle and while it marks: empty strings, sums of 15, 16 and 17 bytes,
// non-ASCII bytes, surrogates paired across the join and not, ropes,
// int32's bounds and past them, -0, fractions, NaN and the infinities.
func TestJITStringAdd(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	rounds := []string{
		`both(3000, short, short2)`, `pre(3000, small)`, `post(3000, small)`, `pre(3000, distinct)`, `post(3000, distinct)`,
		`pre(3000, short)`, `post(3000, short2)`, `both(3000, short, small)`, `both(3000, small, short)`, `both(3000, ropes, short)`,
	}
	rounds = append(rounds, rounds...)
	rounds = append(rounds, `texts(words.length * words.length, word, word2)`, `texts(words.length * nums.length, word, num)`,
		`texts(words.length * nums.length, num, word)`, `pre(nums.length, num)`, `post(nums.length, num)`, `both(words.length * 4, word, word2)`)
	for _, marking := range []bool{false, true} {
		name := "idle"
		if marking {
			name = "marking"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			want := newTestRuntime(t, Config{})
			defer want.Close()
			r := jitRuntimeForTest(t, Config{JIT: true})
			for _, rt := range []*Runtime{want, r} {
				if _, err := rt.Run(compileForTest(t, stringAddSetup)); err != nil {
					t.Fatal(err)
				}
			}
			for _, c := range rounds {
				c = "String(" + c + ")"
				wv, err := want.Run(compileForTest(t, c))
				if err != nil {
					t.Fatal(err)
				}
				gv, err := r.Run(compileForTest(t, c))
				if err != nil {
					t.Fatalf("%s: %v", c, err)
				}
				if got, w := r.strGo(gv.String()), want.strGo(wv.String()); got != w {
					t.Fatalf("%s: got %q, interpreter %q", c, got, w)
				}
			}
		})
	}
}

// The calls of Go short sums make, the collector idle and while it marks:
// none once compiled for two short strings, a constant and an int32 whose
// sum fits the room, but the pool's filling; Go's, as before, for a sum
// past the room.
func TestJITStringAddCalls(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const n = 3000
	refills := n/16 + 1
	kinds := []struct {
		name, body string
		max        int
	}{
		{"strs", "s += sum(ws[i & 3] + ws2[i % 3])", refills},
		{"pre", "s += sum('v' + (base + i))", refills},
		{"post", "s += sum((base - i) + '!')", refills},
		{"pair", "s += sum(String(i & 7) + (i & 1023))", 2 * refills},
		{"long", "s += sum('abcdefghijklmn' + (base + i))", n},
	}
	for _, marking := range []bool{false, true} {
		name := "idle"
		if marking {
			name = "marking"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			r := jitRuntimeForTest(t, Config{JIT: true})
			want := newTestRuntime(t, Config{})
			defer want.Close()
			var src strings.Builder
			src.WriteString("function sum(t) { return t.length * 100 + t.charCodeAt(0) + t.charCodeAt(t.length - 1) }\n")
			src.WriteString("const ws = ['ab', 'abc', 'x', 'abcdefg'], ws2 = ['y', 'yz', 'xyzw']\n")
			for _, k := range kinds {
				fmt.Fprintf(&src, "function %s(n, base) { let s = 0; for (let i = 0; i < n; i++) %s; return s }\n", k.name, k.body)
			}
			for _, rt := range []*Runtime{want, r} {
				if _, err := rt.Run(compileForTest(t, src.String())); err != nil {
					t.Fatal(err)
				}
			}
			base := 100000
			for _, k := range kinds {
				var stubs, calls int
				var cv jitCodeView
				for run := range 4 {
					if run == 3 {
						var ok bool
						if cv, ok = jitViewForTest(r, jitClosureOfForTest(t, r, k.name)); !ok {
							t.Fatalf("%s was not compiled", k.name)
						}
						stubs, calls = int(r.jit.goStub), int(cv.e.ssaStats.goCalls)
					}
					c := fmt.Sprintf("String(%s(%d, %d))", k.name, n, base)
					base += n
					wv, err := want.Run(compileForTest(t, c))
					if err != nil {
						t.Fatal(err)
					}
					gv, err := r.Run(compileForTest(t, c))
					if err != nil {
						t.Fatalf("%s: %v", c, err)
					}
					if got, w := r.strGo(gv.String()), want.strGo(wv.String()); got != w {
						t.Fatalf("%s: got %q, interpreter %q", c, got, w)
					}
				}
				got := int(r.jit.goStub) - stubs + int(cv.e.ssaStats.goCalls) - calls
				t.Logf("%s: %d calls of Go", k.name, got)
				if got > k.max {
					t.Errorf("%s made %d calls of Go, want at most %d", k.name, got, k.max)
				}
			}
		})
	}
}

// Short sums in eight runtimes at once, each its own pool of strings (run
// with -race).
func TestJITStringAddRuntimes(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := newTestRuntime(t, Config{JIT: true})
			defer r.Close()
			src := fmt.Sprintf(`function f(n) { let s = 0; for (let i = 0; i < n; i++) { const t = 'k' + (i * 31 + %d); s += t.charCodeAt(t.length - 1) - 48 + t.length } return s }
				let s = 0; for (let k = 0; k < 20; k++) s = f(4096); s`, 1000*(g+1))
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				errs <- err
				return
			}
			want := 0
			for i := range 4096 {
				d := fmt.Sprint("k", i*31+1000*(g+1))
				want += int(d[len(d)-1]-'0') + len(d)
			}
			if v.Number() != float64(want) {
				errs <- fmt.Errorf("runtime %d: %v, want %d", g, v, want)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}
