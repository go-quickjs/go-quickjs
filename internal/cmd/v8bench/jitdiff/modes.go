package main

import (
	"cmp"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	modesFlag  = flag.Bool("modes", false, "compare -tip with itself: its compiles made on the spot, the table's base, with those made in the background, its tip")
	stressFlag = flag.String("stress", "background=1", "with -modes, the background's QJS_JIT_STRESS: background=1 installs each compile at the check after the one it was asked for at, so that two runs compile alike; none leaves the workers their own time. Not background alone, whose compile is installed while it is being asked for: a loop's is asked for again at every check")
)

// The two sides of a table of -modes, and the counters it reads beside the
// ones every table does.
const (
	spotSide       = "on the spot"
	backgroundSide = "in the background"

	onTheSpot       = "compiles on the spot"
	inTheBackground = "compiles prepared for the background"
	builtAgain      = "background compiles built again on the goroutine"
	minorHeap       = "minor collections"
	majorHeap       = "major collections"
	// What scripts allocated in the engine's heap, where nothing collected
	// it (-jitheld), as an object an inlined callee need not make shows.
	heapKB    = "kB the heap took"
	allocated = "Go allocations"

	// Of the functions both modes compiled, as their last codes inline.
	inlinedBytes = "bytes inlined where both compiled"
)

// oneMode are the reasons a call is not inlined for that one mode alone can
// have, each with why: any other that one mode alone has is a question the
// background's snapshot was not asked, or answers otherwise.
var oneMode = map[string]string{
	// The walk that asks ahead what a build may ask has a budget of its own
	// (vm's jitWalkBudget), and a callee past it is prepared, not gathered.
	feedbackNotMade: "the walk's budget ran out",
}

const (
	feedbackNotMade = "callee's feedback not made"
	// severalNotMade is the reason of a call of several functions, one of
	// which a callee not gathered is.
	severalNotMade = "several functions: not made past them"
	notGathered    = "not inlined: not gathered"
)

var (
	reRefused   = regexp.MustCompile(`^  jit: inline refusals: (.*)$`)
	reRefusedIn = regexp.MustCompile(`^  jit: inline refusals by function: (.*)$`)
	reParts     = regexp.MustCompile(`^  jit tier: the runtime goroutine's part: (\d+) compiles on the spot .*?; in the background (\d+) prepared`)
	reAgain     = regexp.MustCompile(`^  jit tier: (\d+) background compiles built again on the goroutine(?:: asked what their snapshot was not: (.*))?`)
	reHeap      = regexp.MustCompile(`^heap: (\d+) minor and (\d+) major collections.*, ([\d.]+) MB committed`)
	reAllocs    = regexp.MustCompile(`^TOTAL\s.*\s(\d+) allocs`)
)

// modeLine takes what -modes compares from a line of a run's output, and
// reports whether it was one with nothing else in it.
func (r *report) modeLine(l string) bool {
	num := func(s string) uint64 { n, _ := strconv.ParseUint(s, 10, 64); return n }
	if m := reRefused.FindStringSubmatch(l); m != nil {
		semis(m[1], r.refused)
		return true
	}
	if m := reRefusedIn.FindStringSubmatch(l); m != nil {
		semis(m[1], r.refusedIn)
		return true
	}
	if m := reParts.FindStringSubmatch(l); m != nil {
		r.modes[onTheSpot] += num(m[1])
		r.modes[inTheBackground] += num(m[2])
		return true
	}
	if m := reAgain.FindStringSubmatch(l); m != nil {
		r.modes[builtAgain] += num(m[1])
		if m[2] != "" {
			r.asked = append(r.asked, m[2])
		}
		return true
	}
	if m := reHeap.FindStringSubmatch(l); m != nil {
		r.modes[minorHeap] += num(m[1])
		r.modes[majorHeap] += num(m[2])
		mb, _ := strconv.ParseFloat(m[3], 64)
		r.modes[heapKB] += uint64(float64(mb*1000) + 0.5)
		return true
	}
	if m := reAllocs.FindStringSubmatch(l); m != nil {
		r.modes[allocated] += num(m[1])
	}
	return false
}

// modeArgs are the arguments and the environment of a run of -modes, held
// or not, that has its compiles in the background or on the spot. Neither
// makes a compile twice, as -jitheld does: the micro-benchmarks, which run
// until a time has passed, would run less where it is made on the spot.
func modeArgs(background, held bool, stress string) (args, env []string) {
	if held {
		args = append(args, "-jitonce")
	}
	if !background {
		return args, nil
	}
	if stress != "none" {
		env = []string{"QJS_JIT_STRESS=" + stress}
	}
	return append(args, "-jitbackground"), env
}

// stressFile is the file of -out that holds the background's -stress, which
// a table made later (-diff) names.
const stressFile = "stress.txt"

func keepStress(dir, stress string) error {
	return os.WriteFile(filepath.Join(dir, stressFile), []byte(stress+"\n"), 0o644)
}

// stressLine is the table's line on how the background of the runs in dir
// was scheduled, and what its counts serve.
func stressLine(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, stressFile))
	switch stress := strings.TrimSpace(string(b)); {
	case err != nil:
		return "The background's setting was not recorded."
	case stress == "none":
		return "The background: real workers (-stress none). Its counts are what a program has; which compiles it makes differs from run to run."
	default:
		return "The background: QJS_JIT_STRESS=" + stress + " (-stress). Its counts compare the two modes; they are no amounts or rates of a program's, which -stress none gives."
	}
}

// modeProblems are what makes the runs of b say nothing of the two modes:
// a side whose compiles were not made as its name says.
func modeProblems(base, tip *report) []string {
	var out []string
	if n := base.modes[inTheBackground]; n != 0 {
		out = append(out, fmt.Sprintf("the run on the spot prepared %d compiles for the background", n))
	}
	if base.counters["compiled"] != 0 && tip.modes[inTheBackground] == 0 {
		out = append(out, "the run in the background prepared no compile for it")
	}
	return out
}

// apart reports whether base and tip differ, either way, by more than a
// share of the larger and by least or more.
func apart(base, tip uint64, share float64, least uint64) bool {
	lo, hi := min(base, tip), max(base, tip)
	return hi-lo >= least && float64(hi-lo) > share*float64(hi)
}

// modeFlags are the differences between the modes that the inlining's
// decisions, the snapshots and the heap show: base ran on the spot, tip in
// the background.
func modeFlags(b bench, base, tip *report) []flagRow {
	var rows []flagRow
	add := func(kind, what, bv, tv, known string) {
		rows = append(rows, flagRow{bench: b, kind: kind, what: what, base: bv, tip: tv, id: kind + "|" + what, known: known})
	}
	both := func(f string) bool { return base.compiled[f] > 0 && tip.compiled[f] > 0 }
	for _, why := range slices.Sorted(keysOf(base.refused, tip.refused)) {
		bn, tn := base.refused[why], tip.refused[why]
		switch {
		case bn == 0 || tn == 0:
			known := oneMode[why]
			if why == severalNotMade && bn == 0 && tip.counters[notGathered] != 0 {
				known = "a callee of theirs not gathered, " + oneMode[feedbackNotMade]
			}
			if from := cmp.Or(bn, tn); known == "" && refusedOnlyIn(base, tip, why, from, both) {
				known = "in functions that mode alone compiled"
			}
			bv, tv := refusals(base, why), refusals(tip, why)
			add("refused in one mode only", why, bv, tv, known)
		case apart(bn, tn, 0.2, 5):
			add("refused", why, strconv.FormatUint(bn, 10), fmt.Sprintf("%d (%s)", tn, ratio(bn, tn)), "")
		}
	}
	// What is inlined compares function by function: when each is compiled,
	// and which are, goes with when the code of its callers is there.
	for _, f := range slices.Sorted(keysOf(base.inlined, tip.inlined)) {
		if bn, tn := base.inlined[f], tip.inlined[f]; both(f) && apart(bn, tn, 0.1, 20) {
			add("inlined, bytes of the last code", f, strconv.FormatUint(bn, 10), fmt.Sprintf("%d (%+.0f%%)", tn, percent(bn, tn)), "")
		}
	}
	for _, c := range []struct {
		name  string
		share float64
		least uint64
	}{{minorHeap, 0.1, 5}, {majorHeap, 0.1, 5}, {heapKB, 0.05, 1000}} {
		if bn, tn := base.modes[c.name], tip.modes[c.name]; tn > bn && apart(bn, tn, c.share, c.least) {
			add("allocated", c.name, strconv.FormatUint(bn, 10), fmt.Sprintf("%d (%+.0f%%)", tn, percent(bn, tn)), "")
		}
	}
	// The compiles that asked what their snapshot was not asked, with what.
	if n := tip.modes[builtAgain]; n != 0 {
		tv := strconv.FormatUint(n, 10)
		if len(tip.asked) != 0 {
			tv += " (" + strings.Join(tip.asked, "; ") + ")"
		}
		add("missed", builtAgain, "0", tv, "")
	}
	return rows
}

func percent(base, tip uint64) float64 {
	return 100 * (float64(tip) - float64(base)) / float64(max(base, 1))
}

// refusedAt are r's refusals for why, by function.
func refusedAt(r *report, why string) map[string]uint64 {
	at := map[string]uint64{}
	for k, c := range r.refusedIn {
		if f, ok := strings.CutPrefix(k, why+" in "); ok {
			at[f] += c
		}
	}
	return at
}

// refusedOnlyIn reports whether none of the n refusals for why, which one of
// the two has, is in a function both compiled, by their list of functions,
// which must have them all.
func refusedOnlyIn(base, tip *report, why string, n uint64, both func(string) bool) bool {
	var listed uint64
	for _, r := range []*report{base, tip} {
		for f, c := range refusedAt(r, why) {
			if both(f) {
				return false
			}
			listed += c
		}
	}
	return listed == n
}

// refusals is r's count of refusals for why, with the functions that have
// the most of them.
func refusals(r *report, why string) string {
	at := refusedAt(r, why)
	names := slices.SortedFunc(maps.Keys(at), func(x, y string) int {
		if at[x] != at[y] {
			return int(at[y]) - int(at[x])
		}
		return strings.Compare(x, y)
	})
	var parts []string
	for _, f := range names[:min(len(names), 3)] {
		parts = append(parts, fmt.Sprintf("%s %d", f, at[f]))
	}
	s := strconv.FormatUint(r.refused[why], 10)
	if len(parts) != 0 {
		s += " (in " + strings.Join(parts, ", ") + ")"
	}
	return s
}

// modeTotals are the suites' sums of what the two modes did, the table's
// first part.
type modeTotals map[string]*[2]map[string]uint64

func (t modeTotals) add(b bench, base, tip *report) {
	if t[b.suite] == nil {
		t[b.suite] = &[2]map[string]uint64{{}, {}}
	}
	for i, r := range []*report{base, tip} {
		s := t[b.suite][i]
		for _, k := range []string{"compiled", "callees inlined", "inlined instructions", "guard failures", "exits to Go"} {
			s[k] += r.counters[k]
		}
		for k, n := range r.modes {
			s[k] += n
		}
		for _, n := range r.refused {
			s["calls refused"] += n
		}
		for f, n := range r.inlined {
			if base.compiled[f] > 0 && tip.compiled[f] > 0 {
				s[inlinedBytes] += n
			}
		}
	}
}

func (t modeTotals) write(w *strings.Builder) {
	fmt.Fprintf(w, "\n## The suites' sums, %s → %s\n\n", spotSide, backgroundSide)
	cols := []string{"compiled", inlinedBytes, "callees inlined", "inlined instructions", "calls refused", "guard failures", "exits to Go", minorHeap, majorHeap, heapKB, allocated, builtAgain}
	fmt.Fprintf(w, "| suite | %s |\n|---|%s\n", strings.Join(cols, " | "), strings.Repeat("---:|", len(cols)))
	for _, s := range slices.Sorted(maps.Keys(t)) {
		var cells []string
		for _, c := range cols {
			b, u := t[s][0][c], t[s][1][c]
			if c == builtAgain {
				cells = append(cells, strconv.FormatUint(u, 10))
				continue
			}
			cells = append(cells, fmt.Sprintf("%d → %d (%+.1f%%)", b, u, percent(b, u)))
		}
		fmt.Fprintf(w, "| %s | %s |\n", s, strings.Join(cells, " | "))
	}
}
