package vm

import "testing"

// A built-in constructor that gives no object has an ordinary one of
// new.target's prototype stand in, a class's that extends it and
// Reflect.construct's too: the class's had come from the object made ahead
// of its constructor, and Reflect.construct's had been Object's.
func TestNativeParentOfNothing(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	c := r.newCtor("Nothing", 0, r.newObj(r.proto.object, ClassObject), func(rt *Runtime, this Value, args []Value) (Value, error) {
		return Undefined, nil
	})
	r.objSetOwnRaw(r.global, r.atoms.intern("Nothing"), Obj(c), propWritable|propConfigurable)
	v, err := r.Run(compileForTest(t, `
		class D extends Nothing { constructor() { super(); this.a = 1 } }
		class D2 extends D {}
		const of = o => Object.getPrototypeOf(o)
		let s = ''
		for (let i = 0; i < 3; i++)
			s += [of(new D) === D.prototype, new D().a, of(new D2) === D2.prototype, of(Reflect.construct(Nothing, [], D)) === D.prototype, of(new Nothing) === Object.prototype].join() + ';'
		s`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.strGo(v.String()), "true,1,true,true,true;true,1,true,true,true;true,1,true,true,true;"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

// TestArraySubclassArguments holds what a class that extends Array makes of
// its arguments, an array of its own prototype made for super() or
// Reflect.construct, against what the Array constructor makes of them.
func TestArraySubclassArguments(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		class A extends Array {}
		class B extends Array { constructor(...a) { super(...a) } }
		const lists = [[], [0], [3], [17], [70000], [4294967295], ['3'], [1, 2], Array.from({ length: 20 }, (_, i) => i), [undefined], [-1], [1.5], [4294967296], [NaN]]
		const show = f => { try { const a = f(); return a.length + (0 in a ? 'e' : 'h') + a.hasOwnProperty(a.length - 1) + (a.push(1), a.length) } catch (e) { return e.name + e.message } }
		const bad = []
		for (let k = 0; k < 3; k++) for (const l of lists) {
			const want = show(() => new Array(...l))
			for (const [C, f] of [[A, () => new A(...l)], [B, () => new B(...l)], [A, () => Reflect.construct(Array, l, A)]]) {
				if (show(f) !== want) bad.push(C.name + l.length + ':' + show(f) + ' for ' + want)
				let o; try { o = f() } catch { continue }
				if (Object.getPrototypeOf(o) !== C.prototype || !Array.isArray(o) || !(o.slice(0, 1) instanceof C)) bad.push('prototype')
			}
		}
		bad.join()`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "" {
		t.Error(got)
	}
}
