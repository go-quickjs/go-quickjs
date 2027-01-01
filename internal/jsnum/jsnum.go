// Package jsnum implements ECMAScript number parsing and formatting.
//
// JavaScript's number-to-string algorithm is the "shortest round-trippable
// decimal" rule, which Go's strconv already implements with 'g' and precision
// -1. The differences that remain are in presentation: JavaScript switches to
// exponential notation at different thresholds than Go, spells the exponent
// without zero padding, and has its own rules for negative zero and infinity.
// This package encodes those differences so the rest of the engine can treat
// number formatting as a solved problem.
package jsnum

import (
	"encoding/binary"
	"math"
	"math/bits"
	"strconv"
	"strings"
)

// AppendFloat appends what FormatFloat would return.
//
// An integer below 2^53 is written digit by digit, which is what a serializer
// meets most: the great majority of the numbers in JSON text are small
// integers, and formatting one that way costs no string at all.
//
// The bound is where integers stop being exactly representable. Above it a
// double stands for a range of integers, and what must be printed is the
// shortest decimal that reads back as the same double rather than the exact
// value -- the two differ, so anything that large uses the shortest
// representation, with JavaScript's fixed/exponential thresholds.
func AppendFloat(dst []byte, v float64) []byte {
	if v == 0 {
		// Negative zero included, which prints as "0".
		return append(dst, '0')
	}
	const maxExactInt = 1 << 53
	if v > -maxExactInt && v < maxExactInt {
		if i := int64(v); float64(i) == v {
			// One or two digits, the integers serialized most, are
			// appended as they are.
			if uint64(i) < 100 {
				if i < 10 {
					return append(dst, byte('0'+i))
				}
				return append(dst, digitPairs[2*i], digitPairs[2*i+1])
			}
			return appendInt(dst, i)
		}
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return append(dst, FormatFloat(v)...)
	}
	if a := math.Abs(v); a >= 1e-6 && a < 1e21 {
		return appendDecimal(dst, v, a)
	}
	// strconv writes the same shortest digits, but pads an exponent below
	// ten with a zero. JavaScript's exponential form has no such padding.
	start := len(dst)
	dst = strconv.AppendFloat(dst, v, 'e', -1, 64)
	for i := len(dst) - 1; i >= start; i-- {
		if dst[i] == 'e' {
			if dst[i+2] == '0' {
				copy(dst[i+2:], dst[i+3:])
				dst = dst[:len(dst)-1]
			}
			break
		}
	}
	return dst
}

// FormatFloat renders v using the ECMAScript Number::toString algorithm in
// base 10.
func FormatFloat(v float64) string {
	switch {
	case math.IsNaN(v):
		return "NaN"
	case v == 0:
		// Negative zero stringifies as "0", unlike strconv's "-0".
		return "0"
	case math.IsInf(v, 1):
		return "Infinity"
	case math.IsInf(v, -1):
		return "-Infinity"
	}
	if i := int64(v); float64(i) == v && v > -1<<53 && v < 1<<53 {
		// An integer below 2^53 is its own shortest representation, and
		// printing it as one is much quicker than finding that out.
		return strconv.FormatInt(i, 10)
	}
	if v == math.Trunc(v) && math.Abs(v) < 1e21 {
		// Integral values below 1e21 always print without a decimal point or
		// exponent, which strconv's 'f' gives us directly.
		return strconv.FormatFloat(v, 'f', -1, 64)
	}

	// Decide between fixed and exponential using the decimal exponent, which we
	// recover from the shortest representation rather than via log10 (log10 is
	// inexact near powers of ten and would misclassify values like 1e21).
	mant, exp := shortest(v)
	// n is the position of the decimal point relative to the digit string: the
	// spec's `n` in "s * 10^(n-k)".
	n := exp + len(mant)
	neg := ""
	if v < 0 {
		neg = "-"
	}
	k := len(mant)

	switch {
	case k <= n && n <= 21:
		// Integer with trailing zeros.
		return neg + mant + strings.Repeat("0", n-k)
	case 0 < n && n <= 21:
		return neg + mant[:n] + "." + mant[n:]
	case -6 < n && n <= 0:
		return neg + "0." + strings.Repeat("0", -n) + mant
	}
	// Exponential notation.
	e := n - 1
	sign := "+"
	if e < 0 {
		sign = "-"
		e = -e
	}
	if k == 1 {
		return neg + mant + "e" + sign + strconv.Itoa(e)
	}
	return neg + mant[:1] + "." + mant[1:] + "e" + sign + strconv.Itoa(e)
}

// shortest returns the shortest decimal digit string that round-trips to v,
// along with the base-10 exponent such that v = 0.digits * 10^(exp+len(digits)).
func shortest(v float64) (digits string, exp int) {
	s := strconv.FormatFloat(math.Abs(v), 'e', -1, 64)
	// s has the form "d.dddde±dd".
	epos := strings.IndexByte(s, 'e')
	mant := s[:epos]
	exp, _ = strconv.Atoi(s[epos+1:])
	mant = strings.Replace(mant, ".", "", 1)
	// Strip trailing zeros; strconv already does this, but be defensive so the
	// digit count used for placement is always minimal.
	mant = strings.TrimRight(mant, "0")
	if mant == "" {
		mant = "0"
	}
	// Convert "leading digit before the point" form to "all digits after the
	// point" form: 1.5e3 -> digits "15", exp 2.
	return mant, exp - len(mant) + 1
}

// FormatRadix renders v in the given radix (2..36), as Number.prototype.toString
// does for a non-10 radix: V8's DoubleToRadixCString, as Node writes it. The
// fraction's digits stop where they no longer tell v from its neighbours --
// half the distance to the next double, scaled by the radix with each digit
// -- the last rounded half to even and carried back; the integer's digits
// past a double's 53 bits are zeros. Every digit of the binary fraction, as
// this had written, made 0.1 in base 3 a thousand digits long, where every
// engine writes 34; and an integer past 2**53 came out exact, where V8
// writes 1e21 in base 36 as 5v1j4f4ds7c000.
func FormatRadix(v float64, radix int) string {
	if radix == 10 {
		return FormatFloat(v)
	}
	// No radix is 0: the layout lock's pad is kept in the binary, never
	// called (internal/cmd/layoutpad's keptBy).
	if radix == 0 {
		layoutPadXF()
	}
	switch {
	case math.IsNaN(v):
		return "NaN"
	case math.IsInf(v, 1):
		return "Infinity"
	case math.IsInf(v, -1):
		return "-Infinity"
	case v == 0:
		return "0"
	}
	neg := v < 0
	v = math.Abs(v)
	r := float64(radix)

	integer := math.Floor(v)
	fraction := v - integer
	// Digits only to v's own precision: half the step to the next double.
	delta := max(0.5*(math.Nextafter(v, math.Inf(1))-v), math.SmallestNonzeroFloat64)
	var frac []byte
	if fraction >= delta {
		for {
			// Each product rounded before what follows it, which an arm64
			// build would otherwise fuse.
			fraction = float64(fraction * r)
			delta = float64(delta * r)
			digit := int(fraction)
			frac = append(frac, digitChar(digit))
			fraction -= float64(digit)
			// Rounded half to even, where the rest is past the precision.
			if (fraction > 0.5 || fraction == 0.5 && digit&1 != 0) && fraction+delta > 1 {
				// The carry, back through the digits written.
				for {
					if len(frac) == 0 {
						integer++
						break
					}
					last := frac[len(frac)-1]
					frac = frac[:len(frac)-1]
					if d := digitValue(last); d+1 < radix {
						frac = append(frac, digitChar(d+1))
						break
					}
				}
				break
			}
			if fraction < delta {
				break
			}
		}
	}

	// The integer's digits from the least, zeros for those past 53 bits.
	var digits []byte
	for integer/r >= 1<<53 {
		integer /= r
		digits = append(digits, '0')
	}
	for {
		rem := math.Mod(integer, r)
		digits = append(digits, digitChar(int(rem)))
		if integer = (integer - rem) / r; integer <= 0 {
			break
		}
	}
	var sb strings.Builder
	sb.Grow(len(digits) + len(frac) + 2)
	if neg {
		sb.WriteByte('-')
	}
	for i := len(digits) - 1; i >= 0; i-- {
		sb.WriteByte(digits[i])
	}
	if len(frac) != 0 {
		sb.WriteByte('.')
		sb.Write(frac)
	}
	return sb.String()
}

// digitValue is the value of a digit digitChar writes.
func digitValue(c byte) int {
	if c <= '9' {
		return int(c - '0')
	}
	return int(c-'a') + 10
}

func digitChar(d int) byte {
	if d < 10 {
		return byte('0' + d)
	}
	return byte('a' + d - 10)
}

// ParseFloatPrefix parses the longest prefix of s that forms a StrDecimalLiteral,
// as parseFloat does. It returns NaN if no prefix is numeric.
func ParseFloatPrefix(s string) float64 {
	s = TrimLeftSpace(s)
	end := decimalPrefixEnd(s)
	if end == 0 {
		// Infinity is accepted by parseFloat but not by strconv.
		return math.NaN()
	}
	f, err := ParseFloat(s[:end])
	if err != nil {
		// Overflow: ParseFloat reports ErrRange but still returns ±Inf, which
		// is what the spec wants.
		if ne, ok := err.(*strconv.NumError); ok && ne.Err == strconv.ErrRange {
			return f
		}
		return math.NaN()
	}
	return f
}

// decimalPrefixEnd returns the length of the longest numeric prefix of s,
// including the Infinity spelling.
func decimalPrefixEnd(s string) int {
	i := 0
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		i++
	}
	if strings.HasPrefix(s[i:], "Infinity") {
		return i + len("Infinity")
	}
	digitsStart := i
	i = digitsEnd(s, i)
	if i < len(s) && s[i] == '.' {
		i = digitsEnd(s, i+1)
	}
	if i == digitsStart || (i == digitsStart+1 && s[digitsStart] == '.') {
		return 0
	}
	// Only consume an exponent if it is well formed; otherwise the numeric
	// prefix ends before the 'e'.
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		j := i + 1
		if j < len(s) && (s[j] == '+' || s[j] == '-') {
			j++
		}
		if j < len(s) && isDigit(s[j]) {
			i = digitsEnd(s, j)
		}
	}
	return i
}

// ParseIntPrefix implements parseInt(s, radix).
func ParseIntPrefix(s string, radix int) float64 {
	s = TrimLeftSpace(s)
	neg := false
	if len(s) > 0 && (s[0] == '+' || s[0] == '-') {
		neg = s[0] == '-'
		s = s[1:]
	}
	// The 0x is taken off even with nothing after it, which leaves no
	// digits: parseInt("0x") is NaN.
	switch radix {
	case 0:
		if hasHexMark(s) {
			s, radix = s[2:], 16
		} else {
			radix = 10
		}
	case 16:
		// An explicit radix of 16 still permits the 0x prefix.
		if hasHexMark(s) {
			s = s[2:]
		}
	}
	if radix < 2 || radix > 36 {
		return math.NaN()
	}

	end := 0
	if radix == 10 {
		end = digitsEnd(s, 0)
	}
	for end < len(s) && digitVal(s[end]) < radix {
		end++
	}
	if end == 0 {
		return math.NaN()
	}
	s = s[:end]

	v := parseDigits(s, radix)
	if neg {
		return -v
	}
	return v
}

// parseDigits is the value of a string of digits in a radix, as V8 works it
// out: correctly rounded in radix 10 and in a power of two, where the
// standard asks for the exact value; and in any other radix by V8's own
// approximation, which the standard allows and which a script can see.
func parseDigits(s string, radix int) float64 {
	// Values that fit in an int64 are exact, and the conversion rounds once.
	// None has more than 64 digits, and a longer string is not given to
	// ParseInt, whose error would copy it.
	if len(s) <= 64 {
		if v, err := strconv.ParseInt(s, radix, 64); err == nil {
			return float64(v)
		}
	}
	switch radix {
	case 10:
		f, _ := ParseFloat(s)
		return f
	case 2, 4, 8, 16, 32:
		return parsePow2(s, bits.TrailingZeros(uint(radix)))
	}
	// V8 multiplies in chunks that keep the multiplier within 32 bits, and
	// folds each chunk into the double -- the chunks counted from the first
	// digit that is not a zero, which it skips first.
	s = strings.TrimLeft(s, "0")
	const maxMultiplier = 0xFFFFFFFF / 36
	var v float64
	for i := 0; i < len(s); {
		part, multiplier := uint32(0), uint32(1)
		for i < len(s) {
			m := multiplier * uint32(radix)
			if m > maxMultiplier {
				break
			}
			part = part*uint32(radix) + uint32(digitVal(s[i]))
			multiplier = m
			i++
		}
		// The product is rounded before the sum, as V8's is: an arm64 build
		// would otherwise fuse them.
		v = float64(v*float64(multiplier)) + float64(part)
	}
	return v
}

// parsePow2 is the correctly rounded value of digits in a radix of 2^k: the
// first 64 significant bits are kept, whether any after them are set is
// remembered, and the rounding to 53 is made once, to nearest, ties to even.
func parsePow2(s string, k int) float64 {
	var m uint64
	n, extra := 0, 0
	sticky := false
	for i := 0; i < len(s); i++ {
		d := uint64(digitVal(s[i]))
		for b := k - 1; b >= 0; b-- {
			bit := d >> uint(b) & 1
			switch {
			case n == 0 && bit == 0:
				// A leading zero.
			case n < 64:
				m = m<<1 | bit
				n++
			default:
				extra++
				sticky = sticky || bit == 1
			}
		}
	}
	if n <= 53 {
		return math.Ldexp(float64(m), extra)
	}
	shift := uint(n - 53)
	keep, rest := m>>shift, m&(1<<shift-1)
	half := uint64(1) << (shift - 1)
	// Past half, or half with anything set after it, rounds up; exactly
	// half rounds to the even one.
	if rest > half || rest == half && (sticky || keep&1 == 1) {
		keep++
	}
	return math.Ldexp(float64(keep), extra+int(shift))
}

// ToNumber implements the String-to-Number conversion used by the abstract
// ToNumber operation: the whole string must be numeric, and an empty or
// all-whitespace string is 0.
func ToNumber(s string) float64 {
	if f, ok := plainDecimal(s); ok {
		return f
	}
	t := TrimSpace(s)
	if t == "" {
		return 0
	}
	// A number as JSON writes one -- what nearly every string converted
	// is -- is a decimal literal of the same value, which ParseShort reads
	// in the one pass that checks it, where what follows looks the string
	// over for what strconv must not be given before strconv reads it.
	if f, end, ok := ParseShort(t, 0); ok && end == len(t) {
		return f
	}
	// Non-decimal integer literals are accepted here but not by parseFloat.
	if len(t) > 2 && t[0] == '0' {
		switch t[1] {
		case 'x', 'X':
			return parseRadixExact(t[2:], 16)
		case 'o', 'O':
			return parseRadixExact(t[2:], 8)
		case 'b', 'B':
			return parseRadixExact(t[2:], 2)
		}
	}
	switch t {
	case "Infinity", "+Infinity":
		return math.Inf(1)
	case "-Infinity":
		return math.Inf(-1)
	}
	// A literal of many digits is read in its shorter form (shortDecimal),
	// and anything else that long is not a number: what follows is for
	// what strconv reads that a literal is not.
	if len(t) > maxDecimalDigits {
		short, ok := shortDecimal(t)
		if !ok {
			return math.NaN()
		}
		t = short
	}
	// Reject anything strconv accepts but JavaScript does not: underscores,
	// "inf", "nan", and hex-float syntax.
	if strings.ContainsAny(t, "_pPxXnNiI") {
		return math.NaN()
	}
	f, err := strconv.ParseFloat(t, 64)
	if err != nil {
		if ne, ok := err.(*strconv.NumError); ok && ne.Err == strconv.ErrRange {
			return f
		}
		return math.NaN()
	}
	return f
}

// plainDecimal reads a short integer or fixed-point decimal. Its digits
// and the divisor are exact doubles, so the division rounds just once.
func plainDecimal(s string) (float64, bool) {
	t := s
	neg := len(t) > 0 && t[0] == '-'
	if neg {
		t = t[1:]
	}
	if len(t) == 0 || len(t) > 15 {
		return 0, false
	}
	canHavePoint := len(t) > 1
	var n int64
	for len(t) >= 4 {
		word := binary.LittleEndian.Uint32([]byte(t[:4]))
		// A decimal byte has high nibble 3, including after adding 6.
		if word&0xf0f0f0f0 != 0x30303030 || (word+0x06060606)&0xf0f0f0f0 != 0x30303030 {
			break
		}
		digits := word - 0x30303030
		pairs := (digits*10 + digits>>8) & 0x00ff00ff
		n = n*10000 + int64((pairs&255)*100+pairs>>16)
		t = t[4:]
	}
	for i := 0; i < len(t); i++ {
		c := t[i] - '0'
		if c > 9 {
			if t[i] == '.' && canHavePoint {
				return decimalFraction(n, t[i+1:], neg)
			}
			return 0, false
		}
		n = n*10 + int64(c)
	}
	f := float64(n)
	if neg {
		f = -f
	}
	return f, true
}

// decimalFraction finishes plainDecimal after the point. The whole
// part and fraction together have at most fourteen digits.
func decimalFraction(n int64, tail string, neg bool) (float64, bool) {
	for i := 0; i < len(tail); i++ {
		d := tail[i] - '0'
		if d > 9 {
			return 0, false
		}
		n = n*10 + int64(d)
	}
	f := float64(n) / exactPowers[len(tail)]
	if neg {
		f = -f
	}
	return f, true
}

// parseRadixExact converts a whole string of radix digits, returning NaN if any
// character is not a digit in that radix.
func parseRadixExact(s string, radix int) float64 {
	if s == "" {
		return math.NaN()
	}
	for i := 0; i < len(s); i++ {
		if digitVal(s[i]) >= radix {
			return math.NaN()
		}
	}
	// Once, correctly rounded: accumulating in a double rounded at every
	// digit past 2^53.
	return parseDigits(s, radix)
}

// hasHexMark reports whether s begins with 0x or 0X.
func hasHexMark(s string) bool {
	return len(s) >= 2 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X')
}

func digitVal(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'z':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'Z':
		return int(c-'A') + 10
	}
	return 99
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// whitespace is the set of code points ToNumber trims. It covers the ASCII
// space characters plus the Unicode space separators and the BOM. TrimSpace
// reads them from the bytes, and TestTrimSpace checks it against this.
const whitespace = " \t\n\v\f\r" +
	"\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007" +
	"\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000\ufeff"

// TrimSpace is s, WTF-8, without the WhiteSpace and LineTerminator code
// points at either end: whitespace's, what String.prototype.trim and
// ToNumber take off.
//
// It reads the bytes rather than asking strings.Trim, which for a set of
// characters past ASCII decodes each of s's and looks it up in the set's
// text: of " 12.5 ", 80% of what ToNumber took.
func TrimSpace(s string) string { return TrimRightSpace(TrimLeftSpace(s)) }

// TrimLeftSpace is TrimSpace at the start of s only.
func TrimLeftSpace(s string) string {
	i := 0
	for i < len(s) {
		if c := s[i]; c < 0x80 {
			if c != ' ' && c-'\t' > '\r'-'\t' {
				break
			}
			i++
			continue
		}
		n := spaceAt(s, i)
		if n == 0 {
			break
		}
		i += n
	}
	return s[i:]
}

// TrimRightSpace is TrimSpace at the end of s only.
func TrimRightSpace(s string) string {
	j := len(s)
	for j > 0 {
		if c := s[j-1]; c < 0x80 {
			if c != ' ' && c-'\t' > '\r'-'\t' {
				break
			}
			j--
			continue
		}
		// Every space past ASCII is two bytes, U+00A0, or three; the lead
		// byte of either is no continuation byte, so it begins the
		// character the end is in.
		switch {
		case j >= 2 && s[j-2] == 0xC2 && s[j-1] == 0xA0:
			j -= 2
			continue
		case j >= 3 && s[j-3]&0xF0 == 0xE0 && spaceAt(s, j-3) == 3:
			j -= 3
			continue
		}
		break
	}
	return s[:j]
}

// spaceAt is the length in bytes of the space past ASCII that s[i:] begins
// with, or 0 if it begins with none.
func spaceAt(s string, i int) int {
	switch c := s[i]; {
	case c == 0xC2:
		if i+1 < len(s) && s[i+1] == 0xA0 {
			return 2
		}
	case c&0xF0 == 0xE0:
		if i+2 >= len(s) || s[i+1]&0xC0 != 0x80 || s[i+2]&0xC0 != 0x80 {
			return 0
		}
		r := rune(c&0x0F)<<12 | rune(s[i+1]&0x3F)<<6 | rune(s[i+2]&0x3F)
		switch {
		case r == 0x1680, r >= 0x2000 && r <= 0x200A, r == 0x2028, r == 0x2029,
			r == 0x202F, r == 0x205F, r == 0x3000, r == 0xFEFF:
			return 3
		}
	}
	return 0
}

// ToInt32 implements the ToInt32 abstract operation.
func ToInt32(v float64) int32 {
	// Almost every operand lies within what an int64 holds, where Go's
	// conversion truncates toward zero and keeping the low 32 bits is the
	// reduction modulo 2^32. NaN fails both comparisons.
	if v > -(1<<63) && v < 1<<63 {
		return int32(int64(v))
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	// Truncate toward zero, then reduce modulo 2^32 into the signed range. The
	// uint32 conversion in Go is undefined for out-of-range floats, so the
	// modulo must happen in float64 first.
	return int32(uint32(int64(math.Mod(math.Trunc(v), 4294967296))))
}

// ToUint32 implements the ToUint32 abstract operation.
func ToUint32(v float64) uint32 { return uint32(ToInt32(v)) }

// ToInteger implements ToIntegerOrInfinity: truncation toward zero with NaN
// mapped to 0.
func ToInteger(v float64) float64 {
	if math.IsNaN(v) {
		return 0
	}
	return math.Trunc(v)
}
