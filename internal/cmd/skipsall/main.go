// Command skipsall reads the `go test -json` output of a round's lanes, a
// file a lane, and prints the tests that skipped in every lane that ran
// them: a test that no lane runs any more, which no lane fails for. Each
// is printed with the lanes that ran it and the first one's skip message.
//
//	go tool test2json < vmjit.log > vmjit.json   # a lane's -v output
//	go run ./internal/cmd/skipsall lanes/*.json
//
// A test the reviewed list names (-reviewed, by default
// internal/cmd/skipsall/reviewed.txt) is printed apart: the list is of the
// tests that skip wherever the lanes run them by design, a line a test --
// its name, a space and why -- and '#' begins a comment. A name the list
// has that ran in some lane is said to be stale, so that the list shrinks
// as its tests come to run. skipsall exits 1 where a test skipped in every
// lane and the list does not name it, and 2 where an entry of the list
// gives no reason, a file cannot be read or holds no test that ran -- a
// lane that prints its packages' results alone, or -v output not made
// -json, is refused rather than taken for one that skipped nothing. A test
// that began and never ended, its lane cut short, counts as having run in
// no lane, and each lane's are named.
//
// A test is known by its name alone, a subtest's whole name: test2json
// gives no package where the go command's -json does, and a lane's -v
// output says it nowhere a test's lines can be told by. Where some lanes run
// other packages' tests too, which no other lane given does, -package names
// the one whose tests the report is of: a lane that ran tests, and none of that
// package's, is passed over and named, and where every lane is, skipsall exits 2.
// A test that skipped as its parent did is no test of its own here: it never ran.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// event is a line of `go test -json`'s output, the fields read of it.
type event struct {
	Action  string
	Package string
	Test    string
	Output  string
}

// lane is what one lane's output says of its tests: which ran to an end
// -- passed, failed or skipped -- which skipped, each skipped one's
// message, and which began and never ended, the lane cut short. others is how
// many tests of other packages than the one asked for it began.
type lane struct {
	name       string
	ran        map[string]bool
	skipped    map[string]bool
	why        map[string]string
	unfinished []string
	others     int
}

// message is a line a test's t.Skip and t.Log write: its file and line,
// then what it says.
var message = regexp.MustCompile(`^\s+\S+_test\.go:\d+: `)

// readLane reads a lane's output, passing over the tests of a package
// other than pkg where the output says one's and pkg is not "". A lane with
// such tests alone has none that ran; a file with no test at all is an error.
func readLane(path, pkg string, r io.Reader) (*lane, error) {
	l := &lane{
		name:    strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)),
		ran:     map[string]bool{},
		skipped: map[string]bool{},
		why:     map[string]string{},
	}
	last := map[string]string{}
	began := map[string]bool{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 1<<26)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var e event
		if err := json.Unmarshal(line, &e); err != nil || e.Test == "" {
			continue
		}
		if pkg != "" && e.Package != "" && e.Package != pkg {
			if e.Action == "run" {
				l.others++
			}
			continue
		}
		switch e.Action {
		case "run":
			began[e.Test] = true
		case "output":
			if message.MatchString(e.Output) {
				last[e.Test] = strings.TrimSpace(e.Output)
			}
		case "pass", "fail":
			l.ran[e.Test] = true
		case "skip":
			l.ran[e.Test], l.skipped[e.Test] = true, true
			if m, ok := last[e.Test]; ok {
				l.why[e.Test] = m
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(began)+l.others == 0 {
		return nil, fmt.Errorf("no test ran in it: give a lane's go test -json output, or its -v output through go tool test2json")
	}
	for _, t := range slices.Sorted(maps.Keys(began)) {
		if !l.ran[t] {
			l.unfinished = append(l.unfinished, t)
		}
	}
	return l, nil
}

// readLanes reads the lanes of paths, apart those in which tests ran but none
// of pkg. It is an error that all are such: the report would be of nothing, and
// say that nothing skips.
func readLanes(paths []string, pkg string) (lanes, over []*lane, err error) {
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			return nil, nil, err
		}
		l, err := readLane(path, pkg, f)
		f.Close()
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", path, err)
		}
		if len(l.ran)+len(l.unfinished) == 0 {
			over = append(over, l)
		} else {
			lanes = append(lanes, l)
		}
	}
	if len(lanes) == 0 {
		return nil, nil, fmt.Errorf("no test of %s ran in any of the %d lanes", pkg, len(paths))
	}
	return lanes, over, nil
}

// readReviewed reads the reviewed list: a test's name and why it skips, a
// line each.
func readReviewed(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string]string{}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, why, _ := strings.Cut(line, " ")
		if strings.TrimSpace(why) == "" {
			return nil, fmt.Errorf("%s:%d: %s gives no reason", path, n, name)
		}
		out[name] = strings.TrimSpace(why)
	}
	return out, sc.Err()
}

// report is what the lanes say together: the tests that skipped in every
// lane that ran them, those the reviewed list names, and its entries that
// ran somewhere.
type report struct {
	skipped, reviewed, stale []string
	lanes                    map[string][]string
	why                      map[string]string
}

func compare(lanes []*lane, reviewed map[string]string) report {
	rep := report{lanes: map[string][]string{}, why: map[string]string{}}
	tests := map[string]bool{}
	for _, l := range lanes {
		for t := range l.ran {
			tests[t] = true
		}
	}
	for _, t := range slices.Sorted(maps.Keys(tests)) {
		everywhere, passed := true, false
		for _, l := range lanes {
			if !l.ran[t] {
				continue
			}
			rep.lanes[t] = append(rep.lanes[t], l.name)
			if !l.skipped[t] {
				everywhere, passed = false, true
				continue
			}
			if rep.why[t] == "" {
				rep.why[t] = l.why[t]
			}
		}
		switch {
		case everywhere && reviewed[t] != "":
			rep.reviewed = append(rep.reviewed, t)
		case everywhere:
			rep.skipped = append(rep.skipped, t)
		case passed && reviewed[t] != "":
			rep.stale = append(rep.stale, t)
		}
	}
	return rep
}

func main() {
	list := flag.String("reviewed", filepath.Join("internal", "cmd", "skipsall", "reviewed.txt"), "the reviewed list: a test that skips everywhere by design, and why, a line each")
	pkg := flag.String("package", "", "read the tests of this package alone, by its import path; output that names no package is taken for its")
	flag.Parse()
	if flag.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: skipsall [-reviewed FILE] [-package PATH] LANE.json...")
		os.Exit(2)
	}
	reviewed, err := readReviewed(*list)
	if err != nil {
		fmt.Fprintln(os.Stderr, "skipsall:", err)
		os.Exit(2)
	}
	lanes, over, err := readLanes(flag.Args(), *pkg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "skipsall:", err)
		os.Exit(2)
	}
	rep := compare(lanes, reviewed)
	for _, l := range lanes {
		fmt.Printf("lane %s: %d tests ran to an end, %d skipped, %d began and never ended\n", l.name, len(l.ran), len(l.skipped), len(l.unfinished))
		for i, t := range l.unfinished {
			if i == 10 {
				fmt.Printf("  and %d more\n", len(l.unfinished)-i)
				break
			}
			fmt.Printf("  never ended: %s\n", t)
		}
	}
	for _, l := range over {
		fmt.Printf("passed over %s: its %d tests are all of other packages\n", l.name, l.others)
	}
	fmt.Printf("skipped in every lane that ran them, %d not on the reviewed list:\n", len(rep.skipped))
	for _, t := range rep.skipped {
		fmt.Printf("  %s (%s): %s\n", t, strings.Join(rep.lanes[t], ", "), rep.why[t])
	}
	fmt.Printf("on the reviewed list, %d:\n", len(rep.reviewed))
	for _, t := range rep.reviewed {
		fmt.Printf("  %s: %s\n", t, reviewed[t])
	}
	if len(rep.stale) != 0 {
		fmt.Printf("on the reviewed list but ran in a lane, %d (take them off it):\n", len(rep.stale))
		for _, t := range rep.stale {
			fmt.Printf("  %s (%s)\n", t, strings.Join(rep.lanes[t], ", "))
		}
	}
	if len(rep.skipped) != 0 {
		os.Exit(1)
	}
}
