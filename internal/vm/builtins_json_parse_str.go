package vm

import (
	"math/bits"
	"strconv"
	"strings"
	"unicode/utf8"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jsonscan"
	"github.com/go-quickjs/go-quickjs/internal/wtf8"
)

// builtins_json_parse_object.go's strings (jsonPlainEnd first), in a file of
// their own after the layout lock's pad PS
// (builtins_json_parse_s_layoutpad.go), so that what changes in the objects'
// code moves none of them (docs/optimizing.md, "The layout lock").

// The word-at-a-time tests of a string's text: each has the top bit of a byte
// of its result set if that byte, or a lower one, is what it looks for, so
// that the lowest bit set is the first such byte, exactly. A subtraction
// borrows only from a byte that is itself found.
const (
	jsonOnes   = 0x0101010101010101
	jsonHigh   = 0x8080808080808080
	jsonQuotes = 0x2222222222222222 // '"'
	jsonSlashs = 0x5C5C5C5C5C5C5C5C // '\\'
	jsonSpaces = 0x2020202020202020 // the first character that is not a control
	jsonLeadED = 0xEDEDEDEDEDEDEDED // what a surrogate's three bytes begin with
)

// jsonStops finds in w a quotation mark, a backslash, a control character or
// a byte that is not ASCII.
func jsonStops(w uint64) uint64 {
	return (w | (w ^ jsonQuotes - jsonOnes) | (w ^ jsonSlashs - jsonOnes) | (w - jsonSpaces)) & jsonHigh
}

// jsonStopsWide is jsonStops for text that may have bytes above ASCII, which
// are stepped over. A byte's own top bit would otherwise be taken for a find.
func jsonStopsWide(w uint64) uint64 {
	q, b := w^jsonQuotes, w^jsonSlashs
	return ((q-jsonOnes)&^q | (b-jsonOnes)&^b | (w-jsonSpaces)&^w) & jsonHigh
}

// jsonWordsFirst is how many words of a string are read before it is taken for
// a long one.
const jsonWordsFirst = 4

// jsonPlainEnd is where the plain text from i ends: the index of the first
// quotation mark, backslash or control character from there, or the text's
// length, and whether the text is all ASCII to there.
func jsonPlainEnd(s string, i int) (int, bool) {
	n := len(s)
	ascii := true
	// s is the rest of the document, whose strings are short: the scan of
	// long ones is for one that has got this far.
	for words := 0; i+8 <= n; words++ {
		if words == jsonWordsFirst {
			if i += jsonscan.ASCII(s[i:]); i+8 > n {
				break
			}
		}
		if m := jsonStops(wtf8.Load64(s, i)); m != 0 {
			i += bits.TrailingZeros64(m) >> 3
			if s[i] < utf8.RuneSelf {
				return i, true
			}
			ascii = false
			break
		}
		i += 8
	}
	if ascii {
		for ; i < n; i++ {
			c := s[i]
			if c >= utf8.RuneSelf {
				ascii = false
				break
			}
			if c == '"' || c == '\\' || c < 0x20 {
				return i, true
			}
		}
		if ascii {
			return n, true
		}
	}
	for words := 0; i+8 <= n; words++ {
		// Bytes above ASCII are stepped over: a quotation mark is stopped
		// at anyway.
		if words == jsonWordsFirst {
			if i += jsonscan.Wide(s[i:], '"'); i+8 > n {
				break
			}
		}
		if m := jsonStopsWide(wtf8.Load64(s, i)); m != 0 {
			return i + bits.TrailingZeros64(m)>>3, false
		}
		i += 8
	}
	for ; i < n; i++ {
		if c := s[i]; c == '"' || c == '\\' || c < 0x20 {
			return i, false
		}
	}
	return n, false
}

// parseString parses a string: a property name, which only the shape tree or
// the atom table goes on to keep, or the text of a value.
func (p *jsonParser) parseString() (string, error) {
	s, _, err := p.parseStringASCII()
	return s, err
}

// parseStringASCII is parseString, which says too if a string it could slice
// out of the document is all ASCII.
func (p *jsonParser) parseStringASCII() (string, bool, error) {
	p.pos++ // consume '"'

	// A string with no escape in it -- which nearly every string in real JSON
	// is -- is a slice of the source text, costing neither a copy nor an
	// allocation. Sharing the bytes is what the engine's own substrings do.
	start := p.pos
	i, ascii := jsonPlainEnd(p.src, start)
	if i >= len(p.src) {
		p.pos = i
		return "", false, p.rt.throwSyntaxError("unterminated string in JSON")
	}
	if c := p.src[i]; c == '"' {
		p.pos = i + 1
		return p.src[start:i], ascii, nil
	} else if c != '\\' {
		p.pos = i
		return "", false, p.rt.throwSyntaxError(
			"a control character is not allowed in a JSON string at position %d", i)
	}
	return p.parseEscaped(start, i, ascii)
}

// parseEscaped builds the string from start, whose first escape is at i, and
// says if it is all ASCII, as the text before i is if ascii says so.
func (p *jsonParser) parseEscaped(start, i int, ascii bool) (string, bool, error) {
	buf := append(p.esc[:0], p.src[start:i]...)
	p.pos = i
	for {
		if p.pos >= len(p.src) {
			return "", false, p.rt.throwSyntaxError("unterminated string in JSON")
		}
		c := p.src[p.pos]
		switch {
		case c == '"':
			p.pos++
			p.esc = buf
			return p.keepText(buf), ascii, nil
		case c == '\\':
			p.pos++
			if p.pos >= len(p.src) {
				return "", false, p.rt.throwSyntaxError("unterminated escape in JSON")
			}
			var b byte
			switch p.src[p.pos] {
			case '"':
				b = '"'
			case '\\':
				b = '\\'
			case '/':
				b = '/'
			case 'n':
				b = '\n'
			case 'r':
				b = '\r'
			case 't':
				b = '\t'
			case 'b':
				b = '\b'
			case 'f':
				b = '\f'
			case 'u':
				r, err := p.parseUnicodeEscape()
				if err != nil {
					return "", false, err
				}
				if r >= utf8.RuneSelf {
					ascii = false
				}
				if r >= 0xDC00 && r <= 0xDFFF {
					// Text can end in a high surrogate just as an escape
					// can, and the two are then one character (AppendJoin).
					buf = wtf8.AppendJoin(buf, string(wtf8.AppendRune(nil, r)))
					continue
				}
				// A lone surrogate is preserved rather than replaced.
				buf = wtf8.AppendRune(buf, r)
				continue
			default:
				return "", false, p.rt.throwSyntaxError(
					"invalid escape %q in JSON at position %d", p.src[p.pos], p.pos)
			}
			buf = append(buf, b)
			p.pos++
		case c < 0x20:
			return "", false, p.rt.throwSyntaxError(
				"a control character is not allowed in a JSON string at position %d", p.pos)
		default:
			// Escapes come close together where there are any, and the text
			// between them is taken a byte at a time for as long as it is
			// short.
			j, end := p.pos, min(p.pos+jsonShortRun, len(p.src))
			for j < end {
				if c := p.src[j]; c < 0x20 || c == '"' || c == '\\' || c >= utf8.RuneSelf {
					break
				}
				j++
			}
			if j == end || j < len(p.src) && p.src[j] >= utf8.RuneSelf {
				var plain bool
				if j, plain = jsonPlainEnd(p.src, j); !plain {
					ascii = false
				}
			}
			if c == 0xED {
				// May be a low surrogate, after an escape of a high one.
				buf = wtf8.AppendJoin(buf, p.src[p.pos:j])
			} else {
				buf = append(buf, p.src[p.pos:j]...)
			}
			p.pos = j
		}
	}
}

// jsonShortRun is how many bytes of text between escapes are read one by one.
const jsonShortRun = 8

// jsonTextBatch is the most text made room for at once.
const jsonTextBatch = 1 << 12

// keepText is a string of the text an escaped string came to. A document's
// are written one after another into a batch, one allocation for many, which
// a string that outlives the rest holds: no more than jsonTextBatch, and no
// more than is left of the document it would otherwise be a slice of.
func (p *jsonParser) keepText(b []byte) string {
	if len(b) > jsonTextBatch/8 || p.doc != nil {
		return string(b)
	}
	if cap(p.text)-len(p.text) < len(b) {
		p.text = make([]byte, 0, max(min(len(p.src)-p.pos, jsonTextBatch), len(b)))
	}
	at := len(p.text)
	p.text = append(p.text, b...)
	return unsafe.String(unsafe.SliceData(p.text[at:]), len(b))
}

// parseStringValue parses a string that is a value.
func (p *jsonParser) parseStringValue() (Value, error) {
	s, ascii, err := p.parseStringASCII()
	if err != nil {
		return Undefined, err
	}
	if s == "" {
		return Str(emptyString), nil
	}
	if p.doc != nil {
		return jsonKept[struct{}](p, s), nil
	}
	if !ascii {
		// WTF-8 joined from an escape's pairs is what NewString reads, as it
		// reads any other.
		ascii, length := scanString(s)
		out := p.newString()
		out.s, out.length, out.ascii = s, length, ascii
		if !ascii {
			out.endsHigh, out.startsLow = wtf8.UnpairedEnds(s)
		}
		return Str(out), nil
	}
	out := p.newString()
	out.s, out.length, out.ascii = s, len(s), true
	return Str(out), nil
}

// jsonMaxStrs is the most strings made at once.
const jsonMaxStrs = 32

// newString is a new empty String. A document's strings are made a batch at a
// time, which is one allocation for many, and a string that outlives the rest
// holds its batch, as it holds the document its text is a slice of. So that
// what the batches of a document hold together is never more than its size
// again, whichever strings outlive it -- one of each record's ten had held
// every String of a document, four times its size -- they take strRoom's
// bytes in all, and the strings past that one allocation each. A batch is
// smaller than what is left of the document too, which has room for that
// many strings.
func (p *jsonParser) newString() *String {
	if len(p.strs) == 0 {
		size := int(unsafe.Sizeof(String{}))
		n := min((len(p.src)-p.pos)/(2*size), p.strRoom/size, jsonMaxStrs)
		if n < 2 {
			return new(String)
		}
		p.strRoom -= n * size
		p.strs = make([]String, n)
	}
	s := &p.strs[0]
	p.strs = p.strs[1:]
	return s
}

// parseUnicodeEscape reads \uXXXX, combining a surrogate pair when the next
// escape completes one.
func (p *jsonParser) parseUnicodeEscape() (rune, error) {
	if p.pos+4 >= len(p.src) {
		return 0, p.rt.throwSyntaxError("truncated \\u escape in JSON")
	}
	v, err := strconv.ParseUint(p.src[p.pos+1:p.pos+5], 16, 32)
	if err != nil {
		return 0, p.rt.throwSyntaxError("invalid \\u escape in JSON at position %d", p.pos)
	}
	p.pos += 5
	r := rune(v)
	if r >= 0xD800 && r <= 0xDBFF && strings.HasPrefix(p.src[p.pos:], `\u`) && p.pos+6 <= len(p.src) {
		if lo, err := strconv.ParseUint(p.src[p.pos+2:p.pos+6], 16, 32); err == nil {
			if lo >= 0xDC00 && lo <= 0xDFFF {
				p.pos += 6
				return 0x10000 + (r-0xD800)<<10 + (rune(lo) - 0xDC00), nil
			}
		}
	}
	return r, nil
}
