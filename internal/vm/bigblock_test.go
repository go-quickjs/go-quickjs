package vm

import (
	"math/big"
	"runtime"
	"sync/atomic"
	"testing"
)

// TestBigIntBlocks pins BigInts on the engine heap (no Go pointers in Value):
// of each size from none to 40 words, of both signs, each made from a
// big.Int, read back as one (Cmp, String, Text), and as a Value, while Go's
// collector runs, with garbage allocated in between; zero's digits are nil.
func TestBigIntBlocks(t *testing.T) {
	// Serial: forces collections (runtime.GC) in a background goroutine.
	r := newTestRuntime(t, Config{})
	var stop atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for !stop.Load() {
			runtime.GC()
		}
	}()
	defer func() { stop.Store(true); <-done }()
	var kept []BigInt
	var wants []*big.Int
	for round := range 50 {
		for n := 0; n <= 40; n++ {
			for _, neg := range []bool{false, true} {
				want := new(big.Int)
				for i := range n {
					want.Lsh(want, 64)
					want.Or(want, new(big.Int).SetUint64(uint64(round*7919+n*104729+i*31+1)|1<<63))
				}
				if neg {
					want.Neg(want)
				}
				b := blockOf(r, want)
				// Garbage between the blocks kept.
				_ = make([]byte, 64+n*8)
				if r.bigIntDigits(b) != len(want.Bits()) || r.bigIntNegative(b) != (want.Sign() < 0) {
					t.Fatalf("%v: %d digits, negative %v", want, r.bigIntDigits(b), r.bigIntNegative(b))
				}
				if n == 0 && r.bigIntWords(b) != nil {
					t.Fatalf("zero's digits are a slice")
				}
				if bigIntOf(r, b).Cmp(want) != 0 || r.bigIntText(b, 10) != want.String() || r.bigIntText(b, 16) != want.Text(16) {
					t.Fatalf("%v read back as %v", want, bigIntOf(r, b))
				}
				v := valueOf(r, want)
				// Held inline in its Value in the 50-bit signed ShortBigInt range [-2^49, 2^49-1].
				wantShort := want.IsInt64() && want.Int64() >= shortBigMin && want.Int64() <= shortBigMax
				if got := bigValOf(r, v); got.Cmp(want) != 0 || v.isShortBig() != wantShort || v.isInt64Big() != wantShort {
					t.Fatalf("%v as a Value: %v, short %v (want %v)", want, got, v.isShortBig(), wantShort)
				}
				if round%10 == 0 {
					kept, wants = append(kept, b), append(wants, want)
				}
			}
		}
	}
	runtime.GC()
	for i, b := range kept {
		if r.bigIntCmp(b, blockOf(r, wants[i])) != 0 {
			t.Fatalf("kept %v is now %v", wants[i], bigIntOf(r, b))
		}
	}
}
