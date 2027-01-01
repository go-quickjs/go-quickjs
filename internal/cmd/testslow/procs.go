package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// goTest is a `go test` command of one package taken apart, so that its
// test binary is built once and run by testslow itself, in several
// processes.
type goTest struct {
	goCmd     []string // the go command and what precedes "test": go -C dir
	build     []string // the build's flags: -tags, -gcflags, -race
	test      []string // the test binary's, -run and -skip aside: -test.short
	exec      []string // -exec's command
	run, skip string   // -run and -skip
	pkg       string
	parallel  bool // the command has a -parallel of its own
}

// goTestFlags is the flags of `go test` testslow knows and whether each
// takes a value, and is the test binary's rather than the build's.
var goTestFlags = map[string]struct{ value, test bool }{
	"tags": {true, false}, "gcflags": {true, false}, "ldflags": {true, false}, "race": {false, false},
	"timeout": {true, true}, "count": {true, true}, "parallel": {true, true}, "cpu": {true, true}, "short": {false, true},
	"run": {true, true}, "skip": {true, true}, "exec": {true, false}, "json": {false, false},
}

// parseGoTest takes the command args apart. It takes no flag it does not
// know, and one package.
func parseGoTest(args []string) (goTest, error) {
	var g goTest
	i := slices.Index(args, "test")
	if i < 1 {
		return g, fmt.Errorf("-procs needs a go test command, not %s", strings.Join(args, " "))
	}
	g.goCmd = args[:i]
	for i++; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			if g.pkg != "" || strings.Contains(a, "...") {
				return g, fmt.Errorf("-procs takes one package, not %s %s", g.pkg, a)
			}
			g.pkg = a
			continue
		}
		name, value, has := strings.Cut(strings.TrimLeft(a, "-"), "=")
		f, ok := goTestFlags[name]
		if !ok {
			return g, fmt.Errorf("-procs does not know the flag %s", a)
		}
		if f.value && !has {
			if i++; i == len(args) {
				return g, fmt.Errorf("the flag %s has no value", a)
			}
			value, has = args[i], true
		}
		flag := "-" + name
		if has {
			flag += "=" + value
		}
		switch {
		case name == "json":
		case name == "run":
			g.run = value
		case name == "skip":
			g.skip = value
		case name == "exec":
			g.exec = strings.Fields(value)
		case f.test:
			g.test = append(g.test, "-test."+flag[1:])
			g.parallel = g.parallel || name == "parallel"
		default:
			g.build = append(g.build, flag)
		}
	}
	if g.pkg == "" {
		return g, errors.New("-procs needs a package")
	}
	if strings.Contains(g.run+g.skip, "/") {
		return g, errors.New("-procs picks whole tests: -run and -skip may name no subtest")
	}
	return g, nil
}

// picked is the tests of names the command's -run and -skip pick.
func (g goTest) picked(names []string) ([]string, error) {
	in, err := split(names, []shard{{run: g.run, skip: g.skip}})
	if in == nil {
		return nil, err // -run or -skip is no expression; a test in no shard is one not picked
	}
	return in[0], nil
}

// batch is tests one process runs.
type batch struct {
	names   []string
	seconds float64
	kind    string
}

// expression is the -run that picks b's tests.
func (b batch) expression() string { return "^(" + strings.Join(b.names, "|") + ")$" }

// share is what a process has of the machine.
type share struct {
	parallel int    // its parallel tests at once
	cpus     int    // its GOMAXPROCS, where the environment has none
	memory   uint64 // its memory limit, GOMEMLIMIT; 0 for none
}

// env is the variables that tell a process s.
func (s share) env() []string {
	var e []string
	if os.Getenv("GOMAXPROCS") == "" {
		e = append(e, fmt.Sprintf("GOMAXPROCS=%d", s.cpus))
	}
	if s.memory != 0 {
		e = append(e, fmt.Sprintf("GOMEMLIMIT=%d", s.memory))
	}
	return e
}

// repeat is the command line that runs t again as run ran it: the go test
// command with the environment's variables that change how the tests run.
func (b *binary) repeat(t batch, s share) string {
	var line []string
	for _, e := range os.Environ() {
		for _, p := range []string{"QJS_", "QUICKJS_", "WASM_", "GODEBUG=", "GOGC=", "GOMAXPROCS=", "GOARCH=", "CGO_ENABLED="} {
			if strings.HasPrefix(e, p) {
				line = append(line, e)
			}
		}
	}
	line = append(line, s.env()...)
	line = append(append(append(line, b.g.goCmd...), "test"), b.g.build...)
	if len(b.g.exec) != 0 {
		line = append(line, "-exec="+strings.Join(b.g.exec, " "))
	}
	for _, f := range b.g.test {
		line = append(line, "-"+strings.TrimPrefix(f, "-test."))
	}
	if !b.g.parallel {
		line = append(line, fmt.Sprintf("-parallel=%d", s.parallel))
	}
	line = append(line, "-run="+t.expression(), b.g.pkg)
	for i, a := range line {
		if strings.ContainsAny(a, " |()$") {
			if name, value, ok := strings.Cut(a, "="); ok {
				line[i] = name + "='" + value + "'"
			} else {
				line[i] = "'" + a + "'"
			}
		}
	}
	return strings.Join(line, " ")
}

// The kinds of tests in a times' file, the word after its seconds.
const (
	// big is a test whose memory is in the gigabytes: no two of these run
	// at once, in processes that do not know of each other's.
	big = "big"
	// alone is a test that reads time against a deadline, sets GOMAXPROCS or
	// otherwise asks for the machine to itself, which a process of its own
	// does not give it: these run one after another once every other has
	// ended.
	alone = "alone"
	// source is a test of the source and of what the toolchain makes of it --
	// the generated files, what is inlined, where the code lies -- which no
	// switch of a run changes.
	source = "source"
	// own, beside a kind or alone, is a test whose runtimes each have
	// settings of their own, which a run's stress (QJS_JIT_STRESS) does not
	// reach: it does there what it does in a run without.
	own = "own"
	// together is no word of the file but the kind of the batch of the
	// parallel tests under -together.
	together = "together"
)

// parallelTests is the tests in dir's files that call t.Parallel in their own
// body, not in a subtest's. One that calls it through a helper, which has it
// wait for its turn at the memory, is not among them.
func parallelTests(dir string) (map[string]bool, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil {
		return nil, err
	}
	in := map[string]bool{}
	for _, path := range files {
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			continue // a newer Go's file: its tests are as serial ones here
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Recv != nil || fd.Body == nil || !strings.HasPrefix(fd.Name.Name, "Test") {
				continue
			}
			for _, s := range fd.Body.List {
				x, _ := s.(*ast.ExprStmt)
				if x == nil {
					continue
				}
				c, _ := x.X.(*ast.CallExpr)
				if c == nil || len(c.Args) != 0 {
					continue
				}
				if f, ok := c.Fun.(*ast.SelectorExpr); ok && f.Sel.Name == "Parallel" {
					in[fd.Name.Name] = true
				}
			}
		}
	}
	return in, nil
}

// without is names without the tests of times of the kinds, source and own
// ones, comma-separated, and how many these were.
func without(names []string, times []timed, kinds string) (rest []string, left int, err error) {
	var sources, owns bool
	for _, k := range strings.Split(kinds, ",") {
		switch k {
		case source:
			sources = true
		case own:
			owns = true
		default:
			return nil, 0, fmt.Errorf("-without %q: it takes source and own", kinds)
		}
	}
	out := map[string]bool{}
	for _, t := range times {
		out[t.name] = sources && t.kind == source || owns && t.own
	}
	for _, name := range names {
		if !out[name] {
			rest = append(rest, name)
		}
	}
	return rest, len(names) - len(rest), nil
}

// plan is names in batches, in the order they are begun in, for procs
// processes at once, and the tests to run once all of these have ended. A
// test of times is a batch of its own, the big ones first, then the longest
// first; the others, each short, are together in batches as many as keep the
// processes busy to the end, and begin as evenly between those of times as these'
// seconds allow: what a run takes is judged by the tests that have a time (speed),
// and a machine is not as quick at one end of a run as at the other. Those of
// parallel, but for the big and the alone, are one batch, the first of all,
// however long each takes.
func plan(names []string, times []timed, parallel map[string]bool, procs int) (batches []batch, last batch) {
	of := map[string]timed{}
	for _, t := range times {
		of[t.name] = t
	}
	var rest []string
	beside := batch{kind: together}
	for _, name := range names {
		switch t, ok := of[name]; {
		case parallel[name] && t.kind != big && t.kind != alone:
			beside.names = append(beside.names, name)
		case !ok:
			rest = append(rest, name)
		case t.kind == alone:
			last.names = append(last.names, name)
			last.seconds += t.seconds
		default:
			batches = append(batches, batch{names: []string{name}, seconds: t.seconds, kind: t.kind})
		}
	}
	slices.SortStableFunc(batches, func(a, b batch) int {
		if (a.kind == big) != (b.kind == big) {
			if a.kind == big {
				return -1
			}
			return 1
		}
		switch {
		case a.seconds > b.seconds:
			return -1
		case a.seconds < b.seconds:
			return 1
		}
		return 0
	})
	chunks := slices.Collect(slices.Chunk(rest, max(1, len(rest)/(8*procs))))
	all, begun, k := 0.0, 0.0, 0
	for _, b := range batches {
		all += b.seconds
	}
	var among []batch
	for _, b := range batches {
		// The k-th of n begins halfway through the k-th of n parts of the seconds.
		for ; k < len(chunks) && begun*float64(2*len(chunks)) >= all*float64(2*k+1); k++ {
			among = append(among, batch{names: chunks[k]})
		}
		among = append(among, b)
		begun += b.seconds
	}
	batches = among
	for _, c := range chunks[k:] {
		batches = append(batches, batch{names: c})
	}
	if len(beside.names) != 0 {
		batches = slices.Insert(batches, 0, beside)
	}
	return batches, last
}

// queue hands batches out to the processes' starters.
type queue struct {
	mu      sync.Mutex
	cond    *sync.Cond
	batches []batch
	big     bool // a big one runs
	stop    bool
}

// next is the first batch that may begin, once one may; ok is false where
// there is none left.
func (q *queue) next() (b batch, ok bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.batches) != 0 && !q.stop {
		i := slices.IndexFunc(q.batches, func(b batch) bool { return b.kind != big || !q.big })
		if i >= 0 {
			b = q.batches[i]
			q.batches = slices.Delete(q.batches, i, i+1)
			q.big = q.big || b.kind == big
			return b, true
		}
		q.cond.Wait()
	}
	return batch{}, false
}

// ended says that b's process has.
func (q *queue) ended(b batch) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if b.kind == big {
		q.big = false
	}
	q.cond.Broadcast()
}

func (q *queue) end() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.stop = true
	q.cond.Broadcast()
}

// binary is a built test binary and what runs it.
type binary struct {
	g         goTest
	path, dir string // the binary, and the package's directory, where it runs
	pkg       string // the package's import path
	test2json string
	stopped   *atomic.Bool       // the command is interrupted
	memory    uint64             // what the processes share, 0 where nothing says
	each      bool               // -each: a line for what each test of its own process took
	spent     map[string]float64 // the CPU seconds of each test that had a process of its own
	parallel  map[string]bool    // -together: the tests that run in parallel, in one process
}

// limit is the memory limit, GOMEMLIMIT, of a process of kind beside
// procs-1 others: half of what they share for a big one, which is the only
// one, and as much of the other half for each of the rest, but that the
// parallel tests' process, of many at once, has half of that half. It is 0
// where they have none to share.
func (b *binary) limit(kind string, procs int) uint64 {
	switch {
	case kind == big, procs == 1:
		return b.memory / 2
	case kind == together:
		return b.memory / 4
	case b.parallel != nil && procs > 2:
		return b.memory / 4 / uint64(procs-2)
	}
	return b.memory / 2 / uint64(procs-1)
}

// buildTests builds g's test binary, and test2json, which the newer Go
// installations have no binary of, in tmp.
func buildTests(g goTest, tmp string, stopped *atomic.Bool) (*binary, error) {
	exe := ""
	if runtime.GOOS == "windows" {
		exe = ".exe"
	}
	b := &binary{g: g, path: filepath.Join(tmp, "p.test"+exe), test2json: filepath.Join(tmp, "test2json"+exe), stopped: stopped, spent: map[string]float64{}}
	command := func(args ...string) *exec.Cmd {
		cmd := exec.Command(g.goCmd[0], append(slices.Clone(g.goCmd[1:]), args...)...)
		cmd.Stderr = os.Stderr
		return cmd
	}
	out, err := command(append(append([]string{"list", "-f", "{{.ImportPath}}\n{{.Dir}}"}, g.build...), g.pkg)...).Output()
	if err != nil {
		return nil, fmt.Errorf("go list %s: %w", g.pkg, err)
	}
	at := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(at) != 2 {
		return nil, fmt.Errorf("go list %s: %q", g.pkg, out)
	}
	b.pkg, b.dir = strings.TrimSpace(at[0]), strings.TrimSpace(at[1])
	c := command(append(append([]string{"test", "-c", "-o", b.path}, g.build...), g.pkg)...)
	c.Stdout = os.Stdout
	if err := c.Run(); err != nil {
		return nil, fmt.Errorf("building %s's tests: %w", g.pkg, err)
	}
	// For this machine, whatever system the tests are built for.
	t := command("build", "-o", b.test2json, "cmd/test2json")
	t.Env = append(os.Environ(), "GOOS="+runtime.GOOS, "GOARCH="+runtime.GOARCH)
	if err := t.Run(); err != nil {
		return nil, fmt.Errorf("building test2json: %w", err)
	}
	return b, nil
}

// command is the binary run with args.
func (b *binary) command(args ...string) *exec.Cmd {
	c := append(append(slices.Clone(b.g.exec), b.path), args...)
	cmd := exec.Command(c[0], c[1:]...)
	cmd.Dir = b.dir
	return cmd
}

// list is the binary's tests, benchmarks left out.
func (b *binary) list() ([]string, error) {
	cmd := b.command("-test.list=.")
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("listing %s's tests: %w", b.pkg, err)
	}
	var names []string
	for _, s := range strings.Fields(string(out)) {
		if isTest(s) {
			names = append(names, s)
		}
	}
	return names, nil
}

// usage is what processes took: CPU seconds, and the largest one's memory,
// -1 where the system does not say.
type usage struct {
	cpu  time.Duration
	peak int64
}

func (u *usage) add(ps *os.ProcessState) {
	u.cpu += ps.UserTime() + ps.SystemTime()
	if peak, ok := peakRSS(ps); ok {
		u.peak = max(u.peak, peak)
	}
}

// run runs t in a process of its own, which has s of the machine, and
// writes its tests' events to w, an event a write; what the process prints
// outside its tests comes after them, but for the word that all passed. It
// gives the process's exit code.
func (b *binary) run(t batch, s share, w io.Writer) (ps *os.ProcessState, err error) {
	args := append([]string{"-test.v=test2json", "-test.paniconexit0"}, b.g.test...)
	if !b.g.parallel {
		args = append(args, fmt.Sprintf("-test.parallel=%d", s.parallel))
	}
	cmd := b.command(append(args, "-test.run="+t.expression())...)
	cmd.Env = append(os.Environ(), s.env()...)
	conv := exec.Command(b.test2json, "-t", "-p", b.pkg)
	r, pw, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = pw, pw
	conv.Stdin, conv.Stderr = r, os.Stderr
	events, err := conv.StdoutPipe()
	if err != nil {
		return nil, err
	}
	err = conv.Start()
	r.Close()
	if err != nil {
		pw.Close()
		return nil, err
	}
	err = cmd.Start()
	pw.Close()
	if err != nil {
		conv.Wait()
		return nil, err
	}
	var own []byte
	sc := bufio.NewScanner(events)
	sc.Buffer(make([]byte, 0, 1<<16), 1<<26)
	for sc.Scan() {
		var e event
		line := sc.Bytes()
		if json.Unmarshal(line, &e) == nil && e.Test == "" {
			if e.Action == "output" && e.Output != "PASS\n" {
				own = append(append(own, line...), '\n')
			}
			continue
		}
		if _, err := w.Write(append(line, '\n')); err != nil {
			break
		}
	}
	io.Copy(io.Discard, events)
	err = errors.Join(sc.Err(), conv.Wait())
	werr := cmd.Wait()
	if len(own) != 0 {
		w.Write(own)
	}
	var exit *exec.ExitError
	if werr != nil && !errors.As(werr, &exit) {
		err = errors.Join(err, werr)
	}
	return cmd.ProcessState, err
}

// runProcs runs the tests names of b's binary, procs processes at once,
// and writes their events to w, each whole. It gives what they took and 1
// where one failed: the others run all the same, as a package's do beside one
// that fails.
func (b *binary) runProcs(names []string, times []timed, procs int, w io.Writer) (code int, u usage, err error) {
	u.peak = -1
	batches, last := plan(names, times, b.parallel, procs)
	q := &queue{batches: batches}
	q.cond = sync.NewCond(&q.mu)
	var mu sync.Mutex
	locked := writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return w.Write(p)
	})
	do := func(t batch, s share) {
		s.memory = b.limit(t.kind, procs)
		began := time.Now()
		ps, e := b.run(t, s, locked)
		mu.Lock()
		defer mu.Unlock()
		err = errors.Join(err, e)
		if ps == nil {
			return
		}
		u.add(ps)
		if len(t.names) == 1 {
			b.spent[t.names[0]] = (ps.UserTime() + ps.SystemTime()).Seconds()
		}
		if b.each && (len(t.names) == 1 || t.kind == together) {
			peak := ""
			if m, ok := peakRSS(ps); ok {
				peak = fmt.Sprintf(", %d MB", m>>20)
			}
			what := t.names[0]
			if t.kind == together {
				what = fmt.Sprintf("the %d parallel tests, in %.0f s", len(t.names), time.Since(began).Seconds())
			}
			fmt.Fprintf(w, "%s: %.1f s of CPU%s\n", what, (ps.UserTime() + ps.SystemTime()).Seconds(), peak)
		}
		if ps.ExitCode() != 0 {
			code = 1
			fmt.Fprintf(w, "a process of %d tests: %s; to repeat it:\n\t%s\n", len(t.names), ps, b.repeat(t, s))
		}
	}
	// Two of a process's parallel tests at once: runtimes on goroutines of
	// their own are what they are parallel for, and the processes beside it
	// have the CPUs. GOMAXPROCS is as many: a collection stops and wakes as
	// many threads, which with every CPU taken wait for each other, and the
	// tests that force thousands took ten times as long at one a CPU. Under
	// -together, the run that is to have code beside more, it is all the CPUs.
	n := max(2, runtime.NumCPU()/procs)
	var wg sync.WaitGroup
	for range procs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				t, ok := q.next()
				if !ok {
					return
				}
				s := share{parallel: n, cpus: n}
				if b.parallel != nil {
					s.cpus = runtime.NumCPU()
				}
				if t.kind == together {
					s.parallel = runtime.NumCPU()
				}
				do(t, s)
				q.ended(t)
				if b.stopped.Load() {
					q.end()
				}
			}
		}()
	}
	wg.Wait()
	if len(last.names) != 0 && !b.stopped.Load() {
		do(last, share{parallel: 1, cpus: runtime.NumCPU()})
	}
	return code, u, err
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// procsOptions is what the flags beside -procs ask for.
type procsOptions struct {
	which   string  // -shard
	times   string  // -times
	plan    bool    // -plan
	without string  // -without
	memory  uint64  // -memory, in bytes
	beside  bool    // -together
	budget  float64 // -budget, in CPU seconds
}

// runTests is run for a go test command args run in procs processes, or of
// them the shard which.
func runTests(args []string, procs int, o procsOptions, r report, stdout io.Writer, stopped *atomic.Bool) (int, error) {
	g, err := parseGoTest(args)
	if err != nil {
		return 0, err
	}
	var times []timed
	if o.times != "" {
		if times, err = readTimesFile(o.times); err != nil {
			return 0, err
		}
	}
	tmp, err := os.MkdirTemp("", "testslow")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(tmp)
	start := time.Now()
	b, err := buildTests(g, tmp, stopped)
	if err != nil {
		return 0, err
	}
	b.memory, b.each = o.memory, r.each
	if o.beside {
		if b.parallel, err = parallelTests(b.dir); err != nil {
			return 0, err
		}
	}
	names, err := b.list()
	if err != nil {
		return 0, err
	}
	all := names
	if names, err = g.picked(names); err != nil {
		return 0, err
	}
	left := 0
	if o.without != "" {
		if names, left, err = without(names, times, o.without); err != nil {
			return 0, err
		}
	}
	if o.which != "" {
		k, n, err := parseShard(o.which)
		if err != nil {
			return 0, err
		}
		if _, names, err = dealt(stdout, names, timesOf(times, all, names), k, n, o.times); err != nil {
			return 0, err
		}
	}
	if len(names) == 0 {
		return 0, fmt.Errorf("no test of %s to run", b.pkg)
	}
	built := time.Since(start)
	fmt.Fprintf(stdout, "%d of the %d tests of %s in %d processes at once, built in %.0fs\n", len(names), len(all), b.pkg, procs, built.Seconds())
	if model := cpuModel(); model != "" {
		fmt.Fprintf(stdout, "CPU: %s\n", model)
	}
	if left != 0 {
		fmt.Fprintf(stdout, "%d tests are left to the runs without -without %s\n", left, o.without)
	}
	if o.plan {
		return 0, nil
	}
	start = time.Now()
	pr, pw := io.Pipe()
	var code int
	var u usage
	done := make(chan error, 1)
	go func() {
		c, used, err := b.runProcs(names, times, procs, pw)
		code, u = c, used
		pw.Close()
		done <- err
	}()
	results, rerr := r.relay(pr, stdout)
	io.Copy(io.Discard, pr)
	err = errors.Join(rerr, <-done)
	r.wall, r.cpu, r.procs = time.Since(start), u.cpu, procs
	inSpent(results, b.spent)
	if o.budget != 0 && code == 0 && err == nil {
		s := share{parallel: 2, cpus: 2, memory: b.limit("", procs)}
		err = byItself(results, times, b.spent, b.parallel, o.times, stdout, func(name string) (float64, error) {
			t := batch{names: []string{name}}
			var events bytes.Buffer
			ps, err := b.run(t, s, &events)
			if err != nil {
				return 0, err
			}
			if ps.ExitCode() != 0 {
				report{verbose: true}.relay(&events, stdout)
				return 0, fmt.Errorf("%s passed, and failed as it was run once more, by itself, for its seconds: %s; to repeat it:\n\t%s", name, ps, b.repeat(t, s))
			}
			return (ps.UserTime() + ps.SystemTime()).Seconds(), nil
		})
	}
	verdict := "ok  "
	wrong := notRun(names, results)
	if o.budget != 0 && code == 0 && err == nil && wrong == nil {
		wrong = overBudget(times, b.spent, b.parallel, results, u.cpu.Seconds(), o.budget, o.times)
	}
	if code != 0 || err != nil || wrong != nil {
		verdict = "FAIL"
	}
	fmt.Fprintf(stdout, "%s\t%s\t%.3fs, %.0fs of CPU\n", verdict, b.pkg, r.wall.Seconds(), u.cpu.Seconds())
	if o.budget != 0 {
		machine := speed(times, b.spent)
		fmt.Fprintf(stdout, "%.0f s of CPU of the %.0f of -budget, in the seconds of %s, for one of which this run takes %.2f\n", u.cpu.Seconds()/machine, o.budget, o.times, machine)
	}
	if e := r.write(results, u.peak); e != nil {
		err = errors.Join(err, e)
	}
	return code, errors.Join(err, wrong)
}

// timesOf is times without those of all's tests that are not in names: a run
// that leaves tests out deals the others alone, and says of none of the former
// that the build has it not.
func timesOf(times []timed, all, names []string) []timed {
	in := map[string]bool{}
	for _, name := range all {
		in[name] = false
	}
	for _, name := range names {
		in[name] = true
	}
	return slices.DeleteFunc(slices.Clone(times), func(t timed) bool { picked, listed := in[t.name]; return listed && !picked })
}

// inSpent has the results of the tests spent names, each of which had a process
// of its own, say what that took of the CPUs: the seconds of parallel subtests
// have the waits for a CPU in them, one test's twice what it took and another's
// five times.
func inSpent(results []result, spent map[string]float64) {
	for i, r := range results {
		if s, ok := spent[r.test]; ok {
			results[i].whole = s
		}
	}
}
