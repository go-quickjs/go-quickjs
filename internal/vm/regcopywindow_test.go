package vm

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
)

// A copy of a window's registers is every one of them and nothing past them,
// for each length: the blocks' and those copied otherwise, and a length that
// is not the other side's, which copies the shorter's.
func TestRegCopyWindow(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	of := func(i int) Value {
		if i%3 == 0 {
			return Int(i)
		}
		return Str(r.newString(fmt.Sprint("value ", i)))
	}
	text := func(v Value) string {
		if v.IsString() {
			return r.strGo(v.String())
		}
		return fmt.Sprint(v.Number())
	}
	const guard = 3
	for n := range 40 {
		for _, m := range []int{n, n + 1, max(n-1, 0)} {
			src, dst := make([]Value, guard+n+guard), make([]Value, guard+m+guard)
			for i := range src {
				src[i] = of(i)
			}
			for i := range dst {
				dst[i] = of(1000 + i)
			}
			regCopyWindow(dst[guard:guard+m], src[guard:guard+n])
			for i := range dst {
				want := of(1000 + i)
				if i >= guard && i < guard+min(n, m) {
					want = of(i)
				}
				if got := text(dst[i]); got != text(want) {
					t.Fatalf("%d registers to %d: register %d is %s, want %s", n, m, i-guard, got, text(want))
				}
			}
		}
	}
}

// What a suspended generator's registers hold, nothing else does: objects
// moved from the window to the generator's values and back while collections
// run one after another, at each count of registers the blocks copy and past
// them, by the interpreter and with the JIT, and an async function's at its
// first suspension.
func TestRegCopyWindowWhileCollecting(t *testing.T) {
	// Serial: collections, forced, all the while.
	var src strings.Builder
	src.WriteString("const makers = [], waits = [];\n")
	for n := range 18 {
		var decl, sum strings.Builder
		for i := range n {
			fmt.Fprintf(&decl, "let v%d = { at: [i + %[1]d] };\n", i)
			fmt.Fprintf(&sum, " + v%d.at[0]", i)
		}
		fmt.Fprintf(&src, "makers.push(function* (i) {\n%sfor (;;) { yield i%s } });\n", decl.String(), sum.String())
		fmt.Fprintf(&src, "waits.push(async function (i) {\n%sawait null; return i%s });\n", decl.String(), sum.String())
	}
	src.WriteString(`
		const want = (n, i) => i + n * i + n * (n - 1) / 2;
		var left = 0, wrong = [];
		function steps(rounds) {
			for (let n = 0; n < makers.length; n++) {
				const gens = [];
				for (let i = 0; i < 12; i++) gens.push(makers[n](i));
				for (let k = 0; k < rounds; k++)
					for (let i = 0; i < gens.length; i++) {
						const got = gens[i].next().value;
						if (got !== want(n, i)) wrong.push(n + ":" + got);
					}
				for (let i = 0; i < 12; i++) { left++; waits[n](i).then(got => { left--; if (got !== want(n, i)) wrong.push("async " + n + ":" + got) }) }
			}
		}`)
	for _, cfg := range []Config{{}, {JIT: true}} {
		r := newTestRuntime(t, cfg)
		stop, done := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			for {
				select {
				case <-stop:
					return
				default:
					runtime.GC()
				}
			}
		}()
		run := func(src string) string {
			v, err := r.Run(compileForTest(t, src))
			if err == nil {
				err = r.runMicrotasks()
			}
			if err != nil {
				t.Error(err)
			}
			if err != nil || !v.IsString() {
				return ""
			}
			return r.strGo(v.String())
		}
		run(src.String())
		for range 8 {
			run("steps(20)")
		}
		if got := run(`left + "|" + wrong.slice(0, 5).join()`); got != "0|" {
			t.Errorf("JIT %v: %s, want none left and none wrong", cfg.JIT, got)
		}
		close(stop)
		<-done
		r.Close()
	}
}
