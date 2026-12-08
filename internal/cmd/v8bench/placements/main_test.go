package main

import (
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestPadFunctionsOccupy32Bytes(t *testing.T) {
	dir := t.TempDir()
	for p := range nPads {
		body := strings.Replace(string(padFile(p, 4, 0)), "package vm", "package main", 1)
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("pad%d.go", p)), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, arch := range []string{"amd64", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			binary := filepath.Join(dir, "pads-"+arch)
			args := []string{"build", "-o", binary, "main.go"}
			for p := range nPads {
				args = append(args, fmt.Sprintf("pad%d.go", p))
			}
			cmd := exec.Command("go", args...)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("build padding: %v\n%s", err, output)
			}
			output, err := exec.Command("go", "tool", "nm", "-size", binary).Output()
			if err != nil {
				t.Fatal(err)
			}
			// The closures' pad's functions are its array's literals,
			// main.init.funcM, numbered from 1 in order.
			closures := regexp.MustCompile(`^main\.init\.func(\d+)$`)
			found := 0
			var addresses [nPads][4]uint64
			for _, line := range strings.Split(string(output), "\n") {
				fields := strings.Fields(line)
				// A closure is a local symbol (t).
				if len(fields) != 4 || fields[2] != "T" && fields[2] != "t" {
					continue
				}
				var p, n int
				if m := closures.FindStringSubmatch(fields[3]); m != nil {
					p = closurePad
					n, _ = strconv.Atoi(m[1])
					n--
				} else if !strings.HasPrefix(fields[3], "main.padF") {
					continue
				} else if _, err := fmt.Sscanf(fields[3], "main.padF%d_%d", &p, &n); err != nil {
					t.Fatal(err)
				}
				address, err := strconv.ParseUint(fields[0], 16, 64)
				if err != nil {
					t.Fatal(err)
				}
				addresses[p][n] = address
				found++
			}
			if found != 4*nPads {
				t.Fatalf("found %d padding functions, want %d", found, 4*nPads)
			}
			for p := range addresses {
				for n := 1; n < 4; n++ {
					if addresses[p][n]-addresses[p][n-1] != 32 {
						t.Fatalf("padding must occupy a 32-byte slot: %x", addresses[p])
					}
				}
			}
		})
	}
}

// TestDesignBalanced pins that over the eight placements every target is at
// each phase four times, and every pair of targets in each combination of
// phases twice: what keeps a change from being measured at the placements
// that happen to suit it.
func TestDesignBalanced(t *testing.T) {
	var ones [nPads + 1]int
	var pairs [nPads + 1][nPads + 1][4]int
	for n := range 8 {
		// The targets' phases, and the data's as a factor of its own.
		var d [nPads + 1]int
		dn := design(n)
		copy(d[:], dn[:])
		d[nPads] = dataPhase(n) / 32
		for i := range d {
			ones[i] += d[i]
			for j := i + 1; j < len(d); j++ {
				pairs[i][j][2*d[i]+d[j]]++
			}
		}
	}
	for i := range ones {
		if ones[i] != 4 {
			t.Errorf("target %d is at phase 1 in %d placements, want 4", i, ones[i])
		}
		for j := i + 1; j < len(ones); j++ {
			for c, got := range pairs[i][j] {
				if got != 2 {
					t.Errorf("targets %d and %d are in combination %d in %d placements, want 2", i, j, c, got)
				}
			}
		}
	}
}

// TestPadCountsReachTheDesign pins that the pads padCounts chooses put the
// targets at the design's phases, wherever the targets start: a pad of m
// slots moves its target and every later one by 32*m bytes, the targets
// in the pads' order.
func TestPadCountsReachTheDesign(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for range 1000 {
		var ref [nPads]uint64
		a := uint64(0x140000000) + uint64(rng.Intn(1<<20))*32
		for _, i := range order {
			ref[i] = a
			a += uint64(rng.Intn(1<<16)) * 32
		}
		// A build without the JIT has no jitLeafGo: half of these.
		if rng.Intn(2) == 0 {
			ref[1] = 0
		}
		for n := range 8 {
			counts := padCounts(ref, n)
			var got [nPads]uint64
			shift := uint64(0)
			for _, i := range order {
				shift += uint64(counts[i]) * 32
				if ref[i] != 0 {
					got[i] = ref[i] + shift
				}
			}
			if !phasesMatch(got, n) {
				t.Fatalf("ref %x, placement %d: pads %v give phases %v, want %v", ref, n, counts, phases(got), design(n))
			}
		}
	}
}

// targetAddrs finds each target by its symbol's end: a Go function's, not
// the ABI0 wrapper of one (jitLeafGo.abi0), and an assembly function's by
// its ABI0 symbol; an optional target may be absent, another may not.
func TestTargetAddrs(t *testing.T) {
	const vm = "github.com/go-quickjs/go-quickjs/internal/vm."
	nm := strings.Join([]string{
		"140001000 T " + vm + "(*Runtime).callObject",
		"140002000 T " + vm + "jitLeafGo.abi0",
		"140003000 T " + vm + "(*Runtime).runReg",
		"140003400 T " + vm + "(*Runtime).runRegNot",
		"140004000 T " + vm + "rhCallW",
		"140005000 T " + vm + "(*Runtime).nativeDrive",
		"140006000 T " + vm + "regNativeHandlers.abi0",
		"140007000 D " + vm + "padSink",
	}, "\n")
	got, err := targetAddrs([]byte(nm))
	if err != nil {
		t.Fatal(err)
	}
	want := [nPads]uint64{0x140001000, 0, 0x140003000, 0x140004000, 0x140005000, 0x140006000}
	if got != want {
		t.Errorf("targets at %x, want %x", got, want)
	}
	if _, err := targetAddrs([]byte(strings.Replace(nm, "rhCallW", "rhCall", 1))); err == nil {
		t.Error("a build without rhCallW passed")
	}
}

// TestPadsInOrder pins order to the order the pads' files sort in, which
// is where the linker lays them out, and checks each pad sorts before the
// file of the target it moves.
func TestPadsInOrder(t *testing.T) {
	for i := 1; i < nPads; i++ {
		if a, b := filepath.Base(pads[order[i-1]]), filepath.Base(pads[order[i]]); a >= b {
			t.Errorf("pad %s sorts after %s, but order puts it before", a, b)
		}
	}
	before := map[string]string{
		"jit_leaf_pad.go":  "jit_leaffast.go",
		"native_r_pad.go":  "native_run.go",
		"reg_ru_pad.go":    "reg_run.go",
		"reg_run_b_pad.go": "reg_run_call.go",
		"vm_b_pad.go":      "vm_call.go",
	}
	for _, p := range pads {
		base := filepath.Base(p)
		target, ok := before[base]
		if !ok {
			continue
		}
		if base >= target {
			t.Errorf("pad %s does not sort before %s", base, target)
		}
		if _, err := os.Stat(filepath.Join("..", "..", "..", "vm", target)); err != nil {
			t.Errorf("pad %s's target file: %v", base, err)
		}
	}
}

// A benchmark whose name has a hyphen -- Web Tooling's babel-minify,
// source-map and uglify-js -- is compared too: its line of the fixed mode
// and its runs' times (-perrun) are read, as every other's. Both had been
// read as \w+ alone, and the three were left out of every comparison.
func TestHyphenatedNamesCompared(t *testing.T) {
	// Serial: sets the environment (t.Setenv), which the fake build reads.
	out := fakeBuild(t, "new")
	t.Setenv(fakeNamesEnv, "babel-minify,uglify-js,Long")
	got := figures(t, out, "", runConfig{perRun: true})
	for _, name := range []string{"babel-minify", "uglify-js"} {
		if w, ok := got[name]; !ok || w.ms != 20 || w.reps != 10 || w.first != 100 {
			t.Errorf("%s: %+v (found %v), want a steady 20 ms over 10 runs, its first 100", name, w, ok)
		}
	}
	if l := got["Long"]; l.ms != 1800 {
		t.Errorf("Long: %v ms, want 1800", l.ms)
	}
	if tot := got["TOTAL"]; tot.ms != 1840 {
		t.Errorf("TOTAL %v, want 1840", tot.ms)
	}
}
