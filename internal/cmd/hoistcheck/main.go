// Command hoistcheck finds the pointer sums Go's loop invariant pass moves
// out of the loops and branches that compute them, and fails for one it
// does not know to be safe.
//
//	go run ./internal/cmd/hoistcheck            # from the repository root
//	go run ./internal/cmd/hoistcheck -v         # every sum moved, known or not
//	go run ./internal/cmd/hoistcheck -p 2       # on a machine that is busy
//
// Go 1.27's pass (cmd/compile/internal/ssa/licm.go) means to leave pointer
// arithmetic where the program has it -- "can't move pointer arithmetic, as
// it may be guarded by conditionals and thus could materialize a bad
// pointer across a safepoint" -- but tests Type.IsPtr, which a *T has and
// an unsafe.Pointer has not. unsafe.Add's sum is an unsafe.Pointer, so the
// pass moves it out of an innermost loop, and out of the branch that guards
// it, to the loop's preheader, wherever its operands are defined outside
// the loop and the sum is used as an address rather than folded into a
// load's or a store's: passed to a call, stored, or, under -d=checkptr,
// given to checkptr's check, which makes almost every sum one. Where the
// base is nil on the path the branch excluded, or the offset past its
// allocation, the sum is then a bad pointer in a slot live across the
// loop's calls, and a stack's copy or a collection throws ("invalid pointer
// found on stack"). A sum into the engine's heap, which is mapped apart from
// Go's memory, is no such pointer: neither looks at it. It is reported as
// golang/go#82865, which Go 1.27.5 and 1.28 have mended (golang/go#83421):
// hoistcheck is run with Go 1.27.4, the last to have it, and finds nothing
// with a later one. Once go.mod requires a mended Go, it and its CI job can go.
//
// No Go reports what the pass moves, so hoistcheck builds one that does:
// the toolchain's own compiler, with licm.go given, through -overlay, a
// line that reports each pointer-shaped value it moves. It then builds
// every package and test binary of the module with it, through -toolexec
// and a build cache of its own, with and without the JIT and with and
// without -d=checkptr=2, and compares each sum moved in the module's code
// with known: a sum is known by its file, its function and its line's text,
// with why its base exists, and has its offset, wherever the loop is
// entered. A new one fails until the code reads what it needs before the
// loop, or reaches it by a field's address, or it is
// added to known with its reason.
//
// Before that it builds a sample (sampleSource) in the same way, which has
// the loop the fault was found by, and fails unless each sum in it is
// reported and a constant nil, which is moved too and is no sum, is not.
//
// It needs the toolchain's sources, which every Go distribution has, and
// does nothing with a Go that has no loop invariant pass, or whose pass leaves
// such sums alone: it says so and ends with 0. It ends with 1 for a sum that is
// not known, and with 2 where it could not look; a known one that is no longer
// moved it only names, as another system's build may have it. It takes a few
// minutes: the build cache is its own, so the standard library is compiled
// again too.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
)

// known is every sum the pass moves in the module's code, plain or with the
// JIT, with checkptr or without, that is safe: its key (sumKey) and why.
var known = map[string]string{
	// A slot of an ephemeron table, which is in the engine's heap: memory
	// mapped apart from Go's, whose base is there as long as the heap.
	// Neither Go's collector nor a stack's copy looks at an address in it,
	// the first slot of no table (RefNull) included. Where the system maps
	// none (os_other.go) the heap is one block of Go's, and the address in it.
	"internal/vm/weak_test.go|liveEphemeronEntries|ek := *h.ValueArraySlotPtr(m.tbl, 2*i)": "in the engine's heap",
	// A runtime's counters, at their offsets in it.
	"stopwatch.go|pokeEngine|*field(vm.OffsetInterruptCounter), *field(vm.OffsetBackEdges) = 0, 0":     "rt is never nil",
	"stopwatch.go|pokeEngine|if *field(vm.OffsetFrameDepth) == 0 && *field(vm.OffsetHostCalls) == 0 {": "rt is never nil",
}

// patchAnchor is where in licm.go a value is moved; the report goes before
// it.
const patchAnchor = "\t\t\tb.Values[i] = nil\n\t\t\tv.Block = dest\n"

// patchReport reports a pointer-shaped value the pass moves. A constant nil,
// as a func left out of a struct's literal, is no sum: it is reported in
// other words, which only the sample's check reads. Any other constant is
// one: that of a nil base and an offset.
const patchReport = "\t\t\tif v.Type.IsPtrShaped() {\n" +
	"\t\t\t\tif len(v.Args) == 0 && v.AuxInt == 0 && v.Aux == nil {\n" +
	"\t\t\t\t\tf.Warnl(v.Pos, \"" + nilReport + "\", f.Name)\n" +
	"\t\t\t\t} else {\n" +
	"\t\t\t\t\tf.Warnl(v.Pos, \"licm: hoisted %s %v from b%d to b%d in %s\", v.Op, v.Type, b.ID, dest.ID, f.Name)\n" +
	"\t\t\t\t}\n" +
	"\t\t\t}\n"

// nilReport is the report of a constant nil that is moved.
const nilReport = "licm: a nil moved in %s"

// reportLine is one report: file:line:col: licm: hoisted OP TYPE from bN to bM in FUNC.
var reportLine = regexp.MustCompile(`^(.+?):(\d+):\d+: licm: hoisted (\S+) (\S+) from b\d+ to b\d+ in (.+)$`)

// parallel is the builds' -p.
var parallel int

// closureSuffix is a closure's number, which a closure added before it
// changes.
var closureSuffix = regexp.MustCompile(`\.func\d+`)

// sum is one value the pass moved.
type sum struct {
	file, fn, line string // the module-relative file, the function, the line's text
	pos            string // where, as the compiler said it
	configs        map[string]bool
}

// key is how known names s.
func (s *sum) key() string { return s.file + "|" + s.fn + "|" + s.line }

func main() {
	verbose := flag.Bool("v", false, "print every sum moved, known or not")
	keep := flag.String("work", "", "keep the patched compiler and the build cache in this directory")
	flag.IntVar(&parallel, "p", runtime.NumCPU(), "the builds' -p")
	flag.Parse()
	if err := run(*verbose, *keep); err != nil {
		fmt.Fprintln(os.Stderr, "hoistcheck:", err)
		os.Exit(2)
	}
}

func run(verbose bool, work string) error {
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		return fmt.Errorf("run from the repository root: %v", err)
	}
	goroot, err := output("go", "env", "GOROOT")
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(goroot, "src", "cmd", "compile")); err != nil {
		return fmt.Errorf("the toolchain's sources are not there: %v", err)
	}
	licm := filepath.Join(goroot, "src", "cmd", "compile", "internal", "ssa", "licm.go")
	src, err := os.ReadFile(licm)
	if os.IsNotExist(err) {
		fmt.Println("hoistcheck: this Go has no loop invariant pass; nothing to check")
		return nil
	} else if err != nil {
		return err
	}
	src = bytes.ReplaceAll(src, []byte("\r\n"), []byte("\n"))
	if !bytes.Contains(src, []byte(patchAnchor)) {
		return fmt.Errorf("%s has changed: patchAnchor no longer finds where it moves a value", licm)
	}
	patched := bytes.Replace(src, []byte(patchAnchor), []byte(patchReport+patchAnchor), 1)

	if work == "" {
		if work, err = os.MkdirTemp("", "hoistcheck"); err != nil {
			return err
		}
		defer os.RemoveAll(work)
	} else if err := os.MkdirAll(work, 0o755); err != nil {
		return err
	}
	work, err = filepath.Abs(work)
	if err != nil {
		return err
	}

	// The compiler, with the report.
	if err := os.WriteFile(filepath.Join(work, "licm.go"), patched, 0o644); err != nil {
		return err
	}
	overlay, err := json.Marshal(map[string]map[string]string{"Replace": {licm: filepath.Join(work, "licm.go")}})
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(work, "overlay.json"), overlay, 0o644); err != nil {
		return err
	}
	exe := ""
	if runtime.GOOS == "windows" {
		exe = ".exe"
	}
	compiler := filepath.Join(work, "compile"+exe)
	if err := do(root, nil, "go", "build", "-overlay", filepath.Join(work, "overlay.json"), "-o", compiler, "cmd/compile"); err != nil {
		return fmt.Errorf("building the compiler: %v", err)
	}

	// The -toolexec program, which runs that compiler for the go command's.
	// Its source has a directory of its own name, apart from the binary's,
	// which has no suffix where the binary has none.
	wrapDir := filepath.Join(work, "toolexec-src")
	if err := os.MkdirAll(wrapDir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(wrapDir, "go.mod"), []byte("module toolexec\n\ngo 1.25\n"), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(wrapDir, "main.go"), []byte(toolexecSource), 0o644); err != nil {
		return err
	}
	wrapper := filepath.Join(work, "toolexec"+exe)
	if err := do(wrapDir, nil, "go", "build", "-o", wrapper, "."); err != nil {
		return fmt.Errorf("building the -toolexec program: %v", err)
	}

	env := []string{
		"GOCACHE=" + filepath.Join(work, "cache"),
		"HOISTCHECK_COMPILE=" + compiler,
		"GOFLAGS=",
	}
	if found, err := checkSample(filepath.Join(work, "sample"), wrapper, env); err != nil {
		return err
	} else if !found {
		fmt.Println("hoistcheck: this Go leaves pointer sums where the program has them; nothing to check")
		return nil
	}

	sums := map[string]*sum{}
	for _, tags := range []string{"", "quickjs_jit"} {
		for _, gc := range []string{"", "all=-d=checkptr=2"} {
			config := "plain"
			if tags != "" {
				config = "jit"
			}
			if gc != "" {
				config += "+checkptr"
			}
			args := []string{"-p", fmt.Sprint(parallel), "-toolexec", wrapper}
			if tags != "" {
				args = append(args, "-tags", tags)
			}
			if gc != "" {
				args = append(args, "-gcflags", gc)
			}
			var log bytes.Buffer
			if err := doTo(&log, root, env, "go", append(append([]string{"build"}, args...), "./...")...); err != nil {
				return fmt.Errorf("go build (%s): %v\n%s", config, err, log.String())
			}
			list := []string{"list", "-f", "{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}"}
			if tags != "" {
				list = append(list, "-tags", tags)
			}
			pkgs, err := output("go", append(list, "./...")...)
			if err != nil {
				return err
			}
			for _, pkg := range strings.Fields(pkgs) {
				test := append(append([]string{"test", "-c", "-o", filepath.Join(work, "pkg.test"+exe)}, args...), pkg)
				if err := doTo(&log, root, env, "go", test...); err != nil {
					return fmt.Errorf("go test -c %s (%s): %v\n%s", pkg, config, err, log.String())
				}
			}
			if err := collect(root, log.String(), config, sums); err != nil {
				return err
			}
		}
	}

	var keys []string
	for k := range sums {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	unknown := 0
	for _, k := range keys {
		s := sums[k]
		reason, ok := known[k]
		if !ok {
			unknown++
		}
		if ok && !verbose {
			continue
		}
		var configs []string
		for c := range s.configs {
			configs = append(configs, c)
		}
		sort.Strings(configs)
		status := "NEW"
		if ok {
			status = "known: " + reason
		}
		fmt.Printf("%s\n\t%s (%s)\n\tkey %q\n\t%s\n", s.pos, s.fn, strings.Join(configs, ", "), k, status)
	}
	for k := range known {
		if sums[k] == nil {
			fmt.Printf("stale: %q is no longer moved\n", k)
		}
	}
	fmt.Printf("hoistcheck: %d sums moved, %d not known\n", len(sums), unknown)
	if unknown > 0 {
		fmt.Println("Read what the loop needs before it, or reach it by a field's address, or add the key to known with why its base exists wherever the loop is entered.")
		os.Exit(1)
	}
	return nil
}

// faulty is the versions of Go whose pass moves pointer sums.
var faulty = regexp.MustCompile(`^go1\.27(\.[0-4]|rc\d+)?( |-|$)`)

// checkSample builds sampleSource in dir with the patched compiler and
// says whether the pass moves any sum in it. It fails unless those reported
// are the lines marked for it, all of them and no other, and a nil was moved
// and let off; and if a Go that is known to move sums moves none.
func checkSample(dir, wrapper string, env []string) (bool, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, err
	}
	for name, text := range map[string]string{"go.mod": "module sample\n\ngo 1.25\n", "sample.go": sampleSource} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			return false, err
		}
	}
	sums, nils := map[string]*sum{}, 0
	for _, gc := range []string{"", "-d=checkptr=2"} {
		var log bytes.Buffer
		if err := doTo(&log, dir, env, "go", "build", "-toolexec", wrapper, "-gcflags", gc, "."); err != nil {
			return false, fmt.Errorf("building the sample: %v\n%s", err, log.String())
		}
		if err := collect(dir, log.String(), "sample", sums); err != nil {
			return false, err
		}
		nils += strings.Count(log.String(), fmt.Sprintf(nilReport, "constants"))
	}
	version, err := output("go", "env", "GOVERSION")
	if err != nil {
		return false, err
	}
	if len(sums) == 0 && !faulty.MatchString(version) {
		return false, nil
	}
	found := map[string]bool{}
	for _, s := range sums {
		if !strings.HasSuffix(s.line, "// moved") {
			return false, fmt.Errorf("the sample's %q (%s) is reported, and is no sum", s.line, s.fn)
		}
		found[s.line] = true
	}
	for _, line := range strings.Split(sampleSource, "\n") {
		if line = strings.TrimSpace(line); strings.HasSuffix(line, "// moved") && !found[line] {
			return false, fmt.Errorf("the sample's %q is not reported with %s: the check no longer finds what it is for", line, version)
		}
	}
	if nils == 0 {
		return false, fmt.Errorf("no nil is moved in the sample's constants with %s: it no longer shows that one is let off", version)
	}
	return true, nil
}

// collect adds the reports in log of the module's own code to sums.
func collect(root, log, config string, sums map[string]*sum) error {
	sc := bufio.NewScanner(strings.NewReader(log))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		m := reportLine.FindStringSubmatch(strings.TrimSpace(sc.Text()))
		if m == nil {
			continue
		}
		file := m[1]
		if !filepath.IsAbs(file) {
			file = filepath.Join(root, file)
		}
		rel, err := filepath.Rel(root, file)
		if err != nil || strings.HasPrefix(rel, "..") {
			continue // the standard library's
		}
		rel = filepath.ToSlash(rel)
		text, err := lineOf(file, m[2])
		if err != nil {
			return err
		}
		s := &sum{file: rel, fn: closureSuffix.ReplaceAllString(m[5], ".func"), line: text, pos: m[1] + ":" + m[2]}
		if old := sums[s.key()]; old != nil {
			s = old
		} else {
			s.configs = map[string]bool{}
			sums[s.key()] = s
		}
		s.configs[config] = true
	}
	return sc.Err()
}

// lineOf is the text of line n of file, its spaces trimmed.
func lineOf(file, n string) (string, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	var i int
	fmt.Sscan(n, &i)
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	if i < 1 || i > len(lines) {
		return "", fmt.Errorf("%s has no line %s", file, n)
	}
	return strings.TrimSpace(lines[i-1]), nil
}

// do runs a command in dir with env added, its output to the terminal.
func do(dir string, env []string, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Env = dir, append(os.Environ(), env...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

// doTo runs a command in dir with env added, its output to w.
func doTo(w *bytes.Buffer, dir string, env []string, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Env = dir, append(os.Environ(), env...)
	cmd.Stdout, cmd.Stderr = w, w
	return cmd.Run()
}

// output is a command's standard output, its spaces trimmed, and an error where the
// command fails or says nothing: with no Go, or no packages, nothing would be checked.
func output(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	text := strings.TrimSpace(string(out))
	if err == nil && text == "" {
		err = errors.New("it says nothing")
	}
	if err != nil {
		return "", fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return text, nil
}

// toolexecSource is the -toolexec program: it runs HOISTCHECK_COMPILE for
// the compiler and every other tool as it is.
const toolexecSource = `package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func main() {
	tool := os.Args[1]
	if strings.TrimSuffix(filepath.Base(tool), ".exe") == "compile" {
		tool = os.Getenv("HOISTCHECK_COMPILE")
	}
	cmd := exec.Command(tool, os.Args[2:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		if e, ok := err.(*exec.ExitError); ok {
			os.Exit(e.ExitCode())
		}
		os.Exit(1)
	}
}
`

// sampleSource is a package with sums the pass moves, each on a line marked
// for it, and a nil that it moves too.
const sampleSource = `package sample

import (
	"encoding/binary"
	"math"
	"unsafe"
)

// object and ext are an array and its elements, which follow it in its
// allocation.
type object struct{ w [4]uint64 }

type ext struct{ elems []value }

type value struct{ num float64 }

type typed struct{ data []float64 }

//go:noinline
func (t *typed) at(i int) value { return value{t.data[i]} }

func (o *object) ext() *ext {
	return (*ext)(unsafe.Add(unsafe.Pointer(o), unsafe.Sizeof(*o)))
}

// sortCopy is the loop that golang/go#82865 was found by: with a typed array
// given a is nil, and the sum nil+32, on the stack while at is called. The
// pass moves it where checkptr's check has it as an operand.
func sortCopy(t *typed, a *object, n int) []byte {
	b := make([]byte, n<<3)
	for i := range n {
		var v value
		if t != nil {
			v = t.at(i)
		} else {
			v = a.ext().elems[i] // moved
		}
		binary.LittleEndian.PutUint64(b[i<<3:], math.Float64bits(v.num))
	}
	return b
}

//go:noinline
func use(p unsafe.Pointer, i int) bool { return p != nil && i > 0 }

// mayBeNil's base is nil wherever its caller says so.
func mayBeNil(o *object, n int) (c int) {
	for i := range n {
		if o != nil && use(unsafe.Add(unsafe.Pointer(o), 32), i) { // moved
			c++
		}
		use(nil, i)
	}
	return c
}

// ofNil's base is nil always, and the sum a constant with no operand.
func ofNil(guard bool, n int) (c int) {
	for i := range n {
		if guard && use(unsafe.Add(unsafe.Pointer(nil), 32), i) { // moved
			c++
		}
		use(nil, i)
	}
	return c
}

// config is made with its functions left out, and is too large for a
// register each while it is made.
type config struct {
	rate       uint64
	minor, all bool
	seed       uint64
	f, g       func()
}

//go:noinline
func (o *object) start(c config) bool { return c.f == nil && c.rate == o.w[0] }

// constants has no sum: what is moved is the nil of f and g.
func constants(o *object, all []bool) (c int) {
	for _, minor := range all {
		if o.start(config{}) || o.start(config{minor: minor}) {
			c++
		}
	}
	return c
}
`
