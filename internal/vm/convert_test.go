package vm

import "testing"

func TestOrdinaryConversionCallbacks(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const a = {n: 2, valueOf() { return this.n; }, toString() { return "s"; }};
		let sum = 0;
		for (let i = 0; i < 3000; i++) sum += +a;
		const str = String(a);
		a.n = {};
		const fallback = a + 1;
		a.valueOf = function() { this.toString = () => "new"; return this; };
		const changed = a + 2;
		a.valueOf = new Proxy(() => 0, {
			apply(f, receiver, args) { return receiver === a && !args.length ? 9 : -1; }
		});
		const proxied = +a;
		a.valueOf = function() { throw 17; };
		let thrown;
		try { +a; } catch (e) { thrown = e; }
		[sum, str, fallback, changed, proxied, thrown].join("|")
	`))
	if err != nil {
		t.Fatal(err)
	}
	if got := v.String().Go(); got != "6000|s|s1|new2|9|17" {
		t.Fatalf("ordinary conversion callbacks: %s", got)
	}
}

func TestOrdinaryConversionFrameLimit(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const obj = {valueOf() { return 1; }};
		+obj;
		obj
	`))
	if err != nil {
		t.Fatal(err)
	}
	limit := r.maxFrames
	r.maxFrames = r.frameDepth
	_, err = r.toPrimitive(v, hintNumber)
	r.maxFrames = limit
	if err == nil {
		t.Fatal("conversion accepted a script call at the frame limit")
	}
}

// A method that cannot be run as a plain call's body -- a class, which a
// call refuses, a generator or an async function, whose bodies wait --
// is called as it was, not as a leaf.
func TestOrdinaryConversionUnrunBodies(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const a = {toString() { return "t"; }};
		a.valueOf = class {};
		let refused;
		try { a + ""; } catch (e) { refused = e instanceof TypeError; }
		a.valueOf = function* () { throw 1; };
		const gen = a + "";
		a.valueOf = async function () { return 2; };
		const later = a + "";
		[refused, gen, later].join("|")
	`))
	if err != nil {
		t.Fatal(err)
	}
	if got := v.String().Go(); got != "true|t|t" {
		t.Fatalf("conversion by unrun bodies: %s", got)
	}
}
