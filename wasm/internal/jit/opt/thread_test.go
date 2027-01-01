//go:build amd64 || arm64

package opt

import (
	"fmt"
	"strings"
	"testing"
)

// TestThreadDispatch threads a dispatch loop: every back edge sets the
// dispatch local to a constant, so after threading the loop's header is
// entered from the function's entry alone, its switch reads the parameter,
// and the cases' loop is a loop of its own, at depth 1 by loopDepths.
func TestThreadDispatch(t *testing.T) {
	m := compileWat(t, `(module (func (export "run") (param $pc i32) (param $n i32) (result i32)
  (local $a i32) (local $b i32)
  (loop $L
    (block $exit (block $c1 (block $c0
      (br_table $c0 $c1 $exit (local.get $pc)))
      ;; case 0: a loop of its own, through the dispatch.
      (local.set $a (i32.add (local.get $a) (local.get $n)))
      (local.set $n (i32.sub (local.get $n) (i32.const 1)))
      (local.set $pc (i32.const 0))
      (br_if $L (local.get $n))
      (local.set $pc (i32.const 1))
      (br $L))
      ;; case 1: swap, then out.
      (local.set $b (local.get $a))
      (local.set $a (i32.const 7))
      (local.set $pc (i32.const 2))
      (br $L)))
  (i32.sub (local.get $a) (local.get $b))))`)
	f, err := Build(m, 0)
	if err != nil {
		t.Fatal(err)
	}
	Optimize(f, func(pass string) {
		if err := Verify(f); err != nil {
			t.Fatalf("after %s: %v\n%v", pass, err, f)
		}
	})
	var sw *Block
	for _, b := range f.Blocks {
		if b.Kind == BSwitch {
			sw = b
		}
	}
	if sw == nil || sw.Control.Op != OpParam {
		t.Fatalf("the dispatch still switches on its local:\n%v", f)
	}
	for _, p := range sw.Preds {
		if p != f.Entry {
			t.Fatalf("the dispatch is entered from %v:\n%v", p, f)
		}
	}
	deep := 0
	for _, b := range f.Blocks {
		if b.Depth > 0 {
			deep++
		}
	}
	if deep == 0 {
		t.Fatalf("no block in a loop:\n%v", f)
	}
}

// TestThreadEachValueOnce threads the edges into a loop's header whose branch hangs on a
// row of values, each of which takes the one before twice: on each edge each of them is
// evaluated once, and of a header's other values none is. Of a header of more edges and
// values than edgeWork allows some edges stay.
func TestThreadEachValueOnce(t *testing.T) {
	t.Parallel()
	// loop is a loop whose header squares a local n times over and branches on the last,
	// entered from its first edge and from edges more, each of which sets the local.
	loop := func(n, edges int) string {
		var b strings.Builder
		b.WriteString(`(module (func (export "run") (param $n i32) (result i32) (local $v i32) (local $s i32) (local $x i32)
  (local.set $v (i32.const 3))
  (loop $L
    (local.set $x (i32.add (local.get $v) (i32.const -50000)))
    (local.set $x (local.get $v))
`)
		for range n {
			b.WriteString("    (local.set $x (i32.mul (local.get $x) (local.get $x)))\n")
		}
		b.WriteString(`    (if (local.get $x)
      (then (local.set $s (i32.add (local.get $s) (i32.const 1))))
      (else (local.set $s (i32.add (local.get $s) (i32.const 2)))))
    (local.set $n (i32.sub (local.get $n) (i32.const 1)))
`)
		for i := range edges {
			// An even number's squares come to 0, an odd one's do not.
			fmt.Fprintf(&b, "    (local.set $v (i32.const %d)) (br_if $L (i32.gt_s (local.get $n) (i32.const %d)))\n", i+2, 1000-i)
		}
		b.WriteString("  ) (local.get $s)))")
		return b.String()
	}
	// The third of these ends, if slowly, where a value is evaluated as often as it is
	// taken, and the test with it: the longer ones after it would not.
	for _, c := range []struct {
		n, edges int
		past     bool // what edgeWork allows
	}{{0, 1, false}, {1, 1, false}, {18, 1, false}, {64, 1, false}, {64, 5, false}, {2000, 2000, true}} {
		f, err := Build(compileWat(t, loop(c.n, c.edges)), 0)
		if err != nil {
			t.Fatal(err)
		}
		// into is how many edges enter blocks that branch on the last of the row.
		into := func() (n int) {
			for _, b := range f.Blocks {
				if b.Kind == BIf && !b.dead && len(b.Phis) != 0 && len(b.Values) >= c.n && len(b.Succs) == 2 && b.Control.Block == b {
					n += len(b.Preds)
				}
			}
			return n
		}
		// most is how much the function has where its jumps are threaded.
		most, steps, before, after := 0, 0, 0, 0
		Optimize(f, func(pass string) {
			if err := Verify(f); err != nil {
				t.Fatalf("after %s: %v\n%v", pass, err, f)
			}
			if pass == "fold" {
				most, before = f.NumValues()+int(f.nextBlock), into()
			} else if pass == "thread" {
				steps, after = f.ws.edgeSteps, into()
			}
		})
		// Whether an edge would be threaded is asked before the uses are counted, and
		// each edge again as it is; the branch may ask one value of the last.
		want := 2 * (c.n + 1) * (c.edges + 1)
		if c.past {
			want = edgeWork*most + 2*(c.edges+1)
		}
		if steps < c.n || steps > want {
			t.Fatalf("%d values, %d edges: %d evaluated, want %d to %d", c.n, c.edges, steps, c.n, want)
		}
		if before <= after || c.past && after == 0 {
			t.Fatalf("%d values, %d edges: %d enter the branch's block, and %d did", c.n, c.edges, after, before)
		}
	}
}
