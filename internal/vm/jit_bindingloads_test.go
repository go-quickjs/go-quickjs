//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
)

// jitLoopHeader is a listing's line of a loop's header block.
var jitLoopHeader = regexp.MustCompile(`^(b\d+) \(pc -?\d+\).* loop( |$)`)

// jitLoopLoadCells is, of each loop in a function's listing (ssa.Func's
// String), how many loads of a cell its blocks make: those from its
// header's to the last that branches back to it, the blocks being in
// reverse post-order.
func jitLoopLoadCells(listing string) []int {
	lines := strings.Split(listing, "\n")
	var loops []int
	for i, l := range lines {
		m := jitLoopHeader.FindStringSubmatch(strings.TrimSpace(l))
		if m == nil {
			continue
		}
		latch := i
		for j := i; j < len(lines); j++ {
			t := strings.Fields(lines[j])
			if len(t) > 0 && (t[0] == "goto" || t[0] == "if") && slices.Contains(t[1:], m[1]) {
				latch = j
			}
		}
		n := 0
		for _, x := range lines[i : latch+1] {
			if strings.Contains(x, "= loadcell ") {
				n++
			}
		}
		loops = append(loops, n)
	}
	return loops
}

// jitUnboxedBoxes is how many of a listing's values unbox, or take the
// number of, a value that boxes a number (ssa.OpBoxF64).
func jitUnboxedBoxes(listing string) int {
	boxes := map[string]bool{}
	n := 0
	for _, l := range strings.Split(listing, "\n") {
		t := strings.Fields(l)
		if len(t) < 5 || t[1] != "=" {
			continue
		}
		if t[2] == "boxf" {
			boxes[t[0]] = true
		}
		if (t[2] == "unbox" || t[2] == "numberf") && boxes[t[4]] {
			n++
		}
	}
	return n
}

// jitOSRListing is, of a function's listings, the code compiled for a
// frame waiting at a loop: the one with no entry at the function's start.
func jitOSRListing(listings []string) (string, bool) {
	for _, l := range listings {
		if !strings.Contains(l, "entry pc 0 ") {
			return l, true
		}
	}
	return "", false
}

// jitBindingsSrc's functions are each called once, a loop's frame going on
// in the code compiled for it apart (OSR), which inlines the closures it
// calls behind the check that each is the one it was compiled for, reading
// the bindings they capture from their cells (ssa.OpUpvalueCell's Aux 2).
const jitBindingsSrc = `var res
function four(n) {
	function f(a) { sum++ }
	var j, sum = 0
	for (j = 0; j < n; j++) { f(j); f(j); f(j); f(j) }
	res = sum
	return n * 4
}
function called() {
	var x = 0
	var f = function () { return x }
	function bump() { try { x += 100 } catch (e) {} }
	return function viaBump(n) { var s = 0; for (var j = 0; j < n; j++) { s += f() + f(); bump(); s += f() + f() } return s }
}
var throughBump = called()
function mapped(p) {
	var args = arguments
	var f = function () { return p }
	function put(v) { try { args[0] = v } catch (e) {} }
	return function viaPut(n) { var s = 0; for (var j = 0; j < n; j++) { s += f() + f(); put(j); s += f() + f() } return s }
}
var throughCall = mapped(0)
function mappedHere(p) {
	var args = arguments
	var f = function () { return p }
	return function viaArgs(n) { var s = 0; for (var j = 0; j < n; j++) { s += f() + f(); args[0] = j; s += f() + f() } return s }
}
var inPlace = mappedHere(0)
function suspends() {
	let x = 0
	const rd = () => x
	async function reader(n) { let s = 0; for (let j = 0; j < n; j++) { s += rd() + rd(); await null; s += rd() + rd() } return s }
	async function writer(n) { for (let j = 0; j < 2 * n; j++) { x = j; await null } }
	return function (n) { reader(n).then(v => { res = v }); writer(n) }
}
var interleaved = suspends()
function yields() {
	let x = 0
	const rd = () => x
	function* gen(n) { for (let j = 0; j < n; j++) { const a = rd() + rd(); yield a; const b = rd() + rd(); yield b } }
	return function (n) { var s = 0, k = 0; for (const v of gen(n)) { s += v; x = ++k } return s }
}
var resumed = yields()
function numbers(n) {
	function ga() { a = (a + 3) | 0; return a }
	function gb() { b = b * 0.5 - 0.25; return b }
	function gc() { c = -c; return c }
	var j, a = 0, b = 1, c = 0, s = 0, z = 0
	for (j = 0; j < n; j++) { s += ga() + gb(); if (1 / gc() < 0) z++ }
	return s + z
}`

// A captured binding's value is what its cell's load read or a write to it
// stored (ssa's knownFacts), until a write to any captured binding's cell,
// a call or an entry. four's code for its loop, which inlines f four times
// a turn, carries the sum in a double phi from its incoming stores. A
// call that writes the binding (bump, kept from the inliner by its try
// statement) is read past again, as is one
// that writes a sloppy function's parameter through its mapped arguments
// object (put); a write of it in place (viaArgs') native code makes only
// after an exit, its element stores taking no mapped arguments object. An
// await that suspends resumes at an entry, which knows nothing, the writer
// having run between (interleaved), and so does a resumed generator
// (resumed, whose code's entries leave it nothing to find again). A
// number read back where its store boxed it is the number stored, of
// whichever kind -- an int32's, a fraction, a signed zero (numbers) -- with
// no unboxing of the box left. Run by
// the native handlers and the Go table's loop, the collector idle and
// marking, every answer the interpreter's, each code entered.
func TestJITCapturedBindingsFoundAgain(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const n = 300000
	// The answers, as the interpreter makes them: mapped's f() reads the
	// parameter put(j) wrote the turn before, then the one it writes; the
	// reader's reads after its await the binding the writer's last write
	// left, as do the generator's after each yield, k the turns resumed.
	twice := 2 * (n - 1) * (n - 1)
	// numbers' sum, of an int32, a fraction and a zero whose sign flips,
	// each written and read back where its store boxed it.
	var nums, z float64
	{
		a, b, c := int32(0), 1.0, 0.0
		for range n {
			a, b, c = a+3, b*0.5-0.25, -c
			nums += float64(a) + b
			if math.Signbit(c) {
				z++
			}
		}
		nums += z
	}
	resumedWant := 0
	for k := 0; k < 2*n; k++ {
		resumedWant += 2 * k
	}
	cases := []struct {
		name, fn, call string
		want           string
		// loops is the loads of a cell in the OSR code's loop, or -1 for
		// none to count; code those in the code compiled for fn, or -1.
		loops, code int
	}{
		// The peeled turn reads sum once, and res reads it after the
		// loop. Every later turn takes sum from its incoming edge.
		{"four", "four", "four(" + strconv.Itoa(n) + "), res", strconv.Itoa(4 * n), 0, 2},
		// x and f's closure once before bump's call and once after, and
		// bump's closure once; and so for put's.
		{"call", "viaBump", "throughBump(" + strconv.Itoa(n) + ")", strconv.Itoa(200 * n * n), 5, -1},
		{"mapped through a call", "viaPut", "throughCall(" + strconv.Itoa(n) + ")", strconv.Itoa(twice), 5, -1},
		{"mapped in place", "viaArgs", "inPlace(" + strconv.Itoa(n) + ")", strconv.Itoa(twice), -1, -1},
		// At its loop's header and its resumption, rd's closure and x once
		// each: the second rd() of each pair reads neither. The loop, whose
		// guards are of what it loads, is not peeled (ssa's decidePeel).
		{"async", "reader", "interleaved(" + strconv.Itoa(n) + ")", strconv.Itoa(twice), -1, 4},
		{"generator", "gen", "resumed(" + strconv.Itoa(n) + ")", strconv.Itoa(resumedWant), -1, -1},
		// a, b and c once a turn each, read back after each store as the
		// number it stored: an int32's, a fraction, a signed zero.
		{"numbers", "numbers", "numbers(" + strconv.Itoa(n) + ")", strconv.FormatFloat(nums, 'f', -1, 64), 3, -1},
	}
	for _, native := range []bool{true, false} {
		for _, marking := range jitMarkingModes() {
			t.Run(fmt.Sprintf("native=%v/marking=%v", native, marking), func(t *testing.T) {
				nativeForTest(t, native)
				if marking {
					jitMarkingForTest(t)
				}
				for _, c := range cases {
					t.Run(c.name, func(t *testing.T) {
						listings := map[string][]string{}
						jitTestSwitch(t, func(jc *jitTestConfig) { jc.annotate = switchOn })
						jitTestSwitch(t, func(jc *jitTestConfig) {
							jc.codeHook = func(f JITFunction, _ []byte, mc *mir.Code) {
								listings[f.Name] = append(listings[f.Name], mc.Listing)
							}
						})
						rts := regNativeRuntimes(t, jitBindingsSrc)
						for k, r := range rts {
							v, err := r.Run(compileForTest(t, c.call))
							if err == nil {
								err = r.DrainJobs()
							}
							if c.name == "async" {
								v, _ = r.GetProp(Obj(r.Global()), r.Intern("res"))
							}
							if got := regNativeShow(r, v, err); got != c.want {
								t.Fatalf("%s with the JIT %v: %s, want %s", c.call, k == 0, got, c.want)
							}
						}
						ls := listings[c.fn]
						for _, l := range ls {
							// What a load found where a store boxed it is the
							// number: no unboxing of a box is left.
							if got := jitUnboxedBoxes(l); got != 0 {
								countErrorf(t, "%s's code unboxes %d boxes\n%s", c.fn, got, l)
							}
						}
						if st := rts[0].JITStats(); st.SSAEntries == 0 {
							countFatalf(t, "%s: no native code entered: %+v", c.call, st)
						}
						if c.loops >= 0 {
							l, ok := jitOSRListing(ls)
							if !ok {
								countFatalf(t, "no code compiled for %s's loop: %d listings", c.call, len(ls))
							}
							if got := jitLoopLoadCells(l); !slices.Equal(got, []int{c.loops}) {
								countErrorf(t, "%s's loop's loads of a cell: %v, want [%d]\n%s", c.call, got, c.loops, l)
							}
							if c.code >= 0 {
								if got := strings.Count(l, "= loadcell "); got != c.code {
									countErrorf(t, "%s's code's loads of a cell: %d, want %d\n%s", c.call, got, c.code, l)
								}
							}
						} else if c.code >= 0 {
							if len(ls) == 0 {
								countSkipf(t, "%s not compiled", c.fn)
							}
							for _, l := range ls {
								if got := strings.Count(l, "= loadcell "); got != c.code {
									countErrorf(t, "%s's code's loads of a cell: %d, want %d\n%s", c.fn, got, c.code, l)
								}
							}
						}
					})
				}
			})
		}
	}
}
