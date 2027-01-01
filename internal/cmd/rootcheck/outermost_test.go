package main

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestNothingHeldAboveAnEntry fails for a function around package vm that has a
// reference in a variable alone while an entry of the host's may begin that is the
// outermost. A collection in that entry may leave the frames above it unread: what the
// host has is what the public API gave it, and each of those has a root
// (TestHostIsGivenRoots).
func TestNothingHeldAboveAnEntry(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles the packages with -gcflags=-m and type-checks them")
	}
	t.Parallel()
	ofModule(t)
	for _, tags := range []string{"", "quickjs_jit,quickjs_wasm"} {
		t.Run("tags="+tags, func(t *testing.T) {
			t.Parallel()
			p, err := loaded(tags, "internal/vm", around...)
			if err != nil {
				t.Fatal(err)
			}
			framed, err := framedCalls(p)
			if err != nil {
				t.Fatal(err)
			}
			for _, u := range overOutermost(p, vmRules(), hostEntries, framed) {
				t.Error(u)
			}
			names := map[string]bool{}
			g, done := linked(p, vmRules())
			defer done()
			for _, f := range g.fns {
				names[f.name] = true
			}
			for _, l := range []map[string]string{entersNot, calledIn} {
				for n := range l {
					if !names[n] {
						t.Errorf("no function is called %s", n)
					}
				}
			}
			for n := range hostEntries {
				if !names[n] {
					t.Errorf("no function is called %s", n)
				}
			}
		})
	}
}

// TestAboveSample holds overOutermost to each way a reference lies above an entry, and
// beside each to what is like it and in order.
func TestAboveSample(t *testing.T) {
	t.Parallel()
	dir := filepath.Join("testdata", "above")
	p, err := loadAll(filepath.Join(dir, "engine"), "", filepath.Join(dir, "host"))
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(filepath.Join(dir, "host", "host.go"))
	if err != nil {
		t.Fatal(err)
	}
	var wants, got []string
	for i, l := range strings.Split(string(src), "\n") {
		if strings.HasSuffix(strings.TrimSpace(l), "// want") {
			wants = append(wants, strconv.Itoa(i+1))
		}
	}
	found := overOutermost(p, rules{refs: set("Value"), rooted: set("Runtime")}, set("host.Runtime.enterHost"), set("Runtime.Script"))
	for _, u := range found {
		at := strings.Split(u.at, ":")
		got = append(got, at[len(at)-2])
	}
	slices.Sort(got)
	slices.Sort(wants)
	if len(wants) != 10 || !slices.Equal(got, wants) {
		t.Errorf("findings at lines %v, want %v", got, wants)
		for _, u := range found {
			t.Log(u)
		}
	}
}
