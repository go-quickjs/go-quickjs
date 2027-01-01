package mir

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// TestGoCallOperands holds the word of every kind of call of Go an instruction
// makes whole (ssa.GoCall) to say how many operands the call has
// (abi.GoCallOperands), as many as the SSA gives it, whatever its number of
// arguments; a word of no such kind to say none, by a panic, so that a new
// kind is not taken for another; and goOperands to refuse any other number.
func TestGoCallOperands(t *testing.T) {
	t.Parallel()
	const n = 5
	sites := []struct {
		name string
		site ssa.CallSite
		want int
	}{
		{"function", ssa.CallSite{Argc: n}, n + 1},
		{"method", ssa.CallSite{Argc: n, Method: true}, n + 2},
		{"new", ssa.CallSite{Argc: n, New: true}, n + 1},
		{"super", ssa.CallSite{Argc: n, Super: true}, n + 1},
		{"forward", ssa.CallSite{Argc: 1, Forward: true}, 3},
		{"step", ssa.CallSite{Step: true}, 1},
		{"fill", ssa.CallSite{Step: true, Fill: true}, 1},
		{"step result", ssa.CallSite{Argc: 1, StepResult: true}, 2},
		{"fill result", ssa.CallSite{Argc: 1, StepResult: true, Fill: true}, 2},
		{"rest", ssa.CallSite{Rest: true}, 1},
		{"for of", ssa.CallSite{Argc: 1, ForOf: true}, 1},
		{"for in", ssa.CallSite{Argc: 1, ForIn: true}, 1},
		{"get", ssa.CallSite{Accessor: ssa.AccessorGet, Key: 77}, 1},
		{"set", ssa.CallSite{Accessor: ssa.AccessorSet, Key: 77, Argc: 1}, 2},
		{"typeof", ssa.CallSite{Argc: 1, TypeOf: true}, 1},
		{"instanceof", ssa.CallSite{Argc: 2, InstanceOf: true}, 2},
		{"operation", ssa.CallSite{Argc: n, Instr: 0x1234}, n},
		{"whole", ssa.CallSite{Argc: n, Whole: true}, n},
		{"compare", ssa.CallSite{Argc: 2, Whole: true, Compare: true, Operator: 3}, 2},
		{"operate", ssa.CallSite{Argc: 2, Whole: true, Operate: true, Operator: 3, Form: 1}, 2},
		{"iterator's method", ssa.CallSite{Argc: 1, Iter: abi.IterMethod}, 1},
		{"iterator opened", ssa.CallSite{Argc: 1, Iter: abi.IterOpen}, 1},
		{"iterator's return", ssa.CallSite{Argc: 1, Iter: abi.IterReturn}, 1},
		{"iterator returned", ssa.CallSite{Argc: 2, Iter: abi.IterReturned}, 2},
	}
	refused := func(f func()) (refused bool) {
		defer func() { refused = recover() != nil }()
		f()
		return false
	}
	kinds, parts := map[uint64]bool{}, map[uint64]bool{}
	for _, c := range sites {
		c.site.Go, c.site.ThisSlot = ssa.GoCall, -1
		op := goOpWord(&c.site)
		kind := op >> abi.GoOpKindShift & 0xff
		kinds[kind] = true
		if kind == abi.GoCallIter {
			parts[op>>abi.GoOpIndexShift] = true
		}
		v := &ssa.Value{IC: &ssa.InlineCache{Calls: []*ssa.CallSite{&c.site}}}
		for k := range n + 4 {
			v.Args = make([]*ssa.Value, k)
			got := 0
			// A step may have its cursor's state too, which Go is not given.
			good := k == c.want || c.site.Step && k == 2
			if bad := refused(func() { got = len(goOperands(v, op)) }); bad == good || !bad && got != c.want {
				t.Errorf("%s (word %#x) given %d operands: %d are Go's, refused %v; want %d", c.name, op, k, got, bad, c.want)
			}
		}
	}
	for kind := range uint64(256) {
		op := uint64(ssa.GoCall) | kind<<abi.GoOpKindShift | abi.IterOpen<<abi.GoOpIndexShift
		if none := refused(func() { abi.GoCallOperands(op) }); none == kinds[kind] {
			t.Errorf("kind %d: of the calls above %v, no count of its operands %v", kind, kinds[kind], none)
		}
		op = uint64(ssa.GoCall) | abi.GoCallIter<<abi.GoOpKindShift | kind<<abi.GoOpIndexShift
		if none := refused(func() { abi.GoCallOperands(op) }); none == parts[kind] {
			t.Errorf("an iterator's part %d: of the calls above %v, no count of its operands %v", kind, parts[kind], none)
		}
	}
}
