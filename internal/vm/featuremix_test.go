package vm

import (
	"strconv"
	"strings"
	"testing"
)

// featureMix is a function whose loop uses together what each has tests of
// its own for: private names of several classes, looked for with in and
// reached through accessors; constructions of a class by itself, by a class
// derived from it and through Reflect.construct, a second super() caught;
// functions' names and lengths, their own, inherited, deleted and defined
// anew; a mapped arguments object; generators within generators; BigInts.
// PAD stands for the statements that give it more cache sites. It returns a
// digest of all it read.
const featureMix = `
  return function run(n, z) { PAD
    let h = 0; const mix = v => { v = String(v); for (let i = 0; i < v.length; i++) h = (h * 31 + v.charCodeAt(i)) | 0 };
    const mk = k => class Foo { #p = k; #q = 1; static s = this.name;
      get #acc() { return this.#p + this.#q } set #acc(v) { this.#q = v }
      #m() { return this.#p }
      has(o) { return #p in o && #acc in o && #m in o }
      turn(o) { o.#acc = o.#acc + 1; return o.#acc + o.#m() }
      static name2() { return this.name + this.length } };
    const A = mk(1), B = mk(2), a = new A, b = new B;
    class D extends A { constructor(x, y) { try { super(x) } catch (e) { mix(e.name) } if (x % 7 == 0) try { super(x) } catch (e) { mix(e.message.length > 0) } this.w = y } }
    Object.defineProperty(D, 'length', { value: 9, configurable: true });
    const fns = [run, A, D, mix, function () {}, (x, y) => x, function named(a, b, c) {}, class { static name = 'own' }, class { static length() { } }];
    function sloppy(a, b) { arguments[0] = a + 1; let t = 0; for (let i = 0; i < arguments.length; i++) t += arguments[i]; return t + a + sloppy.name.length + sloppy.length }
    function* g(k) { if (k) yield* g(k - 1); for (const f of fns) yield f.name + typeof f.length }
    const o1 = {}, o2 = { a: 1 };
    for (let i = 0; i < n; i++) {
      const f = fns[i % fns.length];
      mix(f.name); mix(typeof f.length === 'number' ? f.length : typeof f.length);
      mix(a.has(a)); mix(a.has(b)); mix(a.has(i & 1 ? o1 : o2)); mix(a.turn(a));
      if (i % 11 == 0) try { a.turn(b) } catch (e) { mix(e.name) }
      const d = new D(i, i); mix(d.w); mix(d.has(d)); mix(d.constructor.name + D.length); mix(A.name2());
      mix(sloppy(i, 2));
      if (i % 5 == 0) for (const s of g(3)) mix(s);
      const u = Reflect.construct(A, [], f.prototype && i % 3 ? f : A); mix(Object.getPrototypeOf(u) === A.prototype);
      if (i % 50 == 0) { const q = function tmp() {}; delete q.name; mix(q.name); delete q.length; mix(q.length); q.name = 'x'; }
      let bi = BigInt(i) + 0n; mix((bi * 1n + (2n ** 70n)) % 1000003n);
    }
    return h };`

// TestFeatureMix runs featureMix, with few cache sites and with more than 16
// bits count, in every mode: the same digest each time, the one other engines
// give.
func TestFeatureMix(t *testing.T) {
	t.Parallel()
	const want = 960801821
	pads := []struct {
		name string
		n    int
	}{{"few", 0}, {"many", 66000}}
	modes := []struct {
		name string
		cfg  Config
		on   func(*Runtime)
	}{
		{"handlers", nativeConfig(true), nil},
		{"go", nativeConfig(false), nil},
		{"baseline", Config{JIT: true}.withNative(true), func(r *Runtime) { r.SetJITBaselineFirst(true) }},
		{"optimizing", Config{JIT: true}.withNative(true), nil},
	}
	for _, p := range pads {
		var b strings.Builder
		for i := range p.n {
			b.WriteString("if(z)z.q")
			b.WriteString(strconv.Itoa(i))
			b.WriteByte(';')
		}
		src := "var run = (function () {" + strings.Replace(featureMix, "PAD", b.String(), 1) +
			"})(); for (var got = [], k = 0; k < 6; k++) got.push(run(150)); got.join()"
		for _, m := range modes {
			t.Run(p.name+"/"+m.name, func(t *testing.T) {
				t.Parallel()
				if m.cfg.JIT && !jitBuilt {
					t.Skip("built without the JIT")
				}
				r := newTestRuntime(t, m.cfg)
				defer r.Close()
				if m.on != nil {
					m.on(r)
				}
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				s, err := r.ToString(v)
				if w := strings.TrimSuffix(strings.Repeat(strconv.Itoa(want)+",", 6), ","); err != nil || r.strGo(s) != w {
					t.Errorf("%v, %v, want %s", s, err, w)
				}
			})
		}
	}
}
