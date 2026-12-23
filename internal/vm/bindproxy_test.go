package vm

import "testing"

// A proxy is bound as the function it wraps is: called through its apply
// trap, constructed through its construct trap where it is a constructor
// and a TypeError where it is not. Bound, one had crashed the runtime.
func TestBindProxy(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	const src = `
	const p = new Proxy(function f(a, b) { return new.target ? {r: [a, b]} : [this, a, b].join() }, {})
	const c = new Proxy(class { constructor(a, b) { this.s = a + b; this.t = new.target === c } }, {})
	const q = new Proxy((a, b) => a + b, {})
	const trap = new Proxy(function () {}, {apply: (t, x, a) => 'apply' + x + a, construct: (t, a, n) => ({v: 'construct' + a + (n === trap)})})
	const out = []
	const bp = p.bind('x', 1), bc = c.bind(null, 1), bq = Function.prototype.bind.call(q, null, 1), bt = trap.bind('y', 1)
	out.push(bp(2), new bp(2).r, bp.name, bp.length, new bc(2).s, new bc(2).t, bq(2), bt(2), new bt(2).v)
	out.push(new bp(3) instanceof Object, new bc(3) instanceof bc)
	try { new bq(2) } catch (e) { out.push(e.name) }
	try { bc(2) } catch (e) { out.push(e.name) }
	out.join('|')`
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	const want = "x,1,2|1,2|bound f|1|3|true|3|applyy1,2|construct1,2true|true|true|TypeError|TypeError"
	if got := v.String().Go(); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
