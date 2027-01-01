package main

import (
	"bufio"
	"bytes"
	"cmp"
	"debug/buildinfo"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
)

// lockPath is the layout lock's targets, from the repository's root.
const lockPath = "internal/vm/layoutlock.txt"

// anchor is one of the layout lock's: a symbol and where it must be,
// modulo 64 where it is one of the Go runtime's variables (data), whose
// levers' names begin with D and have a second letter, else modulo 4,096.
type anchor struct {
	name   string
	target uint64
	data   bool
}

// span is what a's place is taken modulo.
func (a anchor) span() uint64 {
	if a.data {
		return 64
	}
	return 4096
}

// lock is the layout lock's targets file: the toolchain they are of and
// each configuration's anchors, by GOOS/GOARCH KIND.
type lock struct {
	toolchain string
	configs   map[string][]anchor
}

// parseLock reads the layout lock's targets file (internal/cmd/layoutpad).
func parseLock(b []byte) (lock, error) {
	l := lock{configs: map[string][]anchor{}}
	config := ""
	for i, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		switch {
		case f[0] == "toolchain" && len(f) == 2:
			l.toolchain = f[1]
		case f[0] == "config" && len(f) == 3:
			config = f[1] + " " + f[2]
		case f[0] == "anchor" && len(f) >= 4 && config != "":
			target, err := strconv.ParseUint(f[2], 0, 64)
			if err != nil {
				return l, fmt.Errorf("%s:%d: %w", lockPath, i+1, err)
			}
			name := f[3:]
			if strings.HasPrefix(name[0], "@") {
				name = name[1:]
			}
			// A generic function's name has spaces in it.
			a := anchor{name: strings.Join(name, " "), target: target}
			a.data = strings.HasPrefix(a.name, "runtime.") && f[1] != "D" && f[1][0] == 'D'
			l.configs[config] = append(l.configs[config], a)
		default:
			return l, fmt.Errorf("%s:%d: not understood: %s", lockPath, i+1, line)
		}
	}
	return l, nil
}

// all is every configuration's anchors, each symbol once, by name.
func (l lock) all() []anchor {
	m := map[string]anchor{}
	for _, as := range l.configs {
		for _, a := range as {
			m[a.name] = a
		}
	}
	return slices.SortedFunc(maps.Values(m), func(a, b anchor) int { return cmp.Compare(a.name, b.name) })
}

// layout is where a build's symbols are, and what it was built as.
type layout struct {
	toolchain, config string
	syms              map[string]uint64
	// pads are the functions of each pad but the closures', and initSize
	// the bytes of the pads' init, which is laid before the first pad's
	// (padFile). first is each such pad's first function.
	pads     [nPads]int
	first    [nPads]uint64
	initSize uint64
}

// readLayout reads the build at exe.
func readLayout(exe string) (layout, error) {
	bi, err := buildinfo.ReadFile(exe)
	if err != nil {
		return layout{}, fmt.Errorf("%s: %w", exe, err)
	}
	nm, err := exec.Command("go", "tool", "nm", exe).Output()
	if err != nil {
		return layout{}, fmt.Errorf("go tool nm %s: %w", exe, err)
	}
	l, err := parseLayout(nm)
	if err != nil {
		return l, fmt.Errorf("%s: %w", exe, err)
	}
	l.toolchain = bi.GoVersion
	set := map[string]string{}
	for _, s := range bi.Settings {
		set[s.Key] = s.Value
	}
	tags := strings.Split(set["-tags"], ",")
	jit, wasm := slices.Contains(tags, "quickjs_jit"), slices.Contains(tags, "quickjs_wasm")
	kind := "plain"
	switch {
	case jit && wasm:
		kind = "jit+wasm"
	case jit:
		kind = "jit"
	case wasm:
		kind = "wasm"
	}
	l.config = set["GOOS"] + "/" + set["GOARCH"] + " " + kind
	return l, nil
}

// parseLayout reads go tool nm's output.
func parseLayout(nm []byte) (layout, error) {
	const vm = "github.com/go-quickjs/go-quickjs/internal/vm."
	l := layout{syms: map[string]uint64{}}
	type sym struct {
		addr uint64
		name string
	}
	var text []sym
	sc := bufio.NewScanner(bytes.NewReader(nm))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 3 || f[0] == "U" {
			continue
		}
		addr, err := strconv.ParseUint(f[0], 16, 64)
		if err != nil {
			return l, err
		}
		name := strings.Join(f[2:], " ")
		l.syms[name] = addr
		if f[1] != "T" && f[1] != "t" {
			continue
		}
		text = append(text, sym{addr, name})
		var p, i int
		if s, ok := strings.CutPrefix(name, vm); ok && strings.HasPrefix(s, "padF") {
			if _, err := fmt.Sscanf(s, "padF%d_%d", &p, &i); err != nil || p < 0 || p >= nPads {
				return l, fmt.Errorf("%s is no pad's function", name)
			}
			l.pads[p]++
			if i == 0 {
				l.first[p] = addr
			}
		}
	}
	if err := sc.Err(); err != nil {
		return l, err
	}
	slices.SortFunc(text, func(a, b sym) int { return cmp.Compare(a.addr, b.addr) })
	if at := l.first[order[0]]; at != 0 {
		i, _ := slices.BinarySearchFunc(text, at, func(s sym, a uint64) int { return cmp.Compare(s.addr, a) })
		if i == 0 || !strings.HasPrefix(text[i-1].name, vm+"init.") {
			return l, errors.New("the pads' init is not before the first pad's functions")
		}
		l.initSize = at - text[i-1].addr
	}
	return l, nil
}

// offTarget names each anchor that is not where placement n's build must
// have it: at the lock's target, moved by what the placement moves it by
// and no more. A variable's is the data's phase (dataPhase), code's the
// pads laid before it, the pads' init with the first of them.
func offTarget(l layout, as []anchor, n int) []string {
	// The assembly, which the closures' pad is laid before, and what the
	// linker puts after it.
	asm := ^uint64(0)
	for _, a := range as {
		if at := l.syms[a.name]; strings.HasSuffix(a.name, ".abi0") && strings.Contains(a.name, "/internal/vm.") && at != 0 {
			asm = min(asm, at)
		}
	}
	// The closures have no names of their own to count: they are the even
	// number padCounts takes, or one more where the native handlers' phase
	// needs it.
	closures := uint64(0)
	moved := func(at uint64) uint64 {
		by := uint64(0)
		for p, m := range l.pads {
			if m > 0 && at > l.first[p] {
				by += 32 * uint64(m)
			}
		}
		if l.first[order[0]] != 0 && at > l.first[order[0]] {
			by += l.initSize
		}
		if at >= asm {
			by += closures
		}
		return by
	}
	if l.first[order[0]] != 0 {
		closures = 64 * uint64((n*37+closurePad*11)%32)
		for _, a := range as {
			if strings.HasSuffix(a.name, "/internal/vm."+targets[closurePad]) {
				if int((a.target+moved(l.syms[a.name]))/32%2) != design(n)[closurePad] {
					closures += 32
				}
			}
		}
	}
	var off []string
	for _, a := range as {
		at, ok := l.syms[a.name]
		if !ok {
			off = append(off, a.name+" is not in the build")
			continue
		}
		want := a.target + moved(at)
		if a.data {
			want = a.target + uint64(dataPhase(n))
		}
		if m := a.span(); at%m != want%m {
			off = append(off, fmt.Sprintf("%s is at %#x mod %d, not %#x: %+d", a.name, at%m, m, want%m, distance(want, at, m)))
		}
	}
	return off
}

// dataShort is how many bytes more of padData put the variables of the lock's
// anchors where placement n's build must have them, given l, the build of the
// pads with no function in them: 32 where all of them are 32 bytes off, else 0.
//
// The pads' own data is a multiple of 64 bytes, but not all they add. Their
// init is one more in package vm's list of them, 8 bytes of initialized data
// before the variables, which the alignment of what follows takes up or makes
// 32: as many as the package has inits, so that a revision with one init more
// had every variable half a line off its target. Variables that are apart from
// their targets by anything else, or not by the same, are off for a reason of
// their own, which checkLock names.
func dataShort(k lock, l layout, n int) int {
	as := k.configs[l.config]
	if l.toolchain != k.toolchain {
		return 0
	}
	off := false
	for _, a := range as {
		if !a.data {
			continue
		}
		at, ok := l.syms[a.name]
		if !ok || distance(a.target+uint64(dataPhase(n)), at, 64)%64 != 32 {
			return 0
		}
		off = true
	}
	if !off {
		return 0
	}
	return 32
}

// distance is how far at is from want modulo m, the shorter way.
func distance(want, at, m uint64) int64 {
	d := int64((at - want) % m)
	if d > int64(m/2) {
		d -= int64(m)
	}
	return d
}

// apart names each anchor both builds have at places that differ, modulo
// its span.
func apart(a, b layout, as []anchor) []string {
	var names []string
	for _, x := range as {
		at, ok := a.syms[x.name]
		bt, ok2 := b.syms[x.name]
		if m := x.span(); ok && ok2 && at%m != bt%m {
			names = append(names, fmt.Sprintf("%s is at %#x and %#x mod %d: %+d", x.name, at%m, bt%m, m, distance(at, bt, m)))
		}
	}
	return names
}

// checkLock is an error naming the anchors of placement n's build at exe
// that are off the lock's targets. A build the lock has no targets for,
// another toolchain's or another platform's, has none to be off, which
// note says.
func checkLock(k lock, l layout, exe string, n int) (note string, err error) {
	as := k.configs[l.config]
	if l.toolchain != k.toolchain || len(as) == 0 {
		return fmt.Sprintf("the layout lock has no targets for %s with %s: %s is not checked against them", l.config, l.toolchain, exe), nil
	}
	if off := offTarget(l, as, n); len(off) > 0 {
		return "", fmt.Errorf("%s: %d of the layout lock's %d anchors are off their targets (go run ./internal/cmd/layoutpad pads them back; -force goes on):\n  %s", exe, len(off), len(as), strings.Join(off, "\n  "))
	}
	return "", nil
}

// checkLabels is an error naming the anchors that lie apart in the two
// labels' builds of one of the placements ns, or that are off their
// targets in either. force prints it and goes on.
func checkLabels(out string, labels [2]string, ns []int, force bool) error {
	b, err := os.ReadFile(lockPath)
	if err != nil {
		return fmt.Errorf("%w: run from the repository's root", err)
	}
	k, err := parseLock(b)
	if err != nil {
		return err
	}
	var errs []error
	notes := map[string]bool{}
	for _, n := range ns {
		var ls [2]layout
		for i, label := range labels {
			exe, _ := labelExe(out, label, n)
			if ls[i], err = readLayout(exe); err != nil {
				return err
			}
			note, err := checkLock(k, ls[i], exe, n)
			if err != nil {
				errs = append(errs, err)
			}
			if note != "" && !notes[ls[i].config+ls[i].toolchain] {
				notes[ls[i].config+ls[i].toolchain] = true
				fmt.Println(note)
			}
		}
		if names := apart(ls[0], ls[1], k.all()); len(names) > 0 {
			errs = append(errs, fmt.Errorf("placement %d: %d of the layout lock's anchors lie apart in %s and %s, so the comparison would time where they are (-force goes on):\n  %s", n, len(names), labels[0], labels[1], strings.Join(names, "\n  ")))
		}
	}
	if err := errors.Join(errs...); err != nil {
		if !force {
			return err
		}
		fmt.Fprintln(os.Stderr, "placements: forced:", err)
	}
	return nil
}
