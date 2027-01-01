package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// A shard is one part of a package's tests, examples and fuzz tests' seeds,
// as the -run and -skip flags that pick it.
type shard struct {
	run, skip string
	seconds   float64 // what the tests of the times' file in it take
}

// timed is a test of the times' file: how many seconds of a run's it takes,
// its kind -- big, alone or source -- where the file has one, and whether it
// is one with settings of its own (own).
type timed struct {
	name    string
	seconds float64
	kind    string
	own     bool
}

// others, in a test's name's place in the times' file, gives the seconds that
// each test the file does not name takes, about: without it such a test counts
// for none.
const others = "others"

// lastName is every character but a test's name's last can be, of the
// ASCII ones, by which a test of no known time finds its shard (rest).
const lastName = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ_abcdefghijklmnopqrstuvwxyz"

// rest is the shard, of n, of a test whose name ends in c and whose time
// the times' file does not give. The characters are taken four at a time,
// which has the two shards of internal/vm's tests about as many tests and
// seconds each; every other character's is the first shard.
func rest(c byte, n int) int { return int(c>>2) % n }

// planShards is n shards of the tests names. A test in times goes, the
// longest first, to the shard with the fewest seconds yet; every other, a
// new one among them, by its name's last character (rest), where it counts for
// what the times say of others. The flags name
// only the tests of times: thousands of names are past what a command's
// line holds on Windows. gone is the tests of times names has not.
func planShards(names []string, times []timed, n int) (shards []shard, gone []string) {
	in := make([][]string, n)
	seconds := make([]float64, n)
	have := map[string]bool{}
	for _, name := range names {
		have[name] = true
	}
	order := slices.Clone(times)
	if i := slices.IndexFunc(order, func(t timed) bool { return t.name == others }); i >= 0 {
		each := order[i].seconds
		order = slices.Delete(order, i, i+1)
		named := map[string]bool{}
		for _, t := range order {
			named[t.name] = true
		}
		for _, name := range names {
			if !named[name] {
				seconds[rest(name[len(name)-1], n)] += each
			}
		}
	}
	slices.SortStableFunc(order, func(a, b timed) int {
		if a.seconds != b.seconds {
			if a.seconds > b.seconds {
				return -1
			}
			return 1
		}
		return strings.Compare(a.name, b.name)
	})
	for _, t := range order {
		if !have[t.name] {
			gone = append(gone, t.name)
			continue
		}
		k := 0
		for i := range seconds {
			if seconds[i] < seconds[k] {
				k = i
			}
		}
		in[k] = append(in[k], t.name)
		seconds[k] += t.seconds
	}
	class := make([]string, n)
	for i := range len(lastName) {
		k := rest(lastName[i], n)
		class[k] += lastName[i : i+1]
	}
	for k := range n {
		s := shard{seconds: seconds[k]}
		var others []string
		for i := range n {
			if i != k {
				others = append(others, in[i]...)
			}
		}
		if k == 0 {
			// Whatever ends in none of the other shards' characters.
			s.run = "[^" + strings.Join(class[1:], "") + "]$"
			if n == 1 {
				s.run = "."
			}
		} else {
			s.run = "[" + class[k] + "]$"
		}
		if len(in[k]) != 0 {
			s.run += "|^(" + strings.Join(in[k], "|") + ")$"
		}
		if len(others) != 0 {
			s.skip = "^(" + strings.Join(others, "|") + ")$"
		}
		shards = append(shards, s)
	}
	return shards, gone
}

// split is the tests of names each shard's flags pick, as go test does by
// them. It fails where a test is in no shard or in more than one.
func split(names []string, shards []shard) ([][]string, error) {
	in := make([][]string, len(shards))
	of := map[string][]int{}
	for k, s := range shards {
		run, err := regexp.Compile(s.run)
		if err != nil {
			return nil, err
		}
		var skip *regexp.Regexp
		if s.skip != "" {
			if skip, err = regexp.Compile(s.skip); err != nil {
				return nil, err
			}
		}
		for _, name := range names {
			if run.MatchString(name) && (skip == nil || !skip.MatchString(name)) {
				in[k] = append(in[k], name)
				of[name] = append(of[name], k+1)
			}
		}
	}
	var errs []error
	for _, name := range names {
		switch at := of[name]; {
		case len(at) == 0:
			errs = append(errs, fmt.Errorf("%s is in no shard", name))
		case len(at) > 1:
			errs = append(errs, fmt.Errorf("%s is in shards %v", name, at))
		}
	}
	return in, errors.Join(errs...)
}

// readTimesFile is readTimes of the files of paths, commas between them. Each
// after the first is a lane's whose switches change what the tests take: its
// seconds stand in place of the first's, and it has names and seconds alone, a
// test's kind the first file's to say.
func readTimesFile(paths string) ([]timed, error) {
	first, lanes, _ := strings.Cut(paths, ",")
	times, err := readTimesOf(first)
	if err != nil || lanes == "" {
		return times, err
	}
	at := map[string]int{}
	for i, x := range times {
		at[x.name] = i
	}
	for path := range strings.SplitSeq(lanes, ",") {
		lane, err := readTimesOf(path)
		if err != nil {
			return nil, err
		}
		for _, x := range lane {
			if x.kind != "" || x.own {
				return nil, fmt.Errorf("%s: %s has a kind, which is %s's to say", path, x.name, first)
			}
			if i, ok := at[x.name]; ok {
				times[i].seconds = x.seconds
				continue
			}
			at[x.name] = len(times)
			times = append(times, x)
		}
	}
	return times, nil
}

// readTimesOf is readTimes of the file path.
func readTimesOf(path string) ([]timed, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	times, err := readTimes(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return times, nil
}

// readTimes reads a times' file: a test's name, or others, its seconds and, of
// a test that has one, its kind and "own" a line, but for empty lines and those
// that begin with #.
func readTimes(r io.Reader) ([]timed, error) {
	var times []timed
	seen := map[string]bool{}
	sc := bufio.NewScanner(r)
	for line := 1; sc.Scan(); line++ {
		f := strings.Fields(sc.Text())
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		var t timed
		for _, word := range f[min(2, len(f)):] {
			switch {
			case word == own && !t.own:
				t.own = true
			case (word == big || word == alone || word == source) && t.kind == "":
				t.kind = word
			default:
				return nil, fmt.Errorf("line %d: %q is no kind of test, or a second", line, word)
			}
		}
		if len(f) < 2 {
			return nil, fmt.Errorf("line %d: %q is not a test's name and its seconds", line, sc.Text())
		}
		s, err := strconv.ParseFloat(f[1], 64)
		if err != nil || !(s >= 0) {
			return nil, fmt.Errorf("line %d: %q is no number of seconds", line, f[1])
		}
		if !isTest(f[0]) && !(f[0] == others && len(f) == 2) {
			return nil, fmt.Errorf("line %d: %q is no test's name", line, f[0])
		}
		if seen[f[0]] {
			return nil, fmt.Errorf("line %d: %s is there twice", line, f[0])
		}
		seen[f[0]] = true
		t.name, t.seconds = f[0], s
		times = append(times, t)
	}
	return times, sc.Err()
}

// isTest reports whether name is that of what a run of go test runs: a
// test, an example or a fuzz test, whose seeds it runs.
func isTest(name string) bool {
	for _, c := range name {
		if c != '_' && !unicode.IsLetter(c) && !unicode.IsDigit(c) {
			return false
		}
	}
	return strings.HasPrefix(name, "Test") || strings.HasPrefix(name, "Example") || strings.HasPrefix(name, "Fuzz")
}

// listCommand is the go test -json command args as the one that lists its
// tests: the same flags, and so the same build, with -list for -json.
func listCommand(args []string) ([]string, error) {
	i := slices.Index(args, "-json")
	if i < 0 {
		return nil, errors.New("-shard needs a go test command with -json")
	}
	for _, a := range args {
		switch name, _, _ := strings.Cut(strings.TrimLeft(a, "-"), "="); {
		case !strings.HasPrefix(a, "-"):
		case name == "run", name == "skip", name == "list", name == "bench", name == "fuzz", name == "args":
			return nil, fmt.Errorf("-shard picks the tests: the command may not have %s", a)
		}
	}
	list := slices.Clone(args)
	list[i] = "-list=."
	return list, nil
}

// listTests runs args, a listCommand, and gives the tests it lists, the
// benchmarks left out. It takes one package's: a flag picks a test by its
// name alone.
func listTests(args []string) ([]string, error) {
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		os.Stderr.Write(out)
		return nil, fmt.Errorf("%s: %w", strings.Join(args, " "), err)
	}
	var names []string
	packages := 0
	for line := range bytes.Lines(out) {
		switch s := strings.TrimSpace(string(line)); {
		case isTest(s):
			names = append(names, s)
		case strings.HasPrefix(s, "Benchmark"):
		case strings.HasPrefix(s, "ok "):
			packages++
		default:
			fmt.Fprintln(os.Stderr, s)
		}
	}
	if packages != 1 || len(names) == 0 {
		return nil, fmt.Errorf("%s lists %d tests of %d packages; -shard takes one package", strings.Join(args, " "), len(names), packages)
	}
	return names, nil
}

// pickShard gives the command args with the flags of the shard which says,
// "k/n", the times in the file timesPath, and the tests they pick. It says
// on w what every shard has.
func pickShard(w io.Writer, args []string, which, timesPath string) (cmd, want []string, err error) {
	k, n, err := parseShard(which)
	if err != nil {
		return nil, nil, err
	}
	list, err := listCommand(args)
	if err != nil {
		return nil, nil, err
	}
	var times []timed
	if timesPath != "" {
		if times, err = readTimesFile(timesPath); err != nil {
			return nil, nil, err
		}
	}
	names, err := listTests(list)
	if err != nil {
		return nil, nil, err
	}
	s, want, err := dealt(w, names, times, k, n, timesPath)
	if err != nil {
		return nil, nil, err
	}
	i := slices.Index(args, "-json")
	cmd = append(slices.Clone(args[:i+1]), "-run="+s.run)
	if s.skip != "" {
		cmd = append(cmd, "-skip="+s.skip)
	}
	return append(cmd, args[i+1:]...), want, nil
}

// parseShard is the k and n of "k/n".
func parseShard(which string) (k, n int, err error) {
	if a, b, ok := strings.Cut(which, "/"); ok {
		k, _ = strconv.Atoi(a)
		n, _ = strconv.Atoi(b)
	}
	if k < 1 || k > n || n > 9 {
		return 0, 0, fmt.Errorf("-shard %q is not one as 1/2", which)
	}
	return k, n, nil
}

// dealt is the k-th of n shards of names, by the times of the file timesPath,
// and the tests in it. It says on w what every shard has.
func dealt(w io.Writer, names []string, times []timed, k, n int, timesPath string) (shard, []string, error) {
	shards, gone := planShards(names, times, n)
	in, err := split(names, shards)
	if err != nil {
		return shard{}, nil, err
	}
	for i, s := range shards {
		at := ""
		if i == k-1 {
			at = ", this one"
		}
		fmt.Fprintf(w, "shard %d of %d: %d of %d tests, %.0f seconds by the times' file%s\n", i+1, n, len(in[i]), len(names), s.seconds, at)
	}
	for _, name := range gone {
		fmt.Fprintf(w, "%s has a time in %s and is no test of this build: left out\n", name, timesPath)
	}
	return shards[k-1], in[k-1], nil
}

// notRun is an error naming the tests of want that results, how each test
// that ran ended, has no end of: those that began first.
func notRun(want []string, results []result) error {
	how := map[string]string{}
	for _, r := range results {
		how[r.test] = r.action
	}
	var begun, missing []string
	for _, name := range want {
		switch how[name] {
		case unended:
			begun = append(begun, name)
		case "":
			missing = append(missing, name)
		}
	}
	var errs []error
	if len(begun) != 0 {
		errs = append(errs, fmt.Errorf("%d of the %d tests to run began and did not end: %s", len(begun), len(want), strings.Join(begun, " ")))
	}
	if len(missing) != 0 {
		errs = append(errs, fmt.Errorf("%d of the %d tests to run did not: %s", len(missing), len(want), strings.Join(missing, " ")))
	}
	return errors.Join(errs...)
}
