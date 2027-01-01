package vm

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// exoticSites are testdata/exotic_sites.js's parts, which main runs by name.
var exoticSites = []string{"reads", "keyed", "rests", "privates", "stores", "above", "aboveFixed"}

// exoticSitesCheck runs part of testdata/exotic_sites.js in r, each function
// asked of each kind of object six times a round and twice more -- a
// kind's six differ, and the last asked gives the answer -- and holds each
// line to exotic_sites.want's: Node's answers, but for a sloppy store to a
// strict arguments object's callee, whose setter throws whoever calls it,
// and which Node lets go.
func exoticSitesCheck(t *testing.T, r *Runtime, part string, rounds int) {
	t.Helper()
	src, err := os.ReadFile("testdata/exotic_sites.js")
	if err != nil {
		t.Fatal(err)
	}
	all, err := os.ReadFile("testdata/exotic_sites.want")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut("\n"+strings.ReplaceAll(string(all), "\r\n", "\n"), "\n# "+part+"\n")
	if !ok {
		t.Fatalf("exotic_sites.want has no part %s", part)
	}
	rest, _, _ = strings.Cut(rest, "\n# ")
	want := strings.Split(strings.TrimSuffix(rest, "\n"), "\n")
	if _, err := r.Run(compileForTest(t, string(src))); err != nil {
		t.Fatal(err)
	}
	v, err := r.Run(compileForTest(t, fmt.Sprintf("main(%q, %d)", part, 6*rounds+2)))
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(r.strGo(v.String()), "\n")
	if len(got) != len(want) {
		t.Fatalf("%d lines, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] == want[i] {
			continue
		}
		g, w := strings.Split(got[i], " | "), strings.Split(want[i], " | ")
		if len(g) != len(w) {
			t.Errorf("got  %s\nwant %s", got[i], want[i])
			continue
		}
		name, _, _ := strings.Cut(want[i], ": ")
		for k := range w {
			if g[k] != w[k] {
				t.Errorf("%s, object %d: %s, want %s", name, k, g[k], w[k])
			}
		}
	}
}

// Sites by layout give String objects, typed arrays and arguments objects
// what the objects themselves answer, on the native handlers and the Go
// table.
func TestExoticSites(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		for _, part := range exoticSites {
			t.Run(part+map[bool]string{true: "/native", false: "/go"}[native], func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{}.withNative(native))
				defer r.Close()
				exoticSitesCheck(t, r, part, 1)
			})
		}
	}
}
