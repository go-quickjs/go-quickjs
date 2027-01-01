package main

import (
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestNothingIsLeftKept holds each built-in, each function that native code calls and each
// that the host does to letting go of what it has the collector keep: nobody that calls one
// opens a scope for it. What one leaves stays until the entry of the host's ends, with all
// that it names.
func TestNothingIsLeftKept(t *testing.T) {
	if testing.Short() {
		t.Skip("type-checks package vm and those that use it")
	}
	t.Parallel()
	ofModule(t)
	r := vmScopeRules()
	needed := map[string]bool{}
	t.Run("builds", func(t *testing.T) {
		// Serial: what follows waits for it.
		for _, tags := range []string{"", "quickjs_jit,quickjs_wasm"} {
			p, err := loaded(tags, "internal/vm", around...)
			if err != nil {
				t.Fatal(err)
			}
			found, used := checkScopes(p, r)
			for _, l := range found {
				t.Error(l.String(p))
			}
			for n := range used {
				if r.reasons[n].plain && tags != "" {
					t.Errorf("the WebAssembly engine is there, and it is not known what %s calls", n)
				}
			}
			maps.Copy(needed, used)
		}
	})
	for n, why := range r.reasons {
		file, line, _ := strings.Cut(why.line, ": ")
		src, err := os.ReadFile(filepath.Join("..", "..", "..", filepath.FromSlash(file)))
		if err != nil || line == "" || strings.Count(string(src), line) != 1 {
			t.Errorf("the reason for %s rests on a line that is not there: %s (%v)", n, why.line, err)
		}
	}
	for _, n := range slices.Concat(slices.Collect(maps.Keys(r.reasons)), slices.Collect(maps.Keys(r.unasked))) {
		if !needed[n] && allCode(t) {
			t.Errorf("vmScopeRules has a reason for %s, which nothing needs", n)
		}
	}
}

// TestScopesSample holds what checkScopes finds to the lines of testdata/scopes that say so.
func TestScopesSample(t *testing.T) {
	t.Parallel()
	dir := filepath.Join("testdata", "scopes", "vm")
	p, err := loadAll(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(filepath.Join(dir, "vm.go"))
	if err != nil {
		t.Fatal(err)
	}
	r := vmScopeRules()
	r.keeps[0].sinks, r.always = set("Runtime.Pin"), set("hosts$1", "hostsInScope$1")
	r.reasons = map[string]scopeReason{
		"step: next": {to: "pinning", why: "true"}, "stepped: next": {to: "leaving", why: "of another than it may come to"}, "unknown: r.maker": {why: "of no call"}}
	r.unasked = map[string]string{}
	want := regexp.MustCompile(`// want ([a-z ]+)$`)
	var wants, got []string
	for i, l := range strings.Split(strings.ReplaceAll(string(src), "\r", ""), "\n") {
		if m := want.FindStringSubmatch(l); m != nil {
			for _, w := range strings.Fields(m[1]) {
				wants = append(wants, strconv.Itoa(i+1)+" "+w)
			}
		}
	}
	found, used := checkScopes(p, r)
	for _, l := range found {
		got = append(got, strconv.Itoa(p.fset.Position(l.at).Line)+" "+l.what)
	}
	slices.Sort(wants)
	slices.Sort(got)
	if !slices.Equal(got, wants) {
		t.Errorf("found %q\nwant %q", got, wants)
		for _, l := range found {
			t.Log(l.String(p))
		}
	}
	if !maps.Equal(used, map[string]bool{"step: next": true}) {
		t.Errorf("the reasons needed are %v", used)
	}
}
