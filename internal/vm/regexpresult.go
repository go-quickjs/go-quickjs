package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/regexp"
)

// matchBlockMax is the most elements a match's array is made with in the
// fast matchResultOf path; one of more is buildMatchResult's.
const matchBlockMax = 16

// matchBlockOf returns a match's array of n elements (1..matchBlockMax) with
// room for its index, input and groups properties.
func matchBlockOf[_ any](r *Runtime, proto Object, n int) Object {
	return r.newMatchResult(proto, n, false)
}

// matchFillElems fills arr's n capture slots from caps over input and sets
// index, input, and groups properties with layout t. When reused is false,
// arr and its elements store are freshly allocated in the nursery so per-slot
// write barriers are unnecessary.
func matchFillResult[_ any](r *Runtime, arr Object, t *shape, re *regexp.Regexp, caps []int, input String, reused bool) Object {
	n := len(caps) / 2
	ul, _, flags := r.heap.StringMeta(heap.Ref(input))
	length := int(ul)
	ascii := flags&heap.StrFlagASCII != 0
	text, flat := "", false
	if ascii {
		text, flat = r.heap.StringFlatASCII(heap.Ref(input))
	}
	empty := r.emptyStr()

	ah := r.heap.ArrayHeader(heap.Ref(arr))
	elemsRef := ah.Elems
	elems := unsafe.Slice((*Value)(r.heap.Ptr(ah.Elems)), n)
	var anyStr bool
	for i := 0; i < n; i++ {
		lo, hi := caps[2*i], caps[2*i+1]
		var elem Value
		if lo < 0 || hi < 0 {
			elem = Undefined
		} else if lo == hi {
			elem = Str(empty)
			anyStr = true
		} else if lo == 0 && hi == length {
			elem = Str(input)
			anyStr = true
		} else if i != 0 && lo == caps[0] && hi == caps[1] {
			// A group that took all of the match: its string.
			elem = elems[0]
		} else if flat && hi-lo < cutCopied {
			// Its text is at hand, as in cut.
			if hi-lo == 1 {
				elem = Str(String(r.heap.ImmortalRefs().Chars[text[lo]]))
			} else {
				ref, err := r.heap.AllocFlatASCIIString(text[lo:hi])
				if err != nil {
					panic(err)
				}
				elem = Str(String(ref))
			}
			anyStr = true
		} else if ascii {
			ref, err := r.heap.AllocSliceString(heap.Ref(input), uint32(lo), uint32(hi-lo), uint32(lo), uint32(hi-lo), heap.StrFlagASCII)
			if err != nil {
				panic(err)
			}
			elem = Str(String(ref))
			anyStr = true
		} else {
			elem = Str(r.strSubstring(input, lo, hi))
			anyStr = true
		}
		elems[i] = elem // store: told of below, where the array was there before
	}
	if reused && anyStr {
		store := r.heap.ElemStoreRef(elemsRef)
		va := r.heap.ValueArrayHeader(store)
		if va.IsCarded() {
			for i := 0; i < n; i++ {
				r.heap.ElementBarrier(store, va, uint32(i))
			}
		} else if va.Flags&heap.FlagLogged == 0 {
			r.heap.RememberOwner(store)
		}
	}
	groups := Undefined
	if len(re.GroupNames()) != 0 {
		groups = r.groupsObject(r.groupsLayoutOf(re), elems)
	}
	oh := r.heap.ObjectHeader(heap.Ref(arr))
	oh.Valn = 3
	if oh.Aux32 = t.recordID; oh.Aux32 == 0 {
		oh.Aux32 = r.layoutNumbered(t)
	}
	props := r.heap.Ptr(oh.Vals)
	*(*Value)(props) = Int(caps[0])
	*(*Value)(unsafe.Add(props, heap.ValueSize)) = Str(input) // store: told of below, where the array was there before
	*(*Value)(unsafe.Add(props, 2*heap.ValueSize)) = groups   // store: as the input
	if reused && oh.Flags&heap.FlagLogged == 0 {
		r.heap.RememberOwner(heap.Ref(arr))
	}
	return arr
}

// matchResultOf is buildMatchResult's array of a match of a pattern without
// the d flag, of fewer than matchBlockMax groups, once the first match has
// given the realm the layout of its index, input and groups (matchLayout).
func matchResultOf[_ any](r *Runtime, re *regexp.Regexp, caps []int, input String) Object {
	n := len(caps) / 2
	t := r.matchLayout
	// Under a memory limit buildMatchResult cuts by its rule (kept).
	if t == nil || t.proto != r.proto.array || n > matchBlockMax || re.Flags()&regexp.FlagHasIndices != 0 || r.meter != nil {
		return r.buildMatchResult(re, caps, input)
	}
	arr := r.newMatchResult(r.proto.array, n, false)
	return matchFillResult[struct{}](r, arr, t, re, caps, input, false)
}
