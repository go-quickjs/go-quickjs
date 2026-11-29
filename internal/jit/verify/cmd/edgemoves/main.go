// Command edgemoves counts the register-to-register moves native code makes
// on the edges inside its loops -- an edge whose two ends are in one loop,
// which each turn of the loop runs -- in the amd64 compiles a v8bench
// -jitcode file holds, as the verify module's TestMirPhisCoalesced counts
// them over its corpus (loopEdgeMoves): the moves an allocation leaves
// between a phi group's members where they did not share a register.
//
//	go run -tags quickjs_jit ./internal/cmd/v8bench -jit -jitheld -jitcode /tmp/octane.jsonl -bench octane -dir /tmp/octane -mode fixed -n 1
//	cd internal/jit/verify && go run ./cmd/edgemoves /tmp/octane.jsonl
//
// It prints the totals -- moves, edges inside loops, compiles -- and the
// compiles with the most, by function. With two files it compares them,
// function by function: the moves at the first and at the second.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/arch/x86/x86asm"
)

type code struct {
	Seq          int
	Name, Script string
	Arch         string
	Line         int
	Addr         uint64
	Bytes        []byte
	Marks        []struct {
		Off int
		Tag string
	}
	Listing string
}

var top = flag.Int("top", 20, "how many functions to list")

func main() {
	flag.Parse()
	if flag.NArg() < 1 || flag.NArg() > 2 {
		fmt.Fprintln(os.Stderr, "usage: edgemoves [-top N] code.jsonl [other.jsonl]")
		os.Exit(2)
	}
	var sums []map[string][2]int
	for _, path := range flag.Args() {
		by := map[string][2]int{}
		moves, edges, n := 0, 0, 0
		f, err := os.Open(path)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(nil, 1<<30)
		for sc.Scan() {
			var c code
			if err := json.Unmarshal(sc.Bytes(), &c); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			if c.Arch == "arm64" || c.Addr == 0 || c.Listing == "" {
				continue
			}
			m, e := loopEdgeMoves(&c)
			moves, edges, n = moves+m, edges+e, n+1
			k := fmt.Sprintf("%s:%d %s", c.Script, c.Line, c.Name)
			x := by[k]
			by[k] = [2]int{x[0] + m, x[1] + e}
		}
		f.Close()
		fmt.Printf("%s: %d moves on %d edges inside loops, %d compiles\n", path, moves, edges, n)
		sums = append(sums, by)
	}
	keys := []string{}
	for k := range sums[0] {
		keys = append(keys, k)
	}
	if len(sums) == 2 {
		for k := range sums[1] {
			if _, ok := sums[0][k]; !ok {
				keys = append(keys, k)
			}
		}
	}
	delta := func(k string) int {
		if len(sums) == 2 {
			return sums[1][k][0] - sums[0][k][0]
		}
		return sums[0][k][0]
	}
	sort.Slice(keys, func(i, j int) bool {
		if a, b := abs(delta(keys[i])), abs(delta(keys[j])); a != b {
			return a > b
		}
		return keys[i] < keys[j]
	})
	for i, k := range keys {
		if i >= *top || delta(k) == 0 {
			break
		}
		if len(sums) == 2 {
			fmt.Printf("%5d -> %5d moves (%d -> %d edges)  %s\n", sums[0][k][0], sums[1][k][0], sums[0][k][1], sums[1][k][1], k)
		} else {
			fmt.Printf("%5d moves on %5d edges  %s\n", sums[0][k][0], sums[0][k][1], k)
		}
	}
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

var blockLine = regexp.MustCompile(`^\s*b(\d+) \(pc -?\d+\)(?: <- ([b\d ]+?))?( loop)?(?: state|$)`)

// loopEdgeMoves is the moves on c's edges both of whose ends are in one
// loop, and how many such edges there are: each loop's blocks found from
// the listing, its header (a block marked loop) and every block that
// reaches one of the header's predecessors it reaches without passing
// through the header.
func loopEdgeMoves(c *code) (moves, edges int) {
	preds := map[int][]int{}
	succs := map[int][]int{}
	var headers []int
	for _, l := range strings.Split(c.Listing, "\n") {
		m := blockLine.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		b, _ := strconv.Atoi(m[1])
		for _, p := range strings.Fields(m[2]) {
			q, _ := strconv.Atoi(strings.TrimPrefix(p, "b"))
			preds[b] = append(preds[b], q)
			succs[q] = append(succs[q], b)
		}
		if m[3] != "" {
			headers = append(headers, b)
		}
	}
	in := map[int]uint64{}
	for i, h := range headers {
		if i >= 64 {
			break
		}
		// The blocks h reaches.
		reach := map[int]bool{h: true}
		work := []int{h}
		for len(work) > 0 {
			b := work[len(work)-1]
			work = work[:len(work)-1]
			for _, s := range succs[b] {
				if !reach[s] {
					reach[s] = true
					work = append(work, s)
				}
			}
		}
		body := map[int]bool{h: true}
		for _, p := range preds[h] {
			if reach[p] && !body[p] {
				body[p] = true
				work = append(work, p)
			}
		}
		for len(work) > 0 {
			b := work[len(work)-1]
			work = work[:len(work)-1]
			for _, p := range preds[b] {
				if !body[p] && reach[p] {
					body[p] = true
					work = append(work, p)
				}
			}
		}
		for b := range body {
			in[b] |= 1 << i
		}
	}
	id := func(s string) int { n, _ := strconv.Atoi(strings.TrimPrefix(s, "b")); return n }
	for k, m := range c.Marks {
		if !strings.HasPrefix(m.Tag, "edge ") {
			continue
		}
		ends := strings.Split(strings.Fields(m.Tag)[1], "->")
		if len(ends) != 2 || in[id(ends[0])]&in[id(ends[1])] == 0 {
			continue
		}
		edges++
		end := len(c.Bytes)
		if k+1 < len(c.Marks) {
			end = min(end, c.Marks[k+1].Off)
		}
		for off := m.Off; off < end; {
			inst, err := x86asm.Decode(c.Bytes[off:end], 64)
			if err != nil || inst.Len == 0 {
				break
			}
			_, r0 := inst.Args[0].(x86asm.Reg)
			_, r1 := inst.Args[1].(x86asm.Reg)
			if (inst.Op == x86asm.MOV || inst.Op == x86asm.MOVAPD) && r0 && r1 {
				moves++
			}
			off += inst.Len
		}
	}
	return moves, edges
}
