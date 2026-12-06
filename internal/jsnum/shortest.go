package jsnum

import (
	"math"
	"math/bits"
)

// fixedDecimal implements Raffaello Giulietti's "The Schubfach way to
// render doubles" (https://fmt.dev/papers/Schubfach4.pdf) for
// 1e-6 <= x < 1e21. The result is an integer times
// a power of ten. The digit writer removes any trailing fractional zeros.
func fixedDecimal(x float64) (uint64, int) {
	// x = m * 2^q. In quarter units the rounding interval runs
	// from 4m-2 to 4m+2. At a binade boundary the predecessor
	// is half as far away. Ties belong to even significands.
	raw := math.Float64bits(x)
	q := int(raw>>52) - 1075
	m := raw&(1<<52-1) | 1<<52
	left := 4*m - 2
	// Scale the interval to width [1,10). These fixed-point
	// logs give floor(log10(width)) for -72 <= q <= 17.
	logWidth := q * 78913
	if m == 1<<52 {
		left++
		logWidth -= 32752 // -log10(3/4) in units of 2^-18
	}
	power := logWidth >> 18

	// The parser stores floor(10^-power normalized to 128 bits).
	// Round up to the next multiple of four for Schubfach's
	// strict 126-bit upper bound. The shift undoes the normalization.
	scale := shortPowers[-power-minShortPower]
	var carry uint64
	scale[0], carry = bits.Add64(scale[0]|3, 1, 0)
	scale[1] += carry
	shift := uint(q + 1 + (-power * 217706 >> 16))

	// Round the scaled endpoints inward to integers. The low
	// two bits distinguish an exact boundary from either side.
	open := m & 1
	first := (scaledQuarter(left<<shift, scale) + 3 + open) >> 2
	last := (scaledQuarter((4*m+2)<<shift, scale) - open) >> 2
	// At most one multiple of ten fits. If it does, it gives
	// the shortest form without having to scale the center.
	tens := last / 10
	if tens*10 >= first {
		return tens, power + 1
	}
	if first == last {
		return first, power
	}
	center := scaledQuarter(4*m<<shift, scale)
	// Add half a unit for an odd integer, just under half for
	// an even one, so an exact midpoint rounds to even.
	nearest := (center + 1 + (center>>2)&1) >> 2
	if nearest < first {
		return first, power
	}
	if nearest > last {
		return last, power
	}
	return nearest, power
}

// scaledQuarter takes the high word of a 192-bit product. Jam any
// significant remainder into its low bit (round to odd). The bottom
// 65 bits include the error in the power and are discarded.
func scaledQuarter(x uint64, scale [2]uint64) uint64 {
	upper, middle := bits.Mul64(x, scale[1])
	lower, _ := bits.Mul64(x, scale[0])
	middle, carry := bits.Add64(middle, lower, 0)
	upper += carry
	if middle >= 2 {
		upper |= 1
	}
	return upper
}

// appendFixed formats v where 1e-6 <= abs(v) < 1e21.
func appendFixed(dst []byte, v float64) []byte {
	// At most 17 significant digits, five leading fractional zeros,
	// the decimal point, an integer zero and a sign.
	var room [26]byte
	d, e := fixedDecimal(math.Abs(v))
	digits := IntDigits(room[:], int64(d))
	start := len(room) - len(digits)
	if e >= 0 {
		if v < 0 {
			start--
			room[start] = '-'
		}
		dst = append(dst, room[start:]...)
		return append(dst, "000000"[:e]...)
	}
	point := len(room) + e
	end := len(room)
	for end > point && room[end-1] == '0' {
		end--
	}
	if point <= start {
		for start > point {
			start--
			room[start] = '0'
		}
		start -= 2
		room[start], room[start+1] = '0', '.'
	} else if point < end {
		copy(room[start-1:point-1], room[start:point])
		start--
		room[point-1] = '.'
	}
	if v < 0 {
		start--
		room[start] = '-'
	}
	return append(dst, room[start:end]...)
}
