package quickjs_test

import (
	"errors"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// TestMemoryLimitInAMatch pins that a RegExp's match keeps to the memory limit
// by each way a script has of making one: where what it works with would take
// more, the script ends as by any other allocation that is refused. The RegExp
// matches on then, and so does the rest of the runtime.
func TestMemoryLimitInAMatch(t *testing.T) {
	t.Parallel()
	// Each of the subject's characters is a choice the match may come back to.
	const limit = 4 << 20
	ways := []struct{ name, call, want string }{
		{"exec", `r.exec(s)[0].length`, "200001"},
		{"test", `r.test(s)`, "true"},
		{"match", `s.match(r)[0].length`, "200001"},
		{"match, all", `s.match(g).length`, "1"},
		{"matchAll", `[...s.matchAll(g)].length`, "1"},
		{"replace", `s.replace(r, "z")`, "z"},
		{"replace, all", `s.replace(g, "z")`, "z"},
		{"split", `s.split(r)[0].length`, "0"},
		{"search", `s.search(r)`, "0"},
		{"sticky", `y.test(s)`, "true"},
		{"caught", `try { r.test(s) } catch (e) { "caught" }`, "true"},
	}
	patterns := []struct{ name, source string }{
		{"choices", `^[x一](?:a|b)*$`},
		{"captures", `^[x一](?:(a)|b)*$`},
		{"a lookahead", `^(?=.(?:a|b)*$)[^]*`},
	}
	subjects := []struct{ name, first string }{{"ASCII", "x"}, {"UTF-16", "一"}}
	for _, jit := range []bool{false, true} {
		for _, p := range patterns {
			for _, subject := range subjects {
				run := func(opts ...quickjs.Option) *quickjs.Runtime {
					if jit {
						opts = append(opts, quickjs.WithJIT())
					}
					rt := quickjs.New(opts...)
					// The first matches are short, and as many as the JIT waits for.
					if _, err := rt.Eval(`
						const source = ` + "String.raw`" + p.source + "`" + `;
						const r = new RegExp(source), g = new RegExp(source, "g"), y = new RegExp(source, "y");
						const short = "` + subject.first + `abab", s = "` + subject.first + `" + "ab".repeat(100000);
						const shorts = () => r.test(short) && short.match(g).length === 1 && y.test(short) && (y.lastIndex = 0, true);
						for (let i = 0; i < 300; i++) if (!shorts()) throw new Error("no match");
					`); err != nil {
						t.Fatal(err)
					}
					return rt
				}
				free, held := run(), run(quickjs.WithMemoryLimit(limit))
				for _, way := range ways {
					if v, err := free.Eval(way.call); err != nil || v.String() != way.want {
						t.Errorf("JIT %v, %s, %s, %s: without a limit: %v, %v, want %s", jit, p.name, subject.name, way.name, v, err, way.want)
					}
					if v, err := held.Eval(way.call); !errors.Is(err, quickjs.ErrMemoryLimit) {
						t.Errorf("JIT %v, %s, %s, %s: %v, %v, want ErrMemoryLimit", jit, p.name, subject.name, way.name, v, err)
					}
					if v, err := held.Eval(`y.lastIndex = 0; shorts()`); err != nil || !v.Bool() {
						t.Errorf("JIT %v, %s, %s, %s: a short match after it: %v, %v, want true", jit, p.name, subject.name, way.name, v, err)
					}
				}
				free.Close()
				held.Close()
			}
		}
	}
}
