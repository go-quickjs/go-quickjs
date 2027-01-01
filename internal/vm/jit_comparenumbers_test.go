//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// compareNumbersForms are comparisons whose site a value that is no number
// marks, each a body of a loop over i that adds to s, of the operands a and
// b: as a value and as a branch, of two variables and with a constant on
// either side, negated, joined, and of elements and properties read.
var compareNumbersForms = []struct{ name, body string }{
	{"less, value", "s+=(a<b)*1"},
	{"at most, value", "s+=(a<=b)*1"},
	{"more, value", "s+=(a>b)*1"},
	{"at least, value", "s+=(a>=b)*1"},
	{"less, branch", "if(a<b)s++"},
	{"at most, branch", "if(a<=b)s++;else s+=2"},
	{"more, branch", "if(a>b)s++"},
	{"at least, branch", "if(!(a>=b))s++"},
	{"constant, value", "s+=(a<2)*1"},
	{"constant, branch", "if(a>=2)s++"},
	{"constant on the left", "if(2>a)s++"},
	{"negated", "s+=(!(a<b))*1"},
	{"joined", "if(a<b&&b<=a||a>3)s++"},
	{"itself", "if(a<=a)s++"},
	{"elements", "e[0]=a;e[1]=b;if(e[0]<e[1])s++"},
	{"properties", "o.p=a;o.q=b;s+=(o.p>o.q)*1"},
	{"chosen", "s+=a<b?a<0?1:2:3"},
}

// Two numbers at a comparison that met another kind of value are compared
// in native code (the ssa package's numbersFirst), and the answer is the
// interpreter's whatever the operands: NaN, -0 and the infinities, strings,
// BigInts against numbers and against BigInts, objects, null, undefined and
// symbols among them, a number where another kind was and the other way
// round in one loop, entered at the function's start and in a running loop,
// across a deoptimization, in each tier, over the native handlers and the Go
// table, idle and while the collector marks. What a conversion runs, it runs
// as often and in the same order.
func TestJITCompareNumbersAfterOtherKinds(t *testing.T) {
	t.Parallel()
	modes := []struct {
		name string
		set  func(*jitTestConfig)
		mk   func(*Runtime)
	}{
		{"optimizing", nil, nil},
		{"marking", func(c *jitTestConfig) { c.marking = new(uint8); *c.marking = 1 }, nil},
		{"entered in the loop", func(c *jitTestConfig) { c.osrAtCompile = true }, nil},
		{"baseline", func(c *jitTestConfig) { c.baselineTier, c.baselineOnly, c.baselineFirst = true, true, true }, nil},
		{"stress", nil, func(r *Runtime) { r.jitStress = jitStressConfig{threshold: true, budget: 3, deopt: 7} }},
	}
	met := []struct{ name, value string }{
		{"string", "'5'"}, {"object", "obj"}, {"null", "null"}, {"BigInt", "5n"}, {"numbers alone", "5"},
	}
	for _, native := range []bool{true, false} {
		for _, m := range modes {
			for _, form := range compareNumbersForms {
				t.Run(fmt.Sprintf("native=%v/%s/%s", native, m.name, form.name), func(t *testing.T) {
					t.Parallel()
					nativeForTest(t, native)
					if m.set != nil {
						jitTestSwitch(t, m.set)
					}
					for _, first := range met {
						r, run := jitTierRuntimeForTest(t, 20, `let ran='';
const obj={valueOf(){ran+='v';return 4}},shown={toString(){ran+='t';return '6'}};
const nums=[0,-0,1,-1,2,1.5,NaN,Infinity,-Infinity,2147483647,-2147483648,9007199254740991,5e-324];
const bigs=[0n,5n,-7n,2n**70n,-(2n**70n)],others=['','3','x',null,undefined,true,false];
const f=(()=>{const o={p:0,q:0},e=[0,0];return function f(xs,ys,n){let s=0;for(let i=0;i<n;i++){const a=xs[i%xs.length],b=ys[i%ys.length];`+form.body+`}return s}})();
function lanes(xs,ys){const c=[];for(const x of xs)for(const y of ys)c.push(f([x],[y],1));return c.join()+ran}
function late(x,y){const xs=Array(90).fill(3),ys=Array(90).fill(4);xs[71]=x;ys[83]=y;return f(xs,ys,90)+ran}
function sym(x,y){try{return f(x,y,9)}catch(e){return e.name+ran}}`)
						if m.mk != nil {
							m.mk(r)
						}
						run("f([" + first.value + "],[3],9)")
						if first.name == "BigInt" {
							run("f([5n],[3n],9)")
						}
						for range 3 {
							run("f([7],[3],300)")
							run("f(nums,nums,nums.length*2)")
						}
						for range 2 {
							run("lanes(nums,nums)")
							run("lanes(nums,bigs)")
							run("lanes(bigs,nums)")
							run("lanes(bigs,bigs)")
							run("lanes(others,nums)+lanes(nums,others)")
							run("lanes([obj,shown],nums)+lanes(nums,[obj,shown])+lanes([obj],[shown])")
							run("f([1,'x',2.5,5n,NaN],[2,3,'y'],96)")
							for _, v := range []string{"3n", "'3'", "NaN", "obj", "null"} {
								run("late(3," + v + ")+late(" + v + ",4)+late(" + v + "," + v + ")")
							}
						}
						run("sym([1,2,Symbol()],[1])+sym([1],[1,2,Symbol()])+sym([obj,Symbol()],[Symbol(),obj])")
						run("f([7],[3],300)+f(nums,nums,nums.length)")
					}
				})
			}
		}
	}
}

// Two numbers at a comparison that met another kind of value call no Go and
// leave no code, a NaN every tenth turn among them, the collector idle or
// marking: whether the value came before the code was compiled, after it, or
// in another runtime that runs the same code, whose BigInt marks that code.
func TestJITCompareNumbersCallNoGo(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// Fewer turns than the back edges left, set below: the loop's poll
	// calls no Go either.
	const n, left = 4000, 1 << 20
	forms := []struct{ name, body, want string }{
		{"less, value", "if((a<b)===true)s++", "3600"},
		{"less, branch", "if(a<b)s++", "3600"},
		{"at least, branch", "if(a>=b)s++", "0"},
		{"negated, branch", "if(!(a>=b))s++", "4000"},
		{"constant, value", "if((a<5)===true)s++", "3600"},
		{"constant, branch", "if(a<=5)s++", "3600"},
	}
	for _, marking := range []bool{false, true} {
		for _, met := range []struct{ name, value string }{{"string", "'2'"}, {"object", "{valueOf(){return 2}}"}, {"null", "null"}, {"BigInt", "2n"}, {"BigInts", "2n"}} {
			for _, when := range []string{"before", "after", "elsewhere"} {
				for _, form := range forms {
					t.Run(fmt.Sprintf("marking=%v/%s/%s/%s", marking, met.name, when, form.name), func(t *testing.T) {
						t.Parallel()
						calls := 0
						jitTestSwitch(t, func(c *jitTestConfig) {
							c.goCallWork = func() { calls++ }
							if marking {
								c.marking = new(uint8)
								*c.marking = 1
							}
						})
						setup := compileForTest(t, `function f(a0,b,n){let s=0;for(let i=0;i<n;i++){const a=i%10?a0:NaN;`+form.body+`}return s}`)
						meet := "f(" + met.value + ",3,20)"
						if met.name == "BigInts" {
							meet = "f(2n,3n,20)"
						}
						if when == "elsewhere" {
							other := newTestRuntime(t, Config{JIT: true})
							for _, fn := range []string{"", meet} {
								p := setup
								if fn != "" {
									p = compileForTest(t, fn)
								}
								if _, err := other.Run(p); err != nil {
									t.Fatal(err)
								}
							}
						}
						r := jitRuntimeForTest(t, Config{JIT: true})
						r.SetJITBackground(false)
						r.jitCallThreshold, r.jitICThreshold = 100, 100
						if _, err := r.Run(setup); err != nil {
							t.Fatal(err)
						}
						call := func(src string) string {
							t.Helper()
							v, err := r.Run(compileForTest(t, src))
							return regNativeShow(r, v, err)
						}
						numbers := fmt.Sprintf("f(2,3,%d)", n)
						if when == "after" {
							for range 3 {
								call(numbers)
							}
							jitNativeForTest(t, r, "f")
						}
						if when != "elsewhere" {
							call(meet)
						}
						for range 6 {
							call(numbers)
						}
						e := jitNativeForTest(t, r, "f")
						r.backEdges, r.interruptCounter = left, left
						was, ran, entries := calls, r.jit.interpreted, e.ssaStats.entries
						if got := call(numbers); got != form.want {
							t.Fatalf("got %s, want %s", got, form.want)
						}
						if got := calls - was; got != 0 {
							countErrorf(t, "%d calls of Go in %d turns of two numbers", got, n)
						}
						if now := jitNativeForTest(t, r, "f"); now != e {
							t.Error("the function was compiled again")
						}
						if r.jit.interpreted != ran || e.ssaStats.entries == entries {
							t.Errorf("%d runs finished in the interpreter, %d entries", r.jit.interpreted-ran, e.ssaStats.entries-entries)
						}
					})
				}
			}
		}
	}
}
