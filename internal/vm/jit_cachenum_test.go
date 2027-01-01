//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// cacheNumChild says the process is TestCachesHashShapesByNumber's child,
// and how many objects of a shape's size it keeps before it runs, so that
// its shapes lie elsewhere than another child's; cacheNumNative whether its
// runtimes run the native handlers. cacheNumCycle is what a child prints that a cycle
// of Go's collector came to.
const (
	cacheNumChild  = "QJS_TEST_CACHE_NUM_CHILD"
	cacheNumNative = "QJS_TEST_CACHE_NUM_NATIVE"
	cacheNumCycle  = "CACHEPLACES-CYCLE"
)

// cacheNumSrc's sites meet more layouts than a set of each cache holds --
// 64 objects of a property of their own each, x their second, on their
// own or on a prototype's -- reading x, writing y, testing x and copying
// the object, run with the JIT: the megamorphic cache (abi.MegaSet), the
// realm's shared and deep caches (sharedProp, deepSetOf) and the copies'
// (jitCopySlot) fill, and evict, across many sets. P is met as a
// prototype before them, so that none of them keeps it in its table
// (polyproto.go): the in operator's answer for such an object, found in
// the realm's has cache, gives it a layout of its own (depoly), and that
// cache, hashed by addresses, finds the answer or has let it go as the
// addresses fall. The layouts, and so the caches here, then followed the
// addresses: under qemu, about one child in sixteen, its goroutine moved
// between Ps and allocating elsewhere.
const cacheNumSrc = `
var objs = [], P = {x: 5}
Object.create(P)
for (var i = 0; i < 64; i++) {
	var o = i & 1 ? Object.create(P) : {}
	o['p' + i] = i
	if (!(i & 1)) o.x = i
	objs.push(o)
}
function rd(o) { return o.x }
function wr(o, v) { o['y' + (v & 7)] = v }
function has(o) { return 'x' in o }
function cp(o) { return {...o} }
function run(n) {
	var s = 0
	for (var k = 0; k < n; k++) {
		for (var i = 0; i < objs.length; i++) {
			var o = objs[i]
			s = (s + rd(o)) | 0
			if (has(o)) s = (s + 1) | 0
			s = (s + cp(o).p0 | 0) | 0
			wr(cp(o), k)
		}
	}
	return s
}
run(300)
`

// cacheNumPlaces is where r's caches that hash a layout hold their
// entries: each entry's place, its layout's number and its key. The
// realm's has cache is left out: it hashes its key, a string's address,
// too.
func cacheNumPlaces(r *Runtime) string {
	// Let go of as the turn that filled them ended.
	r.turnCachesBack()
	r.jit.megaBack()
	var b strings.Builder
	if m := r.jit.mega; m != nil {
		for i, e := range m {
			if e.Shape != 0 {
				fmt.Fprintf(&b, "mega %d %d %d\n", i, r.shapeByID(e.Shape).num, e.Key)
			}
		}
	}
	if c := r.shared; c != nil {
		for i, e := range c {
			if e.shape != nil {
				fmt.Fprintf(&b, "shared %d %d %d\n", i, e.shape.num, e.key)
			}
		}
	}
	if d := r.deep; d != nil {
		for i, e := range d {
			if e.from != nil {
				fmt.Fprintf(&b, "deep %d %d %d\n", i, e.from.num, e.key)
			}
		}
	}
	if c := r.jit.copies; c != nil {
		for i, e := range c {
			if e.src != nil {
				fmt.Fprintf(&b, "copy %d %d %d\n", i, e.src.num, e.from.number())
			}
		}
	}
	return b.String()
}

// The caches that hash a layout hash it by its number (shape's num), not
// its address: two processes whose layouts lie at other addresses -- each
// keeps a different count of objects of a layout's size before it runs --
// fill and evict them alike, entry for entry, with the native handlers and
// with the Go table. Hashed by address, the places differ from one child
// to the next (checked by hashing so). The children run with the
// collector off: what a cycle drops of the layouts held weakly is made
// again, numbered anew, at points that move with the heap, and its notice
// (gcEpoch) empties the caches in the middle of the run (turnCachesEmpty).
// A child that a cycle came to all the same says so and is run again.
func TestCachesHashShapesByNumber(t *testing.T) {
	t.Parallel()
	if k := os.Getenv(cacheNumChild); k != "" {
		n, _ := strconv.Atoi(k)
		keep := make([]*[128]byte, 0, 61*n)
		for range 61 * n {
			keep = append(keep, new([128]byte))
		}
		cycles, notice := jitGCCycles(), gcEpoch.Load()
		r := newTestRuntime(t, Config{JIT: true, RandomSeeded: true, RandomSeed: 7}.withNative(os.Getenv(cacheNumNative) != ""))
		defer r.Close()
		jitDefaultsForTest(r)
		if _, err := r.Run(compileForTest(t, cacheNumSrc)); err != nil {
			t.Fatal(err)
		}
		places := cacheNumPlaces(r)
		if jitGCCycles() != cycles || gcEpoch.Load() != notice {
			fmt.Println(cacheNumCycle)
			return
		}
		if !strings.Contains(places, "mega ") || !strings.Contains(places, "shared ") || !strings.Contains(places, "copy ") {
			t.Fatalf("caches not filled:\n%s", places)
		}
		fmt.Printf("CACHEPLACES-BEGIN\n%sCACHEPLACES-END\n", places)
		runtime.KeepAlive(keep)
		return
	}
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, native := range []bool{true, false} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			t.Parallel()
			var first string
			for k, again := 1, 0; k <= 3; k++ {
				cmd := exec.Command(os.Args[0], "-test.run=^TestCachesHashShapesByNumber$", "-test.count=1", "-test.v")
				cmd.Env = append(os.Environ(), cacheNumChild+"="+strconv.Itoa(k), "GOGC=off")
				if native {
					cmd.Env = append(cmd.Env, cacheNumNative+"=1")
				}
				out, err := cmd.CombinedOutput()
				s := string(out)
				if err == nil && strings.Contains(s, cacheNumCycle) {
					if again++; again == 20 {
						t.Fatalf("a cycle of Go's collector came to %d children, which have it off", again)
					}
					k--
					continue
				}
				i, j := strings.Index(s, "CACHEPLACES-BEGIN\n"), strings.Index(s, "CACHEPLACES-END")
				if err != nil || i < 0 || j < i {
					t.Fatalf("child %d: %v\n%s", k, err, out)
				}
				places := s[i+len("CACHEPLACES-BEGIN\n") : j]
				if k == 1 {
					first = places
				} else if places != first {
					countErrorf(t, "child %d's caches are not child 1's:\n%s", k, cacheNumDiff(first, places))
				}
			}
		})
	}
}

// cacheNumDiff is the first lines where a and b differ.
func cacheNumDiff(a, b string) string {
	al, bl := strings.Split(a, "\n"), strings.Split(b, "\n")
	for i := 0; i < len(al) || i < len(bl); i++ {
		var x, y string
		if i < len(al) {
			x = al[i]
		}
		if i < len(bl) {
			y = bl[i]
		}
		if x != y {
			return fmt.Sprintf("line %d: %q, child 1's %q (%d and %d lines)", i, y, x, len(bl), len(al))
		}
	}
	return "the same"
}
