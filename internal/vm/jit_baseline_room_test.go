//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"math"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/baseline"
)

// TestBaselinePieceRoom checks that every piece a baseline compile makes
// between two of its checks of the assembler's room -- an instruction's own
// path, a piece of cold code, a stub, a descriptor, a routine -- fits the
// room the compiler makes for one (baseline.PieceRoom), so that no buffer
// outgrows it into the Go heap (Stats' Outgrown).
//
// What it covers: every operation the compiler has a template for, plain
// and typed, each compiled alone after a block whose instructions leave
// every register of the cache holding a dirty number (the most a miss's
// write-back and an entry's loads take) and after none, with the stress
// mode's check before it and without, its code's feedback recorded and
// not (Plain). Over those, each of its variants is searched for the
// largest piece, a coordinate at a time, twice over: its X byte, all 256
// values; its lattice byte, all 256, and its successor's (a step's
// partner); its registers held in the cache or not, alike or apart; its
// jump's displacement, near, far, back and out of the code; its site's
// cache kind, key (none, length's, any, megamorphic), constant (a number
// or not) and BigInt marks. The pieces of cold code, stubs and
// descriptors those compiles make are measured with them, and the
// routines, of a fixed shape, by building the process's (RoutinesRoom):
// the largest pieces of all, the reads and writes of a site's entry for
// dictionary objects: 1,189 bytes of the 2,048 on amd64 and 1,088 on arm64
// when the room was last raised (from 1,024, for them). A routine that
// grows past the room raises the room (baseline's pieceBytes), not the
// routine trimmed to fit it; the test fails until it does.
// What it does not cover: variants that differ in a coordinate the search
// did not reach from the others' largest -- a template whose largest
// piece needs two coordinates at values that are each not their largest
// alone.
func TestBaselinePieceRoom(t *testing.T) {
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	if testing.Short() {
		t.Skip("compiles every template's variants")
	}
	t.Parallel()
	room := baseline.PieceRoom
	routines, err := baseline.RoutinesRoom(blLayout)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("routines: largest piece %+v", routines)
	check := func(what string, r baseline.Room) {
		if r.Bytes > room.Bytes || r.Labels > room.Labels || r.Fixups > room.Fixups {
			t.Errorf("%s: a piece of %+v, past the room for one, %+v", what, r, room)
		}
	}
	check("routines", routines)

	const held = 20 // the first of the registers the prefix holds
	lattice := func(n int) []uint8 { return make([]uint8, n) }
	num := blLayout.LatticeInt32 | blLayout.LatticeNumber
	type dims struct {
		x, lat, next, regs, jump, ic, key, cnst, bigs int
	}
	regSets := [][3]uint16{
		{held, held + 1, held + 2}, {held, held, held}, {3, 4, 5}, {3, held, held + 1}, {held, 3, 4}, {3, 3, 3},
	}
	// A jump's displacement: none (C a register), as SC, or as BC.
	type jump struct {
		bc bool
		d  int32
	}
	jumps := []*jump{nil, {false, 1}, {false, 2}, {false, 0}, {false, -1}, {false, -3}, {false, 0x7FFF}, {false, -0x8000},
		{true, 1}, {true, 2}, {true, -1}, {true, -3}, {true, 1 << 20}}
	keys := []struct {
		k    uint32
		mega bool
	}{{0, false}, {blLayout.AtomLength, false}, {12345, false}, {12345, true}}
	bigs := [][2]bool{{false, false}, {true, true}, {false, true}}
	sizes := [...]int{256, 256, 4, len(regSets), len(jumps), 6, len(keys), 2, len(bigs)}
	get := func(d *dims, i int) *int {
		return [...]*int{&d.x, &d.lat, &d.next, &d.regs, &d.jump, &d.ic, &d.key, &d.cnst, &d.bigs}[i]
	}
	var largest baseline.Room
	compiles, compiled := 0, 0
	// owned are the operations a compile made code of its own for.
	owned := map[bytecode.ROp]bool{}
	c := new(baseline.Compiler)
	defer c.Release()
	// compile compiles op at d's variant, and gives the largest piece of
	// its compile.
	compile := func(op bytecode.ROp, typed, full, plain bool, stress int32, d dims) baseline.Room {
		var code []bytecode.RInstr
		var lat []uint8
		if full {
			// Every register of the cache a dirty number: an int32 add of
			// each held register to itself.
			for k := uint16(0); k < 12; k++ {
				r := uint64(held + k)
				code = append(code, bytecode.RInstr(uint64(bytecode.RAddI32)|r<<16|r<<32|r<<48))
			}
		}
		lat = lattice(len(code) + 3)
		for i := range code {
			lat[i] = num
		}
		pc := len(code)
		rs := regSets[d.regs]
		w := uint64(op) | uint64(d.x)<<8 | uint64(rs[0])<<16 | uint64(rs[1])<<32 | uint64(rs[2])<<48
		switch j := jumps[d.jump]; {
		case j == nil:
		case j.bc:
			w = uint64(op) | uint64(d.x)<<8 | uint64(rs[0])<<16 | uint64(uint32(j.d))<<32
		default:
			w = uint64(op) | uint64(d.x)<<8 | uint64(rs[0])<<16 | uint64(rs[1])<<32 | uint64(uint16(j.d))<<48
		}
		code = append(code, bytecode.RInstr(w), bytecode.RInstr(bytecode.RNop), bytecode.RInstr(uint64(bytecode.RRet)|held<<16))
		lat[pc] = uint8(d.lat)
		lat[pc+1] = [...]uint8{0, blLayout.LatticeInt32, blLayout.LatticeNumber, 0xFF}[d.next]
		var r baseline.Room
		tm := baseline.Template{
			Code: code, CodeAddr: 0x6200000000, Lattice: lat, LatticeAddr: 0x6300000000,
			EdgesAddr: 0x6400000000, ICAddr: 0x6500000000, ICSites: 8, EpochsAddr: 0x6600000000, Epochs: 8,
			CountsAddr: 0x6700000000, Counts: 8, ConstsAddr: 0x6800000000, Consts: 8,
			UsedAddr: 0x6100000000, Plain: plain, Typed: typed, Floats: []float64{1.5, math.NaN()},
			Room:    &r,
			ICKind:  func(int) int { return d.ic },
			SiteKey: func(int) (uint32, bool) { return keys[d.key].k, keys[d.key].mega },
			ConstNumber: func(int) (uint64, bool) {
				return math.Float64bits(2.5), d.cnst == 1
			},
		}
		if !plain {
			tm.BigMarks = func(int) (bool, bool) { return bigs[d.bigs][0], bigs[d.bigs][1] }
		}
		if stress > 0 {
			tm.Stress, tm.StressAddr = stress, 0x6000000000
		}
		compiles++
		_, _, st, err := c.Compile(blLayout, &tm)
		if err != nil {
			return baseline.Room{}
		}
		compiled++
		if !full && st.Owned != 0 {
			// The instruction's own path, not the prefix's.
			owned[op] = true
		}
		if st.Outgrown {
			t.Errorf("%s at %+v: a buffer outgrew its room", op, d)
		}
		largest.Bytes, largest.Labels, largest.Fixups = max(largest.Bytes, r.Bytes), max(largest.Labels, r.Labels), max(largest.Fixups, r.Fixups)
		return r
	}
	score := func(r baseline.Room) int { return r.Bytes + 16*r.Labels + 16*r.Fixups }
	ops := 0
	for _, typed := range []bool{false, true} {
		for o := 0; o < int(bytecode.ROpCount); o++ {
			op := bytecode.ROp(o)
			if !baseline.Templated(op, typed) {
				continue
			}
			ops++
			for _, full := range []bool{false, true} {
				for _, plain := range []bool{false, true} {
					for _, stress := range []int32{0, 1} {
						// The largest variant, a coordinate at a time.
						var best dims
						top := compile(op, typed, full, plain, stress, best)
						for round := 0; round < 2; round++ {
							for i, n := range sizes {
								cur := best
								for v := 0; v < n; v++ {
									*get(&cur, i) = v
									if r := compile(op, typed, full, plain, stress, cur); score(r) > score(top) {
										top, best = r, cur
									}
								}
							}
						}
						check(op.String(), top)
					}
				}
			}
		}
	}
	var never []string
	for o := 0; o < int(bytecode.ROpCount); o++ {
		if op := bytecode.ROp(o); (baseline.Templated(op, false) || baseline.Templated(op, true)) && !owned[op] {
			never = append(never, op.String())
		}
	}
	t.Logf("operations no variant owned (run by their handlers): %v", never)
	t.Logf("%d operations, %d of them owned by some variant; %d compiles, %d not refused: largest piece %+v, the room %+v", ops, len(owned), compiles, compiled, largest, room)
	check("templates", largest)
}
