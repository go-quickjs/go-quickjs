package bytecode

import (
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"
)

// Script is the source text a set of functions was compiled from: a script, a
// module, or the code one eval or Function call compiled. Every function in it
// shares it, and a stack trace turns an instruction's position in it into a
// line and a column.
type Script struct {
	// Name is the file or origin name a stack trace shows.
	Name string
	// EvalOrigin is set for the code of an eval or a Function call, and says
	// where it was compiled, as a stack trace shows it: "eval at f
	// (main.js:3:9)".
	EvalOrigin string
	// Referrer is what an import() in this code is resolved against, as the
	// module loader's referrer: a module's specifier, a script's name, empty
	// for code with no name ("<eval>"), and for the code of an eval or a
	// Function call, the referrer of the code that called it.
	Referrer string
	// Comments are what the source's //# sourceURL= and
	// //# sourceMappingURL= comments say, and nil when it has neither.
	Comments *SourceComments

	// Own says the text was compiled for one runtime, which alone runs its code:
	// what that takes is the runtime's script's, where a Program's, which
	// runtimes share, is the host's. HostText says that the text itself is the
	// host's all the same, which it gave to be run (Eval) and may give others.
	Own, HostText bool

	text string
	// lineStarts holds the byte offset at which each line begins, made by
	// lineOnce when a position is first asked for: a compile needs none,
	// and most scripts never report a position. Functions of a compiled
	// Program may run in several runtimes at once.
	lineOnce   sync.Once
	lineStarts []int32
	// lineCount is how many lineStarts has, for who does not make them (Kept).
	lineCount atomic.Int32
	// lineOffset and columnOffset place the text within a larger file, as
	// node:vm's options of those names do: every line is lineOffset further
	// down, and the first is columnOffset further right.
	lineOffset, columnOffset int32
}

// SourceComments are what a source's //# sourceURL= and
// //# sourceMappingURL= comments say: the name it gives itself, which stack
// traces and debuggers call it by, an eval's code with no word of where it
// was evaluated; and the source map it names. It has ast.SourceComments's
// fields, so that the compiler hands the parser's on as they are.
type SourceComments struct {
	SourceURL, SourceMapURL string
}

// SourceURL is the name the source gave itself with a //# sourceURL=
// comment, or empty.
func (s *Script) SourceURL() string {
	if s.Comments == nil {
		return ""
	}
	return s.Comments.SourceURL
}

// SourceMapURL is the source map a //# sourceMappingURL= comment names, or
// empty.
func (s *Script) SourceMapURL() string {
	if s.Comments == nil {
		return ""
	}
	return s.Comments.SourceMapURL
}

// SetOffset places the script's text within a larger file: its first line is
// line lineOffset+1 and starts at column columnOffset+1.
func (s *Script) SetOffset(lineOffset, columnOffset int32) {
	s.lineOffset, s.columnOffset = lineOffset, columnOffset
}

// NewScript returns the script for a source text.
func NewScript(name, text string) *Script {
	s := &Script{Name: name, Referrer: name, text: text}
	if name == "<eval>" {
		s.Referrer = ""
	}
	return s
}

// lines is the offset at which each line begins.
func (s *Script) lines() []int32 {
	s.lineOnce.Do(func() {
		s.lineStarts = lineStartsOf(s.text)
		s.lineCount.Store(int32(len(s.lineStarts)))
	})
	return s.lineStarts
}

// lineStartsOf is the offset at which each line of text begins. A line
// ends at each of the language's line terminators, as the lexer counts
// them for a syntax error's line: LF, CR, U+2028 and U+2029, a CR followed
// by LF ending one line. Text whose every CR is followed by LF, and which
// has no U+2028 or U+2029, is split at its LFs by IndexByte: each of its
// lines starts after an LF.
func lineStartsOf(text string) []int32 {
	lf := strings.Count(text, "\n")
	others := strings.Count(text, "\r") + strings.Count(text, "\u2028") + strings.Count(text, "\u2029")
	if others > 0 {
		others -= strings.Count(text, "\r\n")
	}
	starts := make([]int32, 1, 1+lf+others)
	if others == 0 {
		for p := 0; ; {
			i := strings.IndexByte(text[p:], '\n')
			if i < 0 {
				return starts
			}
			p += i + 1
			starts = append(starts, int32(p))
		}
	}
	for i := 0; i < len(text); {
		switch c := text[i]; {
		case c == '\n':
			i++
		case c == '\r':
			i++
			if i < len(text) && text[i] == '\n' {
				i++
			}
		case c == 0xE2 && i+2 < len(text) && text[i+1] == 0x80 && (text[i+2] == 0xA8 || text[i+2] == 0xA9):
			// U+2028 and U+2029, encoded.
			i += 3
		default:
			i++
			continue
		}
		starts = append(starts, int32(i))
	}
	return starts
}

// Offsets are where the script's text is placed within a larger file: how
// many lines down it starts, and how many columns in.
func (s *Script) Offsets() (line, col int32) { return s.lineOffset, s.columnOffset }

// Text is the script's source text, or empty when it is not known.
func (s *Script) Text() string { return s.text }

// HasText reports whether the script's text is known, without which no
// position in it is.
func (s *Script) HasText() bool { return s != nil && s.text != "" }

// Offset returns a byte offset as a count of UTF-16 code units, which is how
// JavaScript measures a position in source text.
func (s *Script) Offset(pos int32) int32 {
	if !s.HasText() || pos < 0 || int(pos) > len(s.text) {
		return 0
	}
	n := int32(0)
	for p := 0; p < int(pos); {
		r, size := utf8.DecodeRuneInString(s.text[p:])
		n++
		if r > 0xFFFF {
			n++
		}
		p += size
	}
	return n
}

// Position returns the 1-based line and column of a byte offset, or zeros when
// the text is not known. The column counts UTF-16 code units, as a JavaScript
// position does, so a character outside the Basic Multilingual Plane counts
// twice.
func (s *Script) Position(pos int32) (line, col int32) {
	if !s.HasText() || pos < 0 || int(pos) > len(s.text) {
		return 0, 0
	}
	lines := s.lines()
	i := sort.Search(len(lines), func(i int) bool { return lines[i] > pos }) - 1
	col = 1
	for p := int(lines[i]); p < int(pos); {
		r, size := utf8.DecodeRuneInString(s.text[p:])
		if r > 0xFFFF {
			col += 2
		} else {
			col++
		}
		p += size
	}
	if i == 0 {
		col += s.columnOffset
	}
	return int32(i+1) + s.lineOffset, col
}
