package vm

import (
	"strings"
	"testing"
)

// pushesOfSeveral pushes no value, two, three and nine at once, and an array's own
// elements: with room for them all, for some of them and for none, into an array of
// more than a card's elements, into itself, and into arrays that take none, or not
// by push's own fast path: of another prototype, or whose elements a literal's other
// arrays have. The values are objects just made, by turns. inherited()
// pushes where a prototype has an index of its own to be asked.
const pushesOfSeveral = `var show = a => a.length + ':' + Array.from(a.length > 1e4 ? [] : a, (v, i) => i in a ? v === a ? 'self' : v && typeof v === 'object' ? 'o' + v.n : String(v) : '-').join();
	var tried = (a, f) => { try { return f(a) + ' ' + show(a) } catch (e) { return e.constructor.name + ' ' + show(a) } };
	var two = (a, x, y) => a.push(x, y), three = (a, x, y, z) => a.push(x, y, z), none = a => a.push();
	var nine = (a, x) => a.push(x, x + 1, x + 2, x + 3, x + 4, x + 5, x + 6, x + 7, x + 8), self = a => a.push(a, 1, a), all = a => a.push(...a);
	var filled = (n, f) => { var a = []; for (var i = 0; i < n; i++) f(a, i); return a };
	var sealedLength = a => Object.defineProperty(a, 'length', { writable: false });
	var round = () => {
	  var out = [], put = s => out.push(s), order = [];
	  put(tried([], a => none(a)));
	  put(tried([1, 2], a => two(a, { n: 3 }, 'x')));
	  put(tried([], a => three(a, 1.5, undefined, null)));
	  put(tried([1, , 3], a => three(a, 4, 5, 6)));
	  for (var n = 0; n < 12; n++) { var a = filled(n, (a, i) => a.push(i)); three(a, { n: 1 }, { n: 2 }, { n: 3 }); nine(a, 20); put(show(a)) }
	  var big = filled(600, (a, i) => two(a, { n: i }, i)), s = 0;
	  nine(big, 7);
	  for (var i = 0; i < 1200; i += 2) s += big[i].n + big[i + 1];
	  put(big.length + ' ' + s + ' ' + big.slice(1198).map(v => typeof v === 'object' ? v.n : v));
	  put(tried([5], self)); put(tried([5, 6, 7], all)); put(tried([1, 2, 3, 4, 5, 6, 7, 8, 9, 10], all)); put(tried([], all));
	  for (var f of [Object.freeze, Object.seal, Object.preventExtensions, sealedLength]) {
	    put(tried(f([1, 2]), a => two(a, 3, 4)));
	    put(tried(f([1, 2]), a => a.push((order.push('a'), 3), (order.push('b'), 4), order.push('c'))));
	    put(tried(f([1, 2]), none));
	  }
	  put(order.join(''));
	  var sparse = [1]; sparse[4000000000] = 2; put(two(sparse, 3, 4) + ' ' + sparse[4000000001] + sparse[4000000002]);
	  var end = []; end.length = 4294967294;
	  try { three(end, 'a', 'b', 'c') } catch (e) { put(e.constructor.name + end.length + end[4294967294] + end[4294967295] + end[4294967296]) }
	  put(Array.prototype.push.call({ length: 1 }, 7, 8) + '');
	  var kin = Object.setPrototypeOf([1], Object.create(Array.prototype, { 2: { set(v) { put('set ' + v) } } }));
	  put(tried(kin, a => three(a, 2, 3, 4)));
	  var lit = () => [1, 2]; two(lit(), 3, 4); lit().push(5); put(show(lit()));
	  return out.join('\n');
	};
	var inherited = () => {
	  var got = [], out = [], put = (o, k, d) => Object.defineProperty(o, k, { configurable: true, ...d });
	  var tries = () => tried([1], a => three(a, 'x', 'y', 'z')) + ' ' + got.splice(0);
	  for (var o of [Array.prototype, Object.prototype]) {
	    put(o, '2', { set(v) { got.push(v) } });
	    out.push(tries()); delete o[2];
	    put(o, '3', { value: 'p' });
	    out.push(tries()); delete o[3];
	    o[2] = 'q';
	    out.push(tries()); delete o[2];
	    out.push(tries());
	  }
	  Object.setPrototypeOf(Array.prototype, put({}, '3', { set(v) { got.push(v) } }));
	  out.push(tries()); Object.setPrototypeOf(Array.prototype, Object.prototype);
	  out.push(tries());
	  Array.prototype[2] = 'r'; Object.freeze(Array.prototype); // and stays so
	  out.push(tries());
	  return out.join('\n');
	};`

// pushesOfSeveralWant is what Node (v26.12.1) answers to round(), and
// pushesInheritedWant to inherited().
const (
	pushesOfSeveralWant = `0 0:
4 4:1,2,o3,x
3 3:1.5,undefined,null
6 6:1,-,3,4,5,6
12:o1,o2,o3,20,21,22,23,24,25,26,27,28
13:0,o1,o2,o3,20,21,22,23,24,25,26,27,28
14:0,1,o1,o2,o3,20,21,22,23,24,25,26,27,28
15:0,1,2,o1,o2,o3,20,21,22,23,24,25,26,27,28
16:0,1,2,3,o1,o2,o3,20,21,22,23,24,25,26,27,28
17:0,1,2,3,4,o1,o2,o3,20,21,22,23,24,25,26,27,28
18:0,1,2,3,4,5,o1,o2,o3,20,21,22,23,24,25,26,27,28
19:0,1,2,3,4,5,6,o1,o2,o3,20,21,22,23,24,25,26,27,28
20:0,1,2,3,4,5,6,7,o1,o2,o3,20,21,22,23,24,25,26,27,28
21:0,1,2,3,4,5,6,7,8,o1,o2,o3,20,21,22,23,24,25,26,27,28
22:0,1,2,3,4,5,6,7,8,9,o1,o2,o3,20,21,22,23,24,25,26,27,28
23:0,1,2,3,4,5,6,7,8,9,10,o1,o2,o3,20,21,22,23,24,25,26,27,28
1209 359400 599,599,7,8,9,10,11,12,13,14,15
4 4:5,self,1,self
6 6:5,6,7,5,6,7
20 20:1,2,3,4,5,6,7,8,9,10,1,2,3,4,5,6,7,8,9,10
0 0:
TypeError 2:1,2
TypeError 2:1,2
TypeError 2:1,2
TypeError 2:1,2
TypeError 2:1,2
2 2:1,2
TypeError 2:1,2
TypeError 2:1,2
2 2:1,2
TypeError 2:1,2
TypeError 2:1,2
TypeError 2:1,2
abcabcabcabc
4000000003 34
RangeError4294967295abc
3
set 3
4 4:1,2,undefined,4
2:1,2`
	pushesInheritedWant = `4 4:1,x,undefined,z y
TypeError 3:1,x,y
4 4:1,x,y,z
4 4:1,x,y,z
4 4:1,x,undefined,z y
TypeError 3:1,x,y
4 4:1,x,y,z
4 4:1,x,y,z
4 4:1,x,y,undefined z
4 4:1,x,y,z
TypeError 2:1,x`
)

// A push of several values does what as many of one value do, or throws before it has
// written any, in every tier and whatever collection comes between.
func TestPushOfSeveral(t *testing.T) {
	t.Parallel()
	for _, m := range arrayWalkModes {
		for heapName, checks := range cursorHeaps {
			t.Run(m.name+"/"+heapName, func(t *testing.T) {
				t.Parallel()
				cfg := m.cfg
				test := testConfig{}
				if cfg.test != nil {
					test = *cfg.test
				}
				test.heapChecks, test.heapSteps = checks.heapChecks, checks.heapSteps
				cfg.test = &test
				r := newTestRuntime(t, cfg)
				if m.set != nil {
					m.set(r)
				}
				stressRun(t, r, pushesOfSeveral+"; 0")
				rounds := 10
				if heapName == "minors" || heapName == "majors" {
					rounds = 3
				}
				same := func(call, want string) {
					t.Helper()
					got := strings.Split(stressRun(t, r, call), "\n")
					for i, w := range strings.Split(want, "\n") {
						if i >= len(got) || strings.TrimRight(got[i], " ") != w {
							t.Fatalf("%s, line %d: got\n%s\nwant\n%s", call, i, strings.Join(got, "\n"), want)
						}
					}
				}
				for range rounds {
					same("round()", pushesOfSeveralWant)
				}
				same("inherited()", pushesInheritedWant)
			})
		}
	}
}
