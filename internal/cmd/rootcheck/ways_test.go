package main

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestWaysSample holds the graph to each way that a call can come to what it calls: what
// is held over one that may collect is found, and a call of which nothing says what it
// calls is among those the tool prints.
func TestWaysSample(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"ways", "public"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join("testdata", name)
			p, err := loadAll(dir, "")
			if err != nil {
				t.Fatal(err)
			}
			p.public = set("public")
			src, err := os.ReadFile(filepath.Join(dir, name+".go"))
			if err != nil {
				t.Fatal(err)
			}
			r := rules{refs: set("Value"), rooted: set("Runtime"), sinks: set("Runtime.collect")}
			want := regexp.MustCompile(`// want( lost)?\r?$`)
			var wants, got []string
			lost := 0
			for i, l := range strings.Split(string(src), "\n") {
				if m := want.FindStringSubmatch(l); m != nil && i > 6 {
					wants = append(wants, strconv.Itoa(i+1))
					if m[1] != "" {
						lost++
					}
				}
			}
			found := check(p, r)
			for _, h := range found {
				got = append(got, strconv.Itoa(p.fset.Position(h.pos).Line))
			}
			if !slices.Equal(got, wants) {
				t.Errorf("findings at lines %v, want %v", got, wants)
				for _, h := range found {
					t.Log(h.String(p))
				}
			}
			g := newGraph(p)
			g.link(r.sinks, nil)
			if l := g.lostCalls(); len(l) != lost {
				t.Errorf("%d calls of which it is not known what they call, want %d: %v", len(l), lost, l)
			}
		})
	}
}
