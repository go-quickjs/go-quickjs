// Command faultcheck runs the module's tests with a Go whose runtime
// reports every hardware fault it turns into a panic, and fails for one.
//
//	go run ./internal/cmd/faultcheck               # from the repository root
//	go run ./internal/cmd/faultcheck -p 4          # on a machine that is busy
//	go run ./internal/cmd/faultcheck ./internal/vm # some packages only
//
// A fault Go recovers -- a nil dereference a deferred recover catches, in
// the code's own recover or in fmt's, which prints "<nil>" for a nil
// pointer's String method -- is a hazard on Windows: the system puts the
// exception's frame on the faulting goroutine's own stack, about 11.6 KB
// with a CPU's AMX state, where Go keeps 4 KB for it, so a fault on a small
// stack writes below the stack (golang/go#81238). Go 1.27.5 throws there
// instead; before, the heap was corrupted. No test fails for such a fault
// on Linux, and on Windows only where the stack is short and the CPU has
// AMX, so faultcheck finds them all: it gives the toolchain's
// runtime/signal_unix.go, through -overlay, a report at the top of
// sigpanic, where a SIGSEGV, SIGBUS or SIGFPE becomes a panic -- a line,
// the faulting goroutine's traceback and the room it had below its stack
// pointer -- and runs go test -json over the packages once for each set of
// tags: none, quickjs_jit, and quickjs_jit with quickjs_wasm. It groups the
// faults by package, test and faulting line, and exits 1 if there was one,
// 2 if a package did not build or the runtime's sigpanic no longer has the
// line the report goes after. A test that fails is listed, not counted:
// the other gates fail it.
//
// It needs a Unix (the report is in signal_unix.go) and the toolchain's
// sources, which every Go distribution has. The patched runtime is a build
// of its own in the build cache, so the standard library is compiled again
// the first time; the three runs take about as long as the tests do.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// patchAnchor is the start of sigpanic in runtime/signal_unix.go: the report
// goes after it, where the fault is known to become a panic or a throw.
const patchAnchor = "\tif !canpanic() {\n\t\tthrow(\"unexpected signal during runtime execution\")\n\t}\n"

// patchReport reports the fault: a line, the traceback from the faulting
// frame (on the system stack: a goroutine's cannot be traced on itself),
// the end's line, under the print lock so that another goroutine's report
// does not come between.
const patchReport = "\tif gp.sig == _SIGSEGV || gp.sig == _SIGBUS || gp.sig == _SIGFPE {\n" +
	"\t\tfcpc, fcsp := sys.GetCallerPC(), sys.GetCallerSP()\n" +
	"\t\tprintlock()\n" +
	"\t\tprint(\"" + markBegin + " sig=\", gp.sig, \" addr=\", hex(gp.sigcode1), \" pc=\", hex(gp.sigpc), \" stack=\", gp.stack.hi-gp.stack.lo, \" room=\", fcsp-gp.stack.lo, \"\\n\")\n" +
	"\t\tsystemstack(func() { traceback(fcpc, fcsp, 0, gp) })\n" +
	"\t\tprint(\"" + markEnd + "\\n\")\n" +
	"\t\tprintunlock()\n" +
	"\t}\n"

// The report's first and last lines.
const (
	markBegin = "faultcheck: recovered fault"
	markEnd   = "faultcheck: end"
)

// defaultSets are the tags of each run.
const defaultSets = "-;quickjs_jit;quickjs_jit quickjs_wasm"

func main() {
	sets := flag.String("sets", defaultSets, "the runs' tags, a run's separated by ';', '-' for none")
	par := flag.Int("p", 0, "go test's -p (0: go's default)")
	timeout := flag.String("timeout", "120m", "go test's -timeout")
	logPath := flag.String("log", "", "write every run's go test -json output to this file")
	flag.Parse()
	pkgs := flag.Args()
	if len(pkgs) == 0 {
		pkgs = []string{"./..."}
	}
	code, err := run(strings.Split(*sets, ";"), *par, *timeout, *logPath, pkgs)
	if err != nil {
		fmt.Fprintln(os.Stderr, "faultcheck:", err)
		os.Exit(2)
	}
	os.Exit(code)
}

// patch is signal_unix.go's src with the report in sigpanic.
func patch(src []byte) ([]byte, error) {
	src = bytes.ReplaceAll(src, []byte("\r\n"), []byte("\n"))
	if bytes.Count(src, []byte(patchAnchor)) != 1 {
		return nil, fmt.Errorf("runtime/signal_unix.go has changed: patchAnchor does not find sigpanic's start once")
	}
	return bytes.Replace(src, []byte(patchAnchor), []byte(patchAnchor+patchReport), 1), nil
}

func run(sets []string, par int, timeout, logPath string, pkgs []string) (int, error) {
	if runtime.GOOS == "windows" || runtime.GOOS == "plan9" {
		return 0, fmt.Errorf("the report is in signal_unix.go: run it on a Unix")
	}
	root, err := os.Getwd()
	if err != nil {
		return 0, err
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		return 0, fmt.Errorf("run from the repository root: %v", err)
	}
	out, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		return 0, fmt.Errorf("go env GOROOT: %v", err)
	}
	signal := filepath.Join(strings.TrimSpace(string(out)), "src", "runtime", "signal_unix.go")
	src, err := os.ReadFile(signal)
	if err != nil {
		return 0, err
	}
	patched, err := patch(src)
	if err != nil {
		return 0, err
	}
	work, err := os.MkdirTemp("", "faultcheck")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(work)
	if err := os.WriteFile(filepath.Join(work, "signal_unix.go"), patched, 0o644); err != nil {
		return 0, err
	}
	overlay, err := json.Marshal(map[string]map[string]string{"Replace": {signal: filepath.Join(work, "signal_unix.go")}})
	if err != nil {
		return 0, err
	}
	overlayPath := filepath.Join(work, "overlay.json")
	if err := os.WriteFile(overlayPath, overlay, 0o644); err != nil {
		return 0, err
	}
	var logw io.Writer = io.Discard
	if logPath != "" {
		f, err := os.Create(logPath)
		if err != nil {
			return 0, err
		}
		defer f.Close()
		logw = f
	}
	rep := newReport()
	for _, set := range sets {
		set = strings.TrimSpace(set)
		args := []string{"test", "-json", "-count=1", "-overlay", overlayPath, "-timeout", timeout}
		if par > 0 {
			args = append(args, "-p", fmt.Sprint(par))
		}
		if set != "" && set != "-" {
			args = append(args, "-tags", set)
		} else {
			set = "-"
		}
		args = append(args, pkgs...)
		fmt.Fprintf(os.Stderr, "faultcheck: go %s\n", strings.Join(args, " "))
		cmd := exec.Command("go", args...)
		cmd.Stderr = os.Stderr
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return 0, err
		}
		if err := cmd.Start(); err != nil {
			return 0, err
		}
		events := rep.scan(set, io.TeeReader(stdout, logw))
		// go test exits 1 where a test fails, which the report lists.
		_ = cmd.Wait()
		if events == 0 {
			return 0, fmt.Errorf("go test with tags %q reported nothing", set)
		}
	}
	return rep.print(os.Stdout), nil
}

// event is one of go test -json's.
type event struct {
	Action     string
	Package    string
	ImportPath string
	Test       string
	Output     string
}

// fault is the faults recovered at one place: their package, test and
// faulting frame, the runs they came in, how many, the least room met
// and the first's report.
type fault struct {
	pkg, test, site string
	sets            map[string]bool
	n               int
	room            string
	example         []string
}

// report gathers the runs' faults and the packages that failed.
type report struct {
	faults      map[string]*fault
	open        map[string]*fault // a package's report being read
	failed      map[string]bool   // set|package: a test failed
	buildFailed map[string]bool
	pkgs        map[string]bool
}

func newReport() *report {
	return &report{faults: map[string]*fault{}, open: map[string]*fault{}, failed: map[string]bool{}, buildFailed: map[string]bool{}, pkgs: map[string]bool{}}
}

// scan reads one run's events, of the tags set, and returns how many it
// read.
func (r *report) scan(set string, rd io.Reader) int {
	n := 0
	sc := bufio.NewScanner(rd)
	sc.Buffer(make([]byte, 1<<20), 1<<26)
	for sc.Scan() {
		var e event
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		n++
		pkg := e.Package
		if pkg == "" {
			pkg = e.ImportPath
		}
		switch e.Action {
		case "build-fail":
			r.buildFailed[set+"|"+pkg] = true
		case "fail":
			if e.Test == "" {
				r.failed[set+"|"+pkg] = true
			}
		case "pass", "skip":
			if e.Test == "" {
				r.pkgs[pkg] = true
			}
		case "output":
			r.line(set, pkg, e.Test, strings.TrimRight(e.Output, "\n"))
			if strings.Contains(e.Output, "[build failed]") || strings.Contains(e.Output, "[setup failed]") {
				r.buildFailed[set+"|"+pkg] = true
			}
		}
	}
	// A report cut off by the end of its package's output.
	for pkg, f := range r.open {
		r.close(set, pkg, f)
	}
	return n
}

// line takes one line of a package's output.
func (r *report) line(set, pkg, test, l string) {
	f := r.open[pkg]
	switch {
	case strings.HasPrefix(l, markBegin):
		if f != nil {
			r.close(set, pkg, f)
		}
		room := ""
		if i := strings.Index(l, " room="); i >= 0 {
			room = l[i+len(" room="):]
		}
		r.open[pkg] = &fault{pkg: pkg, test: test, room: room, example: []string{l}}
	case f == nil:
	case strings.HasPrefix(l, markEnd):
		r.close(set, pkg, f)
	default:
		if f.site == "" && strings.HasPrefix(l, "\t") {
			// The faulting frame's file:line, without its offset.
			f.site = strings.Fields(l)[0]
		}
		if len(f.example) < 24 {
			f.example = append(f.example, l)
		}
	}
}

// close counts f, a report read to its end.
func (r *report) close(set, pkg string, f *fault) {
	delete(r.open, pkg)
	if f.test == "" {
		f.test = "-"
	}
	key := pkg + "|" + f.test + "|" + f.site
	g := r.faults[key]
	if g == nil {
		g = f
		g.sets = map[string]bool{}
		r.faults[key] = g
	} else if roomLess(f.room, g.room) {
		g.room = f.room
	}
	g.sets[set] = true
	g.n++
}

// roomLess reports whether room a, a decimal, is less than b.
func roomLess(a, b string) bool {
	return len(a) < len(b) || len(a) == len(b) && a < b
}

// print writes the report and returns the exit code: 1 for a fault, 2 for
// a package that did not build, 0 otherwise.
func (r *report) print(w io.Writer) int {
	var keys []string
	total := 0
	for k, f := range r.faults {
		keys = append(keys, k)
		total += f.n
	}
	sort.Strings(keys)
	for _, k := range keys {
		f := r.faults[k]
		var sets []string
		for s := range f.sets {
			sets = append(sets, s)
		}
		sort.Strings(sets)
		fmt.Fprintf(w, "%d recovered faults at %s in %s %s (tags %s), least room below SP %s bytes:\n",
			f.n, f.site, f.pkg, f.test, strings.Join(sets, ", "), f.room)
		for _, l := range f.example {
			fmt.Fprintf(w, "    %s\n", l)
		}
	}
	var failed, broken []string
	for k := range r.failed {
		failed = append(failed, k)
	}
	for k := range r.buildFailed {
		broken = append(broken, k)
	}
	sort.Strings(failed)
	sort.Strings(broken)
	for _, k := range failed {
		fmt.Fprintf(w, "tests failed (not counted here): %s\n", k)
	}
	for _, k := range broken {
		fmt.Fprintf(w, "did not build: %s\n", k)
	}
	switch {
	case total > 0:
		fmt.Fprintf(w, "faultcheck: FAIL: %d recovered hardware faults at %d places\n", total, len(keys))
		return 1
	case len(broken) > 0:
		fmt.Fprintf(w, "faultcheck: FAIL: %d packages did not build\n", len(broken))
		return 2
	}
	fmt.Fprintf(w, "faultcheck: ok: no recovered hardware fault in %d packages\n", len(r.pkgs))
	return 0
}
