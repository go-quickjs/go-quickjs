//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// A number's conversion or a short string's sum the runtime's pool of
// strings has run out at is made again after Go fills it, its operands
// read again: where they live past the call of Go that fills the pool,
// saved and restored there (ssa.RefillsPools), not left in a register Go
// has had. Each function's
// first string, in a runtime of its own, runs the pool out, empty until
// then; an operand read from an object's property lives nowhere past the
// conversion -- o.t += a's o.t in no register of the frame at all, which
// a sum without its operands kept read back as a number's bits. The calls of Go and the stores through storeRef fill every
// register native code may keep with junk first.
func TestJITStringsRefillOperands(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
function add(o){return o.v+''}
function pre(o){return ''+o.v}
function str(o){return String(o.v)}
function method(o){return o.v.toString()}
function tmpl(o){return ` + "`${o.v}`" + `}
function prop(o){o.t+='';return o.t}
function app(o,n){let s='';for(let i=0;i<n;i++)s+=o.v;return s}
function cat(o,a,n){for(let i=0;i<n;i++)o.t+=a;return o.t}
function key(o){return 'k'+o.v}`
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			jitClobberCallsForTest(t)
			jitClobberStoresForTest(t)
			for _, fn := range []string{"add", "pre", "str", "method", "tmpl", "prop", "app", "cat", "key"} {
				r, _ := jitTierRuntimeForTest(t, 8, setup)
				for i := range 40 {
					v := 100000 + 977*i
					call, want := fmt.Sprintf("%s({v:%d})", fn, v), fmt.Sprint(v)
					switch fn {
					case "prop":
						call = fmt.Sprintf("prop({t:%d})", v)
					case "app":
						call, want = fmt.Sprintf("app({v:%d},2)", v), fmt.Sprintf("%d%d", v, v)
					case "cat":
						call, want = fmt.Sprintf("cat({t:''},'x%d',2)", i), fmt.Sprintf("x%dx%d", i, i)
					case "key":
						want = fmt.Sprint("k", v)
					}
					got, err := r.Run(compileForTest(t, call))
					if err != nil {
						t.Fatalf("%s: %v", call, err)
					}
					if r.strGo(got.String()) != want {
						t.Fatalf("run %d, %s: got %q, want %q", i, call, r.strGo(got.String()), want)
					}
				}
				r.Close()
			}
		})
	}
}
