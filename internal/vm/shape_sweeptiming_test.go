package vm

// The sweep-timing differential test: a script run with no sweep and with
// a sweep every few shapes the tree makes, the collector held in both, must
// give the same results and the same partition of its objects by the
// layouts the tree holds for their keys (canonicalShape), and each read
// site must meet the layouts it met with no sweep but for what a sweep may
// change: a layout a sweep dropped made again between its first object and
// a later one, an object of a dropped layout read once before a cache moves
// it (undrop). The classifier below names each differing site's kind; a
// site that goes back to a layout it had left, or meets layouts of other
// keys, fails.
//
// The suite runs a fast form over scripts of its own. The long form runs
// test262's object tests, the micro rows or Web Tooling's tools:
//
//	go test ./internal/vm -run '^TestShapeSweepTimingLong$' -timeout 20h -args \
//	    -sweeptiming.kind=test262 -sweeptiming.list=FILE -sweeptiming.root=DIR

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
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

var (
	sweepTimingKind    = flag.String("sweeptiming.kind", "", "the long form's inputs: test262, micro or wt")
	sweepTimingList    = flag.String("sweeptiming.list", "", "the long form's list: test262 files, micro rows or Web Tooling tools, one a line")
	sweepTimingRoot    = flag.String("sweeptiming.root", "", "test262's checkout, for its harness")
	sweepTimingPrelude = flag.String("sweeptiming.prelude", "", "the micro suite's or Web Tooling's script, run before each item")
	sweepTimingN       = flag.String("sweeptiming.n", "20", "a micro row's argument")
	sweepTimingEvery   = flag.Int("sweeptiming.every", 1, "the shapes the tree makes between two sweeps")
	sweepTimingSites   = flag.Bool("sweeptiming.sites", false, "print each differing read site")
)

// sweepSites is what each read site met: per site (its function's ordinal
// by first read and its cache's index), the layouts of the objects it read,
// each as its text and the ordinal of its shape among the shapes of that
// text met anywhere; kept as a hash of the sequence of texts and, per text,
// the sequence of ordinals (consecutive repeats once, 16 at most), and the
// first 256 entries for display.
type sweepSites struct {
	at     *atomTable
	fns    map[*bytecode.Function]int
	protos map[Object]int
	class  map[*shape]sweepClass
	ofText map[string]int
	order  [][2]int
	shown  map[[2]int][]string
	hash   map[[2]int]uint64
	last   map[[2]int]string
	ords   map[sweepSiteText][]int
	texts  map[[2]int][]string
}

type sweepClass struct {
	d, txt string
	k      int
}

type sweepSiteText struct {
	site [2]int
	txt  string
}

func newSweepSites(at *atomTable) *sweepSites {
	return &sweepSites{at: at, fns: map[*bytecode.Function]int{}, protos: map[Object]int{}, class: map[*shape]sweepClass{},
		ofText: map[string]int{}, shown: map[[2]int][]string{}, hash: map[[2]int]uint64{}, last: map[[2]int]string{},
		ords: map[sweepSiteText][]int{}, texts: map[[2]int][]string{}}
}

// layoutText is s's layout as text: its prototype's ordinal, its keys and
// their flags.
func (z *sweepSites) layoutText(s *shape) string {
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

func (z *sweepSites) note(r *Runtime, fn *bytecode.Function, ic int, o Object) {
	s := r.objShape(o)
	c, ok := z.class[s]
	if !ok {
		switch {
		case s == nil:
			c = sweepClass{d: "nil", txt: "nil"}
		case s.unique || s.loose:
			c = sweepClass{d: "own", txt: "own"}
		default:
			txt := z.layoutText(s)
			k := z.ofText[txt]
			z.ofText[txt] = k + 1
			c = sweepClass{d: fmt.Sprintf("%s#%d", txt, k), txt: txt, k: k}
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
	st := sweepSiteText{key, c.txt}
	seq2, ok := z.ords[st]
	if !ok {
		z.texts[key] = append(z.texts[key], c.txt)
	}
	if n := len(seq2); (n == 0 || seq2[n-1] != c.k) && n < 16 {
		z.ords[st] = append(seq2, c.k)
	}
}

// sweepSiteKind is the kind of a site whose reads differ between a, with
// no sweep, and b, with sweeps:
//   - "same": no difference;
//   - "twin-only": per text, one layout, not the first of its text met
//     anywhere: no read more missed;
//   - "one-episode": per text, a second layout met in one run (p q, q p,
//     p q p);
//   - "episodes": per text, layouts met each in one run, never gone back
//     to but for one: each a remake after a sweep;
//   - "capped": as far as seen one of the kinds above, the run's sequence
//     at its 16;
//   - "alternating": two layouts of a text each met in more than one run;
//   - "other": the texts met differ;
//   - "n-multi": a itself met two layouts of a text, and b differs.
//
// The first five are what sweeps may change.
func sweepSiteKind(a, b *sweepSites, site [2]int) string {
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
		st := sweepSiteText{site, txt}
		no, so := a.ords[st], b.ords[st]
		if slices.Equal(no, so) {
			continue
		}
		if len(no) == 1 {
			up(sweepRunsKind(so, len(so) == 16))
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
				up(sweepRunsKind(seq, len(so) == 16))
			}
		}
	}
	return worst
}

// sweepRunsKind is the kind of the layouts b met in place of one a met, in
// order, consecutive repeats once: capped where the sequence is at its
// hook's 16.
func sweepRunsKind(so []int, capped bool) string {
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

// sweepAdmitted reports whether kind is one sweeps may make.
func sweepAdmitted(kind string) bool {
	switch kind {
	case "same", "twin-only", "one-episode", "episodes", "capped":
		return true
	}
	return false
}

// sweepOutcome is what a run gave: its results, the partition of the
// objects reachable from its global by the layout the tree holds for their
// keys, each object's index of the first of its layout, and its reads.
type sweepOutcome struct {
	result string
	part   []int
	desc   []string
	own    string
	sites  *sweepSites
	stats  ShapeStats
}

// sweepWatchReads makes the Go handler table note each property read's
// object in the runtime's sites, for the test's while; the table is the
// process's.
func sweepWatchReads(t *testing.T, sites func(*Runtime) *sweepSites) {
	orig := regTable
	for _, op := range []bytecode.ROp{bytecode.RGetProp, bytecode.RGetMethod} {
		h := orig[op]
		regTable[op] = func(regs *[1 << 16]Value, w bytecode.RInstr, pc int, st *regState) int {
			if o := regs[w.B()]; o.IsObject() {
				if z := sites(st.r); z != nil {
					z.note(st.r, st.cl.fn, int(w.C()), o.Object())
				}
			}
			return h(regs, w, pc, st)
		}
	}
	t.Cleanup(func() { regTable = orig })
}

// sweepRun runs src and then after in a runtime of its own on the Go
// handler table, sweeping every every shapes the tree makes or, at 0,
// never.
func sweepRun(t *testing.T, live map[*Runtime]*sweepSites, src, after string, every int) sweepOutcome {
	r := newTestRuntime(t, Config{}.withNative(false))
	defer r.Close()
	r.seedRandom(42)
	r.SetEvaluator(captureEvaluator)
	if every == 0 {
		r.shapes.sweepAt = maxShapes
	} else {
		r.shapes.sweepEvery = every
		r.shapes.sweepAt = r.shapes.count + every
	}
	z := newSweepSites(r.atoms)
	live[r] = z
	defer delete(live, r)
	run := func(s string) string {
		prog, err := parser.Parse(s, parser.Options{})
		if err != nil {
			return "parse: " + err.Error()
		}
		fn, err := compiler.Compile(prog, compiler.Options{Source: "sweeptiming", Text: s})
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
	var out sweepOutcome
	out.result = run(src)
	if after != "" {
		out.result += " | " + run(after)
	}
	delete(live, r)
	out.sites = z
	// No sweep while the walk asks for the tree's layouts.
	r.shapes.sweepEvery, r.shapes.sweepAt = 0, maxShapes
	first := map[*shape]int{}
	texts := newSweepSites(r.atoms)
	seen := map[Object]bool{}
	var own strings.Builder
	var walk func(o Object)
	walk = func(o Object) {
		if o == 0 || seen[o] || len(out.part) >= 20000 {
			return
		}
		seen[o] = true
		s := r.objShape(o)
		if s != nil && !s.unique && !s.loose {
			s = canonicalShape[struct{}](s)
		}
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
			out.desc = append(out.desc, fmt.Sprintf("%s raw %p dropped %v", texts.layoutText(s), r.objShape(o), r.objShape(o).marks&shapeDropped != 0))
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

// sweepCompare is what differs between a, with no sweep, and b, with
// sweeps, beyond what sweeps may change, and the kinds of the read sites
// that differ.
func sweepCompare(t *testing.T, name string, a, b sweepOutcome) (bad []string, kinds map[string]int) {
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
			d += fmt.Sprintf(": no sweep %d %s, sweeps %d %s", a.part[i], a.desc[i], b.part[i], b.desc[i])
		}
		bad = append(bad, d)
	}
	kinds = map[string]int{}
	for _, k := range a.sites.order {
		kind := sweepSiteKind(a.sites, b.sites, k)
		if kind == "same" {
			continue
		}
		kinds[kind]++
		if !sweepAdmitted(kind) {
			bad = append(bad, fmt.Sprintf("read site %v: %s: no sweep %.300v; sweeps %.300v", k, kind, a.sites.shown[k], b.sites.shown[k]))
		} else if *sweepTimingSites {
			t.Logf("%s: read site %v %s", name, k, kind)
		}
	}
	if len(a.sites.order) != len(b.sites.order) {
		bad = append(bad, fmt.Sprintf("read sites %d against %d", len(a.sites.order), len(b.sites.order)))
	}
	return bad, kinds
}

// sweepTimingScripts are the fast form's: the ways a layout is made and
// kept.
var sweepTimingScripts = map[string]string{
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

// The fast form: each script with no sweep and with a sweep at every shape
// made, then every third.
func TestShapeSweepTiming(t *testing.T) {
	// Serial: wraps the Go handler table runReg indexes (regTable).
	holdCollector(t)
	live := map[*Runtime]*sweepSites{}
	sweepWatchReads(t, func(r *Runtime) *sweepSites { return live[r] })
	names := slices.Sorted(func(yield func(string) bool) {
		for k := range sweepTimingScripts {
			if !yield(k) {
				return
			}
		}
	})
	for _, name := range names {
		src := sweepTimingScripts[name]
		a := sweepRun(t, live, src, "", 0)
		for _, every := range []int{1, 3} {
			b := sweepRun(t, live, src, "", every)
			if b.stats.Sweeps == 0 {
				t.Errorf("%s, a sweep every %d: no sweep", name, every)
			}
			bad, kinds := sweepCompare(t, name, a, b)
			for _, d := range bad {
				t.Errorf("%s, a sweep every %d: %s", name, every, d)
			}
			t.Logf("%s, a sweep every %d: %s; read sites differing %v", name, every, a.result, kinds)
		}
	}
}

var (
	sweepIncludes     = regexp.MustCompile(`(?s)includes:\s*\[([^\]]*)\]`)
	sweepIncludesList = regexp.MustCompile(`(?m)includes:\s*\n((?:\s+-\s*\S+\n)+)`)
	sweepFlagsSkipped = regexp.MustCompile(`flags:.*\b(module|async|raw|CanBlockIsTrue|CanBlockIsFalse)\b`)
	sweepFlagsStrict  = regexp.MustCompile(`flags:.*\bonlyStrict\b`)
)

// sweepTest262 is a test262 test with its harness, or "" for one the long
// form skips: a module, an async test, one that needs the host ($262).
func sweepTest262(root, file string) string {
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
	if sweepFlagsSkipped.MatchString(meta) || strings.Contains(src, "$262") {
		return ""
	}
	var inc []string
	if m := sweepIncludes.FindStringSubmatch(meta); m != nil {
		for _, s := range strings.Split(m[1], ",") {
			if s = strings.TrimSpace(s); s != "" {
				inc = append(inc, s)
			}
		}
	} else if m := sweepIncludesList.FindStringSubmatch(meta); m != nil {
		for _, l := range strings.Split(m[1], "\n") {
			if l = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "-")); l != "" {
				inc = append(inc, l)
			}
		}
	}
	var sb strings.Builder
	if sweepFlagsStrict.MatchString(meta) {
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
func TestShapeSweepTimingLong(t *testing.T) {
	// Serial: wraps the Go handler table runReg indexes (regTable).
	if *sweepTimingList == "" {
		t.Skip("no -sweeptiming.list")
	}
	holdCollector(t)
	live := map[*Runtime]*sweepSites{}
	sweepWatchReads(t, func(r *Runtime) *sweepSites { return live[r] })
	f, err := os.Open(*sweepTimingList)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var prelude string
	if *sweepTimingPrelude != "" {
		b, err := os.ReadFile(*sweepTimingPrelude)
		if err != nil {
			t.Fatal(err)
		}
		prelude = string(b)
	}
	run, skipped, differ, failed := 0, 0, 0, 0
	total := map[string]int{}
	var sweeps ShapeStats
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		item := strings.TrimSpace(sc.Text())
		if item == "" {
			continue
		}
		var src, after string
		switch *sweepTimingKind {
		case "test262":
			src = sweepTest262(*sweepTimingRoot, item)
		case "micro":
			src, after = prelude, fmt.Sprintf("var __r = %s(%s); typeof __r === 'object' && __r !== null && typeof __r.then === 'function' ? 'promise' : String(__r)", item, *sweepTimingN)
		case "wt":
			src = prelude
			after = fmt.Sprintf("var __b = Array.prototype.find.call(__webtoolingSuite, function (b) { return b.name === %q }); var __o = ''; try { for (var __i = 0; __i < 2; __i++) __b.fn(); __o = 'OK' } catch (e) { __o = 'ERR: ' + e } __o", item)
		default:
			t.Fatalf("-sweeptiming.kind %q", *sweepTimingKind)
		}
		if src == "" {
			skipped++
			continue
		}
		run++
		a := sweepRun(t, live, src, after, 0)
		b := sweepRun(t, live, src, after, *sweepTimingEvery)
		s := &sweeps
		s.Sweeps += b.stats.Sweeps
		s.Dropped += b.stats.Dropped
		s.Revived += b.stats.Revived
		s.Migrated += b.stats.Migrated
		s.Remade += b.stats.Remade
		bad, kinds := sweepCompare(t, item, a, b)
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
		if *sweepTimingKind != "test262" || len(kinds) != 0 {
			t.Logf("%s: %.100s; read sites %d, differing %v; sweeps: %v", item, a.result, len(a.sites.order), kinds, b.stats)
		}
	}
	t.Logf("SUMMARY %s, a sweep every %d: %d run, %d skipped, %d with differing read sites, %d failed; differing read sites %v; %d sweeps, %d dropped, %d revived, %d migrated, %d remade",
		*sweepTimingKind, *sweepTimingEvery, run, skipped, differ, failed, total, sweeps.Sweeps, sweeps.Dropped, sweeps.Revived, sweeps.Migrated, sweeps.Remade)
}
