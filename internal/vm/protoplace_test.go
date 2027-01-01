package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// An object whose prototype is taken from it is registered with none: what its
// layout noted of the old one is not kept by anybody, and the object made where
// that one was is another, whose list of users does not have it. Given the new
// object as its prototype, it was taken for registered with it, and a read
// through it went on finding what the prototype had no longer.
func TestPrototypeMadeWhereTheOldOneWas(t *testing.T) {
	t.Parallel()
	for _, verify := range []bool{false, true} { // verify: askProtoNoted at each collection
		t.Run(fmt.Sprintf("verify=%v", verify), func(t *testing.T) {
			t.Parallel()
			prototypeMadeWhereTheOldOneWas(t, verify)
		})
	}
}

func prototypeMadeWhereTheOldOneWas(t *testing.T, verify bool) {
	checks := heapChecksDefault
	checks.VerifyHeap = checks.VerifyHeap || verify
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &checks}})
	defer r.Close()
	run := func(src string) string {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		if !v.IsString() {
			return ""
		}
		return r.strGo(v.String())
	}
	// Objects of two sizes by turns, so that some begin where a line does, as the
	// first object made there again will.
	const sites, hide = 200, 0x5a5a5a5a
	run(`
		var protos = [], sites = []
		for (var i = 0; i < 200; i++) { protos.push({foo: 1, u: 1}); ({j: 1}) }
		var reads = [` + strings.Repeat("function (o) { return o.foo },", sites) + `]
		function site(proto, read) {
			class Q {}
			class B extends Q {}
			class A extends B {}
			Object.setPrototypeOf(Q.prototype, proto)
			var x = new A
			for (var i = 0; i < 5; i++) read(x)
			Object.setPrototypeOf(Q.prototype, null)
			return {q: Q.prototype, x, read}
		}`)
	// By place, hidden from the scan of the stack.
	was := map[Object]int{}
	for i, v := range r.objElems(globalObject(r, "protos")) {
		was[v.Object()^hide] = i
	}
	run(`for (var i = 0; i < protos.length; i++) sites.push(site(protos[i], reads[i])); protos = null`)
	r.heap.CollectMajor()
	r.heap.CollectMajor()
	for at := range was {
		if r.heap.IsReached(heap.Ref(at ^ hide)) {
			delete(was, at)
		}
	}
	again := 0
	run(`var made = []; for (var i = 0; i < 20000; i++) made.push({foo: 2, w: 1})`)
	for i, v := range r.objElems(globalObject(r, "made")) {
		at, ok := was[v.Object()^hide]
		if !ok {
			continue
		}
		again++
		if got := run(fmt.Sprintf(`(function (proto, s) {
			Object.setPrototypeOf(s.q, proto)
			for (var i = 0; i < 5; i++) s.read(s.x)
			var out = s.read(s.x) + ','
			delete proto.foo
			out += s.read(s.x) + ','
			proto.foo = 3
			return out + s.read(s.x)
		})(made[%d], sites[%d])`, i, at)); got != "2,undefined,3" {
			t.Fatalf("site %d reads %s, not 2, undefined and 3", at, got)
		}
	}
	t.Logf("%d of %d places had an object again", again, len(was))
	if again == 0 {
		t.Fatal("no place had an object again")
	}
}

// An object given two prototypes by turns is registered with each again at every
// turn. What a prototype lists as registered with it stays short: it is looked
// through as it fills, and an object is on it once then.
func TestPrototypesByTurnsListAnObjectOnce(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		class Q {}
		class B extends Q {}
		class A extends B {}
		var one = {foo: 1}, two = {foo: 2}, q = Q.prototype, x = new A, sum = 0
		function read(o) { return o.foo }
		for (var i = 0; i < 10000; i++) {
			Object.setPrototypeOf(q, one)
			sum += read(x)
			Object.setPrototypeOf(q, null)
			Object.setPrototypeOf(q, two)
			sum += read(x)
		}
		sum`))
	if err != nil || v.Number() != 30000 {
		t.Fatalf("the reads sum to %v, %v", v, err)
	}
	for _, name := range []string{"one", "two"} {
		info := infoOf[struct{}](r.objShape(globalObject(r, name)))
		if info == nil || len(info.users) == 0 {
			t.Fatalf("%s has no object registered with it: the test asks nothing", name)
		}
		if n := len(info.users); n > 64 {
			t.Errorf("%s lists %d objects registered with it, of one", name, n)
		}
	}
}
