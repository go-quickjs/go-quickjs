package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestCompare holds which tests the lanes report: one that skipped in
// every lane that ran it, unless the reviewed list names it; one the list
// names that ran in a lane, stale; one that passed somewhere, nothing;
// one that began and never ended in a lane, run in it not at all, so that
// TestCut's skip in b is its only lane's.
func TestCompare(t *testing.T) {
	t.Parallel()
	read := func(name, src string) *lane {
		t.Helper()
		l, err := readLane(name+".json", "", strings.NewReader(src))
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	a := read("a", `{"Action":"run","Test":"TestGone"}
{"Action":"output","Test":"TestGone","Output":"    x_test.go:12: not asked\n"}
{"Action":"skip","Test":"TestGone"}
{"Action":"run","Test":"TestKept"}
{"Action":"skip","Test":"TestKept"}
{"Action":"run","Test":"TestSome"}
{"Action":"skip","Test":"TestSome"}
{"Action":"run","Test":"TestOld"}
{"Action":"pass","Test":"TestOld"}
{"Action":"run","Test":"TestCut"}
not JSON
`)
	b := read("b", `{"Action":"run","Test":"TestGone"}
{"Action":"skip","Test":"TestGone"}
{"Action":"run","Test":"TestSome"}
{"Action":"pass","Test":"TestSome"}
{"Action":"run","Test":"TestCut"}
{"Action":"skip","Test":"TestCut"}
`)
	rep := compare([]*lane{a, b}, map[string]string{"TestKept": "by design", "TestOld": "once"})
	if !slices.Equal(rep.skipped, []string{"TestCut", "TestGone"}) || !slices.Equal(rep.reviewed, []string{"TestKept"}) || !slices.Equal(rep.stale, []string{"TestOld"}) {
		t.Errorf("skipped %v, reviewed %v, stale %v", rep.skipped, rep.reviewed, rep.stale)
	}
	if !slices.Equal(a.unfinished, []string{"TestCut"}) || len(b.unfinished) != 0 {
		t.Errorf("never ended: %v and %v", a.unfinished, b.unfinished)
	}
	if got := rep.why["TestGone"]; got != "x_test.go:12: not asked" || !slices.Equal(rep.lanes["TestGone"], []string{"a", "b"}) {
		t.Errorf("TestGone: %q in %v", got, rep.lanes["TestGone"])
	}
}

// TestNoTestRan holds that a file in which no test ran -- a lane that
// prints its packages' results alone, -v output not made -json, an empty
// file -- is refused, not taken for a lane that skipped nothing.
func TestNoTestRan(t *testing.T) {
	t.Parallel()
	for _, src := range []string{"", "ok  \tgithub.com/go-quickjs/go-quickjs/internal/vm\t12.3s\n", "=== RUN   TestA\n--- SKIP: TestA (0.00s)\n", `{"Action":"output","Output":"PASS\n"}`} {
		if _, err := readLane("lane.json", "", strings.NewReader(src)); err == nil || !strings.Contains(err.Error(), "no test ran") {
			t.Errorf("%q: %v", src, err)
		}
	}
}

// TestOtherPackages holds what -package makes of lanes that ran other packages'
// tests: one with none of the package's is passed over, whatever its place among
// the files, and the others are reported as they are without it; a file in which
// no test ran is refused beside them, and so are lanes that are all passed over,
// which would report that nothing skips.
func TestOtherPackages(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := func(name, src string) string {
		t.Helper()
		path := filepath.Join(dir, name+".json")
		if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	root := file("root", `{"Action":"run","Package":"m","Test":"TestRoot"}
{"Action":"run","Package":"m","Test":"TestRoot/a"}
{"Action":"skip","Package":"m","Test":"TestRoot/a"}
{"Action":"pass","Package":"m","Test":"TestRoot"}
`)
	every := file("every", `{"Action":"run","Package":"m","Test":"TestBoth"}
{"Action":"pass","Package":"m","Test":"TestBoth"}
{"Action":"run","Package":"m/vm","Test":"TestBoth"}
{"Action":"skip","Package":"m/vm","Test":"TestBoth"}
`)
	cut := file("cut", `{"Action":"run","Package":"m/vm","Test":"TestBoth"}
`)
	none := file("none", `{"Action":"output","Package":"m","Output":"PASS\n"}
`)
	lanes, over, err := readLanes([]string{root, every, cut}, "m/vm")
	if err != nil {
		t.Fatal(err)
	}
	names := func(lanes []*lane) (out []string) {
		for _, l := range lanes {
			out = append(out, l.name)
		}
		return out
	}
	if !slices.Equal(names(lanes), []string{"every", "cut"}) || !slices.Equal(names(over), []string{"root"}) || over[0].others != 2 {
		t.Errorf("read %v, passed over %v", names(lanes), names(over))
	}
	if rep := compare(lanes, nil); !slices.Equal(rep.skipped, []string{"TestBoth"}) {
		t.Errorf("skipped %v, not m/vm's TestBoth", rep.skipped)
	}
	for _, c := range []struct {
		paths []string
		want  string
	}{
		{[]string{root, every, none}, "none.json: no test ran in it"},
		{[]string{root, root}, "no test of m/vm ran in any of the 2 lanes"},
	} {
		if _, _, err := readLanes(c.paths, "m/vm"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v, not %s", c.paths, err, c.want)
		}
	}
}
