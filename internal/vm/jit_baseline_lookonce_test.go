//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math"
	"math/rand/v2"
	"testing"
	"weak"
)

// blLookWays are the looks at all the baseline code there are, each letting
// go of what nothing holds.
var blLookWays = []struct {
	name string
	look func(r *Runtime, setEpoch func(uint64))
}{
	{"flush", func(r *Runtime, _ func(uint64)) {
		blClearUsed(r.jit)
		r.jit.blFlush(math.MaxUint64 / 2)
	}},
	{"room", func(r *Runtime, setEpoch func(uint64)) {
		blClearUsed(r.jit)
		setEpoch(r.jit.epoch() + 10*jitCodeAge)
		r.jit.blMakeRoom(r.jit.blBudget())
	}},
	{"release", func(r *Runtime, _ func(uint64)) { r.releaseJIT() }},
}

// lookOnceRuntime is a runtime whose global fs holds n functions with
// baseline code, no two of one template, and the functions' templates.
func lookOnceRuntime(t *testing.T, n int) (r *Runtime, ccs []*closureCode, setEpoch func(uint64)) {
	t.Helper()
	baselineTierForTest(t)
	setEpoch = jitFlushForTest(t)
	jitNoFlushForTest(t)
	heldNoStress(t)
	r = newTestRuntime(t, Config{JIT: true}.withNative(true))
	t.Cleanup(r.Close)
	r.SetEvaluator(captureEvaluator)
	v, err := r.Run(compileForTest(t, fmt.Sprintf(`
		var fs = [];
		for (var j = 0; j < %d; j++) {
			var h = (0, eval)("(function (n) { var s = " + j + "; for (var i = 0; i < n; i++) s = (s * 31 + i) | 0; return s })");
			for (var i = 0; i < 40; i++) h(20 + i);
			fs.push(h);
		}
		fs`, n)))
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		f, err := r.GetProp(v, r.Intern(fmt.Sprint(i)))
		if err != nil {
			t.Fatal(err)
		}
		cc := f.Object().fn().closure.closureCode
		if cc.jitBL == nil {
			t.Fatalf("function %d has no baseline code", i)
		}
		ccs = append(ccs, cc)
	}
	return r, ccs, setEpoch
}

// TestBaselineLookReadsTheStackTwice has each look at the baseline code --
// the flush, the room made, the state's release -- find 300 functions'
// code nothing holds, from the host and from a getter under a recursion: a
// function's baseline code waits for its read, held by its native context
// alone, and the recursion's calls' records return into the recursion's.
// The stack in use is read twice a look at most -- for its first question
// and for all the rest -- not once for each code; the 300 codes go; and the two held stay, and are gone on in.
func TestBaselineLookReadsTheStackTwice(t *testing.T) {
	t.Parallel()
	const n, deep = 300, 200
	for _, way := range blLookWays {
		t.Run(way.name, func(t *testing.T) {
			t.Parallel()
			look := func(t *testing.T, r *Runtime, ccs []*closureCode, setEpoch func(uint64)) {
				s := r.jit
				words, stack := s.blHeld.words, uint64(s.blStackWords())
				way.look(r, setEpoch)
				if got := s.blHeld.words - words; got == 0 || got > 2*stack {
					t.Errorf("a look at %d codes read %d words of the stack, %d in use", len(ccs), got, stack)
				}
				for i, cc := range ccs {
					if cc.jitBL != nil {
						t.Fatalf("function %d's baseline code, which nothing holds, was kept", i)
					}
				}
			}
			t.Run("from the host", func(t *testing.T) {
				t.Parallel()
				r, ccs, setEpoch := lookOnceRuntime(t, n)
				// What the frames that ended left in the stack.
				clear(r.stack[r.stackTop:])
				look(t, r, ccs, setEpoch)
			})
			t.Run("from a getter in a recursion", func(t *testing.T) {
				t.Parallel()
				r, ccs, setEpoch := lookOnceRuntime(t, n)
				looks := 0
				heldLook(r, func() error {
					looks++
					waits := []*closureCode{jitGlobalClosure(r, "rec").closureCode, jitGlobalClosure(r, "last").closureCode}
					return heldLetGo(r, waits, func() { look(t, r, ccs, setEpoch) })
				})
				v, err := r.Run(compileForTest(t, fmt.Sprintf(`
					var shapes = [];
					for (var i = 0; i < 40; i++) { var o = {}; o["a" + i] = 1; o.p = i; shapes.push(o) }
					function last(o) { var r = o.p; return r + 1 }
					function rec(n, o) { if (n === 0) { var r = last(o); return r } return rec(n - 1, o) + 1 }
					for (var i = 0; i < 4000; i++) rec(1, shapes[i %% 40]);
					rec(%d, { get p() { look(); return 5 } })`, deep)))
				if err != nil || v.Number() != deep+6 || looks != 1 {
					t.Fatalf("%v, %v after %d looks, want %d after one", v, err, looks, deep+6)
				}
			})
		})
	}
}

// TestBaselineLookKeepsWhatIsHeld has words at the edges of random codes --
// the byte before, the first, the last, the one past the end, which may be
// a neighbour's -- in the stack and in a native context as a look comes:
// it keeps the codes such a word lies in and no other, and none where
// there is no such word.
func TestBaselineLookKeepsWhatIsHeld(t *testing.T) {
	t.Parallel()
	const n = 120
	for _, way := range blLookWays {
		for seed := range uint64(5) {
			t.Run(fmt.Sprintf("%s/%d", way.name, seed), func(t *testing.T) {
				t.Parallel()
				r, ccs, setEpoch := lookOnceRuntime(t, n)
				if len(r.nativeCtxs) == 0 {
					t.Fatal("no native context")
				}
				rnd := rand.New(rand.NewPCG(seed, 1))
				clear(r.stack[r.stackTop:])
				r.stackHigh = r.stackTop + 1000
				var words []uint64
				// The first seed's look finds nothing held.
				for range seed * 15 {
					b := ccs[rnd.IntN(n)].jitBL
					base := uint64(b.code.Base())
					w := [...]uint64{base - 1, base, base + uint64(b.bytes) - 1, base + uint64(b.bytes)}[rnd.IntN(4)]
					r.stack[r.stackTop+rnd.IntN(1000)].num = math.Float64frombits(w)
				}
				for _, v := range r.stack[r.stackTop : r.stackTop+1000] {
					words = append(words, math.Float64bits(v.num))
				}
				if seed != 0 && way.name != "release" {
					// (A release's tests look for contexts that hold code
					// with no call under way.)
					ctx := r.nativeCtxs[len(r.nativeCtxs)-1]
					ctx.after = ccs[rnd.IntN(n)].jitBL.code.Base() + 4
					defer func() { ctx.after = 0 }()
					words = append(words, uint64(ctx.after))
				}
				want, held := make([]bool, n), 0
				for i, cc := range ccs {
					lo := uint64(cc.jitBL.code.Base())
					for _, w := range words {
						want[i] = want[i] || w >= lo && w < lo+uint64(cc.jitBL.bytes)
					}
					if want[i] {
						held++
					}
				}
				if (held == 0) != (seed == 0) {
					t.Fatalf("%d codes held", held)
				}
				way.look(r, setEpoch)
				for i, cc := range ccs {
					if got := cc.jitBL != nil; got != want[i] {
						t.Errorf("function %d's code kept: %v, held: %v", i, got, want[i])
					}
				}
				clear(r.stack[r.stackTop:])
			})
		}
	}
}

// TestBaselineLookAsksOfOneCode has a flush's look ask of one code alone,
// which a word near the stack's first holds: it reads the stack to that
// word and no further, as a question outside a look does.
func TestBaselineLookAsksOfOneCode(t *testing.T) {
	t.Parallel()
	r, ccs, _ := lookOnceRuntime(t, 3)
	s := r.jit
	clear(r.stack[r.stackTop:])
	r.stackHigh = r.stackTop + 1000
	blClearUsed(s)
	for k, u := range s.blCodes {
		if k != weak.Make(ccs[0].reg) {
			u.used = 1
		}
	}
	b, at := ccs[0].jitBL, r.stackTop+5
	r.stack[at].num = math.Float64frombits(uint64(b.code.Base()))
	defer func() { r.stack[at].num = 0 }()
	words := s.blHeld.words
	s.blFlush(math.MaxUint64 / 2)
	if got := s.blHeld.words - words; ccs[0].jitBL != b || got != uint64(at+1) {
		t.Errorf("function 0's code kept: %v; %d words of the stack read, the one that holds it the %dth", ccs[0].jitBL == b, got, at+1)
	}
}

// TestBaselineLookEndsInAPanic has the clock a flush's look reads panic
// once the look has read the stack: the next question is answered by the
// stack as it is then.
func TestBaselineLookEndsInAPanic(t *testing.T) {
	t.Parallel()
	r, ccs, _ := lookOnceRuntime(t, 40)
	s := r.jit
	clear(r.stack[r.stackTop:])
	blClearUsed(s)
	for _, cc := range ccs[:20] {
		// Used, it is kept, the epoch noted.
		s.blCodes[weak.Make(cc.reg)].used = 1
	}
	epoch, panicked := r.jitTest.epochNow, false
	r.jitTest.epochNow = func() uint64 {
		if s.blHeld.known {
			panicked = true
			panic("the clock")
		}
		return epoch()
	}
	func() {
		defer func() { recover() }()
		s.blFlush(math.MaxUint64 / 2)
	}()
	r.jitTest.epochNow = epoch
	if !panicked {
		t.Fatal("no code was asked of before the last used one was found")
	}
	b := ccs[0].jitBL
	if b == nil || s.blOnStack(b) {
		t.Fatalf("function 0's code: there %v, held", b != nil)
	}
	slot := &r.stack[r.stackTop+1]
	slot.num = math.Float64frombits(uint64(b.code.Base()))
	defer func() { slot.num = 0 }()
	if !s.blOnStack(b) {
		t.Fatal("code a word of the stack holds is not known held after a look that panicked")
	}
}

// TestBaselineTypedLookReadsTheStackTwice is
// TestBaselineLookReadsTheStackTwice for typed baseline code, which the same
// looks let go of.
func TestBaselineTypedLookReadsTheStackTwice(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 || nativeTypedBaselineTable == 0 {
		t.Skip("no typed baseline code in this build")
	}
	for _, way := range blLookWays {
		t.Run(way.name, func(t *testing.T) {
			t.Parallel()
			setEpoch := jitFlushForTest(t)
			r, af, ag := blTypedSetup(t, true, -1, nil)
			for range 10 {
				if _, err := r.Run(compileForTest(t, blTypedDropSrc+`M(this, {h: function (x) { return hook(x) }}, heap).f(2);`)); err != nil {
					t.Fatal(err)
				}
			}
			s := r.jit
			clear(r.stack[r.stackTop:])
			words, stack := s.blHeld.words, uint64(s.blStackWords())
			codes := len(s.blTypedCodes)
			way.look(r, setEpoch)
			if got := s.blHeld.words - words; codes < 20 || got == 0 || got > 2*stack {
				t.Errorf("a look at %d codes read %d words of the stack, %d in use", codes, got, stack)
			}
			if af.closureCode.jitBLTyped != nil || ag.closureCode.jitBLTyped != nil {
				t.Error("typed baseline code nothing holds was kept")
			}
		})
	}
}
