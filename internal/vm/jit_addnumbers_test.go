//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
)

// addNumbersForms are additions whose site a string marks, each a body of a
// loop over i that leaves the sum in s, of the operands a and b: an
// addition, with a constant, made an int32, an append to a local, to a
// captured variable, to a property and to an element, one put before, and
// of elements read.
var addNumbersForms = []struct{ name, body string }{
	{"add", "s=a+b"},
	{"add constant", "s=a+1"},
	{"add int32", "s=(a+b)|0"},
	{"add constant int32", "s=(a+1)|0"},
	{"append", "s=a;s+=b"},
	{"append constant", "s=a;s+=1"},
	{"captured append", "u=a;u+=b;s=u"},
	{"property append", "o.p=a;o.p+=b;s=o.p"},
	{"element append", "e[0]=a;e[0]+=b;s=e[0]"},
	{"prepend", "s=b;s=a+s"},
	{"elements", "e[0]=a;e[1]=b;s=e[0]+e[1]"},
	{"three", "s=a+b+a"},
	{"two results", "const x=a+b,y=b+a;s=x===x?x:y"},
}

// addNumbersSetup is f, body's loop, its operands xs[i%xs.length] and
// ys[i%ys.length]; show, a value with its type, -0 told from 0; g, a loop
// whose s goes from turn to turn, y for x from turn k on; and h, body in a
// function inlined.
func addNumbersSetup(body string) string {
	return `const show=v=>typeof v+':'+(Object.is(v,-0)?'-0':typeof v==='string'&&v.length>40?v.length+v.slice(0,20)+v.slice(-20):String(v));
const nums=[0,-0,1,-1,1.5,NaN,Infinity,-Infinity,2147483647,-2147483648,4294967296,9007199254740991,5e-324,1.7976931348623157e308,-1.7976931348623157e308];
const strs=['','x','-','12345678901234567','é'],odd=[true,null,undefined],obj=[{valueOf(){return 3}},{toString(){return 'o'}}];
const f=(()=>{let u=0;const o={p:0},e=[0,0];return function f(xs,ys,n){let s,out='';for(let i=0;i<n;i++){const a=xs[i%xs.length],b=ys[i%ys.length];` + body + `;out+=show(s)+' '}return out}})();
const h=(()=>{let u=0;const o={p:0},e=[0,0];function add(a,b){let s;` + body + `;return s}return function h(xs,ys,n){let s,t=0,l=0;for(let i=0;i<n;i++){s=add(xs[i%xs.length],ys[i%ys.length]);if(typeof s==='number')t+=s===s?s%1000:7;else l+=s.length}return show(s)+t+'/'+l}})();
function g(s,x,y,k,n){for(let i=0;i<n;i++){if(i===k)x=y;s=s+x}return show(s)}
function p(s,x,y,k,n){for(let i=0;i<n;i++){if(i===k)x=y;s=x+s}return show(s)}
function q(s,x,y,k,n){for(let i=0;i<n;i++){if(i===k)s=y;s+=x}return show(s)}
function lanes(xs,ys){const c=[];for(const x of xs)for(const y of ys)c.push(show(f([x],[y],1)));return c.join()}
function sy(){try{return f([1,2,Symbol()],[1],9)}catch(e){return e.name}}`
}

// The numbers of an addition whose site met a string are added in native
// code (mir's addNumbers), and the answer is the interpreter's whatever the
// operands: NaN, -0, the infinities, sums past int32 and past the doubles,
// strings, objects and symbols among them, a number where a string was and
// the other way round in one loop and from turn to turn, entered at the
// function's start and in a running loop, across a deoptimization, in each
// tier, over the native handlers and the Go table, idle and while the
// collector marks.
func TestJITAddNumbersOfStringSites(t *testing.T) {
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
	for _, native := range []bool{true, false} {
		for _, m := range modes {
			for _, form := range addNumbersForms {
				t.Run(fmt.Sprintf("native=%v/%s/%s", native, m.name, form.name), func(t *testing.T) {
					t.Parallel()
					nativeForTest(t, native)
					if m.set != nil {
						jitTestSwitch(t, m.set)
					}
					r, run := jitTierRuntimeForTest(t, 20, addNumbersSetup(form.body))
					if m.mk != nil {
						m.mk(r)
					}
					// The string that marks the site, then numbers.
					run("f(['5'],[3],9)+h(['5'],[3],9)")
					for range 3 {
						run("f([7],[3],300)")
						run("h([7],[3],300)")
						run("f(nums,nums,nums.length*2)+f(nums,[1],nums.length)")
					}
					for range 2 {
						run("lanes(nums,nums)")
						run("lanes(nums,strs)")
						run("lanes(strs,nums)")
						run("f([1,'x',2.5,''],[2,3,'y'],96)+h([1,'x',2.5,''],[2,3,'y'],96)")
						run("lanes(odd,nums.concat(strs))+lanes(strs.concat(nums),odd)")
					}
					run("f(nums.concat(obj),[1,'z'],64)")
					run("lanes(obj,nums)+lanes(strs,obj)")
					run("sy()")
					run("f(nums,nums,nums.length)+h(nums,nums,300)")
				})
			}
			t.Run(fmt.Sprintf("native=%v/%s/carried", native, m.name), func(t *testing.T) {
				t.Parallel()
				nativeForTest(t, native)
				if m.set != nil {
					jitTestSwitch(t, m.set)
				}
				r, run := jitTierRuntimeForTest(t, 20, addNumbersSetup("s=a+b"))
				if m.mk != nil {
					m.mk(r)
				}
				for _, fn := range []string{"g", "p", "q"} {
					for range 2 {
						for _, args := range []string{
							"0,1,'a',150,200", "0,1,'a',1,60", "'',1,2,30,60", "'a',1,2.5,30,60", "2147483000,7,'x',190,200", "-0,-0,0,150,200",
							"0,1,NaN,150,200", "1e308,1e308,-1e308,3,90", "0.5,1.25,'z',199,200", "NaN,1,'n',150,200", "0,1,{valueOf(){return 2}},150,200",
							"0,1,true,150,200", "0,1,'a',9999,4000",
						} {
							run(fn + "(" + args + ")")
						}
					}
				}
			})
		}
	}
}

// Two numbers at a site that met a string call no Go, once compiled, the
// collector idle or marking, with a memory limit too.
func TestJITAddNumbersCallNoGo(t *testing.T) {
	t.Parallel()
	const n = 4000
	for _, native := range []bool{true, false} {
		for _, mode := range []string{"idle", "marking", "limit"} {
			for _, form := range addNumbersForms {
				t.Run(fmt.Sprintf("native=%v/%s/%s", native, mode, form.name), func(t *testing.T) {
					t.Parallel()
					nativeForTest(t, native)
					calls := 0
					jitTestSwitch(t, func(c *jitTestConfig) {
						c.goCallWork = func() { calls++ }
						if mode == "marking" {
							c.marking = new(uint8)
							*c.marking = 1
						}
					})
					cfg := Config{JIT: true}
					if mode == "limit" {
						cfg.MemoryLimit = 64 << 20
					}
					r := jitRuntimeForTest(t, cfg)
					r.jitCallThreshold, r.jitICThreshold = 100, 100
					call := func(src string) string {
						t.Helper()
						v, err := r.Run(compileForTest(t, src))
						return regNativeShow(r, v, err)
					}
					call(`var f=(()=>{let u=0;const o={p:0},e=[0,0];return function f(a,b,n){let s=0;for(let i=0;i<n;i++){` + form.body + `}return s}})()`)
					call("f('5',3,20)")
					for range 3 {
						call(fmt.Sprintf("f(7,3,%d)", n))
					}
					e := jitNativeForTest(t, r, "f")
					was, left, entries := calls, r.jit.interpreted, e.ssaStats.entries
					want := map[string]string{"add constant": "8", "add constant int32": "8", "append constant": "8", "three": "17"}[form.name]
					if want == "" {
						want = "10"
					}
					if got := call(fmt.Sprintf("f(7,3,%d)", n)); got != want {
						t.Fatalf("got %s, want %s", got, want)
					}
					if got := calls - was; got > n/20 {
						countErrorf(t, "%d calls of Go in %d turns of two numbers", got, n)
					}
					if r.jit.interpreted != left || e.ssaStats.entries == entries {
						countErrorf(t, "%d runs finished in the interpreter, %d entries", r.jit.interpreted-left, e.ssaStats.entries-entries)
					}
				})
			}
		}
	}
}

// What a sum of two numbers does out of line (mir's addNumbers) is in no
// loop's count, whichever loop asks for it: a loop that adds on some turns
// alone goes on counting its budget in a register (mir.CheckBudgets, which the package's tests set).
func TestJITAddNumbersKeepsTheLoopsBudget(t *testing.T) {
	t.Parallel()
	if !jitSSABackend || !regNativeDefault {
		t.Skip("no SSA backend or no native handlers")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			regs := 0
			jitTestSwitch(t, func(c *jitTestConfig) {
				c.noBudgetRegs = switchOff
				if marking {
					c.marking = new(uint8)
					*c.marking = 1
				}
				c.codeHook = func(fn JITFunction, _ []byte, code *mir.Code) {
					if fn.Name == "f" {
						regs = code.RegBudgets
					}
				}
			})
			r := jitRuntimeForTest(t, Config{JIT: true})
			call := func(src string) string {
				t.Helper()
				v, err := r.Run(compileForTest(t, src))
				return regNativeShow(r, v, err)
			}
			call(`function f(a,b,n){let s=0,t=0;for(let i=0;i<n;i++){if((i&3)==1)s=a+b;t=(t+i)|0}return s+t}`)
			call("f('5',3,20)")
			for range 3 {
				call("f(7,3,20000)")
			}
			jitNativeForTest(t, r, "f")
			if got := call("f(7,3,20000)"); got != "199990010" {
				t.Errorf("got %s, want 199990010", got)
			}
			if got := call("f('7',3,20)"); got != "73190" {
				t.Errorf("got %s, want 73190", got)
			}
			if regs == 0 {
				t.Error("the loop counts its budget in memory, want in a register")
			}
		})
	}
}

// A loop that adds two numbers over a string its cell held, its budget in a
// register, stops at the back edge a stop falls due at: after the turn the
// interpreter stops after, and the same loop with its budget in memory,
// whatever the budget had left.
func TestJITAddNumbersStopsAtTheInterpretersTurn(t *testing.T) {
	t.Parallel()
	if !jitSSABackend || !regNativeDefault {
		t.Skip("no SSA backend or no native handlers")
	}
	const src = `const o={i:0},e=['5',7];function f(a,n){let s=0;for(let i=0;i<n;i++){o.i=i;if((i&3)>1)s=a[i&1]+3}return s}`
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	// The turn r stops f after, left back edges due.
	stop := func(t *testing.T, r *Runtime, left int) string {
		t.Helper()
		set, run, turn := compileForTest(t, "o.i=-1"), compileForTest(t, "f(e,1e6)"), compileForTest(t, "o.i")
		if _, err := r.Run(set); err != nil {
			t.Fatal(err)
		}
		r.SetContext(stopped)
		r.backEdges, r.interruptCounter = left, interruptCheckInterval
		_, err := r.Run(run)
		r.SetContext(context.Background())
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("%d back edges left: %v", left, err)
		}
		v, err := r.Run(turn)
		return regNativeShow(r, v, err)
	}
	for _, marking := range []bool{false, true} {
		for _, register := range []bool{false, true} {
			t.Run(fmt.Sprintf("marking=%v/register=%v", marking, register), func(t *testing.T) {
				t.Parallel()
				regs := 0
				jitTestSwitch(t, func(c *jitTestConfig) {
					c.noBudgetRegs, c.noC2 = switchOn, switchOn
					if register {
						c.noBudgetRegs = switchOff
					}
					if marking {
						c.marking = new(uint8)
						*c.marking = 1
					}
					c.codeHook = func(fn JITFunction, _ []byte, code *mir.Code) {
						if fn.Name == "f" {
							regs = code.RegBudgets
						}
					}
				})
				interpreter, r := newTestRuntime(t, Config{}), newTestRuntime(t, Config{JIT: true})
				r.SetJITBackground(false)
				for _, rt := range []*Runtime{interpreter, r} {
					for _, src := range []string{src, "f(e,20001)", "f(e,20001)", "f(e,20001)", "f(e,20001)"} {
						if _, err := rt.Run(compileForTest(t, src)); err != nil {
							t.Fatal(err)
						}
					}
				}
				e := jitNativeForTest(t, r, "f")
				if (regs != 0) != register {
					t.Fatalf("%d loops count in a register, want some %v", regs, register)
				}
				for _, left := range []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 100, 1023, 1024, 1535, 1536} {
					want, entries := stop(t, interpreter, left), e.ssaStats.entries
					got := stop(t, r, left)
					if got != want {
						countErrorf(t, "%d back edges left: stopped after turn %s, the interpreter after %s", left, got, want)
					}
					if n, err := strconv.Atoi(want); err != nil || n >= left {
						t.Errorf("%d back edges left: the interpreter stopped after turn %s", left, want)
					}
					// One back edge left is spent before the loop's code is
					// entered.
					if left > 2 && e.ssaStats.entries == entries {
						countErrorf(t, "%d back edges left: the interpreter ran it", left)
					}
				}
			})
		}
	}
}

// A sum of two numbers keeps every register that holds a value across it --
// the loop's budget, integers and doubles, more of each than there are
// registers -- where its cell held a string, the collector marking or not.
func TestJITAddNumbersKeepsRegisters(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var b strings.Builder
	const ints, floats = 24, 34
	b.WriteString("const e=['5',7,'z',2.5];function f(a,n){let s=0,q='';")
	for i := range ints {
		fmt.Fprintf(&b, "let k%d=%d;", i, i+1)
	}
	for i := range floats {
		fmt.Fprintf(&b, "let d%d=%d.5;", i, i)
	}
	b.WriteString("for(let i=0;i<n;i++){if((i&7)>5){s=a[i&1]+3;if(typeof s!=='number'||s!==10)q=s}")
	for i := range ints {
		fmt.Fprintf(&b, "k%d=(k%d+i)^%d;", i, i, i)
	}
	for i := range floats {
		fmt.Fprintf(&b, "d%d=d%d*0.5+%d;", i, i, i)
	}
	b.WriteString("}return [s,q")
	for i := range ints {
		fmt.Fprintf(&b, ",k%d", i)
	}
	for i := range floats {
		fmt.Fprintf(&b, ",d%d", i)
	}
	b.WriteString("].join()}")
	for _, marking := range []bool{false, true} {
		for _, budget := range []uint16{0, 7} {
			t.Run(fmt.Sprintf("marking=%v/budget=%d", marking, budget), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitTestSwitch(t, func(c *jitTestConfig) { c.marking = new(uint8); *c.marking = 1 })
				}
				r, run := jitTierRuntimeForTest(t, 20, b.String())
				if budget != 0 {
					r.jitStress = jitStressConfig{threshold: true, budget: budget}
				}
				for range 4 {
					run("f(e,2000)+f(e,2001)+f([1,2],2000)+f(['a','b'],2003)+f(e,1999)")
				}
				if e := jitNativeForTest(t, r, "f"); e.ssaStats.entries == 0 {
					t.Error("f never ran natively")
				}
			})
		}
	}
}
