package stdlib

import (
	"bytes"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// textHost is what TextEncoder is made of: the engine keeps a string in UTF-8
// but for its lone surrogates, so that encoding one is a copy of it.
func textHost(rt *quickjs.Runtime) map[string]any {
	fn := func(length int, f vm.NativeFunc) any {
		return hostaccess.Wrap(rt, hostaccess.VM(rt).NewFunction("", length, f))
	}
	return map[string]any{"encode": fn(1, encodeText), "encodeInto": fn(2, encodeTextInto)}
}

// encodeText is encode(s): a new Uint8Array of the string s.
func encodeText(r *vm.Runtime, _ vm.Value, args []vm.Value) (vm.Value, error) {
	text, err := r.ToString(args[0])
	if err != nil {
		return vm.Undefined, err
	}
	s := text.Go()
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
	s := text.Go()
	// A view that is out of its buffer has no bytes, and no room.
	dest, _ := r.Bytes(args[1])
	n, read := len(s), text.Len()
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

// toTextJS declares toText(v) in a script of the library's: the string an
// interface makes of what it is given for one, String(v), but a TypeError of a
// symbol.
const toTextJS = `
  const toText = (v) => {
    if (typeof v === "symbol") throw new TypeError("Cannot convert a Symbol value to a string");
    return String(v);
  };
`
