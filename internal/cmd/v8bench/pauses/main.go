// Command pauses measures how long a script stands still for a collection,
// with 10, 50 and 200 MB of it alive: it runs a small piece of work over and
// over, a server's request in small, and times each turn from outside.
//
//	go run -tags quickjs_jit ./internal/cmd/v8bench/pauses [-jit] [-shape tree]
//
// A turn makes a hundred objects that live until the next one's, so that the
// JIT cannot do without them, and replaces one of the records that live. Each size runs in processes of its own, -procs of them, and the
// line printed is each figure's median over them: a turn's time at the middle,
// at the 99th percentile and the 99.9th, the longest three, how many of the
// turns took more than 1, 5 and 16 ms over the middle one, the time all turns
// took, how many full collections there were at the least, Go's collections
// and the CPU time they marked for, and the process's peak memory. The turns of
// the first tenth warm the code up and are not counted.
//
// The pauses of a run without a full collection say nothing of one. So a
// process whose turns are done goes on until it has seen one, ten times as many
// turns at most, and a line with a process that saw none says so instead of its
// longest pauses. One is seen by what it alone frees: an object that has
// outlived many small collections before the script lets go of it.
//
// The records that live hang on one array, or with -shape tree on each other, as
// a tree's nodes: a collector may do well with one shape and not with the other.
//
// It uses the public API alone, so that it builds in an older checkout, whose
// engine keeps its objects elsewhere: copy the file there. What it is given is
// a number of records, the same in every engine, so that the size named is
// what they take by this one's layout (recordBytes) and may be another there.
// The machine is to be idle, as for every timing.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/memstat"
	"github.com/go-quickjs/go-quickjs/internal/spanclock"
)

// recordBytes is what a record of the script's takes of the engine's heap:
// the object and its properties, its string, its array and the array's
// elements, and its place in the list.
const recordBytes = 161

// nodeBytes is the same of one that is a tree's node: two properties more, and
// no place in a list.
const nodeBytes = 169

const script = `
	function record(i) { return {id: i, name: "record " + i, tags: [i, i + 1, i + 2], next: null} }
	var live = [], young = [], turns = 0;
	// The records of a tree are its nodes: node at has the children 2*at+1 and
	// 2*at+2, and is found from the root by the bits of at+1.
	var tree = false, root = null, count = 0;
	function node(at, r) {
		let o = root, bit = 31 - Math.clz32(at + 1) - 1;
		if (bit < 0) { if (root) { r.l = root.l; r.r = root.r } root = r; return }
		for (; bit > 0; bit--) o = (at + 1) >> bit & 1 ? o.r : o.l;
		const old = at + 1 & 1 ? o.r : o.l;
		if (old) { r.l = old.l; r.r = old.r }
		if (at + 1 & 1) o.r = r; else o.l = r;
	}
	function put(at, i) {
		const r = record(i);
		if (tree) { r.l = r.r = null; node(at, r) } else live[at] = r;
	}
	function fill(n) { count = n; for (let i = 0; i < n; i++) put(i, i) }
	function turn() {
		let sum = 0;
		for (let i = 0; i < 100; i++) {
			const o = young[i] = {id: i, name: "n" + i, tags: [i, turns]};
			sum += o.tags.length + o.name.length;
		}
		put((turns * 7919) % count, turns++);
		return sum;
	}
	function run(n) { for (let i = 0; i < n; i++) { turn(); tick() } }
	// seen is called between two runs, each a job of its own: 1 where a full
	// collection has freed the object that was let go of. An object is held for
	// one run before it is let go of, so that no small collection frees it.
	var held = null, ref = null;
	function seen() {
		if (held) { held = null; return 0 }
		if (ref && ref.deref()) return 0;
		const freed = ref ? 1 : 0;
		held = {}; ref = new WeakRef(held);
		return freed;
	}`

// runTurns is the turns between two looks for a full collection, which make
// about 25 MB of objects.
const runTurns = 1000

// result is what one process found, times in microseconds.
type result struct {
	Mid, P99, P999  float64
	Max             [3]float64
	Over            [3]float64 // turns more than over[i] past the middle one
	Wall, Mark      float64    // of the counted turns, in milliseconds
	Turns, Full     float64    // the turns counted, and the full collections seen in them
	GoCollections   float64
	AllocMB, PeakMB float64
}

var over = [3]time.Duration{time.Millisecond, 5 * time.Millisecond, 16 * time.Millisecond}

func main() {
	sizes := flag.String("live", "10,50,200", "how many MB of records live, a comma between two sizes")
	procs := flag.Int("procs", 5, "processes for each size")
	turns := flag.Int("n", 200000, "turns a process counts at the least")
	jit := flag.Bool("jit", false, "run with the JIT (a build with -tags quickjs_jit)")
	shape := flag.String("shape", "array", "what the live records hang on: array or tree")
	child := flag.Bool("child", false, "run one size in this process and print its figures as JSON")
	flag.Parse()
	if *child {
		mb, err := strconv.Atoi(*sizes)
		check(err)
		check(json.NewEncoder(os.Stdout).Encode(measure(mb, *turns, *jit, *shape == "tree")))
		return
	}
	self, err := os.Executable()
	check(err)
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(w, "live\tmiddle\t99%\t99.9%\tlongest\tsecond\tthird\t>1 ms\t>5 ms\t>16 ms\tturns\ttime\tfull GCs\tGo GCs\tGo marking\tGo allocs\tpeak RSS\t")
	for _, size := range strings.Split(*sizes, ",") {
		var rs []result
		for range *procs {
			cmd := exec.Command(self, "-child", "-live", size, "-n", strconv.Itoa(*turns), "-shape", *shape, "-jit="+strconv.FormatBool(*jit))
			cmd.Stderr = os.Stderr
			out, err := cmd.Output()
			check(err)
			var r result
			check(json.Unmarshal(out, &r))
			rs = append(rs, r)
		}
		mid := func(of func(result) float64) float64 {
			var xs []float64
			for _, r := range rs {
				xs = append(xs, of(r))
			}
			slices.Sort(xs)
			return xs[len(xs)/2]
		}
		us := func(of func(result) float64) string { return fmt.Sprintf("%.0f us", mid(of)) }
		none := 0
		for _, r := range rs {
			if r.Full == 0 {
				none++
			}
		}
		if none != 0 {
			fmt.Fprintf(w, "%s MB\t%s\tno full collection in %d of %d processes, of %.0f turns each: no figure\t\n", size,
				us(func(r result) float64 { return r.Mid }), none, len(rs), mid(func(r result) float64 { return r.Turns }))
			continue
		}
		fmt.Fprintf(w, "%s MB\t%s\t%s\t%s\t%s\t%s\t%s\t%.0f\t%.0f\t%.0f\t%.0f\t%.0f ms\t%.0f\t%.0f\t%.0f ms\t%.0f MB\t%.0f MB\t\n", size,
			us(func(r result) float64 { return r.Mid }), us(func(r result) float64 { return r.P99 }), us(func(r result) float64 { return r.P999 }),
			us(func(r result) float64 { return r.Max[0] }), us(func(r result) float64 { return r.Max[1] }), us(func(r result) float64 { return r.Max[2] }),
			mid(func(r result) float64 { return r.Over[0] }), mid(func(r result) float64 { return r.Over[1] }), mid(func(r result) float64 { return r.Over[2] }),
			mid(func(r result) float64 { return r.Turns }), mid(func(r result) float64 { return r.Wall }),
			mid(func(r result) float64 { return r.Full }), mid(func(r result) float64 { return r.GoCollections }),
			mid(func(r result) float64 { return r.Mark }), mid(func(r result) float64 { return r.AllocMB }), mid(func(r result) float64 { return r.PeakMB }))
	}
	check(w.Flush())
}

// measure runs the script with mb MB of records alive and times its turns.
func measure(mb, turns int, jit, tree bool) result {
	var opts []quickjs.Option
	if jit {
		opts = append(opts, quickjs.WithJIT())
	}
	rt := quickjs.New(opts...)
	defer rt.Close()
	// Made before each run, so that timing its turns allocates nothing.
	var at []time.Duration
	check(rt.Set("tick", func() { at = append(at, spanclock.Now()) }))
	_, err := rt.Eval(script)
	check(err)
	size := recordBytes
	if tree {
		size = nodeBytes
	}
	_, err = rt.Eval(fmt.Sprintf("tree = %v; fill(%d)", tree, mb*1e6/size))
	check(err)
	if c, ok := any(rt).(interface{ GC() }); ok {
		c.GC()
	} else {
		runtime.GC() // an older engine's objects are Go's
	}
	run := func() (start, end time.Duration, full bool) {
		at = make([]time.Duration, 0, runTurns)
		start = spanclock.Now()
		_, err := rt.Eval(fmt.Sprintf("run(%d)", runTurns))
		check(err)
		v, err := rt.Eval("seen()")
		end = spanclock.Now()
		check(err)
		return start, end, v.String() == "1"
	}
	for n := 0; n < turns/9; n += runTurns {
		run()
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	gc := memstat.ReadGC()
	var took []time.Duration
	var wall time.Duration
	full := 0
	for len(took) < turns || full == 0 && len(took) < 10*turns {
		start, end, freed := run()
		if freed {
			full++
		}
		wall += end - start
		for _, t := range at {
			took = append(took, t-start)
			start = t
		}
		// What the engine does as a run ends, a collection perhaps, the next
		// turn waits for.
		took[len(took)-1] += end - start
	}
	gc = memstat.ReadGC().Sub(gc)
	runtime.ReadMemStats(&after)

	slices.Sort(took)
	n := len(took)
	us := func(d time.Duration) float64 { return float64(d) / 1e3 }
	r := result{
		Mid: us(took[n/2]), P99: us(took[n-1-n/100]), P999: us(took[n-1-n/1000]),
		Max:           [3]float64{us(took[n-1]), us(took[n-2]), us(took[n-3])},
		Turns:         float64(n),
		Full:          float64(full),
		Wall:          float64(wall) / 1e6,
		Mark:          float64(gc.Mark()) / 1e6,
		GoCollections: float64(after.NumGC - before.NumGC),
		AllocMB:       float64(after.TotalAlloc-before.TotalAlloc) / 1e6,
		PeakMB:        float64(memstat.PeakRSS()) / 1e6,
	}
	for i, d := range over {
		k, _ := slices.BinarySearch(took, took[n/2]+d)
		r.Over[i] = float64(n - k)
	}
	return r
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "pauses:", err)
		os.Exit(1)
	}
}
