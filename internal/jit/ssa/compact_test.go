package ssa

import (
	"testing"

	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
)

func TestCompactValues(t *testing.T) {
	a := &Value{ID: 7, Type: Tagged}
	b := &Value{ID: 2, Type: Tagged}
	c := &Value{ID: 11, Type: Source, Args: []*Value{a, b}}
	f := &Func{nextID: 12, Blocks: []*Block{{Values: []*Value{a, b, c}}}}
	f.origins.of = make([]int, 8)
	f.origins.of[2], f.origins.of[7] = 5, OriginScalar
	compactValues(f)
	if b.ID != 0 || a.ID != 1 || c.ID != 2 || f.NumValues() != 3 {
		t.Fatalf("IDs %d, %d, %d, bound %d", b.ID, a.ID, c.ID, f.NumValues())
	}
	if f.Blocks[0].Values[0] != a || c.Args[0] != a || c.Args[1] != b {
		t.Fatal("compaction reordered values or changed operands")
	}
	if o, ok := f.origins.Of(b); !ok || o != 5 {
		t.Fatal("slot origin lost")
	}
	if o, ok := f.origins.Of(a); !ok || o != OriginScalar {
		t.Fatal("scalar origin lost")
	}
	if _, ok := f.origins.Of(c); ok {
		t.Fatal("a value newer than the origin map gained an origin")
	}
	compactValues(f)
	if b.ID != 0 || a.ID != 1 || c.ID != 2 || f.NumValues() != 3 {
		t.Fatal("compacting dense IDs changed them")
	}
}

func TestOptimizeAfterCompaction(t *testing.T) {
	for _, src := range []string{
		`function f(n) { let s=0; for(let i=0;i<n;i++) s+=i; return s }`,
		`function f(a,b,n) { let x=a; for(let i=0;i<n;i++) { if(i&1) x=b; else x=a; } return x }`,
		`function f(o,n) { let s=0; for(let i=0;i<n;i++) { s+=o.x; o.x=i; } return s }`,
	} {
		fn := compiledFunctionForTest(t, src)
		p, err := jitcompile.LowerReg(fn.RegCode(), fn)
		if err != nil {
			t.Fatal(err)
		}
		f, err := BuildWith(p, siteFeedback{PropertySite{Shape: 0x10000}})
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			Optimize(f)
			if err := Check(f); err != nil {
				t.Fatalf("%s: %v", src, err)
			}
			if n := count(f, func(*Value) bool { return true }); n != f.NumValues() {
				t.Fatalf("%s: %d values, ID bound %d", src, n, f.NumValues())
			}
		}
	}
}

// A value's new ID is its rank among the IDs left across the bitmap's
// words: at a word's last bit and the next's first (63, 64; 127, 128), and
// past a word with no ID left (192 to 255), the blocks holding the values
// in another order than their IDs. The origins move with them, and a value
// newer than the origins gets none.
func TestCompactValuesRank(t *testing.T) {
	ids := []int{5, 63, 64, 127, 128, 300}
	vals := make([]*Value, len(ids))
	for i, id := range ids {
		vals[i] = &Value{ID: id, Type: Tagged}
	}
	f := &Func{nextID: 301, Blocks: []*Block{
		{Values: []*Value{vals[4], vals[1]}},
		{Values: []*Value{vals[5], vals[0], vals[3], vals[2]}},
	}}
	f.origins.of = make([]int, 200)
	for i := range f.origins.of {
		f.origins.of[i] = originAbsent
	}
	for _, id := range ids[:5] {
		f.origins.of[id] = 1000 + id
	}
	compactValues(f)
	if f.NumValues() != len(ids) {
		t.Fatalf("bound %d, want %d", f.NumValues(), len(ids))
	}
	for rank, v := range vals {
		if v.ID != rank {
			t.Errorf("ID %d numbered %d, want %d", ids[rank], v.ID, rank)
		}
		o, ok := f.origins.Of(v)
		if want := 1000 + ids[rank]; rank < 5 && (!ok || o != want) {
			t.Errorf("ID %d: origin %d, %v; want %d", ids[rank], o, ok, want)
		}
		if rank == 5 && ok {
			t.Errorf("ID %d, newer than the origins, has origin %d", ids[rank], o)
		}
	}
}
