package main

import (
	"fmt"
	gobuild "go/build"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// padDecl is a pad's declaration: a function's or a generic's in a Go file,
// a function's in an assembly one.
var padDecl = regexp.MustCompile(`(?m)^(?:func layoutPad([A-Z]+)[\[(]|TEXT ·layoutPad([A-Z]+)\(SB\))`)

// padsBuilt are the code levers whose pads c builds, by the files under
// root that declare them.
func padsBuilt(root string, c *config) (map[string]string, error) {
	ctx := gobuild.Default
	ctx.GOOS, ctx.GOARCH, ctx.CgoEnabled, ctx.BuildTags = c.goos, c.goarch, false, nil
	if c.jit {
		ctx.BuildTags = append(ctx.BuildTags, "quickjs_jit")
	}
	if c.wasm {
		ctx.BuildTags = append(ctx.BuildTags, "quickjs_wasm")
	}
	dirs := []string{vmDir}
	for _, o := range outerDirs() {
		dirs = append(dirs, o.dir)
	}
	pads := map[string]string{}
	for _, dir := range dirs {
		dir := filepath.Join(root, filepath.FromSlash(dir))
		files, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			if x := filepath.Ext(f.Name()); x != ".go" && x != ".s" {
				continue
			}
			b, err := os.ReadFile(filepath.Join(dir, f.Name()))
			if err != nil {
				return nil, err
			}
			decls := padDecl.FindAllStringSubmatch(string(b), -1)
			if decls == nil {
				continue
			}
			if in, err := ctx.MatchFile(dir, f.Name()); err != nil {
				return nil, err
			} else if !in {
				continue
			}
			for _, d := range decls {
				pads[d[1]+d[2]] = f.Name()
			}
		}
	}
	return pads, nil
}

// jitOnly says whether what l's pad comes before is built with the JIT
// alone: the pad itself, a file every build has, holds nothing without. A
// generic or a method there may be one that other code calls too (MJB).
func jitOnly(l lever) bool {
	for _, p := range positions {
		if l.name == p.name || l.name == "G"+p.name || l.name == "M"+p.name {
			return strings.HasPrefix(p.file, "jit_")
		}
	}
	for _, a := range asmPads {
		if l.name == a.name {
			return strings.HasPrefix(a.prefix, "jit_")
		}
	}
	o, ok := outerOf(l.name)
	return ok && (o.dir == "internal/jit" || strings.HasSuffix(o.dir, "routines"))
}

// unanchored says, a line each, what t's configurations and the pads under
// root do not have of each other: a pad a configuration builds that holds
// no anchor there, its own or, a position's, its generic's or its
// method's, but what holds the JIT's code in a build without; an anchor
// whose pad the configuration does not build, or whose code; and a lever
// of the tool's no configuration builds a pad for.
func unanchored(root string, t *targets) ([]string, error) {
	var out []string
	built := map[string]bool{}
	for _, c := range t.configs {
		pads, err := padsBuilt(root, c)
		if err != nil {
			return nil, err
		}
		anchored := map[string]bool{}
		for _, a := range c.anchors {
			anchored[a.lever] = true
		}
		for _, l := range levers() {
			name := fmt.Sprintf("%s/%s %s: %s", c.goos, c.goarch, kinds[[2]bool{c.jit, c.wasm}], l.name)
			file, is := pads[l.name]
			built[l.name] = built[l.name] || is || l.kind == 'd'
			switch {
			case l.kind == 'd':
				// Variables of the platform's file, which every build has.
				if !anchored[l.name] {
					out = append(out, name+" has no anchor")
				}
			case l.kind != 'g' && anchored[l.name] && !c.jit && jitOnly(l):
				out = append(out, name+" has an anchor in a build without the JIT")
			case is && (c.jit || !jitOnly(l)) && !anchored[l.name] && !(l.kind == 'f' && (anchored["G"+l.name] || anchored["M"+l.name])):
				out = append(out, fmt.Sprintf("%s's pad (%s) has no anchor", name, file))
			case !is && anchored[l.name]:
				out = append(out, name+" has an anchor and no pad")
			}
		}
	}
	for _, l := range levers() {
		// A generic pad no configuration anchors is not written.
		if l.kind != 'g' && !built[l.name] {
			out = append(out, l.name+" has no pad in any configuration")
		}
	}
	return out, nil
}

// Every pad holds something, in every configuration that builds it, and
// every anchor has a pad to hold it. A pad without an anchor is as good as
// none, and nothing else says so: TestLayoutLock compares the anchors the
// targets file has. WM's lines were lost so when a commit of pads, which
// had recorded them, was made again by the generator, which keeps the
// anchors it finds.
func TestEveryPadAnchored(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..", "..")
	tg, err := readTargets(filepath.Join(root, filepath.FromSlash(targetsRel)))
	if err != nil {
		t.Fatal(err)
	}
	missing, err := unanchored(root, tg)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range missing {
		t.Error(m)
	}
	if len(tg.configs) == 0 {
		t.Fatal("no configurations")
	}

	// It sees each of them: a position's anchor gone from one
	// configuration, and an anchor of a pad the JIT's builds alone have.
	c := tg.configs[0]
	if c.jit {
		t.Fatal("the first configuration has the JIT")
	}
	i := slices.IndexFunc(c.anchors, func(a anchor) bool { return a.lever == "Q" })
	if i < 0 {
		t.Fatal("no anchor Q")
	}
	c.anchors[i].lever = "JB"
	seen, err := unanchored(root, tg)
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) != len(missing)+2 {
		t.Errorf("Q's anchor made JB's in a build without the JIT: %d more lines, want 2: %q", len(seen)-len(missing), seen)
	}
}
