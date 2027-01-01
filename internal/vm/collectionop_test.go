package vm

import "testing"

// TestCollectionOpWithoutFrame pins Map.prototype.get, has and set and
// Set.prototype.has and add called from a script, which on a Map or a Set
// are applied without a native frame (collectionOp), from a pure body too:
// keys as SameValueZero has them -- -0 as 0, NaN, a string built by
// concatenation, an object -- set and add returning their receiver, a
// subclass's instance, and the TypeError another receiver gets from the
// built-in. The output is Node's.
func TestCollectionOpWithoutFrame(t *testing.T) {
	t.Parallel()
	const src = `var out = [];
function has(m, k) { return m.has(k) }
function get(m, k) { return m.get(k) }
function put(m, k, v) { return m.set(k, v) }
function run() {
	var m = new Map(), s = new Set();
	for (var i = 0; i < 20; i++) { m.set(i, i * 2); s.add("k" + i) }
	out.push(m.get(3), m.has(19), m.has(20), m.get(20), s.has("k5"), s.has("k20"), m.size, s.size);
	out.push(m.set(-0, "zero") === m, Object.is(m.keys().next().value, 0), m.get(0), m.get(-0));
	m.set(NaN, "nan");
	out.push(m.get(NaN), m.has(0 / 0), s.add(-0) === s, s.has(0));
	var rope = "ab";
	for (var j = 0; j < 5; j++) rope += "cd";
	m.set(rope, "rope");
	out.push(m.get("abcdcdcdcdcd"), has(m, "abcdcdcdcdcd"), get(m, 3), put(m, "p", 1) === m, m.get("p"));
	try { Map.prototype.get.call(s, 1) } catch (e) { out.push(e instanceof TypeError) }
	try { Set.prototype.add.call(m, 1) } catch (e) { out.push(e instanceof TypeError) }
	try { m.has.call({}, 1) } catch (e) { out.push(e instanceof TypeError) }
	class M extends Map {}
	var sub = new M();
	sub.set("x", 1);
	out.push(sub.get("x"), sub.has("x"), sub instanceof M);
	var o = {};
	var wm = new Map([[o, "obj"]]);
	out.push(wm.get(o), wm.get({}), has(wm, o));
	out.push(JSON.stringify([...m.keys()].slice(-3)), JSON.stringify([...s].slice(-2)));
}
for (var k = 0; k < 3; k++) run();
JSON.stringify(out);
`
	const want = `[6,true,false,null,true,false,20,20,true,true,"zero","zero","nan",true,true,true,"rope",true,6,true,1,true,true,true,1,true,true,"obj",null,true,"[null,\"abcdcdcdcdcd\",\"p\"]","[\"k19\",0]",6,true,false,null,true,false,20,20,true,true,"zero","zero","nan",true,true,true,"rope",true,6,true,1,true,true,true,1,true,true,"obj",null,true,"[null,\"abcdcdcdcdcd\",\"p\"]","[\"k19\",0]",6,true,false,null,true,false,20,20,true,true,"zero","zero","nan",true,true,true,"rope",true,6,true,1,true,true,true,1,true,true,"obj",null,true,"[null,\"abcdcdcdcdcd\",\"p\"]","[\"k19\",0]"]`
	r := newTestRuntime(t, Config{})
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	r.Close()
}

// TestSetKeepsOneOfEqualValues checks that a Set to which a value equal to one
// it has is added -- by add, called without a frame or with one, by native
// code, and by symmetricDifference -- holds the first of the two alone, and has
// not written the other beside it.
func TestSetKeepsOneOfEqualValues(t *testing.T) {
	t.Parallel()
	for _, cfg := range []Config{{}, Config{}.withNative(false), Config{JIT: true}.withNative(true)} {
		r := newTestRuntime(t, cfg)
		stressRun(t, r, `
			function name(i) { return "a value of the set, " + (i & 3) }
			function fill(s, n) { for (var i = 0; i < n; i++) s.add(name(i)); return s }
			var other = {size: 8, has() { return false }, keys() { return [0, 1, 2, 3, 0, 1, 2, 3].map(name)[Symbol.iterator]() }}`)
		for _, src := range []string{
			"fill(new Set(), 5000)",
			"var a = new Set(); for (var i = 0; i < 8; i++) Reflect.apply(Set.prototype.add, a, [name(i)]); a",
			"new Set().symmetricDifference(other)",
			"new Set([0, 1, 2, 3, 0, 1, 2, 3].map(name))",
		} {
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			m := r.objData(v.Object()).(*jsMap)
			if m.size != 4 {
				t.Errorf("JIT %v: %s: %d values, want 4", cfg.JIT, src, m.size)
			}
			for j := range m.entriesLen {
				if k, v := m.entryPair(j); !k.sameBits(v) {
					t.Errorf("JIT %v: %s: entry %d has two values, %q and %q", cfg.JIT, src, j, r.strGo(k.String()), r.strGo(v.String()))
				}
			}
		}
	}
}
