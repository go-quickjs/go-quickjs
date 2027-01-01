// Command opcache counts, for loops of the micro-benchmarks run without the
// JIT, the entries of AMD Zen 2's op cache their code takes, and says which
// loops have more in one of its sets than the set holds. Such a loop is decoded
// again on every turn: a ninth entry in one set made one of them 21 % slower
// with the same instructions.
//
// The op cache has 64 sets of 8 entries, the set given by the address's bits 6
// to 11. An entry is of one 64-byte line, holds at most 8 instructions and 8
// immediates and displacements of 32 bits (one of 64 bits counts twice), and
// begins where the line is come into: a line jumped into at two places has
// entries for both.
//
// What a loop runs is read from the processor's own record of its taken
// branches, so the command needs Linux, perf and a processor that keeps one
// (Intel's LBR, AMD's from Zen 4 on). The addresses are those of -at's
// symbols, which may be a Windows build of the same sources: its pads differ,
// its code does not. The count tells loops that fit from loops that do not; by
// how much more a loop decodes it does not say. Nor does a loop that fits take
// the same time everywhere: generator_next, with the same instructions, was 22
// and 9 % slower at two placements where sets of its were overfull; at two where
// none was it was level at one, and still 7 % slower at the other.
//
//	go build -o /tmp/v8bench ./internal/cmd/v8bench
//	GOOS=windows go build -o /tmp/v8bench.exe ./internal/cmd/v8bench
//	cd internal/jit/verify
//	go run ./cmd/opcache -at /tmp/v8bench.exe /tmp/v8bench > loops.txt
//
// -native leaves out the loops that run Go code for more than a tenth of their
// instructions: those of the native handlers alone, which nativegen lays out.
// -jitter N lays the handlers out N times with one in twenty of them 64 bytes
// longer and says how often each loop then has an overfull set, which is how
// likely a change is to leave one so. -pads N looks for the nops before at most
// N handlers that leave the fewest.
//
// -record writes the loops of the native handlers with an overfull set to
// internal/vm/opcache.txt, with a sum of where the handlers begin: layoutpad
// says so when they have moved since.
package main

import (
	"bufio"
	"bytes"
	"debug/elf"
	"debug/pe"
	"flag"
	"fmt"
	"hash/fnv"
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
	setSize = 8
	padMost = 16 // lines of nops -pads may put before a handler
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
	record := flag.Bool("record", false, "with -native, write the count to internal/vm/opcache.txt")
	flag.Parse()
	if flag.NArg() != 1 || *record && (!*native || *rows != ".") {
		fmt.Fprintln(os.Stderr, "usage: opcache [flags] V8BENCH")
		flag.PrintDefaults()
		os.Exit(2)
	}
	if err := run(flag.Arg(0), *at, *rows, *handlers, *native, *record, *runs, *procs, *jitter, *pads); err != nil {
		fmt.Fprintln(os.Stderr, "opcache:", err)
		os.Exit(1)
	}
}

func run(bin, at, rows, handlers string, native, record bool, runs, procs, jitter, pads int) error {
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
	names, starts, sum, err := readHandlers(handlers)
	if err != nil {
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
	loops = slices.DeleteFunc(loops, func(l *loop) bool { return len(l.entries) == 0 || native && l.goShare > 0.1 })
	shift := make([]int, len(names)+1)
	n := 0
	var over strings.Builder
	for _, l := range loops {
		sets, share := l.overfull(shift)
		if len(sets) == 0 {
			continue
		}
		n++
		fmt.Fprintf(&over, "%s%s\n", l.name, strings.Join(sets, ""))
		fmt.Printf("%-30s %3.0f%% of its instructions in overfull sets, %3.0f%% Go's:%s\n", l.name, share*100, l.goShare*100, strings.Join(sets, ""))
	}
	fmt.Printf("%d loops, %d with an overfull set\n", len(loops), n)
	if record {
		text := fmt.Sprintf(recordHead, sum, len(loops), n) + over.String()
		if err := os.WriteFile("../../vm/opcache.txt", []byte(text), 0o644); err != nil {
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

const recordHead = `# Written by opcache -native -record (docs/optimizing.md, "The order of the
# native handlers"): a sum of where the native handlers of amd64 begin, and the
# micro-benchmarks of theirs alone with more entries in a set of Zen 2's op
# cache than it holds, each such set and its entries.
handlers %s
loops %d, %d with an overfull set
`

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

var handlerLine = regexp.MustCompile(`^//\t\s*(\d+)\s+(\S+)$`)

// readHandlers are the handlers' names and where each begins in the block, and
// a sum of both, which layoutpad's handlersSum makes too.
func readHandlers(name string) (names []string, starts []int, sum string, err error) {
	b, err := os.ReadFile(name)
	if err != nil {
		return nil, nil, "", err
	}
	h := fnv.New64a()
	for l := range strings.Lines(string(b)) {
		if strings.HasPrefix(l, "TEXT") {
			break
		}
		if m := handlerLine.FindStringSubmatch(strings.TrimRight(l, "\n")); m != nil {
			at, _ := strconv.Atoi(m[1])
			names, starts = append(names, m[2]), append(starts, at)
			fmt.Fprintf(h, "// %s %s\n", m[1], m[2])
		}
	}
	if len(names) == 0 {
		return nil, nil, "", fmt.Errorf("%s names no handlers", name)
	}
	return names, starts, fmt.Sprintf("%016x", h.Sum64()), nil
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
	type key struct{ addr, handler int }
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
				if f.name == block {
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
		l.entries = append(l.entries, entry{k.addr >> 6, k.handler, n / total})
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

// overfull are the sets a loop has more entries in than they hold, with shift
// how many lines the code of each handler lies further on, and the share of the
// loop's instructions in them.
func (l *loop) overfull(shift []int) (sets []string, share float64) {
	n, in := l.count(shift)
	for i := range n {
		if n[i] > setSize {
			sets = append(sets, fmt.Sprintf(" %d:%d", i, n[i]))
			share += in[i]
		}
	}
	return sets, share
}

func (l *loop) count(shift []int) (n [64]int, share [64]float64) {
	for _, e := range l.entries {
		s := (e.line + shift[e.handler]) & 63
		n[s]++
		share[s] += e.share
	}
	return n, share
}

// cost is the loops' shares in overfull sets, summed, and how many have any.
func cost(loops []*loop, shift []int) (sum float64, with int) {
	for _, l := range loops {
		n, in := l.count(shift)
		had := false
		for i := range n {
			if n[i] > setSize {
				sum += in[i]
				had = true
			}
		}
		if had {
			with++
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
			if sets, _ := l.overfull(shift); len(sets) > 0 {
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
	fmt.Printf("%d layouts with some handlers longer: %.1f loops with an overfull set in each\n", layouts, float64(all)/float64(layouts))
	for _, n := range names[:min(len(names), 20)] {
		fmt.Printf("  %-30s in %3.0f%%\n", n, float64(bad[n])*100/float64(layouts))
	}
}

func findPads(loops []*loop, names []string, most int) {
	pads := make([]int, len(names)+1)
	now, _ := cost(loops, shiftOf(pads))
	for range most {
		type try struct {
			cost   float64
			at, by int
		}
		best := try{cost: now}
		var mu sync.Mutex
		var wg sync.WaitGroup
		next := make(chan [2]int)
		for range runtime.GOMAXPROCS(0) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				p := make([]int, len(pads))
				for c := range next {
					copy(p, pads)
					p[c[0]] = c[1]
					sum, _ := cost(loops, shiftOf(p))
					mu.Lock()
					// The first of equals, whatever order they come in.
					if t := (try{sum, c[0], c[1]}); t.cost < best.cost-1e-9 || t.cost < best.cost+1e-9 && best.at != 0 && (t.by < best.by || t.by == best.by && t.at < best.at) {
						best = t
					}
					mu.Unlock()
				}
			}()
		}
		for i := 2; i < len(pads); i++ {
			for by := 1; by <= padMost; by++ {
				next <- [2]int{i, by}
			}
		}
		close(next)
		wg.Wait()
		if best.cost > now-0.002 {
			break
		}
		now = best.cost
		pads[best.at] = best.by
		_, with := cost(loops, shiftOf(pads))
		fmt.Printf("%d bytes before %s: %d loops with an overfull set\n", best.by*64, names[best.at-1], with)
	}
}
