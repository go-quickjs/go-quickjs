package vm

import (
	"fmt"
	"math/rand/v2"
	"strconv"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/wtf8"
)

// randomUnits is n code units of the kinds a string mixes: runs of ASCII,
// two- and three-byte units, pairs, and lone surrogates of either half.
func randomUnits(rng *rand.Rand, n int) []uint16 {
	u := make([]uint16, 0, n)
	ascii := rng.IntN(4) == 0
	for len(u) < n {
		if ascii {
			for k := rng.IntN(20); k > 0 && len(u) < n; k-- {
				u = append(u, uint16(0x20+rng.IntN(0x5f)))
			}
			ascii = false
			continue
		}
		switch rng.IntN(7) {
		case 0, 1:
			u = append(u, uint16(rng.IntN(0x80)))
		case 2:
			u = append(u, uint16(0x80+rng.IntN(0x780)))
		case 3:
			u = append(u, uint16(0x800+rng.IntN(0xd000)))
		case 4:
			if len(u)+2 <= n {
				u = append(u, uint16(0xd800+rng.IntN(0x400)), uint16(0xdc00+rng.IntN(0x400)))
			}
		case 5:
			u = append(u, uint16(0xd800+rng.IntN(0x800))) // a lone half, or a pair's with what follows
		default:
			ascii = true
		}
	}
	return u
}

// unitBoundaries is, for each unit of units and its end, the byte of their
// WTF-8 at which it begins, or -1 for a pair's second half, by encoding.
func unitBoundaries(units []uint16) []int {
	at := make([]int, len(units)+1)
	for i := range at {
		if i > 0 && i < len(units) && units[i-1] >= 0xd800 && units[i-1] < 0xdc00 && units[i] >= 0xdc00 && units[i] < 0xe000 {
			at[i] = -1
			continue
		}
		at[i] = len(wtf8.FromUTF16(units[:i]))
	}
	return at
}

func TestSeekUnitMatchesDecoding(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(1, 2))
	for iter := range 3000 {
		n := rng.IntN(90)
		if iter%10 == 0 {
			n = 200 + rng.IntN(200)
		}
		units := randomUnits(rng, n)
		b := wtf8.FromUTF16(units)
		at := unitBoundaries(units)
		n = len(units)
		check := func(how string, got int, ok bool, target int) {
			t.Helper()
			if want := at[target]; want < 0 {
				// The second half of a pair: the pair's four bytes begin at got.
				if ok || at[target-1] != got {
					t.Fatalf("%s: units %x, unit %d (a pair's second half): got %d, %v; want %d, false", how, units, target, got, ok, at[target-1])
				}
			} else if !ok || got != want {
				t.Fatalf("%s: units %x, unit %d: got %d, %v; want %d, true", how, units, target, got, ok, want)
			}
		}
		for target := 0; target <= n; target++ {
			got, ok := seekUnit(b, 0, 0, target)
			check("forward from the start", got, ok, target)
			got, ok = seekUnitBack(b, len(b), n, target)
			check("back from the end", got, ok, target)
			// From every boundary before and after it.
			for from := 0; from <= n; from += 1 + n/40 {
				if at[from] < 0 {
					continue
				}
				if from <= target {
					got, ok = seekUnit(b, at[from], from, target)
					check("forward", got, ok, target)
				} else {
					got, ok = seekUnitBack(b, at[from], from, target)
					check("back", got, ok, target)
				}
			}
		}
	}
}

func TestSubstringCutsMatchUnits(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	rng := rand.New(rand.NewPCG(3, 4))
	for iter := range 1500 {
		n := 1 + rng.IntN(70)
		if iter%30 == 0 {
			n = 150 + rng.IntN(100)
		}
		units := randomUnits(rng, n)
		n = len(units)
		at := unitBoundaries(units)
		sc := r.heap.OpenHandleScope()
		s := r.fromUnits(units)
		r.heap.PinValue(Str(s).HeapValue())
		for start := 0; start < n; start++ {
			for end := start + 1; end <= n; end++ {

				if !r.strASCII(s) {
					from, to, ascii, ok := r.sharedSubstring(s, start, end)
					switch {
					case !shareableStart(start, end) || at[start] < 0:
						if ok || from != 0 || to != 0 {
							t.Fatalf("units %x [%d, %d): got %d, %d, %v; want no cut", units, start, end, from, to, ok)
						}
					case at[end] < 0:
						if ok || from != at[start] || to != at[end-1]+4 {
							t.Fatalf("units %x [%d, %d) ends in a pair: got %d, %d, %v; want %d, %d, false", units, start, end, from, to, ok, at[start], at[end-1]+4)
						}
					default:
						allASCII := true
						for _, c := range units[start:end] {
							allASCII = allASCII && c < 0x80
						}
						if !ok || from != at[start] || to != at[end] || ascii != allASCII {
							t.Fatalf("units %x [%d, %d): got %d, %d, %v, %v; want %d, %d, %v, true", units, start, end, from, to, ascii, ok, at[start], at[end], allASCII)
						}
					}
					if at[start] >= 0 {
						f, tt, a, k := substringBounds(r.strGo(s), 0, 0, start, end)
						if at[end] >= 0 && (!k || f != at[start] || tt != at[end] || a != (tt-f == end-start)) {
							t.Fatalf("substringBounds: units %x [%d, %d): got %d, %d, %v, %v", units, start, end, f, tt, a, k)
						}
					}
				}
				subSc := r.heap.OpenHandleScope()
				got := r.strSubstring(s, start, end)
				r.heap.PinValue(Str(got).HeapValue())
				if want := r.fromUnits(units[start:end]); !r.strEquals(got, want) || r.strLen(got) != end-start {
					t.Fatalf("Substring: units %x [%d, %d): got %q, want %q", units, start, end, r.strGo(got), r.strGo(want))
				}
				r.heap.CloseHandleScope(subSc)
			}
		}
		r.heap.CloseHandleScope(sc)
		if iter%100 == 99 {
			// These inner calls come to no safepoint, as a host's do as each
			// ends (entrySafepoint), and left 320 MB by the end, much of a
			// 32-bit process's address space.
			r.heap.CollectMajor()
		}
	}
}

// A cut of 1, 2 or 3 units of two- and four-byte text at the very start,
// across the end of its first eight bytes, and the same from the end of
// the text (whose cuts count back from there), is the code units it
// spans: String.prototype.slice's, and padStart's, whose filler is cut
// from its start, on the same text: the units near an end are stepped
// over a sequence at a time, and words counted only while an end is far.
func TestCutsNearTheEnds(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	const e, hi, lo = 0xe9, 0xd83d, 0xde00
	texts := map[string][]uint16{
		"two-byte":   {e, e, e, e, e, e, e, e, e, e, e, e, e, e, e, e},
		"pairs":      {hi, lo, hi, lo, hi, lo, hi, lo, hi, lo, hi, lo, hi, lo, hi, lo},
		"mixed":      {e, hi, lo, e, hi, lo, e, hi, lo, e, hi, lo, e, hi, lo, e},
		"ascii-led":  {'a', e, hi, lo, 'b', e, e, hi, lo, 'c', e, hi, lo, e, e, e},
		"pairs-led2": {e, e, e, hi, lo, hi, lo, e, e, hi, lo, hi, lo, e, e, e},
	}
	for name, units := range texts {
		n := len(units)
		src := "var t = String.fromCharCode("
		for i, c := range units {
			if i > 0 {
				src += ","
			}
			src += strconv.Itoa(int(c))
		}
		if _, err := r.Run(compileForTest(t, src+")")); err != nil {
			t.Fatal(err)
		}
		eval := func(js string) String {
			t.Helper()
			v, err := r.Run(compileForTest(t, js))
			if err != nil {
				t.Fatalf("%s: %s: %v", name, js, err)
			}
			return v.String()
		}
		for _, k := range []int{1, 2, 3} {
			for start := 0; start+k <= n; start++ {
				if start > 10 && start+k < n-10 {
					continue
				}
				want := keepValue(t, r, Str(r.fromUnits(units[start:start+k]))).String()
				if got := eval(fmt.Sprintf("t.slice(%d, %d)", start, start+k)); !r.strEquals(got, want) {
					t.Errorf("%s: slice(%d, %d) = %q, want %q", name, start, start+k, r.strGo(got), r.strGo(want))
				}
			}
		}
		for k := 2; k <= 12; k++ {
			want := keepValue(t, r, Str(r.fromUnits(append(append([]uint16{}, units[:k-1]...), 'x')))).String()
			if got := eval(fmt.Sprintf(`"x".padStart(%d, t)`, k)); !r.strEquals(got, want) {
				t.Errorf("%s: padStart(%d) = %q, want %q", name, k, r.strGo(got), r.strGo(want))
			}
		}
	}
}

// TestUnitStartsCountsEachByte: unitStarts' count of the units that begin
// in a word is the bytes' own count -- one at each byte that continues no
// sequence, two at a four-byte lead -- for words of every byte's kind at
// every place. Its count summed by a multiplication lies in the product's
// top byte: made an int before it was shifted down, an int of 32 bits
// kept the low half and counted 0 or -1, and a cut of text that is not
// ASCII on 386 or arm read past its bytes or cut in the wrong place.
func TestUnitStartsCountsEachByte(t *testing.T) {
	t.Parallel()
	kinds := []byte{'a', 0x7F, 0x80, 0xBF, 0xC3, 0xDF, 0xE4, 0xEF, 0xF0, 0xF4}
	rnd := rand.New(rand.NewPCG(7, 35))
	for n := 0; n < 20000; n++ {
		var b [8]byte
		for i := range b {
			b[i] = kinds[rnd.IntN(len(kinds))]
		}
		want := 0
		for _, c := range b {
			switch {
			case c&0xC0 == 0x80:
			case c >= 0xF0:
				want += 2
			default:
				want++
			}
		}
		if got := unitStarts(unitWord(string(b[:]), 0)); got != want {
			t.Fatalf("unitStarts(% x) = %d, want %d", b, got, want)
		}
	}
}
