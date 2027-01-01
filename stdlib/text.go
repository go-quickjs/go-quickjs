package stdlib

import (
	"bytes"
	"math/bits"
	"strings"
	"unicode/utf8"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// textHost is what TextEncoder and TextDecoder are made of: the engine keeps a
// string in UTF-8 but for its lone surrogates, so that encoding one is a copy
// of it, and so is decoding bytes that are well formed.
func textHost(rt *quickjs.Runtime) (map[string]any, error) {
	b, err := buffersOf(rt)
	if err != nil {
		return nil, err
	}
	fn := func(length int, f vm.NativeFunc) any {
		return hostFunction(rt, length, f)
	}
	return map[string]any{"encode": fn(1, encodeText), "encodeInto": fn(2, encodeTextInto), "decode": fn(5, b.decodeText)}, nil
}

// encodeText is encode(s): a new Uint8Array of the string s.
func encodeText(r *vm.Runtime, _ vm.Value, args []vm.Value) (vm.Value, error) {
	text, err := r.ToString(args[0])
	if err != nil {
		return vm.Undefined, err
	}
	s := r.StrCopyGo(text)
	if err := vm.HostChargeMemory(r, int64(len(s))); err != nil {
		return vm.Undefined, err
	}
	b := []byte(s)
	replaceSurrogates(b)
	return r.NewTypedArrayOf("Uint8Array", r.NewArrayBufferOf(b, false, false))
}

// encodeTextInto is encodeInto(s, dest), of a string and a typed array of
// bytes: as many whole characters of s as dest has room for are written to
// it, and the answer says how many code units of s those are, read, and how
// many bytes, written.
func encodeTextInto(r *vm.Runtime, _ vm.Value, args []vm.Value) (vm.Value, error) {
	text, err := r.ToString(args[0])
	if err != nil {
		return vm.Undefined, err
	}
	s := r.StrCopyGo(text)
	// A view that is out of its buffer has no bytes, and no room.
	dest, _ := r.Bytes(args[1])
	n, read := len(s), r.StrLen(text)
	if n > len(dest) {
		for n = len(dest); n > 0 && s[n]&0xc0 == 0x80; {
			n--
		}
		read = 0
		for i := 0; i < n; i++ {
			// A character begins at any byte but 10xxxxxx, one of four bytes,
			// a pair's, with 11110xxx.
			if s[i]&0xc0 != 0x80 {
				read++
			}
			if s[i] >= 0xf0 {
				read++
			}
		}
	}
	copy(dest, s[:n])
	replaceSurrogates(dest[:n])
	res := r.NewObject()
	r.DefineValue(res, "read", vm.Int(read))
	r.DefineValue(res, "written", vm.Int(n))
	return vm.Obj(res), nil
}

// replaceSurrogates makes UTF-8 of an engine string's bytes: a lone surrogate,
// which it has as ED A0 80 to ED BF BF, becomes U+FFFD, three bytes too.
func replaceSurrogates(b []byte) {
	for {
		i := bytes.IndexByte(b, 0xed)
		if i < 0 {
			return
		}
		if b[i+1] >= 0xa0 {
			copy(b[i:], "\uFFFD")
		}
		b = b[i+3:]
	}
}

// maxText is the most code units the engine lets a string have.
const maxText = 1<<29 - 24 - (64-bits.UintSize)/32*(1<<28-8)

// decodeText is decode(decoder, input, pending, streaming, fatal): the text of
// input, a buffer or a view, or undefined for none, after the bytes pending,
// null or what the chunk before ended in the middle of. What a stream's chunk
// ends in the middle of is left in the decoder's _pending.
//
// The bytes are read where they are. No script runs between the look at the
// memory and the text made of it, so that none can write, resize or detach it
// meanwhile; only shared memory, which another agent may be writing, is copied
// first, since what is found well formed must be what the text is made of.
func (b *buffers) decodeText(r *vm.Runtime, _ vm.Value, args []vm.Value) (vm.Value, error) {
	defer r.CloseHeld(r.OpenHeld())
	shared, err := b.shared(args[1])
	if err != nil {
		return vm.Undefined, err
	}
	mem, _ := r.Bytes(args[1])
	pending, _ := r.Bytes(args[2])
	if err := vm.HostChargeMemory(r, int64(len(pending))+int64(len(mem))); err != nil {
		return vm.Undefined, err
	}
	if len(pending) > 0 || shared.Truthy() {
		mem = append(pending[:len(pending):len(pending)], mem...)
	}
	var rest []byte
	if args[3].Truthy() {
		n := len(mem) - cutCharacter(mem)
		mem, rest = mem[:n], mem[n:]
	}
	var text vm.String
	switch {
	case utf8.Valid(mem):
		text = r.NewString(string(mem))
	case args[4].Truthy():
		return vm.Undefined, r.ThrowTypeError("the input is not valid utf-8")
	default:
		text = r.NewString(replaceMalformed(mem))
	}
	if r.StrLen(text) > maxText {
		return vm.Undefined, r.ThrowRangeError("Invalid string length")
	}
	if len(rest) > 0 {
		if err := r.SetProp(args[0], r.Intern("_pending"), r.NewUint8ArrayOf(rest)); err != nil {
			return vm.Undefined, err
		}
	}
	return vm.Str(text), nil
}

// characterStart is how many bytes at the start of b, which has some, are the
// start of a character's UTF-8, and how many the character has: 0 and 0 where
// b's first byte begins none.
//
// It is the Encoding Standard's decoder: a lead byte says how many continuation
// bytes follow and the range of the first, which is narrower after E0, ED, F0
// and F4 so that no overlong form, surrogate or value past U+10FFFF is begun.
func characterStart(b []byte) (n, size int) {
	lower, upper := byte(0x80), byte(0xbf)
	switch c := b[0]; {
	case c < 0x80:
		return 1, 1
	case c < 0xc2 || c > 0xf4:
		return 0, 0
	case c < 0xe0:
		size = 2
	case c < 0xf0:
		size = 3
		if c == 0xe0 {
			lower = 0xa0
		} else if c == 0xed {
			upper = 0x9f
		}
	default:
		size = 4
		if c == 0xf0 {
			lower = 0x90
		} else if c == 0xf4 {
			upper = 0x8f
		}
	}
	for n = 1; n < size && n < len(b) && lower <= b[n] && b[n] <= upper; n++ {
		lower, upper = 0x80, 0xbf
	}
	return n, size
}

// cutCharacter is how many bytes at the end of b are the start of a character
// whose rest is not there.
func cutCharacter(b []byte) int {
	for k := 1; k <= 3 && k <= len(b); k++ {
		// A character begins at any byte but 10xxxxxx.
		if tail := b[len(b)-k:]; tail[0]&0xc0 != 0x80 {
			if n, size := characterStart(tail); n == k && n < size {
				return k
			}
			return 0
		}
	}
	return 0
}

// replaceMalformed is b as text, with each byte that begins no character, and
// each longest start of one that is not completed, become one U+FFFD. The byte
// that ends such a start is read again as the next one's lead.
func replaceMalformed(b []byte) string {
	var out strings.Builder
	out.Grow(len(b))
	for len(b) > 0 {
		n, size := characterStart(b)
		if n == size && n > 0 {
			out.Write(b[:n])
		} else {
			out.WriteRune(utf8.RuneError)
		}
		b = b[max(n, 1):]
	}
	return out.String()
}

// toTextJS declares toText(v) in a script of the library's: the string an
// interface makes of what it is given for one, String(v), but a TypeError of a
// symbol.
const toTextJS = `
  const toText = (v) => {
    if (typeof v === "symbol") throw new TypeError("Cannot convert a Symbol value to a string");
    return String(v);
  };
`

// hostFunction is a function of length parameters that calls f, a VM's own.
func hostFunction(rt *quickjs.Runtime, length int, f vm.NativeFunc) any {
	r := hostaccess.VM(rt)
	r.BeginUse()
	defer r.EndUse()
	return hostaccess.Wrap(rt, r.NewFunction("", length, f))
}
