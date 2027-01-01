package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// TestPolyProtoMissesGiveUp reads a prototype's property at a site that
// meets an object made on a fresh prototype each turn, which no entry of
// the site's holds (fillPropCache's objPolyProto): after its first entry,
// each miss Go answers counts as a fill, and the site gives up
// (maxCacheFills) rather than keep its first entry for good -- by the
// native handlers and by the Go table.
func TestPolyProtoMissesGiveUp(t *testing.T) {
	t.Parallel()
	src := `function f(n) { var j, s = 0, o; for (j = 0; j < n; j++) { o = Object.create({ x: j }); s += o.x; } return s }
	String(f(100))`
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprint("native=", native), func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, nativeConfig(native))
			defer r.Close()
			v, err := r.Run(compileForTest(t, src))
			if err != nil || r.strGo(v.String()) != "4950" {
				t.Fatalf("= %v, %v", v, err)
			}
			fn, _ := r.GetProp(Obj(r.Global()), r.Intern("f"))
			cl := r.objFn(fn.Object()).closure
			site := -1
			for _, w := range r.regOf(cl).rc.Code {
				if w.Op() == bytecode.RGetProp || w.Op() == bytecode.RGetPropNext {
					site = int(w.C())
				}
			}
			if site < 0 {
				t.Fatal("no get_prop in f")
			}
			if n := cl.ic[site].fills; n < maxCacheFills {
				countErrorf(t, "the site's fills after 100 misses: %d, want %d (given up)", n, maxCacheFills)
			}
		})
	}
}
