package vm

// The array a method's result goes into.
//
// slice, map, filter, concat and splice all build a new array, and all five ask
// the receiver what kind of array that should be: a subclass of Array gets back
// an instance of itself rather than a plain array. That is what Symbol.species
// is for, and it means the result cannot simply be built in dense storage --
// the species may be any constructor at all, and its elements have to be
// created through the property protocol so that its own behaviour is honoured.
//
// The plain case is still the common one, so arrayOut keeps both: a fast path
// that appends to the dense slice when the result really is an ordinary Array,
// and the general one otherwise.

// maxArrayLengthValue is the largest length an Array may have. It is one more
// than the largest array index, which is the value length may hold without any
// index being able to name it.
const maxArrayLengthValue = 1<<32 - 1

// arrayCreate builds a new Array of a given length.
//
// A length beyond what a length may hold is a RangeError rather than an
// enormous allocation: a method asked to produce one has to say so before it
// starts copying, not after it has exhausted memory trying.
func (r *Runtime) arrayCreate(n int64) (Object, error) {
	if n < 0 || n > maxArrayLengthValue {
		return 0, r.throwError(errRange, "invalid array length")
	}
	o := r.newArrayOfLength(n)
	return o, nil
}

// arrayOut is the result array a method fills.
type arrayOut struct {
	r *Runtime
	o Object
	// plain marks a result that is an ordinary Array with nothing between it
	// and its dense storage, so that elements can be appended directly.
	plain bool
	// n is how many elements have been placed, which the general path needs
	// because it addresses by index rather than appending.
	n int64
	// holes is the run of holes a plain result has been given since its last
	// element, which are not written until something follows them.
	holes int64
}

// plainSpecies reports whether ArraySpeciesCreate would make a plain array
// for o, an array of the realm's (plainArray), without asking anything that
// could run code: o has no constructor of its own, Array.prototype's is the
// realm's Array, and Array's Symbol.species is its getter as it was made,
// which answers Array. The lookup it saves reads the constructor and calls
// the getter at every call of a method that makes an array.
func (r *Runtime) plainSpecies(o Object) bool {
	if r.objFindOwn(o, atomConstructor) >= 0 {
		return false
	}
	if c := r.objGetOwn(r.proto.array, atomConstructor); !c.ok() || c.flags()&propAccessor != 0 || !c.value().IsObject() || c.value().Object() != r.proto.arrayCtor {
		return false
	}
	sp := r.objGetOwn(r.proto.arrayCtor, r.atoms.internSymbol(r.wellKnown.species))
	if !sp.ok() || sp.flags()&propAccessor == 0 {
		return false
	}
	a := sp.value().accessorPair()
	return a != 0 && r.accessorGetter(a) == r.proto.arraySpecies
}

// arraySpeciesCreate makes the array a method's result goes into.
//
// It is small enough to be inlined, so that the result of a method that
// keeps it to itself is on the method's stack rather than the heap: the
// work is speciesCreate's.
func (r *Runtime) arraySpeciesCreate(orig Value, n int64) (*arrayOut, error) {
	a := new(arrayOut)
	return a, r.speciesCreate(a, orig, n)
}

// speciesCreate is arraySpeciesCreate's work, into out.
func (r *Runtime) speciesCreate(out *arrayOut, orig Value, n int64) (err error) {
	*out, err = r.speciesArray(orig, n)
	return err
}

// speciesArray is the result arraySpeciesCreate makes.
func (r *Runtime) speciesArray(orig Value, n int64) (arrayOut, error) {
	isArr, err := r.isArray(orig)
	if err != nil {
		return arrayOut{}, err
	}
	if !isArr {
		o, err := r.arrayCreate(n)
		if err != nil {
			return arrayOut{}, err
		}
		return arrayOut{r: r, o: o, plain: true}, nil
	}

	c, err := r.getValueProp(orig, atomConstructor)
	if err != nil {
		return arrayOut{}, err
	}
	// Another realm's Array makes this realm's arrays, so that an array
	// passed between realms does not carry its realm into what is made of it.
	if r.isConstructor(c) {
		re, err := r.functionRealm(c.Object())
		if err != nil {
			return arrayOut{}, err
		}
		if re != r.Realm && c.Object() == re.proto.arrayCtor {
			c = Undefined
		}
	}
	if c.IsObject() {
		sp, err := r.getValueProp(c, r.atoms.internSymbol(r.wellKnown.species))
		if err != nil {
			return arrayOut{}, err
		}
		// Null means "a plain array", which is how a subclass opts out of
		// having its methods return instances of itself.
		if sp.IsNull() {
			c = Undefined
		} else {
			c = sp
		}
	}
	if c.IsUndefined() || (c.IsObject() && c.Object() == r.proto.arrayCtor) {
		o, err := r.arrayCreate(n)
		if err != nil {
			return arrayOut{}, err
		}
		return arrayOut{r: r, o: o, plain: true}, nil
	}
	if !r.isConstructor(c) {
		return arrayOut{}, r.throwTypeError("the array species is not a constructor")
	}
	res, err := r.construct(c, []Value{Float(float64(n))})
	if err != nil {
		return arrayOut{}, err
	}
	o, err := r.toObject(res)
	if err != nil {
		return arrayOut{}, err
	}
	return arrayOut{r: r, o: o}, nil
}

// push appends one element.
func (a *arrayOut) push(r *Runtime, v Value) error {
	if a.plain && a.holes > 0 {
		// The holes before it are written out if they are a short run; a long
		// one would be holes in the thousands of millions, so the result
		// becomes sparse and the element is defined as a property.
		if a.holes <= maxHoleRun {
			for ; a.holes > 0; a.holes-- {
				if err := r.appendResult(a.o, elemHole); err != nil {
					return err
				}
			}
		} else {
			a.plain = false
		}
		a.holes = 0
	}
	if a.plain {
		if err := r.appendResult(a.o, v); err != nil {
			return err
		}
		a.n++
		return nil
	}
	i := a.n
	a.n++
	// A define that the result refuses -- because it is not extensible, or
	// because the index is past what it can hold -- is a TypeError rather than
	// something to ignore: the method promised to produce the element.
	ok, err := r.defineProperty(a.o, r.indexKey(i), &propDesc{
		value: v, hasValue: true,
		writable: true, hasWritable: true,
		enumerable: true, hasEnumerable: true,
		configurable: true, hasConfigurable: true,
	})
	if err != nil {
		return err
	}
	if !ok {
		return r.throwTypeError("cannot create index %d of the result", i)
	}
	return nil
}

// pushHole leaves a gap, which slice and map do where the source had one: a
// hole is not the same as an undefined element, and copying it as one would be
// visible to `in` and to every method that skips holes.
func (a *arrayOut) pushHole() error {
	if a.plain {
		// Counted, not written: setLength or the next element decides what
		// they become.
		a.holes++
	}
	a.n++
	return nil
}

// setLength fixes the result's length, which matters when holes at the end mean
// no property was ever created for the last index.
func (a *arrayOut) setLength(r *Runtime, n int64) error {
	if a.plain {
		a.holes = 0
		if int64(len(r.objElems(a.o))) != n {
			r.objSetArrayLen(a.o, uint32(n))
		}
		return nil
	}
	return r.setValueProp(Obj(a.o), atomLength, Float(float64(n)), true)
}

// value is the finished array, with any holes it ended with.
func (a *arrayOut) value() Value {
	if a.plain && a.holes > 0 {
		a.r.objSetArrayLen(a.o, uint32(int64(len(a.r.objElems(a.o)))+a.holes))
		a.holes = 0
	}
	return Obj(a.o)
}

// isConcatSpreadable decides whether concat flattens an argument or appends it
// whole.
//
// An array is spread, and anything at all may say it should be by defining
// Symbol.isConcatSpreadable -- which is how an array-like joins in, and how an
// array opts out.
func (r *Runtime) isConcatSpreadable(v Value) (bool, error) {
	if !v.IsObject() {
		return false, nil
	}
	flag, err := r.getValueProp(v, r.atoms.internSymbol(r.wellKnown.isConcatSpreadable))
	if err != nil {
		return false, err
	}
	if !flag.IsUndefined() {
		return r.Truthy(flag), nil
	}
	return r.isArray(v)
}
