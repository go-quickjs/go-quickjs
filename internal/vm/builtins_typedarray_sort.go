package vm

import (
	"encoding/binary"
	"math"
	"slices"
)

// A typed array's elements by themselves: sorted, and converted from one kind to
// another, with no value of the script's made of each.

// sortRun is how many elements are sorted at once, some 100 us of work, between two
// checks for a host's stop.
const sortRun = 1 << 12

// sortInto writes from's elements in ascending order to to, a view of the same kind
// with room for as many: from itself, or a new one. NaN comes last, and -0 before 0.
func (r *Runtime) sortInto(to, from *typedArrayData) error {
	n := from.count()
	if n == 0 {
		return nil
	}
	var few [128]int64
	keys := few[:]
	if n > len(few) {
		keys = make([]int64, n)
	}
	keys = keys[:n]
	size := from.info().size
	b := from.storage().bytes[from.byteOffset:][:n*size]
	elemKeys(from.kind, keys, b)
	if n <= sortRun {
		slices.Sort(keys)
	} else {
		if err := r.countMove(len(b)); err != nil {
			return err
		}
		for run := range slices.Chunk(keys, sortRun) {
			slices.Sort(run)
			if err := r.countWalk(sortRun); err != nil {
				return err
			}
		}
		for other, width := make([]int64, n), sortRun; width < n; width *= 2 {
			for at := 0; at < n; at += 2 * width {
				mid, end := min(at+width, n), min(at+2*width, n)
				if err := r.mergeKeys(other[at:end], keys[at:mid], keys[mid:end]); err != nil {
					return err
				}
			}
			keys, other = other, keys
		}
	}
	keysToElems(to.kind, to.storage().bytes[to.byteOffset:][:n*size], keys)
	return r.countMove(len(b))
}

// mergeKeys writes a and b, each in order, to dst in order.
func (r *Runtime) mergeKeys(dst, a, b []int64) error {
	if len(b) == 0 || a[len(a)-1] <= b[0] {
		copy(dst[copy(dst, a):], b)
		return r.countMove(8 * len(dst))
	}
	for len(dst) != 0 {
		out := dst[:min(len(dst), sortRun)]
		i, j := 0, 0
		for k := range out {
			if j == len(b) || i < len(a) && a[i] <= b[j] {
				out[k] = a[i]
				i++
			} else {
				out[k] = b[j]
				j++
			}
		}
		a, b, dst = a[i:], b[j:], dst[len(out):]
		if err := r.countWalk(sortRun / 4); err != nil {
			return err
		}
	}
	return nil
}

// floatKey is an integer for f that has f's place among numbers: the bits, those of a
// number below 0 turned round but for the sign. A NaN is the canonical one, after
// Infinity.
func floatKey(f float64) int64 {
	if f != f {
		return int64(uint64(canonicalNaN))
	}
	k := int64(math.Float64bits(f))
	return k ^ int64(uint64(k>>63)>>1)
}

// keyFloat is the number whose floatKey is k.
func keyFloat(k int64) float64 {
	return math.Float64frombits(uint64(k ^ int64(uint64(k>>63)>>1)))
}

// elemKeys sets keys to integers that compare as the elements in b, of kind, do.
func elemKeys(kind elemType, keys []int64, b []byte) {
	switch kind {
	case elemInt8:
		for i := range keys {
			keys[i] = int64(int8(b[i]))
		}
	case elemUint8, elemUint8Clamped:
		for i := range keys {
			keys[i] = int64(b[i])
		}
	case elemInt16:
		for i := range keys {
			keys[i] = int64(int16(binary.LittleEndian.Uint16(b[i<<1:])))
		}
	case elemUint16:
		for i := range keys {
			keys[i] = int64(binary.LittleEndian.Uint16(b[i<<1:]))
		}
	case elemInt32:
		for i := range keys {
			keys[i] = int64(int32(binary.LittleEndian.Uint32(b[i<<2:])))
		}
	case elemUint32:
		for i := range keys {
			keys[i] = int64(binary.LittleEndian.Uint32(b[i<<2:]))
		}
	case elemFloat16:
		for i := range keys {
			keys[i] = floatKey(float16frombits(binary.LittleEndian.Uint16(b[i<<1:])))
		}
	case elemFloat32:
		for i := range keys {
			keys[i] = floatKey(float64(math.Float32frombits(binary.LittleEndian.Uint32(b[i<<2:]))))
		}
	case elemFloat64:
		for i := range keys {
			keys[i] = floatKey(math.Float64frombits(binary.LittleEndian.Uint64(b[i<<3:])))
		}
	case elemBigInt64:
		for i := range keys {
			keys[i] = int64(binary.LittleEndian.Uint64(b[i<<3:]))
		}
	case elemBigUint64:
		for i := range keys {
			keys[i] = int64(binary.LittleEndian.Uint64(b[i<<3:]) ^ 1<<63)
		}
	}
}

// keysToElems writes to b, elements of kind, those whose elemKeys keys are.
func keysToElems(kind elemType, b []byte, keys []int64) {
	switch kind {
	case elemInt8, elemUint8, elemUint8Clamped:
		for i, k := range keys {
			b[i] = byte(k)
		}
	case elemInt16, elemUint16:
		for i, k := range keys {
			binary.LittleEndian.PutUint16(b[i<<1:], uint16(k))
		}
	case elemInt32, elemUint32:
		for i, k := range keys {
			binary.LittleEndian.PutUint32(b[i<<2:], uint32(k))
		}
	case elemFloat16:
		for i, k := range keys {
			binary.LittleEndian.PutUint16(b[i<<1:], float16bits(keyFloat(k)))
		}
	case elemFloat32:
		for i, k := range keys {
			binary.LittleEndian.PutUint32(b[i<<2:], math.Float32bits(float32(keyFloat(k))))
		}
	case elemFloat64:
		for i, k := range keys {
			binary.LittleEndian.PutUint64(b[i<<3:], math.Float64bits(keyFloat(k)))
		}
	case elemBigInt64:
		for i, k := range keys {
			binary.LittleEndian.PutUint64(b[i<<3:], uint64(k))
		}
	case elemBigUint64:
		for i, k := range keys {
			binary.LittleEndian.PutUint64(b[i<<3:], uint64(k)^1<<63)
		}
	}
}

// convertStep is how many elements convertElems has as numbers between.
const convertStep = 512

// convertElems writes to dst, elements of kind to, the numbers in src, elements of kind
// from, as many and converted as a store of each converts it. The two do not overlap,
// or dst begins no later than src and its elements are no wider.
func (r *Runtime) convertElems(to elemType, dst []byte, from elemType, src []byte) error {
	var buf [convertStep]float64
	ds, ss := elemInfos[to].size, elemInfos[from].size
	for len(src) != 0 {
		n := min(len(src)/ss, convertStep)
		nums := buf[:n]
		elemNumbers(from, nums, src)
		numbersToElems(to, dst, nums)
		dst, src = dst[n*ds:], src[n*ss:]
		if n == convertStep {
			if err := r.countWalk(convertStep / 2); err != nil {
				return err
			}
		}
	}
	return nil
}

// elemNumbers sets nums to the first elements in b, of kind.
func elemNumbers(kind elemType, nums []float64, b []byte) {
	switch kind {
	case elemInt8:
		for i := range nums {
			nums[i] = float64(int8(b[i]))
		}
	case elemUint8, elemUint8Clamped:
		for i := range nums {
			nums[i] = float64(b[i])
		}
	case elemInt16:
		for i := range nums {
			nums[i] = float64(int16(binary.LittleEndian.Uint16(b[i<<1:])))
		}
	case elemUint16:
		for i := range nums {
			nums[i] = float64(binary.LittleEndian.Uint16(b[i<<1:]))
		}
	case elemInt32:
		for i := range nums {
			nums[i] = float64(int32(binary.LittleEndian.Uint32(b[i<<2:])))
		}
	case elemUint32:
		for i := range nums {
			nums[i] = float64(binary.LittleEndian.Uint32(b[i<<2:]))
		}
	case elemFloat16:
		for i := range nums {
			nums[i] = float16frombits(binary.LittleEndian.Uint16(b[i<<1:]))
		}
	case elemFloat32:
		for i := range nums {
			nums[i] = float64(math.Float32frombits(binary.LittleEndian.Uint32(b[i<<2:])))
		}
	case elemFloat64:
		for i := range nums {
			nums[i] = math.Float64frombits(binary.LittleEndian.Uint64(b[i<<3:]))
		}
	}
}

// numbersToElems writes nums to b as elements of kind, each converted as setElem does.
func numbersToElems(kind elemType, b []byte, nums []float64) {
	switch kind {
	case elemInt8, elemUint8:
		for i, n := range nums {
			b[i] = byte(toInt32Wrap(n))
		}
	case elemUint8Clamped:
		for i, n := range nums {
			b[i] = clampUint8(n)
		}
	case elemInt16, elemUint16:
		for i, n := range nums {
			binary.LittleEndian.PutUint16(b[i<<1:], uint16(toInt32Wrap(n)))
		}
	case elemInt32, elemUint32:
		for i, n := range nums {
			binary.LittleEndian.PutUint32(b[i<<2:], uint32(toInt32Wrap(n)))
		}
	case elemFloat16:
		for i, n := range nums {
			binary.LittleEndian.PutUint16(b[i<<1:], float16bits(n))
		}
	case elemFloat32:
		for i, n := range nums {
			binary.LittleEndian.PutUint32(b[i<<2:], math.Float32bits(float32(n)))
		}
	case elemFloat64:
		for i, n := range nums {
			if n != n {
				n = math.Float64frombits(canonicalNaN)
			}
			binary.LittleEndian.PutUint64(b[i<<3:], math.Float64bits(n))
		}
	}
}
