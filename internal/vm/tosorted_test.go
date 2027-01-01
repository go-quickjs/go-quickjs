package vm

import (
	"errors"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// toSorted has each element of a long list afterwards, whatever collects: the list is
// read over a collection, after which its last fifth is made, and sorted so that these,
// the young, come first. Then the young ones are collected, and others made.
func TestToSortedKeepsItsElements(t *testing.T) {
	t.Parallel()
	modes := map[string]testConfig{
		"collections at a stroke": {heapSteps: &heap.StepMode{}, heapChecks: &heap.Checks{Poison: true, VerifyHeap: true, Remembered: 1}},
		"a mark held open":        {heapSteps: &heap.StepMode{On: true, Small: true, Every: 1, Objects: 50, Hold: 3}, heapChecks: &heap.Checks{Poison: true}},
		"a slow mark":             {heapSteps: &heap.StepMode{On: true, Small: true, Nursery: 64, Every: 1, Objects: 5000, Hold: 4}, heapChecks: &heap.Checks{Poison: true}},
	}
	// By its comparator a list is in order of n, and by its strings too.
	sorts := []struct{ name, src string }{
		{"no comparator", `list().toSorted()`},
		{"a comparator", `list().toSorted((x, y) => x.n - y.n)`},
		{"one that allocates", `list().toSorted((x, y) => { let d = { x, y, n: [x.n - y.n] }; return d.n[0] })`},
		{"one in which a collection falls, late", `(() => {
			let calls = 0, last = 0, by = (x, y) => { if (++calls === last) minor(); return x.n - y.n };
			list().toSorted(by);
			last = calls - n / 8, calls = 0;
			return list().toSorted(by);
		})()`},
		{"one that throws", `(() => {
			let calls = 0, l = list();
			try { l.toSorted((x, y) => { if (++calls === 5000) throw { n: 'thrown' }; return x.n - y.n }) } catch (e) { minor(); if (e.n !== 'thrown') throw e }
			if (calls !== 5000) throw calls;
			return l.toSorted((x, y) => x.n - y.n)
		})()`},
	}
	for mode, test := range modes {
		for _, c := range sorts {
			t.Run(mode+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				test := test
				r := newTestRuntime(t, Config{test: &test})
				defer r.Close()
				if err := r.SetProp(Obj(r.Global()), r.Intern("minor"), r.NewFunction("minor", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
					collectBelow(r, r.heap.CollectMinor)
					return Undefined, nil
				})); err != nil {
					t.Fatal(err)
				}
				v, err := r.Run(compileForTest(t, `
					const n = 2000, k = n * 4 / 5;
					class E { constructor(n) { this.n = n; this.v = 'v' + n } toString() { return String(this.n + n) } }
					const old = Array.from({ length: k }, (_, i) => new E(n - i));
					// Each element is made as it is read, but the old ones.
					const list = () => {
						let l = [];
						for (let i = 0; i < n; i++) Object.defineProperty(l, i, { get() { if (i === k) minor(); return i < k ? old[i] : new E(n - i) } });
						return l;
					};
					minor();
					const sorted = `+c.src+`;
					minor();
					const others = Array.from({ length: n }, (_, i) => ({ n: -1, v: 'w' + i }));
					let wrong = 0;
					for (let i = 0; i < n; i++) if (sorted[i].n !== i + 1 || sorted[i].v !== 'v' + (i + 1)) wrong++;
					sorted.length + ' ' + wrong + ' ' + others.length
				`))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.toGoString(t, v); got != "2000 0 2000" {
					t.Errorf("the sorted list's length, its wrong elements and the others made: %s", got)
				}
			})
		}
	}
}

// Numbers keep no one alive and are sorted in the array's own storage, also where the
// comparator has a collection fall; one reference among them, the last, is enough for the
// list to be sorted outside of it. Either way the array has each element in its place.
func TestToSortedOfNumbers(t *testing.T) {
	t.Parallel()
	sorts := []struct{ name, src, want string }{
		{"no comparator", `show(numbers().toSorted())`, "2000 10000 11999 true"},
		{"a comparator", `show(numbers().toSorted((x, y) => x - y))`, "2000 10000 11999 true"},
		{"a comparator that collects", `let calls = 0; show(numbers().toSorted((x, y) => { if (++calls % 1000 === 0) minor(); return x - y })) + ' ' + (calls > 2000)`, "2000 10000 11999 true true"},
		{"one that throws", `let calls = 0, l = numbers(); try { l.toSorted((x, y) => { if (++calls === 5000) { minor(); throw 'thrown' } return x - y }) } catch (e) { e + ' ' + show(l.toSorted()) }`, "thrown 2000 10000 11999 true"},
		{"the last a reference", `let l = numbers(); l[n - 1] = { valueOf() { return 1 } }; l = l.toSorted((x, y) => { let d = [x - y]; return d[0] }); minor(); Array.from({ length: n }, () => [2]); l[0].valueOf() + ' ' + l.length + ' ' + l[1] + ' ' + l[n - 1]`, "1 2000 10001 11999"},
		{"the last a reference, made as it is read", `let l = numbers(); Object.defineProperty(l, n - 1, { get() { minor(); return { valueOf() { return 1 } } } }); l = l.toSorted((x, y) => x - y); minor(); Array.from({ length: n }, () => [2]); l[0].valueOf() + ' ' + l.length + ' ' + l[1] + ' ' + l[n - 1]`, "1 2000 10001 11999"},
	}
	for _, c := range sorts {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			test := testConfig{heapSteps: &heap.StepMode{}, heapChecks: &heap.Checks{Poison: true, VerifyHeap: true, Remembered: 1}}
			r := newTestRuntime(t, Config{test: &test})
			defer r.Close()
			if err := r.SetProp(Obj(r.Global()), r.Intern("minor"), r.NewFunction("minor", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
				collectBelow(r, r.heap.CollectMinor)
				return Undefined, nil
			})); err != nil {
				t.Fatal(err)
			}
			v, err := r.Run(compileForTest(t, `
				const n = 2000;
				const numbers = () => Array.from({ length: n }, (_, i) => 10000 + n - i - 1);
				const show = (l) => { minor(); return [l.length, l[0], l[n - 1], l.every((x, i) => x === 10000 + i)].join(' ') };
				`+c.src))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.toGoString(t, v); got != c.want {
				t.Errorf("%s, want %s", got, c.want)
			}
		})
	}
}

// A list longer than an array's storage can be ends the script, once it has been read that
// far: what reading it throws before that is thrown.
func TestToSortedPastAStorage(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	r.heap.SetMaxElems(1000)
	if v, err := r.Run(compileForTest(t, `new Array(1000).toSorted().length`)); err != nil || v != Int(1000) {
		t.Errorf("as long as a storage: %v, %v", v, err)
	}
	if v, err := r.Run(compileForTest(t, `try { Array.prototype.toSorted.call({ length: 2 ** 32 - 1, get 9() { throw 5 } }) } catch (e) { e }`)); err != nil || v != Int(5) {
		t.Errorf("one whose tenth element throws: %v, %v", v, err)
	}
	if _, err := r.Run(compileForTest(t, `new Array(1001).toSorted()`)); !errors.Is(err, ErrMemoryLimit) {
		t.Errorf("longer than a storage: %v", err)
	}
}

// A short list is sorted in one that the runtime keeps, which has nothing in it between two
// sorts and is no longer than 32; a sort inside another's comparator has one of its own.
func TestToSortedKeepsAnEmptyList(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	r.GC()
	for _, c := range []struct {
		src, want string
		kept      bool
	}{
		{`return of(5).toSorted(by).join()`, "0,1,2,3,4", true},
		{`return of(5).toSorted().join()`, "0,1,2,3,4", true},
		{`return of(20).toSorted((x, y) => (of(20).toSorted((x, y) => (of(3).toSorted(), by(x, y))).join() === first(20) ? by(x, y) : NaN)).join() === first(20)`, "true", true},
		{`try { of(5).toSorted(() => { throw 'thrown' }) } catch (e) { return e }`, "thrown", false},
		{`return of(9).toSorted(by).join() === first(9)`, "true", true},
		{`return of(33).toSorted(by).join() === first(33)`, "true", false},
	} {
		v, err := r.Run(compileForTest(t, `(() => {
			const of = (n) => Array.from({ length: n }, (_, i) => ({ n: n - 1 - i, toString() { return String(this.n) } }));
			const by = (x, y) => x.n - y.n, first = (n) => [...Array(n).keys()].join();
			return String((() => { `+c.src+` })());
		})()`))
		if err != nil {
			t.Fatal(err)
		}
		if got := r.toGoString(t, v); got != c.want {
			t.Errorf("%s: %s, want %s", c.src, got, c.want)
		}
		kept := r.sortList[:cap(r.sortList)]
		if len(kept) > 32 || (len(kept) > 0) != c.kept {
			t.Errorf("%s: a list of %d kept", c.src, len(kept))
		}
		for i, v := range kept {
			if v != 0 {
				t.Errorf("%s: the list kept has %v at %d", c.src, v, i)
			}
		}
	}
}
