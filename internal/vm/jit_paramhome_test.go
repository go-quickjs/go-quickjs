//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// regParamHomeSrc's hot carries four sums through a loop and reads a
// property of each of its ten parameters once after it, so that the allocation spills the
// parameters, each read from its own slot where it is used (mir's
// homeParams): its slot holds it for the whole run. given is hot but for
// a parameter it assigns, whose slot does not: none of its parameters may
// be read so. The other controls are functions whose parameters' slots do
// not hold them either -- a sloppy function that
// writes its parameter through its mapped arguments object, one that
// assigns its parameter, one whose closure assigns it, a direct eval and
// a with statement that assign it by name -- each with the same pressure,
// which must answer as the interpreter does, its parameter's value the
// one written.
const regParamHomeSrc = `
function hot(a, b, c, d, e, g, h, k, l, m, n) {
	"use strict";
	let s0 = 0, s1 = 0, s2 = 0, s3 = 0;
	for (let i = 0; i < n; i++) { s0 = (s0 + i) | 0; s1 = (s1 + s0) | 0; s2 = (s2 ^ s1) | 0; s3 = (s3 + s2) | 0 }
	return (a.v + b.v + c.v + d.v + e.v + g.v + h.v + k.v + l.v + m.v + s0 + s1 + s2 + s3) | 0;
}
function given(a, b, c, d, e, g, h, k, l, m, n) {
	"use strict";
	let s0 = 0, s1 = 0, s2 = 0, s3 = 0;
	for (let i = 0; i < n; i++) { s0 = (s0 + i) | 0; s1 = (s1 + s0) | 0; s2 = (s2 ^ s1) | 0; s3 = (s3 + s2) | 0 }
	if (n % 2 === 0) a = os[2];
	return (a.v + b.v + c.v + d.v + e.v + g.v + h.v + k.v + l.v + m.v + s0 + s1 + s2 + s3) | 0;
}
function mapped(a, b, c, d, n) {
	let s0 = 0, s1 = 0, s2 = 0, s3 = 0;
	for (let i = 0; i < n; i++) { s0 = (s0 + i) | 0; s1 = (s1 + s0) | 0; s2 = (s2 ^ s1) | 0; s3 = (s3 + s2) | 0 }
	arguments[0] = 7;
	if (n % 3 === 0) arguments[2] = 11;
	return ((a | 0) + (b | 0) + (c | 0) + (d | 0) + s0 + s1 + s2 + s3) | 0;
}
function assigns(a, b, c, d, n) {
	"use strict";
	let s0 = 0, s1 = 0, s2 = 0, s3 = 0;
	for (let i = 0; i < n; i++) { s0 = (s0 + i) | 0; s1 = (s1 + s0) | 0; s2 = (s2 ^ s1) | 0; s3 = (s3 + s2) | 0 }
	if (n % 2 === 0) a = a + 5;
	return ((a | 0) + (b | 0) + (c | 0) + (d | 0) + s0 + s1 + s2 + s3) | 0;
}
function captured(a, b, c, d, n) {
	"use strict";
	const set = () => { a = 13 };
	let s0 = 0, s1 = 0, s2 = 0, s3 = 0;
	for (let i = 0; i < n; i++) { s0 = (s0 + i) | 0; s1 = (s1 + s0) | 0; s2 = (s2 ^ s1) | 0; s3 = (s3 + s2) | 0 }
	if (n % 2 === 1) set();
	return ((a | 0) + (b | 0) + (c | 0) + (d | 0) + s0 + s1 + s2 + s3) | 0;
}
function evals(a, b, c, d, n) {
	let s0 = 0, s1 = 0, s2 = 0, s3 = 0;
	for (let i = 0; i < n; i++) { s0 = (s0 + i) | 0; s1 = (s1 + s0) | 0; s2 = (s2 ^ s1) | 0; s3 = (s3 + s2) | 0 }
	eval("a = 17");
	return ((a | 0) + (b | 0) + (c | 0) + (d | 0) + s0 + s1 + s2 + s3) | 0;
}
function withs(o, a, b, c, d, n) {
	let s0 = 0, s1 = 0, s2 = 0, s3 = 0;
	for (let i = 0; i < n; i++) { s0 = (s0 + i) | 0; s1 = (s1 + s0) | 0; s2 = (s2 ^ s1) | 0; s3 = (s3 + s2) | 0 }
	with (o) { a = 19 }
	return ((a | 0) + (b | 0) + (c | 0) + (d | 0) + s0 + s1 + s2 + s3) | 0;
}
var os = [{ v: 1 }, { v: 2 }, { v: 3 }];
function main(n) {
	var s = 0;
	for (var j = 0; j < n; j++) {
		s = (s + hot(os[j % 3], os[1], os[2], os[0], os[1], os[2], os[0], os[1], os[2], os[0], j % 50) + mapped(j, 1, 2, 3, j % 50) + assigns(j, 1, 2, 3, j % 50)) | 0;
		s = (s + given(os[j % 3], os[1], os[2], os[0], os[1], os[2], os[0], os[1], os[2], os[0], j % 50)) | 0;
		s = (s + captured(j, 1, 2, 3, j % 50) + evals(j, 1, 2, 3, j % 50) + withs({}, j, 1, 2, 3, j % 50)) | 0;
	}
	return s;
}
`

// TestJITRegParamHome runs regParamHomeSrc's main natively and in a
// runtime with no JIT and compares them: hot's spilled parameters are
// read from their own slots, and every function's answer is the
// interpreter's. given's are read from their slots nowhere.
func TestJITRegParamHome(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			// hot's and given's last compiles: their parameters' loads that
			// operands read, and where each is.
			params, locs := map[string][]*ssa.Value{}, map[string]string{}
			homed, spilled := map[string]int{}, map[string]int{}
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
					if fn.Name != "hot" && fn.Name != "given" {
						return
					}
					params[fn.Name] = nil
					read := map[*ssa.Value]bool{}
					for _, b := range f.Blocks {
						for _, v := range b.Values {
							for _, a := range v.Args {
								read[a] = true
							}
						}
					}
					for _, b := range f.Blocks {
						for _, v := range b.Values {
							if v.Op == ssa.OpLoadSlot && v.Aux >= 2 && v.Aux < f.Params && read[v] {
								params[fn.Name] = append(params[fn.Name], v)
							}
						}
					}
				}
				jc.codeHook = func(f JITFunction, _ []byte, code *mir.Code) {
					if f.Name != "hot" && f.Name != "given" {
						return
					}
					l := " " + code.Locations()
					for _, v := range params[f.Name] {
						switch {
						case strings.Contains(l, fmt.Sprintf(" %v:lazy", v)):
							homed[f.Name]++
						case strings.Contains(l, fmt.Sprintf(" %v:spill", v)):
							spilled[f.Name]++
						}
					}
					locs[f.Name] = l
				}
			})
			rts := regNativeRuntimes(t, regParamHomeSrc)
			for _, r := range rts {
				r.SetEvaluator(captureEvaluator)
			}
			rts[0].SetJITWarmUp(1, 1)
			for range 8 {
				var got [2]string
				for i, r := range rts {
					fn, _ := r.GetProp(Obj(r.Global()), r.Intern("main"))
					v, err := r.Call(fn, Undefined, []Value{Float(200)})
					if err != nil {
						t.Fatalf("main: %v; want an answer", err)
					}
					got[i] = regNativeShow(r, v, err)
				}
				if got[0] != got[1] {
					t.Fatalf("main: with the JIT %q, without %q", got[0], got[1])
				}
			}
			// The ten objects' loads, which the loop's sums take the
			// registers from: none in a spill slot -- on amd64, seven or
			// more read from their slots; arm64's registers hold them.
			if spilled["hot"] != 0 || runtime.GOARCH == "amd64" && homed["hot"] < 7 {
				t.Errorf("hot's %d parameters: %d spilled, %d read from their slots: %s", len(params["hot"]), spilled["hot"], homed["hot"], locs["hot"])
			}
			// given's assigned parameter's slot is another value's once it
			// is assigned.
			if len(params["given"]) == 0 || homed["given"] != 0 {
				t.Errorf("given's %d parameters: %d read from their slots, want none: %s", len(params["given"]), homed["given"], locs["given"])
			}
		})
	}
}
