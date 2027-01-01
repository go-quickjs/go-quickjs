package vm

import "testing"

// forInNoKeysSetup's loops walk objects with no key to hand out -- an empty
// object, one whose only key is not enumerable, an empty array, a record
// of index keys emptied, a dictionary emptied, one of no prototype, null,
// an empty string -- each loop's cursor then taken by the next loop, which
// walks keys: a cursor of no keys reads no atom (forInState.keyAtoms),
// and the one after it reads its own.
const forInNoKeysSetup = `
function count(x) { var c = 0; for (var k in x) c++; return c }
function keys(x) { var s = ''; for (var k in x) s += k; return s }
var empty = {}, nonEnum = Object.defineProperty({}, 'h', { value: 1 }), arr = []
var rec = { 3: 1 }; delete rec[3]
var dict = {}; for (var i = 0; i < 40; i++) dict['k' + i] = i; for (var i = 0; i < 40; i++) delete dict['k' + i]
var bare = Object.create(null)
function run() {
	return [count(empty), count(nonEnum), count(arr), count(rec), count(dict), count(bare), count(null), count(''),
		keys({ a: 1, b: 2 }), count(empty), keys([7, 8]), count({}), keys({ 2: 1, x: 1 }), count(rec), keys(rec)].join(',')
}
`

// forInNoKeysWant is run()'s answer, Node's (v26.10.0).
const forInNoKeysWant = "0,0,0,0,0,0,0,0,ab,0,01,0,2x,0,"

// TestForInNoKeys runs forInNoKeysSetup's loops many times.
func TestForInNoKeys(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, forInNoKeysSetup+"; var res; for (var i = 0; i < 300; i++) res = run(); res"))
	if err != nil || r.strGo(v.String()) != forInNoKeysWant {
		t.Fatalf("run() = %v, %v; want %s", v, err, forInNoKeysWant)
	}
}
