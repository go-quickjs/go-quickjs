// Command stepcount counts the machine instructions a program runs between
// one arrival at a function and the next, function by function, by stepping
// them one at a time under gdb. It counts instructions, not time: it says
// what a change made the program run more or less of, and nothing of what
// that costs. Time the change to know that (docs/optimizing.md).
//
//	go build -o /tmp/a ./internal/cmd/v8bench   # at the base; /tmp/b at the change
//	go run ./internal/cmd/stepcount -at newRegGenerator -bin /tmp/a,/tmp/b -- \
//		-bench micro -suite generator_create -mode micro -n 1
//
// The arguments after -- go to each program. -at names the function whose
// arrivals begin and end a turn, by its symbol or the end of it after a dot
// or a slash; it must be a function each turn of the measured loop enters
// equally often. The first -skip arrivals run at full speed, for caches to
// fill and code to be compiled, and the -turns after them are stepped.
//
// The table gives each function's instructions a turn and the 64-byte lines
// of its code they lie on, for each program, and with two or more the change
// from the first to the last. A sampling profile attributes an instruction to
// the wrong function where the processor reports it late; stepping does not.
// A turn may hold work that comes once in many (a collection, a timer): take
// more turns, or compare two settings of -skip, before reading a small
// difference. Code without a symbol, as the JIT's, is counted as "(no
// symbol)".
//
// The programs run with GOMAXPROCS=1 and GOGC=off unless the environment sets
// them, and only the thread that reached -at runs while it is stepped. It
// needs gdb with Python and a program at fixed addresses (not
// -buildmode=pie). Some thousands of instructions are stepped a second.
package main

import (
	"bufio"
	"bytes"
	_ "embed"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
)

//go:embed steps.py
var script []byte

func main() {
	at := flag.String("at", "", "the function whose arrivals begin and end a turn: a symbol, or its end after a dot or a slash")
	bins := flag.String("bin", "", "the programs, separated by commas")
	skip := flag.Int("skip", 5000, "arrivals to run at full speed first")
	turns := flag.Int("turns", 5, "arrivals to step to after them")
	top := flag.Int("top", 40, "functions to print; 0 for all")
	flag.Parse()
	if *at == "" || *bins == "" || *skip < 0 || *turns < 1 {
		fmt.Fprintln(os.Stderr, "stepcount: -at and -bin are needed, -skip of at least 0 and -turns of at least 1")
		flag.Usage()
		os.Exit(2)
	}
	names := strings.Split(*bins, ",")
	var counts []*count
	for _, bin := range names {
		c, err := step(bin, *at, *skip, *turns, flag.Args())
		if err != nil {
			fmt.Fprintf(os.Stderr, "stepcount: %s: %v\n", bin, err)
			os.Exit(1)
		}
		counts = append(counts, c)
	}
	printTable(os.Stdout, names, counts, *turns, *top)
}

// A count is what one program ran: each function's instructions over all the
// turns, and how many 64-byte lines of its code they lay on.
type count struct {
	steps, lines map[string]int
}

// step runs a program under gdb and counts its turns.
func step(bin, at string, skip, turns int, args []string) (*count, error) {
	nm, err := exec.Command("go", "tool", "nm", bin).Output()
	if err != nil {
		return nil, fmt.Errorf("go tool nm: %w", err)
	}
	addr, err := find(nm, at)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "stepcount")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	py, out := filepath.Join(dir, "steps.py"), filepath.Join(dir, "out")
	if err := os.WriteFile(py, script, 0o600); err != nil {
		return nil, err
	}
	cmd := exec.Command("gdb", append([]string{"-nx", "-batch", "-x", py, "--args", bin}, args...)...)
	cmd.Env = append(os.Environ(), "STEPCOUNT_AT="+addr, "STEPCOUNT_OUT="+out,
		"STEPCOUNT_SKIP="+strconv.Itoa(skip), "STEPCOUNT_TURNS="+strconv.Itoa(turns))
	for _, v := range []string{"GOMAXPROCS=1", "GOGC=off"} {
		if name, _, _ := strings.Cut(v, "="); os.Getenv(name) == "" {
			cmd.Env = append(cmd.Env, v)
		}
	}
	said, runErr := cmd.CombinedOutput()
	b, err := os.ReadFile(out)
	if err != nil {
		if len(said) > 2000 {
			said = said[len(said)-2000:]
		}
		return nil, fmt.Errorf("gdb counted nothing (%v); it said last:\n%s", runErr, said)
	}
	return parse(b)
}

// find returns the address of the one function that at names in the output of
// go tool nm.
func find(nm []byte, at string) (string, error) {
	var addr string
	var found []string
	sc := bufio.NewScanner(bytes.NewReader(nm))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 3 || f[1] != "T" && f[1] != "t" {
			continue
		}
		name := strings.Join(f[2:], " ")
		if name == at {
			return "0x" + f[0], nil
		}
		if strings.HasSuffix(name, "."+at) || strings.HasSuffix(name, "/"+at) {
			addr, found = "0x"+f[0], append(found, name)
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	switch len(found) {
	case 0:
		return "", fmt.Errorf("no function's symbol ends in %q (one the compiler inlined everywhere has none)", at)
	case 1:
		return addr, nil
	}
	return "", fmt.Errorf("%q names %d functions: %s", at, len(found), strings.Join(found, ", "))
}

// parse reads what steps.py wrote: a line a function, its instructions, its
// lines and its name.
func parse(b []byte) (*count, error) {
	c := &count{steps: map[string]int{}, lines: map[string]int{}}
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		f := strings.SplitN(l, " ", 3)
		if len(f) != 3 {
			return nil, fmt.Errorf("a line of the count is %q", l)
		}
		n, err1 := strconv.Atoi(f[0])
		m, err2 := strconv.Atoi(f[1])
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("a line of the count is %q", l)
		}
		c.steps[f[2]], c.lines[f[2]] = n, m
	}
	return c, nil
}

// printTable prints the functions by their change from the first program to
// the last, the largest first, or by their count where there is one program.
// A function's lines may be shared with its neighbour's, so that the total of
// lines may count one twice.
func printTable(out io.Writer, bins []string, counts []*count, turns, top int) {
	first, last := counts[0], counts[len(counts)-1]
	change := func(f string) int {
		if len(counts) == 1 {
			return first.steps[f]
		}
		return last.steps[f] - first.steps[f]
	}
	seen, names := map[string]bool{}, []string(nil)
	for _, c := range counts {
		for f := range c.steps {
			if !seen[f] {
				seen[f], names = true, append(names, f)
			}
		}
	}
	sort.Slice(names, func(i, j int) bool {
		a, b := names[i], names[j]
		if x, y := max(change(a), -change(a)), max(change(b), -change(b)); x != y {
			return x > y
		}
		if first.steps[a] != first.steps[b] {
			return first.steps[a] > first.steps[b]
		}
		return a < b
	})
	fmt.Fprintln(out, "instructions a turn (counted, not timed), and 64-byte lines of code")
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', tabwriter.AlignRight)
	for _, b := range bins {
		fmt.Fprintf(w, "%s\tlines\t", filepath.Base(b))
	}
	if len(counts) > 1 {
		fmt.Fprint(w, "change\t")
	}
	fmt.Fprintln(w, "   function")
	row := func(name string, get func(*count) (int, int)) {
		var a, z int
		for i, c := range counts {
			n, l := get(c)
			if z = n; i == 0 {
				a = n
			}
			fmt.Fprintf(w, "%.1f\t%d\t", float64(n)/float64(turns), l)
		}
		if len(counts) > 1 {
			fmt.Fprintf(w, "%+.1f\t", float64(z-a)/float64(turns))
		}
		fmt.Fprintf(w, "   %s\n", name)
	}
	row("(all)", func(c *count) (n, l int) {
		for f := range c.steps {
			n, l = n+c.steps[f], l+c.lines[f]
		}
		return n, l
	})
	for i, f := range names {
		if top > 0 && i == top {
			break
		}
		row(f, func(c *count) (int, int) { return c.steps[f], c.lines[f] })
	}
	w.Flush()
	if top > 0 && len(names) > top {
		fmt.Fprintf(out, "and %d more functions (-top 0 prints all)\n", len(names)-top)
	}
}
