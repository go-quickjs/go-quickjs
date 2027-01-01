package vm

// The collection-timing differential test: a script run with no major
// collection and with one every few layouts made, Go's collector held in both,
// must give the same results and the same partition of its objects by their
// layouts, and each read site must meet the layouts it met with none but for
// what a collection may change: a layout found dead made again between its
// first object and a later one. The classifier below names each differing
// site's kind; a site that goes back to a layout it had left, or meets layouts
// of other keys, fails.
//
// The suite runs a fast form over scripts of its own. The long form runs
// test262's object tests, the micro rows or Web Tooling's tools:
//
//	go test ./internal/vm -run '^TestShapeCollectionTimingLong$' -timeout 20h -args \
//	    -majortiming.kind=test262 -majortiming.list=FILE -majortiming.root=DIR

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/compiler"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

var (
	majorTimingKind    = flag.String("majortiming.kind", "", "the long form's inputs: test262, micro or wt")
	majorTimingList    = flag.String("majortiming.list", "", "the long form's list: test262 files, micro rows or Web Tooling tools, one a line")
	majorTimingRoot    = flag.String("majortiming.root", "", "test262's checkout, for its harness")
	majorTimingPrelude = flag.String("majortiming.prelude", "", "the micro suite's or Web Tooling's script, run before each item")
	majorTimingN       = flag.String("majortiming.n", "20", "a micro row's argument")
	majorTimingEvery   = flag.Int("majortiming.every", 1, "the layouts made between two major collections")
	majorTimingSites   = flag.Bool("majortiming.sites", false, "print each differing read site")
)

// readSites is what each read site met: per site (its function's ordinal
// by first read and its cache's index), the layouts of the objects it read,
// each as its text and the ordinal of its shape among the shapes of that
// text met anywhere; kept as a hash of the sequence of texts and, per text,
// the sequence of ordinals (consecutive repeats once, 16 at most), and the
// first 256 entries for display.
type readSites struct {
	at     *atomTable
	fns    map[*bytecode.Function]int
	protos map[Object]int
	class  map[*shape]timedClass
	ofText map[string]int
	order  [][2]int
	shown  map[[2]int][]string
	hash   map[[2]int]uint64
	last   map[[2]int]string
	ords   map[readSiteText][]int
	texts  map[[2]int][]string
	// A major collection runs every every layouts made, from past the last of
	// them; majors counts them.
	every, from, majors int
}

type timedClass struct {
	d, txt string
	k      int
}

type readSiteText struct {
	site [2]int
	txt  string
}

func newReadSites(at *atomTable) *readSites {
	return &readSites{at: at, fns: map[*bytecode.Function]int{}, protos: map[Object]int{}, class: map[*shape]timedClass{},
		ofText: map[string]int{}, shown: map[[2]int][]string{}, hash: map[[2]int]uint64{}, last: map[[2]int]string{},
		ords: map[readSiteText][]int{}, texts: map[[2]int][]string{}}
}

// layoutText is s's layout as text: its prototype's ordinal, its keys and
// their flags.
func (z *readSites) layoutText(s *shape) string {
	p, ok := z.protos[s.proto]
	if !ok {
		p = len(z.protos)
		z.protos[s.proto] = p
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d|", p)
	for i := range s.n {
		k := s.keys[i]
		fmt.Fprintf(&b, " %s%d", z.at.name(k.key), k.flags)
	}
	return b.String()
}

func (z *readSites) note(r *Runtime, fn *bytecode.Function, ic int, o Object) {
	s := r.objShape(o)
	c, ok := z.class[s]
	if !ok {
		switch {
		case s == nil:
			c = timedClass{d: "nil", txt: "nil"}
		case s.unique || s.loose:
			c = timedClass{d: "own", txt: "own"}
		default:
			txt := z.layoutText(s)
			k := z.ofText[txt]
			z.ofText[txt] = k + 1
			c = timedClass{d: fmt.Sprintf("%s#%d", txt, k), txt: txt, k: k}
		}
		z.class[s] = c
	}
	f, ok := z.fns[fn]
	if !ok {
		f = len(z.fns)
		z.fns[fn] = f
	}
	key := [2]int{f, ic}
	seq, seen := z.shown[key]
	if !seen {
		z.order = append(z.order, key)
	}
	if n := len(seq); (n == 0 || seq[n-1] != c.d) && n < 256 {
		z.shown[key] = append(seq, c.d)
	}
	if last, ok := z.last[key]; !ok || last != c.txt {
		z.last[key] = c.txt
		h := z.hash[key]
		for i := 0; i < len(c.txt); i++ {
			h = (h ^ uint64(c.txt[i])) * 0x100000001b3
		}
		z.hash[key] = h*0x9e3779b97f4a7c15 + 1
	}
	st := readSiteText{key, c.txt}
	seq2, ok := z.ords[st]
	if !ok {
		z.texts[key] = append(z.texts[key], c.txt)
	}
	if n := len(seq2); (n == 0 || seq2[n-1] != c.k) && n < 16 {
		z.ords[st] = append(seq2, c.k)
	}
}

// readSiteKind is the kind of a site whose reads differ between a, with
// no collection, and b, with some:
//   - "same": no difference;
//   - "twin-only": per text, one layout, not the first of its text met
//     anywhere: no read more missed;
//   - "one-episode": per text, a second layout met in one run (p q, q p,
//     p q p);
//   - "episodes": per text, layouts met each in one run, never gone back
//     to but for one: each a remake after a collection;
//   - "capped": as far as seen one of the kinds above, the run's sequence
//     at its 16;
//   - "alternating": two layouts of a text each met in more than one run;
//   - "other": the texts met differ;
//   - "n-multi": a itself met two layouts of a text, and b differs.
//
// The first five are what collections may change.
func readSiteKind(a, b *readSites, site [2]int) string {
	if a.hash[site] != b.hash[site] {
		return "other"
	}
	rank := map[string]int{"same": 0, "twin-only": 1, "one-episode": 2, "episodes": 3, "capped": 4, "n-multi": 5, "alternating": 6}
	worst := "same"
	up := func(k string) {
		if rank[k] > rank[worst] {
			worst = k
		}
	}
	for _, txt := range a.texts[site] {
		st := readSiteText{site, txt}
		no, so := a.ords[st], b.ords[st]
		if slices.Equal(no, so) {
			continue
		}
		if len(no) == 1 {
			up(timedRunsKind(so, len(so) == 16))
			continue
		}
		// Layouts of one text a itself met apart (from roots of their own):
		// b's met in their place, read by position, each a's in turn.
		if len(no) != len(so) {
			up("n-multi")
			continue
		}
		of := map[int]int{}
		for i, k := range so {
			if n, ok := of[k]; ok && n != no[i] {
				up("n-multi")
			}
			of[k] = no[i]
		}
		for _, n := range slices.Compact(slices.Sorted(slices.Values(no))) {
			var seq []int
			for i, k := range so {
				if no[i] == n && (len(seq) == 0 || seq[len(seq)-1] != k) {
					seq = append(seq, k)
				}
			}
			if !slices.Equal(seq, []int{n}) {
				up(timedRunsKind(seq, len(so) == 16))
			}
		}
	}
	return worst
}

// timedRunsKind is the kind of the layouts b met in place of one a met, in
// order, consecutive repeats once: capped where the sequence is at its
// hook's 16.
func timedRunsKind(so []int, capped bool) string {
	runs := map[int]int{}
	for _, k := range so {
		runs[k]++
	}
	again := 0
	for _, n := range runs {
		if n > 1 {
			again++
		}
	}
	switch {
	case again > 1:
		return "alternating"
	case capped:
		return "capped"
	case len(runs) == 1:
		return "twin-only"
	case len(runs) == 2 && (len(so) == 2 || len(so) == 3 && so[0] == so[2]):
		return "one-episode"
	}
	return "episodes"
}

// timedAdmitted reports whether kind is one collections may make.
func timedAdmitted(kind string) bool {
	switch kind {
	case "same", "twin-only", "one-episode", "episodes", "capped":
		return true
	}
	return false
}

// timedOutcome is what a run gave: its results, the partition of the
// objects reachable from its global by layout, each object's index of the first of its layout, and its reads.
type timedOutcome struct {
	result string
	part   []int
	desc   []string
	own    string
	sites  *readSites
	stats  ShapeStats
}

// collect has a major collection run before the instruction at pc, where as many
// layouts have been made since the last as the run asks for.
func (z *readSites) collect(st *regState, pc int) {
	if made := st.r.shapes.stats.Made; z.every != 0 && made-z.from >= z.every {
		z.from = made
		z.majors++
		st.kept.pc = pc + 1
		st.f.pc = uint32(pc) + 1
		st.r.heap.CollectMajor()
	}
}

// watchReads makes the Go handler table note each property read's
// object in the runtime's sites and run their collections, for the test's
// while; the table is the process's.
func watchReads(t *testing.T, sites func(*Runtime) *readSites) {
	orig := regTable
	for op, h := range orig {
		if h == nil {
			continue
		}
		if op := bytecode.ROp(op); op != bytecode.RGetProp && op != bytecode.RGetMethod {
			regTable[op] = func(regs *[1 << 16]Value, w bytecode.RInstr, pc int, st *regState) int {
				if z := sites(st.r); z != nil {
					z.collect(st, pc)
				}
				return h(regs, w, pc, st)
			}
			continue
		}
		regTable[op] = func(regs *[1 << 16]Value, w bytecode.RInstr, pc int, st *regState) int {
			if o := regs[w.B()]; o.IsObject() {
				if z := sites(st.r); z != nil {
					z.collect(st, pc)
					z.note(st.r, st.cl.fn, int(w.C()), o.Object())
				}
			}
			return h(regs, w, pc, st)
		}
	}
	t.Cleanup(func() { regTable = orig })
}

// timedRun runs src and then after in a runtime of its own on the Go
// handler table, with a major collection every every layouts made or, at 0,
// none.
func timedRun(t *testing.T, live map[*Runtime]*readSites, src, after string, every int) timedOutcome {
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Poison: true}, heapSteps: &heap.StepMode{}}}.withNative(false))
	defer r.Close()
	r.heap.SetMajorMinBytes(1 << 30) // none is due by growth
	r.seedRandom(42)
	r.SetEvaluator(captureEvaluator)
	z := newReadSites(r.atoms)
	z.every, z.from = every, r.shapes.stats.Made
	live[r] = z
	defer delete(live, r)
	run := func(s string) string {
		prog, err := parser.Parse(s, parser.Options{})
		if err != nil {
			return "parse: " + err.Error()
		}
		fn, err := compiler.Compile(prog, compiler.Options{Source: "majortiming", Text: s})
		if err != nil {
			return "compile: " + err.Error()
		}
		v, err := r.Run(fn)
		switch {
		case err != nil:
			return "error: " + err.Error()
		case v.IsString():
			return "value: " + r.strGo(v.String())
		case v.IsNumber():
			return fmt.Sprintf("value: %v", v.Number())
		case v.IsObject():
			return "value: object"
		}
		return fmt.Sprintf("value: undefined %v", v.IsUndefined())
	}
	var out timedOutcome
	out.result = run(src)
	if after != "" {
		out.result += " | " + run(after)
	}
	delete(live, r)
	out.sites = z
	first := map[*shape]int{}
	texts := newReadSites(r.atoms)
	seen := map[Object]bool{}
	var own strings.Builder
	var walk func(o Object)
	walk = func(o Object) {
		if o == 0 || seen[o] || len(out.part) >= 20000 {
			return
		}
		seen[o] = true
		s := r.objShape(o)
		id := -1
		switch {
		case s == nil:
		case s.unique || s.loose:
			own.WriteByte('u')
		default:
			own.WriteByte('s')
			if v, ok := first[s]; ok {
				id = v
			} else {
				id = len(out.part)
				first[s] = id
			}
		}
		out.part = append(out.part, id)
		if s != nil {
			out.desc = append(out.desc, fmt.Sprintf("%s at %p", texts.layoutText(s), s))
		} else {
			out.desc = append(out.desc, "-")
		}
		if s := r.objShape(o); s != nil {
			vals := r.objVals(o)
			for i := int32(0); i < s.n && int(i) < len(vals); i++ {
				if s.keys[i].flags&(propAccessor|propDeleted|propUninit) == 0 && vals[i].IsObject() {
					walk(vals[i].Object())
				}
			}
		}
		for _, v := range r.objElems(o) {
			if v.IsObject() {
				walk(v.Object())
			}
		}
		walk(r.objProto(o))
	}
	walk(r.global)
	out.own = own.String()
	out.stats = *r.shapes.stats
	return out
}

// timedCompare is what differs between a, with no collection, and b, with
// some, beyond what collections may change, and the kinds of the read sites
// that differ.
func timedCompare(t *testing.T, name string, a, b timedOutcome) (bad []string, kinds map[string]int) {
	if a.result != b.result {
		bad = append(bad, fmt.Sprintf("result %.200q against %.200q", a.result, b.result))
	}
	if a.own != b.own {
		bad = append(bad, "layouts of their own differ")
	}
	if !slices.Equal(a.part, b.part) {
		i := 0
		for i < len(a.part) && i < len(b.part) && a.part[i] == b.part[i] {
			i++
		}
		d := fmt.Sprintf("partitions differ (%d and %d objects), first at %d", len(a.part), len(b.part), i)
		if i < len(a.part) && i < len(b.part) {
			d += fmt.Sprintf(": no collection %d %s, collections %d %s", a.part[i], a.desc[i], b.part[i], b.desc[i])
		}
		bad = append(bad, d)
	}
	kinds = map[string]int{}
	for _, k := range a.sites.order {
		kind := readSiteKind(a.sites, b.sites, k)
		if kind == "same" {
			continue
		}
		kinds[kind]++
		if !timedAdmitted(kind) {
			bad = append(bad, fmt.Sprintf("read site %v: %s: no collection %.300v; collections %.300v", k, kind, a.sites.shown[k], b.sites.shown[k]))
		} else if *majorTimingSites {
			t.Logf("%s: read site %v %s", name, k, kind)
		}
	}
	if len(a.sites.order) != len(b.sites.order) {
		bad = append(bad, fmt.Sprintf("read sites %d against %d", len(a.sites.order), len(b.sites.order)))
	}
	return bad, kinds
}

// majorTimingScripts are the fast form's: the ways a layout is made and
// kept.
var majorTimingScripts = map[string]string{
	"parse": `var out = []
		for (var i = 0; i < 400; i++) out.push(JSON.parse('{"a":1,"k' + i % 37 + '":2,"x' + i + '":3}'))
		var s = 0; for (var i = 0; i < out.length; i++) s += out[i].a + out[i]["k" + i % 37]
		String(s)`,
	"literals": `function make(i) { return i % 3 ? {p: i, q: 2} : {p: i, q: 2, r: 3} }
		var keep = []; for (var i = 0; i < 300; i++) keep.push(make(i))
		var s = 0; for (var i = 0; i < keep.length; i++) s += keep[i].p + keep[i].q
		String(s)`,
	"constructors": `function P(x) { this.x = x; if (x % 4 == 0) this.y = x; this.z = 1 }
		class Q { a = 1; b = 2; constructor(c) { this.c = c } }
		var keep = []
		for (var i = 0; i < 300; i++) { keep.push(new P(i)); keep.push(new Q(i)) }
		var s = 0; for (var i = 0; i < keep.length; i++) s += keep[i].z || keep[i].a + keep[i].c
		String(s)`,
	"keyed": `var keep = []
		for (var i = 0; i < 300; i++) { var o = {}; o["k" + i % 50] = i; o["j" + i % 7] = 1; o.tail = 2; keep.push(o) }
		var s = 0; for (var i = 0; i < keep.length; i++) { for (var k in keep[i]) s += keep[i][k] }
		String(s)`,
	"stores": `function T() {} var keep = []
		function add(o, i) { o.a = i; o.b = 2; return o }
		for (var i = 0; i < 300; i++) { var o = add(new T(), i); if (i % 5 == 0) o["u" + i] = 1; keep.push(o) }
		var s = 0; for (var i = 0; i < keep.length; i++) s += keep[i].a + keep[i].b
		String(s)`,
	"reconfigure": `var keep = []
		for (var i = 0; i < 200; i++) {
			var o = {v: i, w: 1}
			if (i % 2) Object.defineProperty(o, "v", {enumerable: false})
			if (i % 3 == 0) Object.freeze(o)
			keep.push(o)
		}
		var s = 0; for (var i = 0; i < keep.length; i++) s += keep[i].v + keep[i].w
		String(s)`,
	"copies": `var keep = []
		for (var i = 0; i < 200; i++) {
			var src = {m: i, n: 2}; src["e" + i % 9] = 3
			keep.push({...src}); keep.push(Object.assign({}, src))
		}
		var s = 0; for (var i = 0; i < keep.length; i++) s += keep[i].m + keep[i].n
		String(s)`,
	"in-and-for-in": `var keep = [], s = 0
		for (var i = 0; i < 200; i++) {
			var o = JSON.parse('{"h":1,"g' + i + '":2}')
			if ("h" in o) s++
			for (var k in o) s += o[k]
			keep.push(o)
		}
		String(s)`,
	"prototypes": `function F() {} var keep = []
		for (var i = 0; i < 100; i++) {
			var p = {}; p["m" + i % 6] = function () { return 1 }; p.common = 2
			F.prototype = p
			var o = new F(); keep.push(o)
		}
		var s = 0; for (var i = 0; i < keep.length; i++) s += keep[i].common
		String(s)`,
	"set-prototype": `function N(t) { this.type = t; this.start = 0; this.end = 1 }
		var protos = [{kind() { return 1 }}, {kind() { return 2 }}, {kind() { return 3 }}]
		var keep = []
		for (var i = 0; i < 300; i++) {
			var o = i % 4 ? new N(i) : {type: i, start: 0, end: 1}
			if (i % 5 == 0) o.extra = i
			if (i % 6 == 0) Object.defineProperty(o, "ro", {value: 1, enumerable: true})
			if (i % 2) Object.setPrototypeOf(o, protos[i % 3]); else o.__proto__ = protos[i % 3]
			if (i % 7 == 0) o.after = 1
			if (i % 11 == 0) delete o.start
			keep.push(o)
		}
		var s = 0; for (var i = 0; i < keep.length; i++) s += keep[i].kind() + keep[i].end + (keep[i].ro || 0)
		String(s)`,
	"subclasses": `class Base { static make() { return new this() } }
		var keep = []
		for (var i = 0; i < 120; i++) {
			var C = class extends Base { static extra() { return 1 } }
			if (i % 3 == 0) C.tag = i
			keep.push(C)
		}
		var s = 0; for (var i = 0; i < keep.length; i++) s += keep[i].extra() + (keep[i].make() instanceof Base ? 1 : 0)
		String(s)`,
}

// The fast form: each script with no collection and with one at every layout
// made, then every third.
func TestShapeCollectionTiming(t *testing.T) {
	// Serial: wraps the Go handler table runReg indexes (regTable).
	holdCollector(t)
	live := map[*Runtime]*readSites{}
	watchReads(t, func(r *Runtime) *readSites { return live[r] })
	names := slices.Sorted(func(yield func(string) bool) {
		for k := range majorTimingScripts {
			if !yield(k) {
				return
			}
		}
	})
	for _, name := range names {
		src := majorTimingScripts[name]
		a := timedRun(t, live, src, "", 0)
		for _, every := range []int{1, 3} {
			b := timedRun(t, live, src, "", every)
			if b.sites.majors == 0 {
				t.Errorf("%s, a collection every %d: none", name, every)
			}
			bad, kinds := timedCompare(t, name, a, b)
			for _, d := range bad {
				t.Errorf("%s, a collection every %d: %s", name, every, d)
			}
			t.Logf("%s, a collection every %d: %s; read sites differing %v", name, every, a.result, kinds)
		}
	}
}

var (
	timedIncludes     = regexp.MustCompile(`(?s)includes:\s*\[([^\]]*)\]`)
	timedIncludesList = regexp.MustCompile(`(?m)includes:\s*\n((?:\s+-\s*\S+\n)+)`)
	timedFlagsSkipped = regexp.MustCompile(`flags:.*\b(module|async|raw|CanBlockIsTrue|CanBlockIsFalse)\b`)
	timedFlagsStrict  = regexp.MustCompile(`flags:.*\bonlyStrict\b`)
)

// timedTest262 is a test262 test with its harness, or "" for one the long
// form skips: a module, an async test, one that needs the host ($262).
func timedTest262(root, file string) string {
	b, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	src := string(b)
	meta := src
	if i := strings.Index(src, "/*---"); i >= 0 {
		if j := strings.Index(src[i:], "---*/"); j >= 0 {
			meta = src[i : i+j]
		}
	}
	if timedFlagsSkipped.MatchString(meta) || strings.Contains(src, "$262") {
		return ""
	}
	var inc []string
	if m := timedIncludes.FindStringSubmatch(meta); m != nil {
		for _, s := range strings.Split(m[1], ",") {
			if s = strings.TrimSpace(s); s != "" {
				inc = append(inc, s)
			}
		}
	} else if m := timedIncludesList.FindStringSubmatch(meta); m != nil {
		for _, l := range strings.Split(m[1], "\n") {
			if l = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "-")); l != "" {
				inc = append(inc, l)
			}
		}
	}
	var sb strings.Builder
	if timedFlagsStrict.MatchString(meta) {
		sb.WriteString("\"use strict\";\n")
	}
	for _, h := range append([]string{"assert.js", "sta.js"}, inc...) {
		hb, err := os.ReadFile(filepath.Join(root, "harness", h))
		if err != nil {
			return ""
		}
		sb.Write(hb)
		sb.WriteByte('\n')
	}
	sb.WriteString(src)
	return sb.String()
}

// The long form, over the inputs its flags name.
func TestShapeCollectionTimingLong(t *testing.T) {
	// Serial: wraps the Go handler table runReg indexes (regTable).
	if *majorTimingList == "" {
		t.Skip("no -majortiming.list")
	}
	holdCollector(t)
	live := map[*Runtime]*readSites{}
	watchReads(t, func(r *Runtime) *readSites { return live[r] })
	f, err := os.Open(*majorTimingList)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var prelude string
	if *majorTimingPrelude != "" {
		b, err := os.ReadFile(*majorTimingPrelude)
		if err != nil {
			t.Fatal(err)
		}
		prelude = string(b)
	}
	run, skipped, differ, failed := 0, 0, 0, 0
	total := map[string]int{}
	majors := 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		item := strings.TrimSpace(sc.Text())
		if item == "" {
			continue
		}
		var src, after string
		switch *majorTimingKind {
		case "test262":
			src = timedTest262(*majorTimingRoot, item)
		case "micro":
			src, after = prelude, fmt.Sprintf("var __r = %s(%s); typeof __r === 'object' && __r !== null && typeof __r.then === 'function' ? 'promise' : String(__r)", item, *majorTimingN)
		case "wt":
			src = prelude
			after = fmt.Sprintf("var __b = Array.prototype.find.call(__webtoolingSuite, function (b) { return b.name === %q }); var __o = ''; try { for (var __i = 0; __i < 2; __i++) __b.fn(); __o = 'OK' } catch (e) { __o = 'ERR: ' + e } __o", item)
		default:
			t.Fatalf("-majortiming.kind %q", *majorTimingKind)
		}
		if src == "" {
			skipped++
			continue
		}
		run++
		a := timedRun(t, live, src, after, 0)
		b := timedRun(t, live, src, after, *majorTimingEvery)
		majors += b.sites.majors
		bad, kinds := timedCompare(t, item, a, b)
		for k, n := range kinds {
			total[k] += n
		}
		if len(kinds) != 0 {
			differ++
		}
		if len(bad) != 0 {
			failed++
			t.Errorf("%s: %s", item, strings.Join(bad, "; "))
		}
		if *majorTimingKind != "test262" || len(kinds) != 0 {
			t.Logf("%s: %.100s; read sites %d, differing %v; %v", item, a.result, len(a.sites.order), kinds, b.stats)
		}
	}
	t.Logf("SUMMARY %s, a collection every %d: %d run, %d skipped, %d with differing read sites, %d failed; differing read sites %v; %d collections",
		*majorTimingKind, *majorTimingEvery, run, skipped, differ, failed, total, majors)
}
