// Command opcache counts, for loops of the micro-benchmarks run without the
// JIT, the entries of AMD Zen 2's op cache their code takes, and says which
// loops fill one of its sets. Such a loop is decoded again on every turn, all of
// it and not the code of that set alone: one with 8 entries in one set and at
// most 6 in any other had 3 % of its instructions from the op cache, and with
// two lines of nops that left at most 5 in a set 88 %, in 0.77 of the time.
//
// The op cache has 64 sets of 8 entries, the set given by the address's bits 6
// to 11. An entry is of one 64-byte line, holds at most 8 instructions and 8
// immediates and displacements of 32 bits (one of 64 bits counts twice), and
// begins where the line is come into: a line jumped into at two places has
// entries for both. Loops with 8 entries counted in a set were found decoded
// and loops with 7 not, so a set is full at 8 (fullSet): what more there is of
// such a loop, of paths it seldom takes or is only guessed to, the count leaves
// out.
//
// What a loop runs is read from the processor's own record of its taken
// branches, so the command needs Linux, perf and a processor that keeps one
// (Intel's LBR, AMD's from Zen 4 on). The addresses are those of -at's
// symbols, which may be a Windows build of the same sources: its pads differ,
// its code does not. Where a handler lies in its line counts as well, so the
// handlers must begin at a multiple of 64 bytes there, where the layout lock has
// them: make the pads before each count. The count does not say all: generator_next, with the same
// instructions, was 22 and 9 % slower at two placements where sets of its were
// full; at two where none was it was level at one, and still 7 % slower at the
// other.
//
//	go build -o /tmp/v8bench ./internal/cmd/v8bench
//	GOOS=windows go build -o /tmp/v8bench.exe ./internal/cmd/v8bench
//	cd internal/jit/verify
//	go run ./cmd/opcache -at /tmp/v8bench.exe /tmp/v8bench > loops.txt
//
// It ends with 1 where the handlers lie elsewhere in a line, where the program
// has others than the generated file, and where it saw no loop; a benchmark it saw
// none of is named. The loops with a full set are for the reader.
//
// -native leaves out the loops that run Go code for more than a tenth of their
// instructions: those of the native handlers alone, which nativegen lays out. Of
// a loop with little Go code, up to a fifth, the handlers' entries alone count,
// which are the same in every program: the handlers are one function, and where
// the linker puts others is each program's own.
// -sets prints each loop's sets, with what lies in those that have 7 entries or
// more. -jitter N lays the handlers out N times with one in twenty of them 64
// bytes longer and says how often each loop then has a full set, which is how
// likely a change is to leave one so. -pads N looks for the nops before at most
// N handlers that leave the fewest; it adds to those there are, so that it is
// given a build without any (nativegen's linesBefore) to begin anew.
// -record writes the loops with a full set to internal/vm/opcache.txt, with a sum
// of where the handlers begin: TestOpCacheCounted of internal/cmd/layoutpad fails
// where they have moved since, or where a loop of the handlers alone has one.
package main

import (
	"bufio"
	"bytes"
	"cmp"
	"debug/elf"
	"debug/pe"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/arch/x86/x86asm"
)

const (
	block   = "github.com/go-quickjs/go-quickjs/internal/vm.regNativeHandlers.abi0"
	fullSet = 8   // entries counted in a set that is full
	goMost  = 0.1 // Go's share of the instructions of a loop of the handlers alone
	padMost = 16  // lines of nops -pads may put before a handler
)

func main() {
	at := flag.String("at", "", "the build whose addresses count, an ELF or a PE file; the one that is run, if empty")
	rows := flag.String("rows", ".", "count the micro-benchmarks this regular expression matches")
	native := flag.Bool("native", false, "only loops whose code is the native handlers', nine tenths of it at least")
	runs := flag.Int("n", 12, "runs of each benchmark")
	procs := flag.Int("p", 4, "benchmarks run at once")
	handlers := flag.String("handlers", "../../vm/native_handlers_amd64.s", "the generated handlers, whose head says where each begins")
	jitter := flag.Int("jitter", 0, "layouts to try with some handlers longer")
	pads := flag.Int("pads", 0, "look for the best nops before at most this many handlers")
	sets := flag.Bool("sets", false, "print each loop's sets")
	record := flag.Bool("record", false, "write the count to internal/vm/opcache.txt")
	flag.Parse()
	if flag.NArg() != 1 || *record && (*native || *rows != ".") {
		fmt.Fprintln(os.Stderr, "usage: opcache [flags] V8BENCH")
		flag.PrintDefaults()
		os.Exit(2)
	}
	if err := run(flag.Arg(0), *at, *rows, *handlers, *native, *record, *sets, *runs, *procs, *jitter, *pads); err != nil {
		fmt.Fprintln(os.Stderr, "opcache:", err)
		os.Exit(1)
	}
}

func run(bin, at, rows, handlers string, native, record, sets bool, runs, procs, jitter, pads int) error {
	img, err := readELF(bin)
	if err != nil {
		return err
	}
	place := img.addr
	if at != "" {
		if place, err = symbols(at); err != nil {
			return err
		}
	}
	names, starts, size, sum, err := readHandlers(handlers)
	if err != nil {
		return err
	}
	if err := checkPlace(img, place, size); err != nil {
		return err
	}
	list, err := benchmarks(rows)
	if err != nil {
		return err
	}
	loops := make([]*loop, len(list))
	errs := make([]error, len(list))
	var wg sync.WaitGroup
	next := make(chan int)
	for range procs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				loops[i], errs[i] = trace(img, place, starts, bin, list[i], runs)
			}
		}()
	}
	for i := range list {
		next <- i
	}
	close(next)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			return fmt.Errorf("%s: %w", list[i], err)
		}
	}
	keep := goMost
	if pads > 0 {
		keep *= 2 // the share is sampled: one near the limit is as well served
	}
	loops, unseen, err := counted(loops, native, keep)
	if len(unseen) > 0 {
		fmt.Println("no loop seen of", strings.Join(unseen, ", "))
	}
	if err != nil {
		return err
	}
	if sets {
		for _, l := range loops {
			l.print(names)
		}
	}
	shift := make([]int, len(names)+1)
	n := 0
	for _, l := range loops {
		sets, share := l.full(shift)
		if len(sets) == 0 {
			continue
		}
		n++
		fmt.Printf("%-30s %3.0f%% of its instructions in full sets, %3.0f%% Go's:%s\n", l.name, share*100, l.goShare*100, strings.Join(sets, ""))
	}
	fmt.Printf("%d loops, %d with a full set\n", len(loops), n)
	if record {
		if err := os.WriteFile("../../vm/opcache.txt", []byte(recordOf(loops, sum)), 0o644); err != nil {
			return err
		}
	}
	if jitter > 0 {
		tryLayouts(loops, len(names), jitter)
	}
	if pads > 0 {
		findPads(loops, names, pads)
	}
	return nil
}

// checkPlace is an error where a count would be of other code than the handlers
// whose starts were read, size bytes long, or of them where the layout lock does
// not have them: at other offsets in a line their entries are others.
func checkPlace(img *image, place map[string]uint64, size int) error {
	i := slices.IndexFunc(img.funcs, func(f function) bool { return f.name == block })
	if i < 0 {
		return fmt.Errorf("the program has no %s", block)
	}
	if n := img.funcs[i].size; n != uint64(size) {
		return fmt.Errorf("the program's native handlers are %d bytes and the generated file's %d: build it from this checkout", n, size)
	}
	at, ok := place[block]
	if !ok {
		return fmt.Errorf("-at's build has no %s", block)
	}
	if at&63 != 0 {
		return fmt.Errorf("the native handlers begin at %#x, %d bytes into a line, and the layout lock has them begin one: make the layout pads and build again", at, at&63)
	}
	return nil
}

// counted are the loops to count, of the handlers alone if native, and the
// benchmarks no loop was seen of; an error if none is left.
func counted(loops []*loop, native bool, goMost float64) (keep []*loop, unseen []string, err error) {
	for _, l := range loops {
		if len(l.entries) == 0 {
			unseen = append(unseen, l.name)
		} else if !native || l.goShare <= goMost {
			keep = append(keep, l)
		}
	}
	switch {
	case len(unseen) == len(loops):
		err = errors.New("no loop was seen: perf recorded no branches in the program's functions")
	case len(keep) == 0:
		err = errors.New("no loop is of the native handlers alone")
	}
	return keep, unseen, err
}

const recordHead = `# Written by opcache -record (docs/optimizing.md, "The order of the native
# handlers"): a sum of amd64's native handlers, and the micro-benchmarks that
# fill a set of Zen 2's op cache, each such set and its entries: those that run
# the handlers alone, of which none may, and those that run Go code too, for
# whom it is a report.
handlers %s
`

// recordOf is what -record writes.
func recordOf(loops []*loop, sum string) string {
	var b strings.Builder
	fmt.Fprintf(&b, recordHead, sum)
	for _, inGo := range []bool{false, true} {
		var full strings.Builder
		all, n := 0, 0
		for _, l := range loops {
			if l.goShare > goMost != inGo {
				continue
			}
			all++
			if sets, _ := l.full(nil); len(sets) > 0 {
				n++
				fmt.Fprintf(&full, "%s%s\n", l.name, strings.Join(sets, ""))
			}
		}
		of := "of the handlers alone"
		if inGo {
			of = "with Go code"
		}
		fmt.Fprintf(&b, "loops %s %d, %d with a full set\n%s", of, all, n, full.String())
	}
	return b.String()
}

// image is the program run: its code and its functions, by address.
type image struct {
	text  []byte
	base  uint64
	funcs []function
	addr  map[string]uint64
}

type function struct {
	addr, size uint64
	name       string
}

func readELF(name string) (*image, error) {
	f, err := elf.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	s := f.Section(".text")
	if s == nil {
		return nil, fmt.Errorf("%s has no .text section", name)
	}
	img := &image{base: s.Addr, addr: map[string]uint64{}}
	if img.text, err = s.Data(); err != nil {
		return nil, err
	}
	syms, err := f.Symbols()
	if err != nil {
		return nil, err
	}
	for _, y := range syms {
		if elf.ST_TYPE(y.Info) == elf.STT_FUNC {
			img.funcs = append(img.funcs, function{y.Value, y.Size, y.Name})
			img.addr[y.Name] = y.Value
		}
	}
	sort.Slice(img.funcs, func(i, j int) bool { return img.funcs[i].addr < img.funcs[j].addr })
	return img, nil
}

// symbols are the addresses of the functions of an ELF or a PE file.
func symbols(name string) (map[string]uint64, error) {
	f, err := pe.Open(name)
	if err != nil {
		img, err := readELF(name)
		if err != nil {
			return nil, err
		}
		return img.addr, nil
	}
	defer f.Close()
	base := uint64(0)
	if h, ok := f.OptionalHeader.(*pe.OptionalHeader64); ok {
		base = h.ImageBase
	}
	addr := map[string]uint64{}
	for _, y := range f.Symbols {
		if y.SectionNumber > 0 && int(y.SectionNumber) <= len(f.Sections) {
			addr[y.Name] = base + uint64(f.Sections[y.SectionNumber-1].VirtualAddress) + uint64(y.Value)
		}
	}
	return addr, nil
}

// in is the function that holds addr.
func (img *image) in(addr uint64) (function, bool) {
	i := sort.Search(len(img.funcs), func(i int) bool { return img.funcs[i].addr > addr }) - 1
	if i < 0 || addr >= img.funcs[i].addr+max(img.funcs[i].size, 1) {
		return function{}, false
	}
	return img.funcs[i], true
}

var (
	handlerLine  = regexp.MustCompile(`^//\t\s*(\d+)\s+(\S+)$`)
	handlersSize = regexp.MustCompile(`^// .* native handlers, (\d+)$`)
)

// readHandlers are the handlers' names and where each begins in the block, the
// block's length, and a sum of all three, which layoutpad's handlersSum makes
// too.
func readHandlers(name string) (names []string, starts []int, size int, sum string, err error) {
	b, err := os.ReadFile(name)
	if err != nil {
		return nil, nil, 0, "", err
	}
	h := fnv.New64a()
	for l := range strings.Lines(string(b)) {
		if strings.HasPrefix(l, "TEXT") {
			break
		}
		if l = strings.TrimRight(l, "\r\n"); handlersSize.MatchString(l) {
			size, _ = strconv.Atoi(handlersSize.FindStringSubmatch(l)[1])
			fmt.Fprintf(h, "%s\n", l)
		}
		if m := handlerLine.FindStringSubmatch(l); m != nil {
			at, _ := strconv.Atoi(m[1])
			names, starts = append(names, m[2]), append(starts, at)
			fmt.Fprintf(h, "// %s %s\n", m[1], m[2])
		}
	}
	if len(names) == 0 {
		return nil, nil, 0, "", fmt.Errorf("%s names no handlers", name)
	}
	return names, starts, size, fmt.Sprintf("%016x", h.Sum64()), nil
}

var row = regexp.MustCompile(`\{"(\w+)", \d+\}`)

// benchmarks are the micro-benchmarks' names, from the runner's own table.
func benchmarks(match string) ([]string, error) {
	re, err := regexp.Compile(match)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile("../../v8bench/micro.go")
	if err != nil {
		return nil, fmt.Errorf("run it in internal/jit/verify: %w", err)
	}
	var out []string
	for _, m := range row.FindAllSubmatch(b, -1) {
		if re.Match(m[1]) && !slices.Contains(out, string(m[1])) {
			out = append(out, string(m[1]))
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no benchmark matches %q", match)
	}
	return out, nil
}

// loop is a benchmark's code in the op cache.
type loop struct {
	name    string
	entries []entry
	goShare float64
}

// entry is an entry of the op cache: its line, the handler it is of (0 for
// code no handler's pad moves, else one more than its place), and its share of
// the instructions run.
type entry struct {
	line, handler int
	share         float64
	name          string // the function's, where it is no handler's
}

// trace runs a benchmark and makes its loop of the branches it takes.
func trace(img *image, place map[string]uint64, starts []int, bin, name string, runs int) (*loop, error) {
	dir, err := os.MkdirTemp("", "opcache")
	if err != nil {
		return nil, err
	}
	data := filepath.Join(dir, "perf.data")
	defer func() { os.Remove(data); os.Remove(dir) }()
	cmd := exec.Command("perf", "record", "-m", "8", "-q", "-c", "400009", "-j", "any,u", "-e", "cycles:u", "-o", data,
		bin, "-mode", "micro", "-suite", name+"$", "-n", strconv.Itoa(runs))
	cmd.Env = append(os.Environ(), "GOMAXPROCS=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("perf record: %w\n%s", err, bytes.TrimSpace(out))
	}
	out, err := exec.Command("perf", "script", "-i", data, "-F", "brstack").Output()
	if err != nil {
		return nil, fmt.Errorf("perf script: %w", err)
	}
	return makeLoop(img, place, starts, name, ranges(out)), nil
}

type span struct{ from, to uint64 }

// ranges are the stretches of straight code between two taken branches, and
// how often each was seen: in a line of perf's, the newest branch first, from
// where the older of two goes to where the newer is.
func ranges(brstack []byte) map[span]int {
	r := map[span]int{}
	sc := bufio.NewScanner(bytes.NewReader(brstack))
	sc.Buffer(nil, 1<<20)
	for lines := 0; sc.Scan(); lines++ {
		if lines < 200 {
			continue // the start of the program and the compiler
		}
		var newer uint64
		for _, f := range strings.Fields(sc.Text()) {
			p := strings.SplitN(f, "/", 3)
			if len(p) < 2 {
				continue
			}
			from, err1 := strconv.ParseUint(p[0], 0, 64)
			to, err2 := strconv.ParseUint(p[1], 0, 64)
			if err1 != nil || err2 != nil {
				newer = 0
				continue
			}
			if newer != 0 && to <= newer && newer < to+4096 {
				r[span{to, newer}]++
			}
			newer = from
		}
	}
	return r
}

// makeLoop makes a loop's entries of its ranges, those seen a tenth as often as
// the one seen most.
func makeLoop(img *image, place map[string]uint64, starts []int, name string, r map[span]int) *loop {
	l := &loop{name: name}
	most := 0
	for _, n := range r {
		most = max(most, n)
	}
	type key struct {
		addr, handler int
		name          string
	}
	seen := map[key]float64{}
	total, inGo := 0.0, 0.0
	for s, n := range r {
		f, ok := img.in(s.from)
		to, known := place[f.name]
		if n*10 < most || !ok || !known {
			continue
		}
		var k key
		ops, words, line := 0, 0, -1
		for pc := s.from; pc <= s.to; {
			size, imm := decode(img, pc)
			if size == 0 {
				break
			}
			addr := int(to + pc - f.addr)
			if ops == 0 || addr>>6 != line || ops == 8 || words+imm > 8 {
				k, ops, words, line = key{addr: addr}, 0, 0, addr>>6
				if f.name != block {
					k.name = f.name
				} else {
					k.handler = sort.SearchInts(starts, int(pc-f.addr)+1)
				}
			}
			ops, words = ops+1, words+imm
			seen[k] += float64(n)
			total += float64(n)
			if f.name != block {
				inGo += float64(n)
			}
			pc += uint64(size)
		}
	}
	for k, n := range seen {
		l.entries = append(l.entries, entry{k.addr >> 6, k.handler, n / total, k.name})
	}
	if total > 0 {
		l.goShare = inGo / total
	}
	return l
}

// decode is the length of the instruction at pc and its immediates and
// displacements of more than a byte, in 32-bit words; 0 for one that is not
// known.
func decode(img *image, pc uint64) (size, words int) {
	if pc < img.base || pc >= img.base+uint64(len(img.text)) {
		return 0, 0
	}
	in, err := x86asm.Decode(img.text[pc-img.base:], 64)
	if err != nil {
		return 0, 0
	}
	for _, a := range in.Args {
		switch a := a.(type) {
		case x86asm.Imm:
			if a != x86asm.Imm(int8(a)) {
				words++
				if a != x86asm.Imm(int32(a)) && a != x86asm.Imm(uint32(a)) {
					words++
				}
			}
		case x86asm.Mem:
			if a.Disp != int64(int8(a.Disp)) || a.Base == x86asm.RIP {
				words++
			}
		}
	}
	return in.Len, words
}

// full are the sets a loop fills, with shift how many lines the code of each
// handler lies further on (nil for none), and the share of the loop's
// instructions in them.
func (l *loop) full(shift []int) (sets []string, share float64) {
	n, in := l.count(shift)
	for i := range n {
		if n[i] >= fullSet {
			sets = append(sets, fmt.Sprintf(" %d:%d", i, n[i]))
			share += in[i]
		}
	}
	return sets, share
}

// count is how many entries each set has, and their share. Of a loop with little
// Go code the handlers' alone count: where the rest lies is each program's own.
func (l *loop) count(shift []int) (n [64]int, share [64]float64) {
	for _, e := range l.entries {
		if e.handler == 0 && l.goShare <= 2*goMost {
			continue
		}
		s := e.line & 63
		if shift != nil {
			s = (e.line + shift[e.handler]) & 63
		}
		n[s]++
		share[s] += e.share
	}
	return n, share
}

// print prints how many of the loop's sets have how many entries, and what is
// in those with fullSet-1 or more.
func (l *loop) print(names []string) {
	by := map[int][]entry{}
	most := 0
	for _, e := range l.entries {
		by[e.line&63] = append(by[e.line&63], e)
		most = max(most, len(by[e.line&63]))
	}
	fmt.Printf("%s: %d entries in %d sets, at most %d in one, %.0f%% Go's\n", l.name, len(l.entries), len(by), most, l.goShare*100)
	for s := range 64 {
		if len(by[s]) < fullSet-1 {
			continue
		}
		slices.SortFunc(by[s], func(a, b entry) int { return a.line - b.line })
		fmt.Printf("  set %d:", s)
		for i, e := range by[s] {
			if i > 0 && by[s][i-1].line == e.line {
				fmt.Print("+")
				continue
			}
			name := e.name
			if e.handler > 0 {
				name = names[e.handler-1]
			}
			fmt.Printf(" %#x %s", e.line<<6, name)
		}
		fmt.Println()
	}
}

// cost says how bad a layout is, and how many loops have a full set in it: a
// loop with one is decoded whole, one with an entry less in some set is one
// change away from it, and of two such layouts the one with less code in full
// sets is better. A loop with Go code counts a tenth: its other sets are often
// full whatever the handlers do.
func cost(loops []*loop, shift []int) (sum float64, with int) {
	for _, l := range loops {
		n, in := l.count(shift)
		most, weight := 0, 1.0
		if l.goShare > 2*goMost {
			weight = 0.1
		}
		for i := range n {
			most = max(most, n[i])
			if n[i] >= fullSet {
				sum += in[i] / 100 * weight
			}
		}
		switch {
		case most >= fullSet:
			with++
			sum += weight
		case most == fullSet-1:
			sum += 0.05 * weight
		}
	}
	return sum, with
}

// shiftOf is how many lines each handler's code moves by the lines of nops
// before each: by its own and all before.
func shiftOf(pads []int) []int {
	s := make([]int, len(pads))
	sum := 0
	for i, p := range pads {
		sum += p
		s[i] = sum
	}
	return s
}

func tryLayouts(loops []*loop, handlers, layouts int) {
	rng := rand.New(rand.NewPCG(1, 2))
	bad := map[string]int{}
	all := 0
	for range layouts {
		pads := make([]int, handlers+1)
		for i := 2; i < len(pads); i++ {
			if rng.IntN(20) == 0 {
				pads[i] = 1
			}
		}
		shift := shiftOf(pads)
		for _, l := range loops {
			if sets, _ := l.full(shift); len(sets) > 0 {
				bad[l.name]++
				all++
			}
		}
	}
	names := slices.Collect(func(yield func(string) bool) {
		for n := range bad {
			if !yield(n) {
				return
			}
		}
	})
	sort.Slice(names, func(i, j int) bool {
		if bad[names[i]] != bad[names[j]] {
			return bad[names[i]] > bad[names[j]]
		}
		return names[i] < names[j]
	})
	fmt.Printf("%d layouts with some handlers longer: %.1f loops with a full set in each\n", layouts, float64(all)/float64(layouts))
	for _, n := range names[:min(len(names), 20)] {
		fmt.Printf("  %-30s in %3.0f%%\n", n, float64(bad[n])*100/float64(layouts))
	}
}

// findPads looks for the lines of nops before at most most handlers that cost
// least: from each of the best first places, one after another, each time the
// best that can be added, and then each in turn again with the rest as they are.
func findPads(loops []*loop, names []string, most int) {
	none := make([]int, len(names)+1)
	was, with := cost(loops, shiftOf(none))
	fmt.Printf("as built: %d loops with a full set\n", with)
	all := make([]int, 0, len(none))
	for i := 2; i < len(none); i++ {
		all = append(all, i)
	}
	firsts := tryPads(loops, none, all)
	found := make([]padding, min(len(firsts), 32))
	var wg sync.WaitGroup
	next := make(chan int)
	for range runtime.GOMAXPROCS(0) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				found[i] = fillPads(loops, firsts[i], all, most)
				// Where that ends with a loop full, from there once more, two of
				// the lines, or the one there may be, drawn anew.
				rng := rand.New(rand.NewPCG(uint64(i), 3))
				draws := min(2, most)
				for range 24 {
					if found[i].cost < 1 {
						break
					}
					p := slices.Clone(found[i].lines)
					used := usedPads(p)
					for _, at := range rng.Perm(len(used))[:max(0, len(used)-most+draws)] {
						p[used[at]] = 0
					}
					for range draws {
						p[all[rng.IntN(len(all))]] = rng.IntN(padMost + 1)
					}
					if p := fillPads(loops, padding{p, math.Inf(1)}, all, most); p.cost < found[i].cost-1e-9 {
						found[i] = p
					}
				}
			}
		}()
	}
	for i := range found {
		next <- i
	}
	close(next)
	wg.Wait()
	best := padding{none, was}
	for _, p := range found {
		if p.cost < best.cost-1e-9 {
			best = p
		}
	}
	_, with = cost(loops, shiftOf(best.lines))
	fmt.Printf("%d loops with a full set, with lines before", with)
	for i, n := range best.lines {
		if n != 0 {
			fmt.Printf(" %s:%d", names[i-1], n)
		}
	}
	fmt.Println()
}

// padding is the lines of nops before each handler and their cost.
type padding struct {
	lines []int
	cost  float64
}

// tryPads are what lines become with another count before one of the handlers
// at, the cheapest first. A line more is a small cost by itself.
func tryPads(loops []*loop, lines, at []int) []padding {
	var out []padding
	for _, i := range at {
		for n := 0; n <= padMost; n++ {
			if n == lines[i] {
				continue
			}
			p := slices.Clone(lines)
			p[i] = n
			sum, _ := cost(loops, shiftOf(p))
			for _, n := range p {
				sum += float64(n) * 0.005
			}
			out = append(out, padding{p, sum})
		}
	}
	slices.SortStableFunc(out, func(a, b padding) int { return cmp.Compare(a.cost, b.cost) })
	return out
}

// fillPads goes on from p until no line more or less before one handler is
// better, with lines before most handlers at the most.
func fillPads(loops []*loop, p padding, all []int, most int) padding {
	for {
		used := usedPads(p.lines)
		if t := tryPads(loops, p.lines, used); len(t) > 0 && t[0].cost < p.cost-1e-6 {
			p = t[0]
			continue
		}
		if len(used) >= most {
			return p
		}
		t := tryPads(loops, p.lines, all)
		if t[0].cost > p.cost-0.01 {
			return p
		}
		p = t[0]
	}
}

// usedPads are the handlers with lines before them.
func usedPads(lines []int) []int {
	var used []int
	for i, n := range lines {
		if n != 0 {
			used = append(used, i)
		}
	}
	return used
}
