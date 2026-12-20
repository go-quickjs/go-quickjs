package amd64

import (
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"testing"
)

// Finish over random code -- runs of bytes, jumps and conditional jumps
// forward and back, RIP-relative loads of labels of three to five bytes
// before their displacements, alignments, labels bound anywhere between,
// several at one place -- leaves every byte that is not a fixup's as it
// was, in order; every branch and every load reaches where its label went,
// which Offset gives, as Moved does a position taken before; every aligned
// label is aligned; and a jump shortened is two bytes. Distances are drawn
// around a byte's displacement, so that jumps sit at its bounds, and
// shortened jumps bring others into reach.
func TestFinishRandomCode(t *testing.T) {
	type item struct {
		kind  int // 0 bytes, 1 jmp, 2 jcc, 3 lea, 4 load of a double, 5 align, 6 bind, 7 a position
		n     int
		label Label
		cc    Cond
		at    int // a position's Len
	}
	for seed := range uint64(3000) {
		rng := rand.New(rand.NewPCG(seed, 7))
		var a Asm
		labels := make([]Label, 1+rng.IntN(12))
		for i := range labels {
			labels[i] = a.NewLabel()
		}
		bound := make([]bool, len(labels))
		var items []item
		fill := byte(0)
		emit := func(n int) {
			for range n {
				fill = fill%0x3F + 1 // never a NOP's, a jump's or a prefix's byte
				a.buf = append(a.buf, 0x40|fill)
			}
		}
		steps := 4 + rng.IntN(60)
		for range steps {
			switch k := rng.IntN(20); {
			case k < 5:
				n := rng.IntN(24)
				if rng.IntN(6) == 0 {
					n = 100 + rng.IntN(60)
				}
				items = append(items, item{kind: 0, n: n})
			case k < 9:
				items = append(items, item{kind: 1, label: labels[rng.IntN(len(labels))]})
			case k < 13:
				items = append(items, item{kind: 2, label: labels[rng.IntN(len(labels))], cc: Cond(rng.IntN(16))})
			case k < 14:
				items = append(items, item{kind: 3, label: labels[rng.IntN(len(labels))]})
			case k < 15:
				items = append(items, item{kind: 4, label: labels[rng.IntN(len(labels))], n: rng.IntN(2) * 8})
			case k < 16:
				items = append(items, item{kind: 5, n: 1 << (1 + rng.IntN(6))})
			case k < 19:
				items = append(items, item{kind: 6, label: labels[rng.IntN(len(labels))]})
			default:
				items = append(items, item{kind: 7})
			}
		}
		// Every label bound once, those not bound yet at the end.
		for i, it := range items {
			if it.kind == 6 {
				if bound[it.label] {
					items[i].kind = 7
				}
				bound[it.label] = true
			}
		}
		for i := range labels {
			if !bound[i] {
				items = append(items, item{kind: 6, label: labels[i]})
			}
		}
		// Emit, noting each byte run's original bytes.
		var runs [][]byte
		for i := range items {
			it := &items[i]
			switch it.kind {
			case 0:
				start := len(a.buf)
				emit(it.n)
				runs = append(runs, append([]byte(nil), a.buf[start:]...))
			case 1:
				a.Jmp(it.label)
			case 2:
				a.Jcc(it.cc, it.label)
			case 3:
				a.LeaLabel(RAX, it.label)
			case 4:
				a.LoadSDLabel(XReg(it.n), it.label)
			case 5:
				a.Align(it.n)
			case 6:
				a.Bind(it.label)
			case 7:
				it.at = a.Len()
			}
		}
		code, err := a.Finish()
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		// Walk the code as it was emitted.
		type branch struct {
			to    int
			label Label
		}
		var branches []branch
		pos, run := 0, 0
		fail := func(format string, args ...any) {
			t.Helper()
			t.Fatalf("seed %d at %d: "+format, append([]any{seed, pos}, args...)...)
		}
		for _, it := range items {
			switch it.kind {
			case 0:
				want := runs[run]
				run++
				if pos+len(want) > len(code) || string(code[pos:pos+len(want)]) != string(want) {
					fail("a run of %d bytes is not where it was", len(want))
				}
				pos += len(want)
			case 1, 2:
				b := code[pos]
				switch {
				case it.kind == 1 && b == 0xEB, it.kind == 2 && b == 0x70|byte(it.cc):
					branches = append(branches, branch{pos + 2 + int(int8(code[pos+1])), it.label})
					pos += 2
				case it.kind == 1 && b == 0xE9:
					branches = append(branches, branch{pos + 5 + int(int32(binary.LittleEndian.Uint32(code[pos+1:]))), it.label})
					pos += 5
				case it.kind == 2 && b == 0x0F && code[pos+1] == 0x80|byte(it.cc):
					branches = append(branches, branch{pos + 6 + int(int32(binary.LittleEndian.Uint32(code[pos+2:]))), it.label})
					pos += 6
				default:
					fail("no jump of kind %d (cc %x) but % x", it.kind, it.cc, code[pos:min(pos+6, len(code))])
				}
			case 3, 4:
				n := 3
				if it.kind == 4 {
					n = 4 + it.n/8
				}
				branches = append(branches, branch{pos + n + 4 + int(int32(binary.LittleEndian.Uint32(code[pos+n:]))), it.label})
				pos += n + 4
			case 5:
				k := (it.n - pos%it.n) % it.n
				pos += k
			case 6:
				if a.Offset(it.label) != pos {
					fail("label %d is at %d", it.label, a.Offset(it.label))
				}
			case 7:
				if a.Moved(it.at) != pos {
					fail("position %d moved to %d", it.at, a.Moved(it.at))
				}
			}
		}
		if pos != len(code) {
			t.Fatalf("seed %d: the code is %d bytes, its items %d", seed, len(code), pos)
		}
		for i, b := range branches {
			if b.to != a.Offset(b.label) {
				t.Fatalf("seed %d: branch %d reaches %d, its label is at %d", seed, i, b.to, a.Offset(b.label))
			}
		}
	}
}

// Finish shortens exactly the jumps the rounds' definition does: those
// that fit a byte's displacement once every jump shortened before them is,
// starting from none, until no more fit -- here found the slow way, every
// jump's distance summed afresh in each pass -- over code made of what
// makes jumps shorten in chains: conditional jumps to one label a few
// bytes apart, each fitting once the nearer are shortened, as an
// addition's tests of its operands make them; jumps each reaching just
// past the next one's start, overlapping all the way along the code; runs
// of jumps back to a loop's head; and alignments and loads of labels
// between, which no shortening changes.
func TestFinishShortensAsTheRounds(t *testing.T) {
	t.Parallel()
	deepest := 0
	for seed := range uint64(2000) {
		rng := rand.New(rand.NewPCG(seed, 11))
		var a Asm
		bytes := func(n int) {
			for range n {
				a.emit(0x41)
			}
		}
		var open []Label
		for range 1 + rng.IntN(12) {
			switch rng.IntN(5) {
			case 0:
				// Conditional jumps to one label, the last some 100 to 140
				// bytes before it.
				l := a.NewLabel()
				for range 2 + rng.IntN(30) {
					a.Jcc(Cond(rng.IntN(16)), l)
					bytes(rng.IntN(24))
				}
				bytes(80 + rng.IntN(60))
				a.Bind(l)
			case 1:
				// Each jump to a label just past the next jump, which it
				// reaches in a byte once that one is shortened.
				var ls []Label
				for range 2 + rng.IntN(30) {
					l := a.NewLabel()
					a.Jmp(l)
					if len(ls) > 0 {
						a.Bind(ls[len(ls)-1])
					}
					ls = append(ls, l)
					bytes(118 + rng.IntN(9))
				}
				a.Bind(ls[len(ls)-1])
			case 2:
				// Jumps back to a head, the first some 100 to 140 bytes
				// from it.
				l := a.NewLabel()
				a.Bind(l)
				bytes(80 + rng.IntN(60))
				for range 2 + rng.IntN(30) {
					if rng.IntN(2) == 0 {
						a.Jmp(l)
					} else {
						a.Jcc(Cond(rng.IntN(16)), l)
					}
					bytes(rng.IntN(24))
				}
			case 3:
				// Jumps to labels bound later, anywhere.
				for range 1 + rng.IntN(8) {
					l := a.NewLabel()
					a.Jcc(Cond(rng.IntN(16)), l)
					open = append(open, l)
					bytes(rng.IntN(40))
				}
			default:
				if rng.IntN(3) == 0 {
					a.Align(1 << (1 + rng.IntN(5)))
				}
				if len(open) > 0 && rng.IntN(2) == 0 {
					a.LeaLabel(RAX, open[0])
				}
				for len(open) > 0 && rng.IntN(2) == 0 {
					a.Bind(open[0])
					open = open[1:]
					bytes(rng.IntN(30))
				}
			}
		}
		for _, l := range open {
			a.Bind(l)
		}
		want, passes := slowShortened(&a)
		deepest = max(deepest, passes)
		if _, err := a.Finish(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		for i := range a.fixups {
			if got := i < len(a.short) && a.short[i]; got != want[i] {
				t.Fatalf("seed %d: fixup %d of %d shortened %v, the rounds' definition says %v", seed, i, len(a.fixups), got, want[i])
			}
		}
	}
	if deepest < 6 {
		t.Fatalf("the deepest chain took %d passes: the code is made of too few", deepest)
	}
}

// slowShortened is which of a's fixups Finish shortens, by the rounds'
// definition, before Finish: passes over every jump, each summing what the
// jumps the passes before shortened remove between the jump and its label,
// until a pass shortens none; and how many passes that took.
func slowShortened(a *Asm) ([]bool, int) {
	short := make([]bool, len(a.fixups))
	was := make([]bool, len(a.fixups))
	passes := 0
	for changed := true; changed; {
		changed = false
		passes++
		copy(was, short)
		for i, f := range a.fixups {
			if short[i] || (f.kind() != fixJmp && f.kind() != fixJcc) {
				continue
			}
			lb := a.labels[f.label]
			to, start := int(lb.pos), int(f.start)
			d := to - (start + 2)
			if to > start {
				d -= int(f.kind()) + 2
				for j := i + 1; j < int(lb.first); j++ {
					if was[j] {
						d -= int(a.fixups[j].kind()) + 2
					}
				}
			} else {
				for j := int(lb.first); j < i; j++ {
					if was[j] {
						d += int(a.fixups[j].kind()) + 2
					}
				}
			}
			if d >= -128 && d <= 127 {
				short[i], changed = true, true
			}
		}
	}
	return short, passes
}

// A near jump back over code whose jumps Finish shortens reaches its label
// where the label went, in its two bytes; one whose label is out of a
// byte's reach fails Finish.
func TestFinishJmpNear(t *testing.T) {
	for _, between := range []int{0, 1, 40, 100, 122} {
		var a Asm
		far, to := a.NewLabel(), a.NewLabel()
		a.Bind(to)
		a.Jmp(far) // shortened: far is near
		for range between {
			a.buf = append(a.buf, 0x41)
		}
		at := a.Len()
		a.JmpNear(to)
		a.Bind(far)
		a.Ret()
		code, err := a.Finish()
		if err != nil {
			t.Fatalf("%d bytes between: %v", between, err)
		}
		j := a.Moved(at)
		if code[j] != 0xEB || j+2+int(int8(code[j+1])) != a.Offset(to) {
			t.Fatalf("%d bytes between: % x at %d, to %d", between, code[j:j+2], j, a.Offset(to))
		}
	}
	var a Asm
	to := a.NewLabel()
	a.Bind(to)
	for range 200 {
		a.buf = append(a.buf, 0x41)
	}
	a.JmpNear(to)
	if _, err := a.Finish(); err == nil {
		t.Fatal("a near jump 200 bytes back finished")
	}
}

// Sized code has each jump's length chosen as it is emitted: a jump back
// to a label within a byte's displacement two bytes, one further back or
// to a label not yet bound its long form, JmpNear's and JccNear's two
// bytes, alignments padded at once; Finish moves nothing, patching each
// displacement to its label, and fails on a near jump past its reach.
func TestFinishSized(t *testing.T) {
	t.Parallel()
	var a Asm
	a.Sized = true
	top, far, near, end := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(top)
	a.Ud2()
	a.Jmp(top)             // back, near: EB
	a.Jcc(CondE, top)      // back, near: 74
	a.Jmp(far)             // forward: E9 rel32
	a.Jcc(CondNE, far)     // forward: 0F 85 rel32
	a.JccNear(CondB, near) // 72
	a.JmpNear(near)        // EB
	a.Align(8)
	if a.Len()%8 != 0 {
		t.Fatalf("aligned at %d", a.Len())
	}
	a.Bind(near)
	for range 130 {
		a.emit(0x90)
	}
	a.Jcc(CondL, top) // back, past a byte: 0F 8C
	a.Bind(far)
	a.Jmp(end)
	a.Bind(end)
	n := a.Len()
	code, err := a.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if len(code) != n {
		t.Fatalf("%d bytes after Finish, %d before", len(code), n)
	}
	rel32 := func(at int) int { return at + 4 + int(int32(binary.LittleEndian.Uint32(code[at:]))) }
	rel8 := func(at int) int { return at + 1 + int(int8(code[at])) }
	if code[2] != 0xEB || rel8(3) != 0 || code[4] != 0x74 || rel8(5) != 0 {
		t.Fatalf("back jumps: % x", code[:6])
	}
	if code[6] != 0xE9 || rel32(7) != a.Offset(far) || code[11] != 0x0F || code[12] != 0x85 || rel32(13) != a.Offset(far) {
		t.Fatalf("forward jumps: % x", code[6:17])
	}
	if code[17] != 0x72 || rel8(18) != a.Offset(near) || code[19] != 0xEB || rel8(20) != a.Offset(near) {
		t.Fatalf("near jumps: % x", code[17:21])
	}
	if at := a.Offset(near) + 130; code[at] != 0x0F || code[at+1] != 0x8C || rel32(at+2) != 0 {
		t.Fatalf("far back jump: % x", code[at:at+6])
	}
	var b Asm
	b.Sized = true
	l := b.NewLabel()
	b.JmpNear(l)
	for range 200 {
		b.emit(0x90)
	}
	b.Bind(l)
	if _, err := b.Finish(); !errors.Is(err, ErrNearJump) {
		t.Fatalf("a near jump 200 bytes away: %v", err)
	}
}

// A jump to a label never bound is its caller's bug, not code Finish
// cannot make: it panics, in Finish's relaxation and in Sized code's,
// so that a compile's recovery reports a crash rather than a refusal.
func TestFinishUnboundLabelPanics(t *testing.T) {
	t.Parallel()
	for _, sized := range []bool{false, true} {
		func() {
			var a Asm
			a.Sized = sized
			a.Jmp(a.NewLabel())
			defer func() {
				if v := recover(); v != "amd64: label 0 never bound" {
					t.Fatalf("sized %v: recovered %v", sized, v)
				}
			}()
			code, err := a.Finish()
			t.Fatalf("sized %v: code %x, error %v", sized, code, err)
		}()
	}
}
