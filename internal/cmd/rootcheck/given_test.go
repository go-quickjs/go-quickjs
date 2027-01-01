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

// TestHostIsGivenRoots fails for each error or value that the public packages give the
// host, by a function's result, an exported field or a call of the host's code, which no
// root of the host's keeps: the script may let go of it, and the host has it still.
func TestHostIsGivenRoots(t *testing.T) {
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
			for _, g := range givenHosts(p, vmRules(), "main") {
				t.Error(g)
			}
		})
	}
}

// TestGivenSample holds givenHosts to the sample's lines.
func TestGivenSample(t *testing.T) {
	t.Parallel()
	dir := filepath.Join("testdata", "given")
	p, err := loadAll(filepath.Join("testdata", "sample"), "", dir)
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(filepath.Join(dir, "given.go"))
	if err != nil {
		t.Fatal(err)
	}
	r := rules{
		refs: set("Value", "Object"), rooted: set("Runtime", "given.Value"), rootOf: map[string]string{"given.Value": "root"},
		sinks: set("Runtime.collect"), words: true,
	}
	var wants, got []int
	want := regexp.MustCompile(`// want\r?$`)
	for i, l := range strings.Split(string(src), "\n") {
		if want.MatchString(l) && i > 4 {
			wants = append(wants, i+1)
		}
	}
	found := givenHosts(p, r)
	for _, g := range found {
		n, _ := strconv.Atoi(g.at[strings.LastIndexByte(g.at, ':')+1:])
		got = append(got, n)
	}
	slices.Sort(got)
	if !slices.Equal(got, wants) {
		t.Errorf("findings at lines %v, want %v", got, wants)
		for _, g := range found {
			t.Log(g)
		}
	}
}
