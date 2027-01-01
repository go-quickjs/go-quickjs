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
	if got := r.strGo(v.String()); got != "6000|s|s1|new2|9|17" {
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
	if got := r.strGo(v.String()); got != "true|t|t" {
		t.Fatalf("conversion by unrun bodies: %s", got)
	}
}

// An inherited Symbol.toPrimitive still takes precedence over an own
// method. Only once the symbol lookup has finished can we use the
// method, which even a getter returning undefined may have replaced.
func TestOrdinaryConversionLookupOrder(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const key = Symbol.toPrimitive, log = [];
		const root = {}, mid = Object.create(root), obj = Object.create(mid);
		obj.valueOf = () => 7;
		obj.toString = () => "seven";
		const out = [+obj, String(obj)];
		root[key] = hint => hint === "string" ? "hook" : 8;
		out.push(+obj, String(obj));
		delete root[key];
		for (let i = 0; i < 80; i++) obj["k" + i] = i;
		out.push(+obj);
		Object.defineProperty(mid, key, {configurable: true, get() {
			log.push("symbol");
			this.valueOf = () => 9;
		}});
		out.push(+obj);
		delete mid[key];
		delete obj.valueOf;
		Object.defineProperty(root, "valueOf", {get() {
			log.push("method");
			return function() { this.toString = () => "11"; return this; };
		}});
		out.push(+obj);
		const proxy = new Proxy({}, {get(t, k) {
			log.push(k === key ? "proxy" : k);
			return k === key ? () => 12 : undefined;
		}});
		const child = Object.create(proxy);
		child.valueOf = () => 0;
		out.push(+child);
		out.join("|") + "/" + log.join("|")
	`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "7|seven|8|hook|7|9|11|12/symbol|method|proxy" {
		t.Fatalf("conversion lookup order: %s", got)
	}
}
