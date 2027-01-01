//go:build quickjs_jit && !android && !ios && (((linux || windows) && amd64) || ((darwin || linux) && arm64))

package regexp

import (
	"errors"
	"fmt"
	"math/rand"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/ucd"
)

// testHost is a host with room for any code.
func testHost() *NativeHost {
	arena := jit.NewArena()
	return &NativeHost{
		Place: func(code []byte) (NativeCode, error) { return jit.PlaceRaw(arena, code) },
		Room:  func(int) bool { return true },
		After: 1,
	}
}

// nativeOutcome is a match's result and the steps it took.
type nativeOutcome struct {
	caps  []int
	steps int
	err   error
	// stack is the words of native code's stack, which it grew to.
	stack int
}

// searchASCII is execASCIILent's search over s's bytes, with a matcher of
// its own, reporting the steps the matcher counted as well.
func searchASCII(re *Regexp, s string, start int, check func() error) nativeOutcome {
	if re.native != nil {
		re.nativeTick(false)
	}
	a := &matcherASCII{
		caps:       make([]int, 2*(re.groupCount+1)),
		counters:   make([]int, re.prog.counters),
		emptyMarks: make([]int, re.prog.emptyChecks),
	}
	a.input = inputASCII{units: []byte(s), unicode: re.flags&FlagUnicode != 0}
	a.ready(re.prog, check)
	a.steps, a.checkAt = 0, checkInterval
	caps, err := a.search(re, nil, start, re.flags&FlagSticky != 0)
	return nativeOutcome{caps, a.steps, err, nativeStack(a.native)}
}

// searchUTF16 is exec's search over units, with a matcher of its own,
// reporting the steps the matcher counted as well.
func searchUTF16(re *Regexp, units []uint16, start int, check func() error) nativeOutcome {
	if re.native != nil {
		re.nativeTick(true)
	}
	m := re.newMatcher()
	m.input = input{units: units, unicode: re.flags&FlagUnicode != 0}
	m.ready(re.prog, check)
	m.steps, m.checkAt = 0, checkInterval
	caps, err := m.search(re, nil, start, re.flags&FlagSticky != 0)
	return nativeOutcome{caps, m.steps, err, nativeStack(m.native)}
}

// nativeStack is the length of r's stack.
func nativeStack(r *nativeRun) int {
	if r == nil {
		return 0
	}
	return len(r.stack)
}

// compileBoth is the pattern compiled twice: matched by the matcher, and by
// native code from its first match.
func compileBoth(t testing.TB, pattern, flags string) (plain, native *Regexp, ok bool) {
	t.Helper()
	plain, err := Compile(pattern, flags)
	if err != nil {
		return nil, nil, false
	}
	native, err = Compile(pattern, flags)
	if err != nil {
		t.Fatalf("%q: compiled once, not twice: %v", pattern, err)
	}
	native.UseNative(testHost())
	return plain, native, true
}

// sameOutcome fails t unless native code's match of s is the matcher's,
// over its bytes where it is ASCII and over its UTF-16 code units: the same
// captures, the same error, the same steps.
func sameOutcome(t testing.TB, pattern, flags, s string, start int, plain, native *Regexp) {
	t.Helper()
	if isASCII(s) {
		want := searchASCII(plain, s, start, nil)
		got := searchASCII(native, s, start, nil)
		sameResult(t, "bytes", pattern, flags, fmt.Sprintf("%q", s), start, got, want)
	}
	sameOutcomeUnits(t, pattern, flags, wtf8ToUnits(s), min(start, len(wtf8ToUnits(s))), plain, native)
}

// sameOutcomeUnits is sameOutcome over UTF-16 code units alone.
func sameOutcomeUnits(t testing.TB, pattern, flags string, units []uint16, start int, plain, native *Regexp) {
	t.Helper()
	want := searchUTF16(plain, units, start, nil)
	got := searchUTF16(native, units, start, nil)
	sameResult(t, "UTF-16", pattern, flags, fmt.Sprintf("%x", units), start, got, want)
}

func sameResult(t testing.TB, kind, pattern, flags, s string, start int, got, want nativeOutcome) {
	t.Helper()
	if !slices.Equal(got.caps, want.caps) || !errors.Is(got.err, want.err) || !errors.Is(want.err, got.err) || got.steps != want.steps {
		t.Fatalf("/%s/%s on %s (%s) from %d: native %v %v in %d steps, matcher %v %v in %d steps",
			pattern, flags, s, kind, start, got.caps, got.err, got.steps, want.caps, want.err, want.steps)
	}
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func wtf8ToUnits(s string) []uint16 { return utf16.Encode([]rune(s)) }

// Native code matches what the matcher matches, in the same steps, across
// every instruction it compiles.
func TestNativeMatchesMatcher(t *testing.T) {
	patterns := []struct{ pattern, flags string }{
		{`a`, ""}, {`abc`, ""}, {`abcdefghijklmnop`, ""}, {`a.c`, ""}, {`a.c`, "s"},
		{`[a-c]+`, ""}, {`[^a-c]+`, ""}, {`[aeiou]x`, ""}, {`[a-zA-Z0-9_]+@`, ""}, {`[!-/:-@\[-` + "`" + `{-~]`, ""},
		{`\d+\.\d*`, ""}, {`\w+\s+\w+`, ""}, {`\S+`, ""}, {`\D\W`, ""},
		{`a|b|c`, ""}, {`ab|ac|ad`, ""}, {`(a|ab)(c|bcd)(d*)`, ""},
		{`a*`, ""}, {`a+`, ""}, {`a?b`, ""}, {`a*?b`, ""}, {`a+?b`, ""}, {`.*b`, ""}, {`.*?b`, ""}, {`.+`, "s"},
		{`a{2}`, ""}, {`a{2,4}`, ""}, {`a{2,}`, ""}, {`(ab){1,3}c`, ""}, {`(?:a|b){3,5}?c`, ""}, {`(a{0,2}b){2,3}`, ""},
		{`(a)(b)?(c)`, ""}, {`(a)|(b)`, ""}, {`((a)|(b))+`, ""}, {`(a*)*b`, ""}, {`(a*)+b`, ""}, {`(a|)*b`, ""}, {`(?:a?)*?b`, ""},
		{`(a+)\1`, ""}, {`(a|b)\1+`, ""}, {`(ab)\1`, "i"}, {`(?<x>a)|(?<x>b)`, ""}, {`(?:(?<x>a)|(?<x>b))\k<x>`, ""}, {`\1(a)`, ""},
		{`^a`, ""}, {`a$`, ""}, {`^a$`, "m"}, {`^$`, "m"}, {`^\w+$`, "m"}, {`\bab\b`, ""}, {`\Ba\B`, ""}, {`\b`, ""},
		{`AbC`, "i"}, {`[a-c]+`, "i"}, {`[^b]+`, "i"}, {`\w+`, "iu"}, {`\bk`, "iu"}, {`ſ`, "iu"}, {`K`, "iu"},
		{`a.b`, "u"}, {`[^x]+`, "u"}, {`.+`, "u"}, {`\w*?x`, "u"}, {`b`, "y"}, {`a+`, "y"},
		{`(?i:a)b`, ""}, {`x(?m:^)y`, ""}, {`"[^"]*"`, ""}, {`<[^>]+>`, ""}, {`\s*,\s*`, ""},
		{`(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})`, ""}, {`([a-z]+)://([^/]+)(/.*)?`, ""},
	}
	subjects := []string{
		"", "a", "b", "ab", "abc", "aab", "aaab", "abab", "aabb", "abcd", "abcbcd", "abcdefghijklmnop", "xabcdefghijklmnopx",
		"aaaaaaaaaaaaaaaaaaaa", "aaaaaaaaaaaaaaaaaaaab", "a\nb", "a\nb\n", "\nab\n", "AbC", "aBc", "Kk", "s S",
		"ab ab", "a b c", "12.5 7. x", "foo  bar baz", "a,b , c", "1.22.333.4", "http://example.com/x/y",
		`say "hi" and "bye"`, "<a href><b>", "!@#[`{~", "abba abab", "a1_b2", "xy", "x\ny",
	}
	native := 0
	for _, p := range patterns {
		plain, nat, ok := compileBoth(t, p.pattern, p.flags)
		if !ok {
			t.Fatalf("/%s/%s does not compile", p.pattern, p.flags)
		}
		for _, s := range subjects {
			for start := 0; start <= len(s); start++ {
				sameOutcome(t, p.pattern, p.flags, s, start, plain, nat)
			}
		}
		if nat.HasNative() {
			native++
		} else {
			t.Errorf("/%s/%s: no native code", p.pattern, p.flags)
		}
	}
	t.Logf("%d of %d patterns ran natively", native, len(patterns))
}

// A pattern native code does not compile -- a lookaround -- is matched by
// the matcher.
func TestNativeRefusesLookarounds(t *testing.T) {
	for _, p := range []string{`a(?=b)`, `(?!a)b`, `(?<=a)b`, `(?<!a)b`} {
		plain, nat, _ := compileBoth(t, p, "")
		sameOutcome(t, p, "", "abab", 0, plain, nat)
		if nat.HasNative() {
			t.Errorf("/%s/ has native code", p)
		}
	}
}

// A match whose choice points outgrow the stack has it grown, and goes on.
func TestNativeStackGrows(t *testing.T) {
	for _, p := range []string{`(a|b)*c`, `((a)|(b))*$`, `(?:a|b)*?c`, `(a?){1,9000}x`} {
		plain, nat, _ := compileBoth(t, p, "")
		s := strings.Repeat("ab", 5000)
		sameOutcome(t, p, "", s, 0, plain, nat)
		sameOutcome(t, p, "", s+"c", 0, plain, nat)
		got := searchASCII(nat, s+"c", 0, nil).stack
		if strings.Contains(p, "{") {
			// A run of a's is what grows the counted loop's.
			as := strings.Repeat("a", 5000)
			sameOutcome(t, p, "", as, 0, plain, nat)
			got = searchASCII(nat, as, 0, nil).stack
		}
		if got <= 4*maxLentFrames {
			t.Errorf("/%s/: the stack did not grow (%d words)", p, got)
		}
	}
}

// The step budget runs out at the same step as the matcher's, and a match
// longer than the poll interval goes back to Go and on.
func TestNativeBudget(t *testing.T) {
	for _, tc := range []struct{ pattern, s string }{
		{`(a+)+b`, strings.Repeat("a", 30)},
		{`(a|aa)+c`, strings.Repeat("a", 40)},
		{`[a-z]*x`, strings.Repeat("abcdefgh", 50000)},
		{`(?:a+){2,}?b`, strings.Repeat("a", 28)},
	} {
		plain, nat, _ := compileBoth(t, tc.pattern, "")
		sameOutcome(t, tc.pattern, "", tc.s, 0, plain, nat)
	}
	_, nat, _ := compileBoth(t, `(a+)+b`, "")
	if got := searchASCII(nat, strings.Repeat("a", 40), 0, nil); !errors.Is(got.err, ErrComplexity) {
		t.Fatalf("native: %v, want ErrComplexity", got.err)
	}
}

// A check is asked at the same steps as the matcher asks it, and what it
// returns stops the match.
func TestNativeCheck(t *testing.T) {
	stop := errors.New("stop")
	for _, after := range []int{1, 3, 50} {
		plain, nat, _ := compileBoth(t, `(a+)+b`, "")
		s := strings.Repeat("a", 26)
		checker := func() func() error {
			n := 0
			return func() error {
				if n++; n == after {
					return stop
				}
				return nil
			}
		}
		want := searchASCII(plain, s, 0, checker())
		got := searchASCII(nat, s, 0, checker())
		if !errors.Is(want.err, stop) || !errors.Is(got.err, stop) || got.steps != want.steps {
			t.Fatalf("stopping at check %d: native %v in %d steps, matcher %v in %d steps", after, got.err, got.steps, want.err, want.steps)
		}
	}
}

// randomPattern is a pattern of the instructions native code compiles.
func randomPattern(r *rand.Rand, depth int) string {
	atoms := []string{"a", "b", "c", ".", "[ab]", "[^a]", "\\d", "\\w", "\\s", "\\b", "\\B", "^", "$", "A", "ab", "abc", "[a-cx-z]"}
	if depth <= 0 {
		return atoms[r.Intn(len(atoms))]
	}
	switch r.Intn(10) {
	case 0:
		return "(" + randomPattern(r, depth-1) + ")"
	case 1:
		return "(?:" + randomPattern(r, depth-1) + ")"
	case 2:
		return randomPattern(r, depth-1) + "|" + randomPattern(r, depth-1)
	case 3:
		q := []string{"*", "+", "?", "*?", "+?", "??", "{2}", "{1,3}", "{0,2}?", "{2,}"}
		return "(?:" + randomPattern(r, depth-1) + ")" + q[r.Intn(len(q))]
	case 4:
		return randomPattern(r, depth-1) + "\\1"
	case 5:
		return atoms[r.Intn(len(atoms))] + []string{"*", "+", "*?", "+?"}[r.Intn(4)]
	default:
		return randomPattern(r, depth-1) + randomPattern(r, depth-1)
	}
}

// Random patterns over random subjects match alike.
func TestNativeRandom(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	flagSets := []string{"", "i", "m", "s", "u", "y", "im", "iu"}
	native, n := 0, 2000
	if testing.Short() {
		n = 200
	}
	for i := 0; i < n; i++ {
		p := randomPattern(r, 1+r.Intn(4))
		flags := flagSets[r.Intn(len(flagSets))]
		plain, nat, ok := compileBoth(t, p, flags)
		if !ok {
			continue
		}
		for j := 0; j < 8; j++ {
			b := make([]byte, r.Intn(24))
			for k := range b {
				b[k] = "abcAB 1_\n"[r.Intn(9)]
			}
			sameOutcome(t, p, flags, string(b), r.Intn(len(b)+1), plain, nat)
		}
		if nat.HasNative() {
			native++
		}
	}
	t.Logf("%d of %d random patterns ran natively", native, n)
}

// FuzzNative compares native code with the matcher on any pattern and any
// ASCII subject.
func FuzzNative(f *testing.F) {
	f.Add(`(a|b)*c`, "", "ababc")
	f.Add(`(\w+)\s\1`, "i", "Hey hey")
	f.Add(`^(?:a{2,3}|b)+?$`, "m", "aab\naaa")
	f.Fuzz(func(t *testing.T, pattern, flags, s string) {
		for i := 0; i < len(s); i++ {
			if s[i] >= 0x80 {
				return
			}
		}
		plain, nat, ok := compileBoth(t, pattern, flags)
		if !ok {
			return
		}
		sameOutcome(t, pattern, flags, s, 0, plain, nat)
	})
}

// Code the budget has no room for is not made again at each retry, but once
// there is room: a pattern of a dozen \p{L}, 96 KB of code over UTF-16, in a
// runtime whose JIT had 64 KiB, had its code made and thrown away every
// nativeRetry matches, 3 ms each, which made its matches 75 times slower
// than the matcher's.
func TestNativeNoRoomNotMadeAgain(t *testing.T) {
	arena := jit.NewArena()
	room, asked := false, 0
	h := &NativeHost{
		Place: func(code []byte) (NativeCode, error) { return jit.PlaceRaw(arena, code) },
		Room:  func(int) bool { asked++; return room },
		After: 1,
	}
	pattern := strings.Repeat(`(?:\p{L}\d)`, 12)
	plain, _ := Compile(pattern, "u")
	re, _ := Compile(pattern, "u")
	re.UseNative(h)
	units := wtf8ToUnits("é1é2é3é4é5é6é7é8é9é0é1é2 x")
	sameOutcomeUnits(t, pattern, "u", units, 0, plain, re)
	if re.HasNativeUTF16() || asked != 1 {
		t.Fatalf("native %v, room asked %d times; want no code, asked once", re.HasNativeUTF16(), asked)
	}
	if allocs := testing.AllocsPerRun(1, func() {
		for range 4 * nativeRetry {
			re.nativeTick(true)
		}
	}); allocs != 0 {
		t.Errorf("%v allocations in %d matches with no room: the code made again", allocs, 4*nativeRetry)
	}
	if asked < 4 {
		t.Errorf("room asked %d times, want once a retry", asked)
	}
	room = true
	for range nativeRetry {
		sameOutcomeUnits(t, pattern, "u", units, 0, plain, re)
	}
	if !re.HasNativeUTF16() {
		t.Fatal("no code once there is room")
	}
	sameOutcomeUnits(t, pattern, "u", units, 0, plain, re)
}

// The code is given back when its pattern is collected.
func TestNativeReleased(t *testing.T) {
	h := testHost()
	for i := 0; i < 50; i++ {
		re, _ := Compile(fmt.Sprintf("a%db", i), "")
		re.UseNative(h)
		searchASCII(re, "xa1b", 0, nil)
		if !re.HasNative() {
			t.Fatal("no native code")
		}
	}
	if h.Held() == 0 {
		t.Fatal("the host holds nothing")
	}
	for i := 0; i < 20 && h.Held() != 0; i++ {
		runtimeGC()
	}
	if h.Held() != 0 {
		t.Fatalf("the host still holds %d bytes", h.Held())
	}
}

// Native code goes back to Go for the check, every nativePoll steps and to
// grow its stack, and what it runs over stays where it was meanwhile: the
// collector runs, garbage is made and the goroutine's stack grows in the
// check, the subject held by nothing but the match, and every match is the
// matcher's.
func TestNativeCollectsInReturns(t *testing.T) {
	grow := func(n int) int {
		var pad [64]byte
		if n == 0 {
			return int(pad[0])
		}
		return n + len(pad) - 64
	}
	var deep func(n int) int
	deep = func(n int) int {
		if n == 0 {
			return grow(0)
		}
		return deep(n-1) + 1
	}
	none := func() error { return nil }
	checks := 0
	check := func() error {
		if checks++; checks%8 == 0 {
			runtime.GC()
		}
		_ = make([]byte, 1<<10)
		if deep(2000) != 2000 {
			return errors.New("deep")
		}
		return nil
	}
	for _, tc := range []struct{ pattern, flags, s string }{
		{`(a+)+b`, "", strings.Repeat("a", 18)},
		{`(a|b)*c`, "", strings.Repeat("ab", 20000) + "c"},
		{`((a)|(b))*$`, "u", strings.Repeat("ab", 20000)},
		{`(\p{L}+)+\d`, "u", strings.Repeat("é", 18)},
		{`(?:a|b)*?c`, "", strings.Repeat("ab", 20000) + "c"},
	} {
		plain, _ := Compile(tc.pattern, tc.flags)
		re, _ := Compile(tc.pattern, tc.flags)
		re.UseNative(testHost())
		for range 3 {
			// A subject made anew for each match, which only the match
			// holds.
			s := strings.Clone(tc.s)
			units := wtf8ToUnits(s)
			want, werr := plain.MatchCheckedInto(nil, wtf8ToUnits(s), 0, none)
			got, gerr := re.MatchCheckedInto(nil, units, 0, check)
			units = nil
			if !slices.Equal(got, want) || werr != nil || gerr != nil {
				t.Fatalf("/%s/%s over UTF-16: %v %v, want %v %v", tc.pattern, tc.flags, got, gerr, want, werr)
			}
			if isASCII(s) {
				want, werr := plain.MatchASCIICheckedInto(nil, s, 0, none)
				got, gerr := re.MatchASCIICheckedInto(nil, strings.Clone(s), 0, check)
				if !slices.Equal(got, want) || werr != nil || gerr != nil {
					t.Fatalf("/%s/%s over bytes: %v %v, want %v %v", tc.pattern, tc.flags, got, gerr, want, werr)
				}
			}
		}
		if !re.HasNativeUTF16() || isASCII(tc.s) && !re.HasNative() {
			t.Errorf("/%s/%s: no native code", tc.pattern, tc.flags)
		}
	}
	if checks < 100 {
		t.Fatalf("%d checks, want the matches long enough to ask many", checks)
	}
}

// runtimeGC collects, and gives the cleanups time to run.
func runtimeGC() {
	runtime.GC()
	time.Sleep(10 * time.Millisecond)
}

// Over UTF-16 -- characters past ASCII, pairs of surrogates and lone ones,
// classes of every size, case folding past ASCII -- native code matches
// what the matcher matches, in the same steps.
func TestNativeUTF16MatchesMatcher(t *testing.T) {
	patterns := []struct{ pattern, flags string }{
		{`é`, ""}, {`café`, ""}, {`[à-ÿ]+`, ""}, {`[^à-ÿ]+`, ""}, {`\w+`, ""}, {`\W+`, ""}, {`\s+`, ""}, {`\S+`, ""},
		{`.`, ""}, {`.`, "u"}, {`.+`, "u"}, {`.+?x`, "u"}, {`^.$`, "u"}, {`^.$`, ""}, {`[^x]`, "u"}, {`[^x]+$`, "u"},
		{`😀`, ""}, {`😀`, "u"}, {`😀+`, "u"}, {`[😀-😂]+`, "u"}, {`[^😀]`, "u"}, {`\uD83D`, ""}, {`\uD83D`, "u"},
		{`\uDE00`, "u"}, {`[\uD800-\uDBFF]`, "u"}, {`[\uDC00-\uDFFF]`, ""}, {`😀`, ""},
		{`\p{L}+`, "u"}, {`\P{L}+`, "u"}, {`\p{Lu}`, "u"}, {`\p{Script=Greek}+`, "u"}, {`[\p{L}\p{N}]+`, "u"}, {`\p{Emoji}`, "u"},
		{`[α-ω]+`, "i"}, {`σ`, "i"}, {`ΣΑΣ`, "i"}, {`[а-я]+`, "i"}, {`k`, "iu"}, {`K`, "i"}, {`K`, "iu"}, {`ſ`, "i"}, {`[^k]`, "iu"},
		{`\w`, "iu"}, {`\W`, "iu"}, {`[\w-]+`, "iu"}, {`\bcafé\b`, ""}, {`\B`, "u"}, {`^`, "m"}, {`$`, "m"}, {`^\S+$`, "mu"},
		{`(é)\1`, ""}, {`(.)\1`, "u"}, {`(\p{L})(?:\1)+`, "u"}, {`(?<x>é)|(?<x>è)`, ""},
		{`(?:é|è){2,3}`, ""}, {`(.{2})+`, "u"}, {`(a|é)*?ü`, ""}, {`[éè]+?ç`, "u"}, {`x*`, "u"},
		{`"[^"]*"`, ""}, {`«[^»]*»`, ""}, {`\d+(?:[.,]\d+)?\s*€`, ""},
		{`[Ā-ſƀ-ɏḀ-ỿ]+`, ""}, {`[一-鿿]+`, ""}, {`[^\u0000-\u007F]+`, ""},
	}
	subjects := []string{
		"", "é", "café", "Café CAFÉ", "naïve façade", "über straße", "ΣΑΣ σας", "Привет мир", "日本語テキスト",
		"a😀b", "😀😁😂", "x😀x😀", "k K K", "ſs S", "«quoted» text", `"a" "é"`, "12,5 €", "é\ne\r x",
		"αβγ ΑΒΓ", "mixé ascii 😀 and more", "éé èè", "ééé", "abcü", "àáâãäåæçèéêë", "Ḁỿƀ",
	}
	units := [][]uint16{
		{0xD83D}, {0xDE00}, {0xD83D, 0x61}, {0x61, 0xDE00}, {0xDE00, 0xD83D}, {0xD83D, 0xDE00, 0xDE00},
		{0xD83D, 0xD83D, 0xDE00}, {0x41, 0xD800, 0xDC00, 0x42}, {0xDBFF, 0xDFFF}, {0xE9, 0xD83D, 0xE9},
	}
	refused := 0
	for _, p := range patterns {
		plain, nat, ok := compileBoth(t, p.pattern, p.flags)
		if !ok {
			t.Fatalf("/%s/%s does not compile", p.pattern, p.flags)
		}
		for _, s := range subjects {
			n := len(wtf8ToUnits(s))
			for start := 0; start <= n; start++ {
				sameOutcomeUnits(t, p.pattern, p.flags, wtf8ToUnits(s), start, plain, nat)
			}
		}
		for _, u := range units {
			for start := 0; start <= len(u); start++ {
				sameOutcomeUnits(t, p.pattern, p.flags, u, start, plain, nat)
			}
		}
		if !nat.HasNativeUTF16() {
			refused++
			t.Errorf("/%s/%s: no native code over UTF-16", p.pattern, p.flags)
		}
	}
	t.Logf("%d of %d patterns ran natively over UTF-16", len(patterns)-refused, len(patterns))
}

// A backreference under the i flag is refused over UTF-16, and matched by
// the matcher; over bytes it runs natively.
func TestNativeUTF16RefusesFoldBackref(t *testing.T) {
	plain, nat, _ := compileBoth(t, `(é)\1`, "i")
	sameOutcomeUnits(t, `(é)\1`, "i", wtf8ToUnits("éÉ"), 0, plain, nat)
	sameOutcome(t, `(é)\1`, "i", "xx", 0, plain, nat)
	if nat.HasNativeUTF16() || !nat.HasNative() {
		t.Fatalf("UTF-16 %v, bytes %v", nat.HasNativeUTF16(), nat.HasNative())
	}
}

// What native code takes each instruction to match is what the matcher's
// unitMatches and runeMatches say, for every unit of the BMP and samples
// past it.
func TestNativeItemSpans(t *testing.T) {
	for _, tc := range []struct{ pattern, flags string }{
		{`[a-z]`, ""}, {`[^a-z]`, "i"}, {`\w`, "iu"}, {`\W`, "iu"}, {`\W`, "i"}, {`[à-ÿ]`, "i"}, {`[^à-ÿ]`, "iu"},
		{`\p{L}`, "u"}, {`\P{Lu}`, "iu"}, {`\p{Ll}`, "i"}, {`[\p{Script=Greek}\d]`, "iu"}, {`σ`, "i"}, {`k`, "iu"}, {`ß`, "iu"},
		{`.`, ""}, {`.`, "s"}, {`.`, "u"}, {`[^😀]`, "u"}, {`[😀-😂]`, "iu"}, {`\s`, ""}, {`[\s\S]`, ""}, {`\D`, "u"},
	} {
		re, err := Compile(tc.pattern, tc.flags)
		if err != nil {
			t.Fatal(err)
		}
		m := &matcher{prog: re.prog}
		for _, in := range re.prog.code {
			if !isUnit(in.op) {
				continue
			}
			sp, ok := itemSpans(re.prog, in, 0x10FFFF)
			if !ok {
				t.Fatalf("/%s/%s: no spans for %v", tc.pattern, tc.flags, in.op)
			}
			for c := 0; c <= 0x10FFFF; c++ {
				if c > 0xFFFF && c%97 != 0 {
					continue
				}
				want := m.runeMatches(in, rune(c))
				if c <= 0xFFFF && m.unitMatches(in, uint16(c)) != want {
					t.Fatalf("/%s/%s: unitMatches and runeMatches differ at %U", tc.pattern, tc.flags, c)
				}
				if spansHave(sp, c) != want {
					t.Fatalf("/%s/%s: %U is %v in the spans, %v to the matcher", tc.pattern, tc.flags, c, !want, want)
				}
			}
		}
	}
}

// Every code point with another case is one foldables lists.
func TestNativeFoldables(t *testing.T) {
	f := foldables()
	for c := rune(0); c <= unicode.MaxRune; c++ {
		if ucd.SimpleFold(c) != c {
			if _, ok := slices.BinarySearch(f, c); !ok {
				t.Fatalf("%U has another case but is not listed", c)
			}
		}
	}
}

// Random patterns over random subjects of UTF-16 units -- past ASCII,
// surrogates paired and alone -- match alike.
func TestNativeUTF16Random(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	flagSets := []string{"", "i", "u", "iu", "m", "su"}
	alphabet := []uint16{'a', 'b', 'A', ' ', '1', 0xE9, 0xC9, 0x3C3, 0x3A3, 0x212A, 'k', 0xD83D, 0xDE00, 0xDE01, 0x4E00, '\n'}
	native, n := 0, 2000
	if testing.Short() {
		n = 200
	}
	atoms := []string{"é", "[éa]", "[^é]", `\w`, `\p{L}`, "😀", `\uD83D`, "σ", ".", `\b`}
	for i := 0; i < n; i++ {
		p := randomPattern(r, 1+r.Intn(3))
		if r.Intn(2) == 0 {
			p += atoms[r.Intn(len(atoms))]
		}
		flags := flagSets[r.Intn(len(flagSets))]
		plain, nat, ok := compileBoth(t, p, flags)
		if !ok {
			continue
		}
		for j := 0; j < 8; j++ {
			u := make([]uint16, r.Intn(16))
			for k := range u {
				u[k] = alphabet[r.Intn(len(alphabet))]
			}
			sameOutcomeUnits(t, p, flags, u, r.Intn(len(u)+1), plain, nat)
		}
		if nat.HasNativeUTF16() {
			native++
		}
	}
	t.Logf("%d of %d random patterns ran natively over UTF-16", native, n)
}

// Lone surrogates: native code reads a pair of surrogates as one character
// under the unicode flag and a lone one as a character of its own, and
// without the flag every unit alone, as the matcher does -- over every
// subject of up to four units of a, high and low surrogates, from every
// start, the middle of a pair included.
func TestNativeLoneSurrogates(t *testing.T) {
	patterns := []struct{ pattern, flags string }{
		{`.`, ""}, {`.`, "u"}, {`^.$`, "u"}, {`^..$`, "u"}, {`^.+$`, "u"}, {`.+?$`, "u"}, {`(.)\1`, "u"}, {`(.)\1`, ""},
		{`[^a]`, "u"}, {`[^a]+`, "u"}, {`[^a]*a`, "u"}, {`[^\uDE00]`, "u"}, {`[^\uD83D]+`, "u"},
		{`\uD83D`, ""}, {`\uD83D`, "u"}, {`\uDE00`, ""}, {`\uDE00`, "u"}, {`😀`, ""}, {`😀`, "u"},
		{`[\uD800-\uDBFF]`, ""}, {`[\uD800-\uDBFF]`, "u"}, {`[\uDC00-\uDFFF]+`, "u"}, {`[\uD800-\uDFFF]`, "u"},
		{`\p{Cs}`, "u"}, {`\P{Cs}+`, "u"}, {`[\u{10000}-\u{10FFFF}]`, "u"}, {`[\u{1F600}]`, "u"}, {`😀`, "u"}, {`😀`, ""},
		{`(?:\uD83D|\uDE00)+`, "u"}, {`\uD83D*?\uDE00`, "u"}, {`[^a]*?a`, "u"}, {`a.`, "u"}, {`.a`, "u"},
		{`\b.`, "u"}, {`.$`, "mu"}, {`^.`, "mu"}, {`[^a]`, "iu"}, {`.`, "iu"}, {`\W`, "iu"}, {`.`, "y"}, {`.`, "uy"},
	}
	alphabet := []uint16{'a', 0xD83D, 0xDE00, 0xDBFF, 0xDC00}
	var subjects [][]uint16
	var grow func(u []uint16)
	grow = func(u []uint16) {
		subjects = append(subjects, slices.Clone(u))
		if len(u) == 4 {
			return
		}
		for _, c := range alphabet {
			grow(append(u, c))
		}
	}
	grow(nil)
	for _, p := range patterns {
		plain, nat, ok := compileBoth(t, p.pattern, p.flags)
		if !ok {
			t.Fatalf("/%s/%s does not compile", p.pattern, p.flags)
		}
		for _, u := range subjects {
			for start := 0; start <= len(u); start++ {
				sameOutcomeUnits(t, p.pattern, p.flags, u, start, plain, nat)
			}
		}
		if !nat.HasNativeUTF16() {
			t.Errorf("/%s/%s: no native code over UTF-16", p.pattern, p.flags)
		}
	}

	// What the standard says, as V8 and C QuickJS answer -- but for the last,
	// where Node 26.12 misses the match (/[^a]$/u.exec("😀") is null there,
	// though /^[^a]$/u and /[^a]$/v match), which C QuickJS finds.
	for _, tc := range []struct {
		pattern, flags string
		subject        []uint16
		want           []int
	}{
		{`^.$`, "u", []uint16{0xD83D}, []int{0, 1}},
		{`^.$`, "u", []uint16{0xD83D, 0xDE00}, []int{0, 2}},
		{`^.$`, "", []uint16{0xD83D, 0xDE00}, nil},
		{`\uD83D`, "u", []uint16{0xD83D, 0xDE00}, nil},
		{`\uD83D`, "", []uint16{0xD83D, 0xDE00}, []int{0, 1}},
		{`\uDE00`, "u", []uint16{0xD83D, 0xDE00}, nil},
		{`\uDE00`, "u", []uint16{0xDE00, 0xD83D}, []int{0, 1}},
		{`.`, "u", []uint16{0xDE00, 0xD83D}, []int{0, 1}},
		{`.+`, "u", []uint16{0xD83D, 0xD83D, 0xDE00}, []int{0, 3}},
		{`[\uD800-\uDBFF]`, "u", []uint16{0xD83D, 0xDE00}, nil},
		{`[\uD800-\uDBFF]`, "u", []uint16{0xD83D, 'a'}, []int{0, 1}},
		{`\p{Cs}`, "u", []uint16{'a', 0xDE00}, []int{1, 2}},
		{`(.)\1`, "u", []uint16{0xD83D, 0xD83D}, []int{0, 2, 0, 1}},
		{`[^a]$`, "u", []uint16{0xD83D, 0xDE00}, []int{0, 2}},
	} {
		_, nat, _ := compileBoth(t, tc.pattern, tc.flags)
		searchUTF16(nat, tc.subject, 0, nil)
		got := searchUTF16(nat, tc.subject, 0, nil)
		if !nat.HasNativeUTF16() || !slices.Equal(got.caps, tc.want) || got.err != nil {
			t.Errorf("/%s/%s on %x: %v %v (native %v), want %v", tc.pattern, tc.flags, tc.subject, got.caps, got.err, nat.HasNativeUTF16(), tc.want)
		}
	}
}

// The search native code makes around its attempts is the matcher's:
// sticky and anchored patterns try one position, the unicode flag advances
// over a pair of surrogates whole, the units no match begins with are
// passed over -- one unit or either of two a word at a time, others a unit
// at a time, past ASCII too -- positions out of reach of the required
// literal are not tried, the literal looked for again past where it was,
// and empty matches are found at every position, the end included; over
// subjects long enough for a word's scan and its tail, from every start,
// with the same captures, errors and steps.
func TestNativeSearch(t *testing.T) {
	type kind uint8
	const (
		sole kind = 1 << iota
		pair
		class
		noFirst
		withLit
		anchored
	)
	patterns := []struct {
		pattern, flags string
		kind           kind
	}{
		{`x\d`, "", sole}, {`x(\d)?`, "y", sole}, {`a\w*\.js`, "", sole}, {`[xy]\d`, "", pair}, {`n(e)?`, "i", pair},
		{`[a-f]\d`, "", class}, {`[a-f]\d`, "y", class}, {`\s+-->`, "", class}, {`[éa]b`, "", sole}, {`[éa]b`, "u", sole},
		{`[a😀]x`, "u", sole}, {`[^a]x`, "u", noFirst}, {`\uDE00`, "u", class}, {`(?:)`, "", noFirst}, {`x*`, "", noFirst},
		{`\b`, "", noFirst}, {`(a)|b*`, "", noFirst}, {`$`, "", noFirst}, {`.?`, "u", noFirst},
		// No unit can begin a match.
		{`[]a`, "", class}, {`[^\s\S]ß`, "v", class}, {`[]a`, "y", class},
		{`\d{1,3}px`, "", class | withLit}, {`[ab]?xyz`, "", class | withLit}, {`(\d\d)-(\d\d)-abc`, "", class | withLit},
		{`(\w{1,5})@example`, "", class | withLit}, {`.{0,3}ab(c)?`, "", noFirst | withLit},
		{`^ab`, "", sole | withLit | anchored}, {`^(?:a|b)c`, "", pair | anchored}, {`^.*x`, "", noFirst | anchored},
	}
	var subjects []string
	for _, n := range []int{0, 1, 7, 8, 9, 15, 16, 17, 33} {
		for _, at := range []int{-1, 0, n / 2, n - 1} {
			b := []byte(strings.Repeat("qwertyuiop", 4)[:n])
			if at >= 0 && at < n {
				copy(b[at:], "x1")
			}
			subjects = append(subjects, string(b))
		}
	}
	subjects = append(subjects,
		"zz x y1 x2", "nNnNe NE", "fed 9a 3f2", "a -->\t-->", "ébé ab", "😀x a😀x", "12px 1234px 99px",
		"axyz bxyz xyz", "12-34-abd 56-78-abc", "bob@example joe@exampl", "abab abcab", "ab", "cab", "acbc", "aaax",
		"x\n-->", "a.js ab.j abc.js", "1px2px3px", "x9x9x9x9x9x9x9x9x9x",
		// The units passed over reach past where the literal was found.
		"a px 5 6 7 99px", "12-34-abc 5 6 77-88-abc", "q xyz a b axyz", "ab x x x x x abc")
	units := [][]uint16{
		{0xD83D, 0xDE00, 'x', 'a', 0xD83D, 0xDE00, 'x'}, {'a', 0xDE00, 0xD83D, 0xDE00}, {0xE9, 'b', 0x4E00, 'a', 'b'},
		{0x4E00, 0x4E01, 0x4E02, 0x4E03, 0x4E04, 0x4E05, 0x4E06, 0x4E07, 'x', '1'}, {0xFFFF, 0x8000, 'x', '2', 0x8078, 'x', '3'},
	}
	for _, p := range patterns {
		plain, nat, ok := compileBoth(t, p.pattern, p.flags)
		if !ok {
			t.Fatalf("/%s/%s does not compile", p.pattern, p.flags)
		}
		f, prog := plain.prog.first, plain.prog
		got := kind(0)
		switch {
		case f == nil:
			got = noFirst
		case f.sole:
			got = sole
		case f.pair:
			got = pair
		default:
			got = class
		}
		if prog.lit != nil {
			got |= withLit
		}
		if prog.anchored {
			got |= anchored
		}
		if got != p.kind || prog.litOnly != nil {
			t.Fatalf("/%s/%s is of kind %b, not %b (only a literal: %v)", p.pattern, p.flags, got, p.kind, prog.litOnly != nil)
		}
		for _, s := range subjects {
			for start := 0; start <= len(s); start++ {
				sameOutcome(t, p.pattern, p.flags, s, start, plain, nat)
			}
		}
		for _, u := range units {
			for start := 0; start <= len(u); start++ {
				sameOutcomeUnits(t, p.pattern, p.flags, u, start, plain, nat)
			}
		}
		if !nat.HasNative() || !nat.HasNativeUTF16() {
			t.Errorf("/%s/%s: native code over bytes %v, over UTF-16 %v", p.pattern, p.flags, nat.HasNative(), nat.HasNativeUTF16())
		}
	}
}

// A search's step budget and its check run across its attempts: they stop
// it at an attempt past the first, and the stack grows in one -- with the
// matcher's steps, and the matcher's result once it goes on.
func TestNativeSearchStopsAndGrows(t *testing.T) {
	// Each run of a's has its attempts fail after millions of steps, so
	// that the budget runs out in the fourth or the fifth.
	s := strings.Repeat(strings.Repeat("a", 22)+"c", 5)
	plain, nat, _ := compileBoth(t, `(a+)+b`, "")
	for _, start := range []int{0, 3} {
		want, got := searchASCII(plain, s, start, nil), searchASCII(nat, s, start, nil)
		if !errors.Is(want.err, ErrComplexity) {
			t.Fatalf("the matcher: %v in %d steps, want ErrComplexity", want.err, want.steps)
		}
		sameResult(t, "bytes", `(a+)+b`, "", s, start, got, want)
		sameOutcomeUnits(t, `(a+)+b`, "", wtf8ToUnits(s), start, plain, nat)
	}
	// The check is asked at the matcher's steps from attempt to attempt.
	stop := errors.New("stop")
	s = strings.Repeat("aaaaaaaaaaaaac", 40)
	for _, after := range []int{2, 7, 30} {
		checker := func() func() error {
			n := 0
			return func() error {
				if n++; n == after {
					return stop
				}
				return nil
			}
		}
		want := searchASCII(plain, s, 0, checker())
		got := searchASCII(nat, s, 0, checker())
		if !errors.Is(want.err, stop) || !errors.Is(got.err, stop) || got.steps != want.steps {
			t.Fatalf("stopping at check %d: native %v in %d steps, matcher %v in %d steps", after, got.err, got.steps, want.err, want.steps)
		}
	}
	// The stack grows in an attempt past the first, which then fails: the
	// search goes on from the position under it.
	for _, p := range []string{`(a|b)*c`, `(?:(a)|b)*?c`} {
		plain, nat, _ := compileBoth(t, p, "")
		s := strings.Repeat("ab", 40) + "x" + strings.Repeat("ab", 750) + "x" + "abc"
		for _, start := range []int{0, 81} {
			sameOutcome(t, p, "", s, start, plain, nat)
			if got := searchASCII(nat, s, start, nil); got.stack <= 4*maxLentFrames || got.caps == nil {
				t.Errorf("/%s/ from %d: %v, the stack %d words", p, start, got.caps, got.stack)
			}
		}
	}
}

// A match through the entries the engine calls -- exec and execASCIILent,
// which hand a pattern with native code to it with no more of the matcher
// than the code uses -- is the matcher's: its captures and errors, sticky
// and anchored and from every start, its budget its own each time, its
// check asked, and a lent matcher whose stack the match grew no longer
// lent.
func TestNativeExec(t *testing.T) {
	patterns := []struct{ pattern, flags string }{
		{`x(\d)?`, ""}, {`[xy]\d`, "y"}, {`^ab`, ""}, {`^ab`, "m"}, {`\d{1,3}px`, ""}, {`[a😀]x`, "u"}, {`(a)|b*`, ""},
		{`(?:)`, "u"}, {`[]a`, ""}, {`(\w+)@(\w+)\.com`, "i"}, {`n(e)?`, "i"},
	}
	subjects := []string{"", "x1 y2", "abab", "12px 1234px", "😀x a😀x", "cab", "bob@example.com", "nNnNe NE", "ab\nab"}
	for _, p := range patterns {
		plain, nat, _ := compileBoth(t, p.pattern, p.flags)
		for _, s := range subjects {
			units := wtf8ToUnits(s)
			for start := 0; start <= len(units)+1; start++ {
				want, werr := plain.MatchCheckedInto(nil, units, start, nil)
				got, gerr := nat.MatchCheckedInto(nil, units, start, nil)
				if !slices.Equal(got, want) || gerr != werr {
					t.Fatalf("/%s/%s on %q from %d over UTF-16: %v %v, want %v %v", p.pattern, p.flags, s, start, got, gerr, want, werr)
				}
				want, _ = plain.SearchCheckedInto(nil, units, start, nil)
				got, _ = nat.SearchCheckedInto(nil, units, start, nil)
				if !slices.Equal(got, want) {
					t.Fatalf("/%s/%s on %q from %d, searched over UTF-16: %v, want %v", p.pattern, p.flags, s, start, got, want)
				}
				if !isASCII(s) {
					continue
				}
				want, _ = plain.MatchASCIICheckedInto(nil, s, start, nil)
				got, _ = nat.MatchASCIICheckedInto(nil, s, start, nil)
				if !slices.Equal(got, want) {
					t.Fatalf("/%s/%s on %q from %d over bytes: %v, want %v", p.pattern, p.flags, s, start, got, want)
				}
				want, _ = plain.SearchASCIICheckedInto(nil, s, start, nil)
				got, _ = nat.SearchASCIICheckedInto(nil, s, start, nil)
				if !slices.Equal(got, want) {
					t.Fatalf("/%s/%s on %q from %d, searched over bytes: %v, want %v", p.pattern, p.flags, s, start, got, want)
				}
			}
		}
		if !nat.HasNative() || !nat.HasNativeUTF16() {
			t.Errorf("/%s/%s: native code over bytes %v, over UTF-16 %v", p.pattern, p.flags, nat.HasNative(), nat.HasNativeUTF16())
		}
	}

	// Each match has a budget of its own: a hundred of some million steps
	// each spend none of the next's.
	_, nat, _ := compileBoth(t, `(a+)+b`, "")
	s := strings.Repeat("a", 18) + "c"
	for range 100 {
		if got, err := nat.MatchASCIICheckedInto(nil, s, 0, nil); got != nil || err != nil {
			t.Fatalf("over bytes: %v %v, want no match", got, err)
		}
		if got, err := nat.MatchCheckedInto(nil, wtf8ToUnits(s), 0, nil); got != nil || err != nil {
			t.Fatalf("over UTF-16: %v %v, want no match", got, err)
		}
	}
	// The check is asked.
	stop := errors.New("stop")
	check := func() error { return stop }
	if _, err := nat.MatchASCIICheckedInto(nil, s, 0, check); err != stop {
		t.Fatalf("over bytes with a check: %v, want the check's error", err)
	}
	if _, err := nat.MatchCheckedInto(nil, wtf8ToUnits(s), 0, check); err != stop {
		t.Fatalf("over UTF-16 with a check: %v, want the check's error", err)
	}

	// A match that grows the code's stack past what a lent matcher keeps
	// has the matcher the pattern's own from then on.
	for _, ascii := range []bool{true, false} {
		plain, nat, _ := compileBoth(t, `(a|b)*c`, "")
		s := "abc"
		match := func(re *Regexp) []int {
			if ascii {
				m, _ := re.MatchASCIICheckedInto(nil, s, 0, nil)
				return m
			}
			m, _ := re.MatchCheckedInto(nil, wtf8ToUnits(s), 0, nil)
			return m
		}
		match(nat)
		match(nat)
		if nat.lent == nil || nat.scratch != nil {
			t.Fatalf("ascii %v: lent %v, scratch %v before the stack grows", ascii, nat.lent != nil, nat.scratch != nil)
		}
		s = strings.Repeat("ab", 1500) + "c"
		want, got := match(plain), match(nat)
		if !slices.Equal(got, want) || got == nil {
			t.Fatalf("ascii %v: %v, want %v", ascii, got, want)
		}
		if nat.lent != nil || nat.scratch == nil || !largeMatcher(nat.scratch) {
			t.Fatalf("ascii %v: lent %v, scratch %v once the stack grew", ascii, nat.lent != nil, nat.scratch != nil)
		}
	}
}

// longPattern is n alternatives, each a literal, a class of three ranges,
// which the code tests with a table of its own, and a class of wide
// characters, which it tests with a two-level table: arm64 code of over
// a megabyte for n of 1,500, its ADRs of tables and of resume points past
// their reach.
func longPattern(n int) string {
	var b strings.Builder
	for i := range n {
		if i > 0 {
			b.WriteByte('|')
		}
		fmt.Fprintf(&b, `(x%d[%c%c%c-%c]+[\u%04x-\u%04x]?y)`, i, 'a'+i%20, 'A'+i%23, '0'+i%5, '0'+i%5+3, 0x400+i%200, 0x500+i%97)
	}
	return b.String()
}

// Code past arm64's ADR reach assembles -- its resume points' addresses
// through veneers, its tables placed in reach -- and matches what the
// matcher matches.
func TestNativeLongCode(t *testing.T) {
	for _, flags := range []string{"", "i"} {
		// Folding takes more instructions, of which a program has at most
		// 16,384.
		n := 1500
		if flags == "i" {
			n = 1200
		}
		pattern := longPattern(n)
		re, err := Compile(pattern, flags)
		if err != nil {
			t.Fatal(err)
		}
		for _, wide := range []bool{false, true} {
			for _, arch := range []string{"arm64", "amd64"} {
				p, ok := genNative(arch, re.prog, 2*(re.groupCount+1), wide, false)
				if !ok || len(p.bytes) < 1<<20 {
					t.Fatalf("/%s on %s (wide %v): %v, %d bytes", flags, arch, wide, ok, len(p.bytes))
				}
			}
		}
		plain, nat, _ := compileBoth(t, pattern, flags)
		subjects := []string{"x0aAy", "x0a0\u0400y", "..x1199t4Dy", "x1199ty", "x1199T4d\u04d0Y", "x1199t4D\u04d0y", "x700aK2\u0470y x750", "x9" + strings.Repeat("j", 40)}
		for _, s := range subjects {
			for start := range 3 {
				sameOutcome(t, pattern, flags, s, start, plain, nat)
			}
		}
		if !nat.HasNative() || !nat.HasNativeUTF16() {
			t.Fatalf("/%s: native code over bytes %v, over UTF-16 %v", flags, nat.HasNative(), nat.HasNativeUTF16())
		}
		// The 1,200th alternative's group, past every pool.
		got, _ := nat.SearchCheckedInto(nil, wtf8ToUnits("..x1199t4D\u04d0y"), 0, nil)
		if len(got) != 2+2*n || got[0] != 2 || got[1] != 12 || got[2*1200] != 2 || got[2*1200+1] != 12 {
			t.Fatalf("/%s: %v", flags, got)
		}
	}
}

// Every class -- with points past the BMP, without, negated, folding case
// there -- in every loop, greedy, lazy and entered again by backtracking,
// answers as the matcher does on every subject of up to four units of a
// letter, a pair's halves in both cases of a Deseret letter, and a second
// half of no case: halves alone before a letter, before another half and at
// the end, and pairs.
func TestNativePastBMPClasses(t *testing.T) {
	t.Parallel()
	var subjects [][]uint16
	level := [][]uint16{nil}
	for range 5 {
		subjects = append(subjects, level...)
		var next [][]uint16
		for _, u := range level {
			for _, c := range []uint16{'a', 0xD801, 0xDC00, 0xDC28, 0xDFFF} {
				next = append(next, append(slices.Clone(u), c))
			}
		}
		level = next
	}
	classes := []string{
		`.`, `[a-z]`, `[^a-z]`, `[\u{10400}]`, `[^\u{10400}]`, `[a\u{10400}-\u{10427}]`, `[^a\u{10400}-\u{10427}]`,
		`[\u{107FF}\uD801]`, `[^\uDC00\u{10428}]`, `\p{L}`, `\P{L}`,
	}
	loops := []string{`C`, `^C$`, `C+`, `C+$`, `C+?$`, `^C*?a`, `C+a`, `(C+)(C)$`, `(C+?)(C+)$`, `^(?:C|a)+$`, `C{2,3}`, `(C)\1`}
	for _, class := range classes {
		for _, flags := range []string{"u", "iu"} {
			for _, loop := range loops {
				pattern := strings.ReplaceAll(loop, "C", class)
				plain, nat, ok := compileBoth(t, pattern, flags)
				if !ok {
					t.Fatalf("/%s/%s does not compile", pattern, flags)
				}
				for _, u := range subjects {
					for start := range len(u) + 1 {
						sameOutcomeUnits(t, pattern, flags, u, start, plain, nat)
					}
				}
				if !nat.HasNativeUTF16() && !(flags == "iu" && strings.Contains(loop, `\1`)) {
					t.Errorf("/%s/%s: no native code over UTF-16", pattern, flags)
				}
			}
		}
	}
	for _, tc := range []struct {
		pattern, flags string
		subject        []uint16
		want           []int
	}{
		{`[\u{10400}]+`, "u", []uint16{'a', 0xD801, 0xDC00, 0xD801, 0xDC28}, []int{1, 3}},
		{`[\u{10400}]+`, "iu", []uint16{'a', 0xD801, 0xDC00, 0xD801, 0xDC28}, []int{1, 5}},
		{`[^\u{10400}]+`, "u", []uint16{0xD801, 0xDC00, 0xD801, 0xD801, 0xDC28}, []int{2, 5}},
		{`^(.+)(.)$`, "u", []uint16{0xD801, 0xDC00, 0xD801}, []int{0, 3, 0, 2, 2, 3}},
		{`^(.+)(.)$`, "u", []uint16{0xD801, 0xD801, 0xDC00}, []int{0, 3, 0, 1, 1, 3}},
	} {
		_, nat, _ := compileBoth(t, tc.pattern, tc.flags)
		searchUTF16(nat, tc.subject, 0, nil)
		got := searchUTF16(nat, tc.subject, 0, nil)
		if !nat.HasNativeUTF16() || !slices.Equal(got.caps, tc.want) || got.err != nil {
			t.Errorf("/%s/%s on %x: %v %v (native %v), want %v", tc.pattern, tc.flags, tc.subject, got.caps, got.err, nat.HasNativeUTF16(), tc.want)
		}
	}
}

// longUnicodePattern is longPattern with the class a supplementary one:
// each alternative reads a character that may be a pair, and tests one past
// the BMP, out of line, behind the code of every alternative.
func longUnicodePattern(n int) string {
	var b strings.Builder
	for i := range n {
		if i > 0 {
			b.WriteByte('|')
		}
		fmt.Fprintf(&b, `(x%d[%c%c%c-%c]+[\u{%x}-\u{%x}\u{%x}]?y)`, i, 'a'+i%20, 'A'+i%23, '0'+i%5, '0'+i%5+3, 0x10400+i%200, 0x10500+i%97, 0x1F600+i%64)
	}
	return b.String()
}

// The out-of-line code for pairs of the first alternatives is over a
// megabyte away, past the reach of arm64's conditional branches, and is
// entered and left there as the matcher has it.
func TestNativeLongUnicodeCode(t *testing.T) {
	t.Parallel()
	const n = 1638 // 16,381 of the 16,384 instructions native code takes
	pattern := longUnicodePattern(n)
	re, err := Compile(pattern, "u")
	if err != nil {
		t.Fatal(err)
	}
	for _, arch := range []string{"arm64", "amd64"} {
		p, ok := genNative(arch, re.prog, 2*(re.groupCount+1), true, true)
		if !ok || p.text < 5<<18 {
			t.Fatalf("on %s: %v, %d bytes of code", arch, ok, p.text)
		}
	}
	plain, nat, _ := compileBoth(t, pattern, "u")
	subjects := []string{
		"x0a0\U00010400y", "x0a0\U0001F600y", "x0a0\U00010600y", "x0a0\U00010400",
		"x700aK2\U00010500y x750", "..x1637r4\U00010425y", "x1637r4\U0001F625y", "x1637r4\U00010425",
		"x0a0\xed\xa0\x81y", "x0a0\xed\xb0\x80y", "x0a0\xed\xa0\x81", "x1637r4\xed\xa0\x81\xed\xa0\x81y",
	}
	for _, s := range subjects {
		for start := range 3 {
			sameOutcome(t, pattern, "u", s, start, plain, nat)
		}
	}
	if !nat.HasNativeUTF16() {
		t.Fatal("no native code over UTF-16")
	}
	for _, c := range []struct {
		subject string
		group   int
		end     int
	}{{"..x0a0\U00010400y", 1, 9}, {"..x1637r4\U00010425y", n, 12}} {
		got, _ := nat.SearchCheckedInto(nil, wtf8ToUnits(c.subject), 0, nil)
		if len(got) != 2+2*n || got[0] != 2 || got[1] != c.end || got[2*c.group] != 2 || got[2*c.group+1] != c.end {
			t.Fatalf("%q: %v", c.subject, got)
		}
	}
}

// With no choices or groups, only the attempt's failure address is on
// the stack. Its start is a unit index, including after a failed attempt
// starting on a supplementary character.
func TestNativeWholeMatchBounds(t *testing.T) {
	t.Parallel()
	_, re, ok := compileBoth(t, `.[23]`, "u")
	if !ok {
		t.Fatal("compile")
	}
	re.nativeTick(true)
	m := re.newMatcher()
	m.ready(re.prog, nil)
	m.input = input{units: wtf8ToUnits("🙂1😀2"), unicode: true}
	got, err := m.search(re, nil, 0, false)
	if err != nil || !slices.Equal(got, []int{3, 6}) {
		t.Fatalf("search: %v, %v", got, err)
	}
	if m.native == nil || m.native.ctx.top != 8 {
		t.Fatal("expected one word on the native backtracking stack")
	}
}
