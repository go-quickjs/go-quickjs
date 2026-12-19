package lexer

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/go-quickjs/go-quickjs/internal/ucd"
	"github.com/go-quickjs/go-quickjs/internal/wtf8"
)

// Error is a syntax error produced while scanning.
type Error struct {
	Msg  string
	Pos  int
	Line int
	Col  int
}

func (e *Error) Error() string {
	return fmt.Sprintf("SyntaxError: %s (line %d, column %d)", e.Msg, e.Line, e.Col)
}

// Lexer scans ECMAScript source text into tokens.
//
// Callers drive it one token at a time with Next. Because '/' and '}' are
// ambiguous without grammatical context, the parser calls ScanRegExp or
// ScanTemplateTail instead of Next when it knows which reading applies.
type Lexer struct {
	src  string
	pos  int // byte offset of the next byte to read
	line int
	// lineStart is the byte offset of the current line's first byte, used to
	// derive columns without scanning from the top of the file.
	lineStart int
	// nlBefore records whether a line terminator was skipped before the token
	// currently being scanned.
	nlBefore bool
	// legacyEscape records that the string being scanned used an escape that
	// predates strict mode, which the parser rejects where strict mode applies.
	legacyEscape bool
	// html enables the comments Annex B keeps for pages that hid their
	// scripts from browsers that predated them: <!-- anywhere, and --> at the
	// start of a line. A module has neither.
	html bool
	// inputStart is where the first token may begin, past a hashbang.
	inputStart int
	// identEscaped records that the identifier name last scanned was written
	// with an escape.
	identEscaped bool
	// magic is the magic comments read so far, nil until there is one,
	// which few sources have.
	magic *magicComments
	// cooked is where the value of a literal that differs from its text
	// is built, kept from literal to literal: a value then costs one
	// allocation of its own size, not a builder's doublings.
	cooked cookedBuf
}

// cookedBuf is what an escape's value is written to, over a buffer that
// outlives the value made from it.
type cookedBuf struct{ b []byte }

func (c *cookedBuf) reset()               { c.b = c.b[:0] }
func (c *cookedBuf) writeByte(x byte)     { c.b = append(c.b, x) }
func (c *cookedBuf) writeString(s string) { c.b = append(c.b, s...) }
func (c *cookedBuf) writeRune(r rune)     { c.b = utf8.AppendRune(c.b, r) }
func (c *cookedBuf) String() string       { return string(c.b) }

// magicComments are a source's //# sourceURL= and //# sourceMappingURL=
// comments, each the last one in the source, and where it was, so that a
// region scanned twice changes nothing.
type magicComments struct {
	sourceURL, sourceMapURL       string
	sourceURLPos, sourceMapURLPos int
}

// AllowHTMLComments makes <!-- start a single-line comment anywhere, and -->
// at the start of a line, as Annex B does for scripts.
func (l *Lexer) AllowHTMLComments() { l.html = true }

// New returns a Lexer over src.
func New(src string) *Lexer {
	l := &Lexer{src: src, line: 1}
	// A UTF-8 BOM is skipped, the first line starting after it, so that a
	// hashbang may follow it and its columns are counted without it. The
	// positions are src's still, which the compiler slices a function's
	// text from.
	if strings.HasPrefix(src, "\uFEFF") {
		l.pos = len("\uFEFF")
		l.lineStart = l.pos
	}
	// A hashbang is a comment, and only at the very start: it is there so that
	// a script can be run directly by a shell, which is why nothing may precede
	// it -- not even whitespace.
	if strings.HasPrefix(src[l.pos:], "#!") {
		l.pos += 2
		for !l.atEnd() {
			r, size := l.peekRune()
			if r == '\n' || r == '\r' || r == 0x2028 || r == 0x2029 {
				break
			}
			l.pos += size
		}
	}
	l.inputStart = l.pos
	return l
}

// Pos returns the current byte offset.
func (l *Lexer) Pos() int { return l.pos }

// Seek rewinds or advances the scanner to a position previously obtained from
// Pos, Line and LineStart. The parser uses it to re-scan a region it had to
// look ahead over.
//
// The caller supplies lineStart rather than letting the lexer recover it,
// because searching backwards for the preceding newline would be linear in the
// length of the line and this is called once per identifier.
func (l *Lexer) Seek(pos, line, lineStart int) {
	l.pos = pos
	l.line = line
	l.lineStart = lineStart
}

// LineAt returns the 1-based line of byte offset pos, and the offset its
// line starts at, counting line terminators as the scanner does: LF, CR,
// CRLF as one, LS and PS. It reads the source from its start, so it is
// for reporting a position to a human, not for scanning.
func (l *Lexer) LineAt(pos int) (line, lineStart int) {
	line = 1
	pos = min(pos, len(l.src))
	for i := 0; i < pos; {
		switch c := l.src[i]; {
		case c == '\n':
			i++
			line, lineStart = line+1, i
		case c == '\r':
			i++
			if i < len(l.src) && l.src[i] == '\n' {
				i++
			}
			line, lineStart = line+1, i
		case c >= utf8.RuneSelf:
			r, size := utf8.DecodeRuneInString(l.src[i:])
			i += size
			if r == 0x2028 || r == 0x2029 {
				line, lineStart = line+1, i
			}
		default:
			i++
		}
	}
	return line, lineStart
}

// Line returns the current 1-based line number.
func (l *Lexer) Line() int { return l.line }

// LineStart returns the byte offset of the current line's first byte.
func (l *Lexer) LineStart() int { return l.lineStart }

func (l *Lexer) errf(pos int, format string, args ...any) *Error {
	return &Error{
		Msg:  fmt.Sprintf(format, args...),
		Pos:  pos,
		Line: l.line,
		Col:  l.Column(pos, l.lineStart),
	}
}

// Column returns the 1-based column of pos, given the byte offset of the start
// of its line, in UTF-16 code units as a JavaScript position counts it: a
// character outside the Basic Multilingual Plane counts twice, as in a stack
// trace's column (bytecode.Script.Position). It is called only when reporting
// a position to a human, because counting for every token would make scanning
// quadratic in line length.
func (l *Lexer) Column(pos, lineStart int) int {
	if pos > len(l.src) {
		pos = len(l.src)
	}
	if lineStart > pos {
		lineStart = pos
	}
	col := 1
	for _, r := range l.src[lineStart:pos] {
		col++
		if r > 0xFFFF {
			col++
		}
	}
	return col
}

func (l *Lexer) atEnd() bool { return l.pos >= len(l.src) }

// peekByte returns the byte at offset, or 0 at end of input. Returning 0 rather
// than panicking keeps the hot scanning paths free of bounds checks.
func (l *Lexer) peekByte(offset int) byte {
	if l.pos+offset >= len(l.src) {
		return 0
	}
	return l.src[l.pos+offset]
}

// peekRune decodes the rune at the current position.
func (l *Lexer) peekRune() (rune, int) {
	if l.atEnd() {
		return -1, 0
	}
	if c := l.src[l.pos]; c < utf8.RuneSelf {
		return rune(c), 1
	}
	return utf8.DecodeRuneInString(l.src[l.pos:])
}

func (l *Lexer) newline() {
	l.line++
	l.lineStart = l.pos
	l.nlBefore = true
}

// skipSpaceSlow consumes comments, HTML comments, non-ASCII whitespace, and
// any following whitespace/comments starting from pos.
func (l *Lexer) skipSpaceSlow(pos int, atStart, nlBefore bool) (int, bool, error) {
	src := l.src
	n := len(src)
	for pos < n {
		c := src[pos]
		switch c {
		case ' ', '\t', '\v', '\f':
			pos++
		case '\n':
			pos++
			l.line++
			l.lineStart = pos
			nlBefore = true
		case '\r':
			pos++
			if pos < n && src[pos] == '\n' {
				pos++
			}
			l.line++
			l.lineStart = pos
			nlBefore = true
		case '<':
			if !l.html || pos+3 >= n || src[pos+1] != '!' || src[pos+2] != '-' || src[pos+3] != '-' {
				l.pos = pos
				l.nlBefore = nlBefore
				return pos, nlBefore, nil
			}
			pos = l.skipLineCommentFrom(pos + 4)
		case '-':
			// --> is a comment only where nothing but whitespace and comments
			// precede it on its line.
			if !l.html || !(atStart || nlBefore) || pos+2 >= n || src[pos+1] != '-' || src[pos+2] != '>' {
				l.pos = pos
				l.nlBefore = nlBefore
				return pos, nlBefore, nil
			}
			pos = l.skipLineCommentFrom(pos + 3)
		case '/':
			if pos+1 >= n {
				l.pos = pos
				l.nlBefore = nlBefore
				return pos, nlBefore, nil
			}
			switch src[pos+1] {
			case '/':
				start := pos
				pos = l.skipLineCommentFrom(pos + 2)
				l.pos = pos
				l.magicComment(start)
			case '*':
				start := pos
				pos += 2
				if end, lines, lineStart, ok := l.blockCommentEnd(pos); ok {
					// A line feed inside a comment still counts as one, as
					// the loop below counts each.
					if lines > 0 {
						l.line += lines
						l.lineStart = lineStart
						nlBefore = true
					}
					pos = end
					break
				}
				for {
					if pos >= n {
						l.pos = pos
						return pos, nlBefore, l.errf(start, "unterminated comment")
					}
					bc := src[pos]
					if bc == '*' && pos+1 < n && src[pos+1] == '/' {
						pos += 2
						break
					}
					// A line terminator inside a comment still counts as one:
					// it is what makes `a/*
					// */b` two statements rather than one.
					if bc == '\n' {
						pos++
						l.line++
						l.lineStart = pos
						nlBefore = true
						continue
					}
					if bc == '\r' {
						pos++
						if pos < n && src[pos] == '\n' {
							pos++
						}
						l.line++
						l.lineStart = pos
						nlBefore = true
						continue
					}
					if bc >= utf8.RuneSelf {
						r, size := utf8.DecodeRuneInString(src[pos:])
						pos += size
						if r == 0x2028 || r == 0x2029 {
							l.line++
							l.lineStart = pos
							nlBefore = true
						}
						continue
					}
					pos++
				}
			default:
				l.pos = pos
				l.nlBefore = nlBefore
				return pos, nlBefore, nil
			}
		default:
			if c < utf8.RuneSelf {
				l.pos = pos
				l.nlBefore = nlBefore
				return pos, nlBefore, nil
			}
			r, size := utf8.DecodeRuneInString(src[pos:])
			switch {
			case r == 0x2028 || r == 0x2029:
				pos += size
				l.line++
				l.lineStart = pos
				nlBefore = true
			case r == 0xFEFF || ucd.IsSpaceSeparator(r):
				pos += size
			default:
				l.pos = pos
				l.nlBefore = nlBefore
				return pos, nlBefore, nil
			}
		}
	}
	l.pos = pos
	l.nlBefore = nlBefore
	return pos, nlBefore, nil
}

// magicComment records a single-line comment that names the source --
// //# sourceURL=name -- or its source map -- //# sourceMappingURL=url --
// as V8 reads them: # or the older @ and whitespace, the name, = and a
// value that is the rest of the line but for whitespace around it, with
// none inside it. The last one in the source counts.
func (l *Lexer) magicComment(start int) {
	text := l.src[start+2 : l.pos]
	if len(text) < 2 || text[0] != '#' && text[0] != '@' || text[1] != ' ' && text[1] != '\t' {
		return
	}
	text = strings.TrimLeft(text[1:], " \t")
	mapping := false
	switch {
	case strings.HasPrefix(text, "sourceURL="):
		text = text[len("sourceURL="):]
	case strings.HasPrefix(text, "sourceMappingURL="):
		text, mapping = text[len("sourceMappingURL="):], true
	default:
		return
	}
	value := strings.Trim(text, " \t\v\f")
	if value == "" || strings.ContainsAny(value, " \t\v\f") {
		return
	}
	if l.magic == nil {
		l.magic = &magicComments{}
	}
	url, at := &l.magic.sourceURL, &l.magic.sourceURLPos
	if mapping {
		url, at = &l.magic.sourceMapURL, &l.magic.sourceMapURLPos
	}
	if start+1 < *at {
		return
	}
	*url, *at = value, start+1
}

// SourceURL is the name the source gave itself with a //# sourceURL=
// comment, or empty.
func (l *Lexer) SourceURL() string {
	if l.magic == nil {
		return ""
	}
	return l.magic.sourceURL
}

// SourceMapURL is the source map a //# sourceMappingURL= comment names, or
// empty.
func (l *Lexer) SourceMapURL() string {
	if l.magic == nil {
		return ""
	}
	return l.magic.sourceMapURL
}

// skipLineCommentFrom consumes a single-line comment from pos, up to but not
// including the line terminator that ends it, and returns the new position.
//
// The comment's text is searched, not stepped through a byte at a time
// (strings.IndexByte): for its line feed, then, before that, a carriage
// return or 0xE2, which U+2028 and U+2029 begin with. Any other 0xE2
// begins a character of the comment, which goes on.
func (l *Lexer) skipLineCommentFrom(pos int) int {
	src := l.src
	text := src[pos:]
	end := strings.IndexByte(text, '\n')
	if end < 0 {
		end = len(text)
	}
	if i := strings.IndexByte(text[:end], '\r'); i >= 0 {
		end = i
	}
	for i := strings.IndexByte(text[:end], 0xE2); i >= 0; {
		if lineTerminatorWidth(src, pos+i) != 0 {
			return pos + i
		}
		j := strings.IndexByte(text[i+1:end], 0xE2)
		if j < 0 {
			break
		}
		i += 1 + j
	}
	return pos + end
}

// blockCommentEnd finds the end of a block comment whose text starts at
// pos: the position past its `*/`, how many line feeds the text holds, and
// where the line after the last of them starts, each by a search of the
// text rather than a step through it a byte at a time. It reports false
// where that does not settle it: no `*/`, or a carriage return or 0xE2 in
// the text -- a line break of another kind, or a character that may be
// one -- which skipSpaceSlow's loop steps through as before.
func (l *Lexer) blockCommentEnd(pos int) (end, lines, lineStart int, ok bool) {
	rest := l.src[pos:]
	i := strings.Index(rest, "*/")
	if i < 0 {
		return 0, 0, 0, false
	}
	text := rest[:i]
	if strings.IndexByte(text, '\r') >= 0 || strings.IndexByte(text, 0xE2) >= 0 {
		return 0, 0, 0, false
	}
	if lines = strings.Count(text, "\n"); lines > 0 {
		lineStart = pos + strings.LastIndexByte(text, '\n') + 1
	}
	return pos + i + 2, lines, lineStart, true
}

func isLineTerminatorByte(c byte) bool { return c == '\n' || c == '\r' }

// tokenStartByte are the bytes NextInto stops its skip of spaces and
// comments at without a second look: ASCII past the space but '/', '<'
// and '-', which may begin a comment. A byte past ASCII may begin a space
// of Unicode's, and the rest are spaces and line breaks or stand alone.
var tokenStartByte = func() (t [256]bool) {
	for c := '!'; c < utf8.RuneSelf; c++ {
		t[c] = c != '/' && c != '<' && c != '-'
	}
	return t
}()

// stringStops are the bytes a double-quoted and a single-quoted string
// literal's scan stops at: its quote, a backslash, LF, CR and 0xE2, which
// U+2028 and U+2029 begin with.
var stringStops = func() (t [2][256]bool) {
	for i, q := range []byte{'"', '\''} {
		for _, c := range []byte{q, '\\', '\n', '\r', 0xE2} {
			t[i][c] = true
		}
	}
	return t
}()

// lineTerminatorWidth reports the width in bytes of a line terminator starting
// at i, or 0 if there is none.
//
// U+2028 and U+2029 are line terminators too, which matters wherever a
// construct may not span a line: a regular expression literal ends at one just
// as it does at a newline, even though they are invisible in most editors.
func lineTerminatorWidth(src string, i int) int {
	if i >= len(src) {
		return 0
	}
	if isLineTerminatorByte(src[i]) {
		return 1
	}
	// Both are three bytes in UTF-8 and share their first two.
	if i+2 < len(src) && src[i] == 0xE2 && src[i+1] == 0x80 &&
		(src[i+2] == 0xA8 || src[i+2] == 0xA9) {
		return 3
	}
	return 0
}

// Next scans and returns the next token, treating '/' as a division operator.
func (l *Lexer) Next() (Token, error) {
	var tok Token
	err := l.NextInto(&tok)
	return tok, err
}

// NextInto is Next, the token scanned into *tok: a token is some hundred
// bytes, which the parser had copied out of each scanner, out of Next and
// into its own, three times a token.
func (l *Lexer) NextInto(tok *Token) error {
	src := l.src
	pos := l.pos
	n := len(src)
	startPos := pos
	nlBefore := false

	for pos < n {
		c := src[pos]
		// Most tokens follow no space at all, and begin with a byte that
		// begins no space or comment either: one look settles them.
		if tokenStartByte[c] {
			break
		}
		if c > ' ' {
			if c == '/' {
				if pos+1 >= n || (src[pos+1] != '/' && src[pos+1] != '*') {
					break
				}
			} else if c == '-' {
				if !l.html || !(startPos == l.inputStart || nlBefore) || pos+2 >= n || src[pos+1] != '-' || src[pos+2] != '>' {
					break
				}
			} else if c == '<' {
				if !l.html || pos+3 >= n || src[pos+1] != '!' || src[pos+2] != '-' || src[pos+3] != '-' {
					break
				}
			}
			var err error
			pos, nlBefore, err = l.skipSpaceSlow(pos, startPos == l.inputStart, nlBefore)
			if err != nil {
				return err
			}
			break
		}
		if c == ' ' || c == '\t' || c == '\v' || c == '\f' {
			pos++
			continue
		}
		if c == '\n' {
			pos++
			l.line++
			l.lineStart = pos
			nlBefore = true
			// A line's indentation, eight spaces at a look.
			for pos+8 <= n && src[pos:pos+8] == "        " {
				pos += 8
			}
			continue
		}
		if c == '\r' {
			pos++
			if pos < n && src[pos] == '\n' {
				pos++
			}
			l.line++
			l.lineStart = pos
			nlBefore = true
			continue
		}
		break
	}
	l.nlBefore = nlBefore

	prevKind := tok.Kind
	if prevKind >= Number && prevKind <= Regexp {
		tok.Num = 0
		tok.Raw = ""
		tok.Flags = ""
		tok.TemplateValid = false
		tok.LegacyEscape = false
	}
	tok.Escaped = false
	tok.Code = TokNone
	tok.Pos = pos
	tok.Line = l.line
	tok.LineStart = l.lineStart
	tok.NewlineBefore = nlBefore

	if pos >= n {
		l.pos = pos
		tok.Kind = EOF
		tok.Value = ""
		return nil
	}

	c := src[pos]

	// Fast path for ASCII identifiers and keywords (the most frequent tokens).
	if identStartByte[c] {
		start := pos
		pos++
		for pos < n && identPartByte[src[pos]] {
			pos++
		}
		if pos == n || (src[pos] < utf8.RuneSelf && src[pos] != '\\') {
			name := src[start:pos]
			l.pos = pos
			tok.Value = name
			if len(name) >= 2 && len(name) <= 10 {
				if code := lookupReservedWord(name); code != TokNone {
					tok.Kind = Keyword
					tok.Code = code
					return nil
				}
			}
			tok.Kind = Ident
			return nil
		}
		l.pos = start
		return l.scanIdentToken(tok)
	}

	switch c {
	case '(':
		l.pos = pos + 1
		tok.Kind, tok.Code, tok.Value = Punct, TokLParen, "("
		return nil
	case ')':
		l.pos = pos + 1
		tok.Kind, tok.Code, tok.Value = Punct, TokRParen, ")"
		return nil
	case ',':
		l.pos = pos + 1
		tok.Kind, tok.Code, tok.Value = Punct, TokComma, ","
		return nil
	case ';':
		l.pos = pos + 1
		tok.Kind, tok.Code, tok.Value = Punct, TokSemi, ";"
		return nil
	case '{':
		l.pos = pos + 1
		tok.Kind, tok.Code, tok.Value = Punct, TokLBrace, "{"
		return nil
	case '}':
		l.pos = pos + 1
		tok.Kind, tok.Code, tok.Value = Punct, TokRBrace, "}"
		return nil
	case '[':
		l.pos = pos + 1
		tok.Kind, tok.Code, tok.Value = Punct, TokLBracket, "["
		return nil
	case ']':
		l.pos = pos + 1
		tok.Kind, tok.Code, tok.Value = Punct, TokRBracket, "]"
		return nil
	case ':':
		l.pos = pos + 1
		tok.Kind, tok.Code, tok.Value = Punct, TokColon, ":"
		return nil
	case '~':
		l.pos = pos + 1
		tok.Kind, tok.Code, tok.Value = Punct, TokTilde, "~"
		return nil
	case '@':
		l.pos = pos + 1
		tok.Kind, tok.Code, tok.Value = Punct, TokAt, "@"
		return nil
	case '.':
		if pos+1 < n {
			c1 := src[pos+1]
			if c1 >= '0' && c1 <= '9' {
				l.pos = pos
				return l.scanNumber(tok)
			}
			if c1 == '.' && pos+2 < n && src[pos+2] == '.' {
				l.pos = pos + 3
				tok.Kind, tok.Code, tok.Value = Punct, TokEllipsis, "..."
				return nil
			}
		}
		l.pos = pos + 1
		tok.Kind, tok.Code, tok.Value = Punct, TokDot, "."
		return nil
	case '=':
		if pos+1 < n {
			switch src[pos+1] {
			case '=':
				if pos+2 < n && src[pos+2] == '=' {
					l.pos = pos + 3
					tok.Kind, tok.Code, tok.Value = Punct, TokStrictEq, "==="
					return nil
				}
				l.pos = pos + 2
				tok.Kind, tok.Code, tok.Value = Punct, TokEq, "=="
				return nil
			case '>':
				l.pos = pos + 2
				tok.Kind, tok.Code, tok.Value = Punct, TokArrow, "=>"
				return nil
			}
		}
		l.pos = pos + 1
		tok.Kind, tok.Code, tok.Value = Punct, TokAssign, "="
		return nil
	case '!':
		if pos+1 < n && src[pos+1] == '=' {
			if pos+2 < n && src[pos+2] == '=' {
				l.pos = pos + 3
				tok.Kind, tok.Code, tok.Value = Punct, TokStrictNeq, "!=="
				return nil
			}
			l.pos = pos + 2
			tok.Kind, tok.Code, tok.Value = Punct, TokNeq, "!="
			return nil
		}
		l.pos = pos + 1
		tok.Kind, tok.Code, tok.Value = Punct, TokNot, "!"
		return nil
	case '+':
		if pos+1 < n {
			switch src[pos+1] {
			case '+':
				l.pos = pos + 2
				tok.Kind, tok.Code, tok.Value = Punct, TokInc, "++"
				return nil
			case '=':
				l.pos = pos + 2
				tok.Kind, tok.Code, tok.Value = Punct, TokPlusEq, "+="
				return nil
			}
		}
		l.pos = pos + 1
		tok.Kind, tok.Code, tok.Value = Punct, TokPlus, "+"
		return nil
	case '-':
		if pos+1 < n {
			switch src[pos+1] {
			case '-':
				l.pos = pos + 2
				tok.Kind, tok.Code, tok.Value = Punct, TokDec, "--"
				return nil
			case '=':
				l.pos = pos + 2
				tok.Kind, tok.Code, tok.Value = Punct, TokMinusEq, "-="
				return nil
			}
		}
		l.pos = pos + 1
		tok.Kind, tok.Code, tok.Value = Punct, TokMinus, "-"
		return nil
	case '"', '\'':
		l.pos = pos
		return l.scanString(tok, c)
	case '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		l.pos = pos
		return l.scanNumber(tok)
	case '&':
		if pos+1 < n {
			switch src[pos+1] {
			case '&':
				if pos+2 < n && src[pos+2] == '=' {
					l.pos = pos + 3
					tok.Kind, tok.Code, tok.Value = Punct, TokLogAndEq, "&&="
					return nil
				}
				l.pos = pos + 2
				tok.Kind, tok.Code, tok.Value = Punct, TokLogAnd, "&&"
				return nil
			case '=':
				l.pos = pos + 2
				tok.Kind, tok.Code, tok.Value = Punct, TokBitAndEq, "&="
				return nil
			}
		}
		l.pos = pos + 1
		tok.Kind, tok.Code, tok.Value = Punct, TokBitAnd, "&"
		return nil
	case '|':
		if pos+1 < n {
			switch src[pos+1] {
			case '|':
				if pos+2 < n && src[pos+2] == '=' {
					l.pos = pos + 3
					tok.Kind, tok.Code, tok.Value = Punct, TokLogOrEq, "||="
					return nil
				}
				l.pos = pos + 2
				tok.Kind, tok.Code, tok.Value = Punct, TokLogOr, "||"
				return nil
			case '=':
				l.pos = pos + 2
				tok.Kind, tok.Code, tok.Value = Punct, TokBitOrEq, "|="
				return nil
			}
		}
		l.pos = pos + 1
		tok.Kind, tok.Code, tok.Value = Punct, TokBitOr, "|"
		return nil
	case '<':
		if pos+1 < n {
			switch src[pos+1] {
			case '=':
				l.pos = pos + 2
				tok.Kind, tok.Code, tok.Value = Punct, TokLE, "<="
				return nil
			case '<':
				if pos+2 < n && src[pos+2] == '=' {
					l.pos = pos + 3
					tok.Kind, tok.Code, tok.Value = Punct, TokShlEq, "<<="
					return nil
				}
				l.pos = pos + 2
				tok.Kind, tok.Code, tok.Value = Punct, TokShl, "<<"
				return nil
			}
		}
		l.pos = pos + 1
		tok.Kind, tok.Code, tok.Value = Punct, TokLT, "<"
		return nil
	case '>':
		if pos+1 < n {
			switch src[pos+1] {
			case '=':
				l.pos = pos + 2
				tok.Kind, tok.Code, tok.Value = Punct, TokGE, ">="
				return nil
			case '>':
				if pos+2 < n {
					switch src[pos+2] {
					case '>':
						if pos+3 < n && src[pos+3] == '=' {
							l.pos = pos + 4
							tok.Kind, tok.Code, tok.Value = Punct, TokUShrEq, ">>>="
							return nil
						}
						l.pos = pos + 3
						tok.Kind, tok.Code, tok.Value = Punct, TokUShr, ">>>"
						return nil
					case '=':
						l.pos = pos + 3
						tok.Kind, tok.Code, tok.Value = Punct, TokShrEq, ">>="
						return nil
					}
				}
				l.pos = pos + 2
				tok.Kind, tok.Code, tok.Value = Punct, TokShr, ">>"
				return nil
			}
		}
		l.pos = pos + 1
		tok.Kind, tok.Code, tok.Value = Punct, TokGT, ">"
		return nil
	case '?':
		if pos+1 < n {
			switch src[pos+1] {
			case '?':
				if pos+2 < n && src[pos+2] == '=' {
					l.pos = pos + 3
					tok.Kind, tok.Code, tok.Value = Punct, TokNullishEq, "??="
					return nil
				}
				l.pos = pos + 2
				tok.Kind, tok.Code, tok.Value = Punct, TokNullish, "??"
				return nil
			case '.':
				// `?.3` is a ternary followed by .3, not optional chaining.
				if pos+2 >= n || !isDigit(src[pos+2]) {
					l.pos = pos + 2
					tok.Kind, tok.Code, tok.Value = Punct, TokOptChain, "?."
					return nil
				}
			}
		}
		l.pos = pos + 1
		tok.Kind, tok.Code, tok.Value = Punct, TokQuestion, "?"
		return nil
	case '*':
		if pos+1 < n {
			switch src[pos+1] {
			case '*':
				if pos+2 < n && src[pos+2] == '=' {
					l.pos = pos + 3
					tok.Kind, tok.Code, tok.Value = Punct, TokExpEq, "**="
					return nil
				}
				l.pos = pos + 2
				tok.Kind, tok.Code, tok.Value = Punct, TokExp, "**"
				return nil
			case '=':
				l.pos = pos + 2
				tok.Kind, tok.Code, tok.Value = Punct, TokStarEq, "*="
				return nil
			}
		}
		l.pos = pos + 1
		tok.Kind, tok.Code, tok.Value = Punct, TokStar, "*"
		return nil
	case '/':
		if pos+1 < n && src[pos+1] == '=' {
			l.pos = pos + 2
			tok.Kind, tok.Code, tok.Value = Punct, TokSlashEq, "/="
			return nil
		}
		l.pos = pos + 1
		tok.Kind, tok.Code, tok.Value = Punct, TokSlash, "/"
		return nil
	case '%':
		if pos+1 < n && src[pos+1] == '=' {
			l.pos = pos + 2
			tok.Kind, tok.Code, tok.Value = Punct, TokModEq, "%="
			return nil
		}
		l.pos = pos + 1
		tok.Kind, tok.Code, tok.Value = Punct, TokMod, "%"
		return nil
	case '^':
		if pos+1 < n && src[pos+1] == '=' {
			l.pos = pos + 2
			tok.Kind, tok.Code, tok.Value = Punct, TokBitXorEq, "^="
			return nil
		}
		l.pos = pos + 1
		tok.Kind, tok.Code, tok.Value = Punct, TokBitXor, "^"
		return nil
	case '`':
		l.pos = pos
		return l.scanTemplate(tok, true)
	case '#':
		l.pos = pos + 1
		name, err := l.scanIdentName()
		if err != nil {
			return err
		}
		tok.Kind, tok.Value = PrivateIdent, name
		return nil
	case '\\':
		l.pos = pos
		return l.scanIdentToken(tok)
	}

	if c >= utf8.RuneSelf {
		l.pos = pos
		return l.scanIdentToken(tok)
	}

	l.pos = pos + 1
	return l.errf(tok.Pos, "unexpected character %q", rune(c))
}

func (l *Lexer) scanIdentToken(tok *Token) error {
	name, err := l.scanIdentName()
	if err != nil {
		return err
	}
	tok.Value = name
	tok.Escaped = l.identEscaped
	// A name written with escapes is never a keyword (`\u0069f` is an
	// identifier, not `if`), which matters for correctness of `var if`.
	if !tok.Escaped {
		if code := lookupReservedWord(name); code != TokNone {
			tok.Kind = Keyword
			tok.Code = code
			return nil
		}
	}
	tok.Kind = Ident
	return nil
}

// Ahead is the source from where the next token starts, for a parser
// deciding between two readings of the current token: looking at a byte or
// two of it costs far less than lexing the token, and rewinding to lex it
// again. It is empty where that start is not known so cheaply -- a comment,
// or what may be one, or whitespace past ASCII, comes first -- and at the
// end of the source. It leaves the lexer as it is.
func (l *Lexer) Ahead() string {
	src := l.src
	n := len(src)
	for p := l.pos; p < n; p++ {
		c := src[p]
		if c > ' ' {
			if c < utf8.RuneSelf && c != '/' && c != '<' && c != '-' {
				return src[p:]
			}
			rest := src[p:]
			if c >= utf8.RuneSelf || strings.HasPrefix(rest, "//") || strings.HasPrefix(rest, "/*") ||
				strings.HasPrefix(rest, "<!--") || strings.HasPrefix(rest, "-->") {
				return ""
			}
			return rest
		}
		if c != ' ' && c != '\t' && c != '\v' && c != '\f' && c != '\n' && c != '\r' {
			return src[p:]
		}
	}
	return ""
}

// ArrowMayFollow reports whether the next token on the same line may be `=>`.
// It settles almost all identifiers in a couple of byte checks without lexing
// or slicing, returning true conservatively only where a block comment or a
// byte past ASCII, which may be a space, comes first.
//
// Nothing else that may follow an identifier on its line can be followed by
// `=>` there: a `//` comment, and a script's `<!--`, run to the line's end;
// `-->` is a comment only where a line begins, so after an identifier it is
// `--` and `>`; and `/`, `<` or `-` that begins no comment is the next token.
func (l *Lexer) ArrowMayFollow() bool {
	src := l.src
	n := len(src)
	for p := l.pos; p < n; p++ {
		c := src[p]
		if c > ' ' {
			switch c {
			case '=':
				return p+1 < n && src[p+1] == '>'
			case '/':
				return p+1 < n && src[p+1] == '*'
			}
			return c >= utf8.RuneSelf
		}
		if c == ' ' || c == '\t' || c == '\v' || c == '\f' {
			continue
		}
		// A newline (\n or \r) forbids `=>`, and any other control char cannot be `=>`.
		return false
	}
	return false
}

// ColonMayFollow reports whether the next token may be `:`. It settles almost
// all identifier-led statements without lexing or slicing, returning true
// conservatively when a comment or non-ASCII byte intervenes.
func (l *Lexer) ColonMayFollow() bool {
	src := l.src
	n := len(src)
	for p := l.pos; p < n; p++ {
		c := src[p]
		if c > ' ' {
			if c == ':' {
				return true
			}
			return c == '/' || c == '<' || c == '-' || c >= utf8.RuneSelf
		}
		if c == ' ' || c == '\t' || c == '\v' || c == '\f' || c == '\n' || c == '\r' {
			continue
		}
		return false
	}
	return false
}

// ScanRegExp rescans from the start of a token known to begin a regular
// expression literal. The parser calls this when it has just seen '/' in a
// position where an expression may start.
func (l *Lexer) ScanRegExp(start Token) (Token, error) {
	l.pos = start.Pos
	tok := start
	tok.Kind = Regexp
	l.pos++ // consume the opening '/'

	inClass := false
	for {
		if l.atEnd() {
			return tok, l.errf(tok.Pos, "unterminated regular expression")
		}
		c := l.src[l.pos]
		if lineTerminatorWidth(l.src, l.pos) != 0 {
			return tok, l.errf(tok.Pos, "unterminated regular expression")
		}
		switch c {
		case '\\':
			l.pos++
			if l.atEnd() || lineTerminatorWidth(l.src, l.pos) != 0 {
				return tok, l.errf(tok.Pos, "unterminated regular expression")
			}
			_, size := l.peekRune()
			l.pos += size
			continue
		case '[':
			inClass = true
		case ']':
			inClass = false
		case '/':
			// A '/' inside a character class is literal, not the terminator.
			if !inClass {
				body := l.src[start.Pos+1 : l.pos]
				l.pos++
				flagStart := l.pos
				flags, err := l.scanIdentName()
				if err != nil && !l.atEnd() {
					return tok, err
				}
				// The flags are read as written: a unicode escape there is not
				// a flag but an error, because the flags are a token of their
				// own rather than an identifier.
				if strings.Contains(l.src[flagStart:l.pos], "\\") {
					return tok, l.errf(flagStart,
						"a regular expression's flags cannot use an escape sequence")
				}
				tok.Value, tok.Flags = body, flags
				tok.Raw = l.src[start.Pos:l.pos]
				return tok, nil
			}
		}
		_, size := l.peekRune()
		l.pos += size
	}
}

// ScanTemplateTail rescans a '}' as the continuation of a template literal,
// returning the TemplateMid or TemplateTail part that follows it.
func (l *Lexer) ScanTemplateTail(brace Token) (Token, error) {
	l.pos = brace.Pos // position at the '}'
	tok := brace
	err := l.scanTemplate(&tok, false)
	return tok, err
}

// templateValue is a template part's Value: its cooked text where its
// escapes are well formed, and else none for a part NextInto reads, which
// is given a token whose Value is the token before's. A middle or a tail
// part, read from its closing brace's token (ScanTemplateTail), keeps that
// token's Value where it has no cooked text, which nothing reads.
func templateValue(old, cooked string, valid, head bool) string {
	switch {
	case valid:
		return cooked
	case head:
		return ""
	}
	return old
}

// scanTemplate reads one template part. When head is true the scanner is
// positioned at the opening backtick; otherwise it is at the '}' that resumes
// the literal.
func (l *Lexer) scanTemplate(tok *Token, head bool) error {
	start := l.pos
	l.pos++ // consume '`' or '}'
	begin := l.pos
	// A part with no escape, carriage return or ill-formed text is its own
	// value, sliced rather than copied, as a string literal's is; cooked
	// holds a value only once one of those makes it differ.
	cooked := &l.cooked
	differs := false
	// A template part whose cooked value is invalid is still legal in a tagged
	// template, where it surfaces as undefined; we record that rather than fail.
	valid := true

	for {
		if l.atEnd() {
			return l.errf(start, "unterminated template literal")
		}
		c := l.src[l.pos]
		switch c {
		case '`':
			// The literal ends here, so this part is either a complete
			// no-substitution template or the tail of one.
			raw := l.src[start+1 : l.pos]
			value := raw
			if differs {
				value = cooked.String()
			}
			l.pos++
			if head {
				tok.Kind = Template
			} else {
				tok.Kind = TemplateTail
			}
			tok.Raw = normalizeTemplateRaw(raw)
			tok.TemplateValid = valid
			tok.Value = templateValue(tok.Value, value, valid, head)
			return nil
		case '$':
			if l.peekByte(1) == '{' {
				// A substitution follows, so this part is a head or a middle.
				raw := l.src[start+1 : l.pos]
				value := raw
				if differs {
					value = cooked.String()
				}
				l.pos += 2
				if head {
					tok.Kind = TemplateHead
				} else {
					tok.Kind = TemplateMid
				}
				tok.Raw = normalizeTemplateRaw(raw)
				tok.TemplateValid = valid
				tok.Value = templateValue(tok.Value, value, valid, head)
				return nil
			}
			if differs {
				cooked.writeByte('$')
			}
			l.pos++
		case '\\':
			differs = l.startCooked(differs, begin)
			if err := l.scanEscapeIn(cooked, true); err != nil {
				// Defer the error: it is only fatal for untagged templates,
				// which the parser decides.
				valid = false
			}
		case '\r':
			// Line terminators are normalized to \n in both raw and cooked.
			differs = l.startCooked(differs, begin)
			l.pos++
			if l.peekByte(0) == '\n' {
				l.pos++
			}
			cooked.writeByte('\n')
			l.newline()
		case '\n':
			l.pos++
			if differs {
				cooked.writeByte('\n')
			}
			l.newline()
		default:
			r, size := l.peekRune()
			separator := false
			if r >= utf8.RuneSelf {
				if r == utf8.RuneError && size == 1 {
					// Ill-formed text, which the value has U+FFFD for.
					differs = l.startCooked(differs, begin)
				}
				// U+2028 and U+2029 end a line, and stay in the value.
				separator = r == 0x2028 || r == 0x2029
			}
			if differs {
				cooked.writeRune(r)
			}
			l.pos += size
			if separator {
				l.newline()
			}
		}
	}
}

// startCooked has cooked hold the literal's text from begin to here, if it
// does not hold a value already (started), and reports that it does now.
func (l *Lexer) startCooked(started bool, begin int) bool {
	if !started {
		l.cooked.reset()
		l.cooked.writeString(l.src[begin:l.pos])
	}
	return true
}

// normalizeTemplateRaw applies the spec's line-terminator normalization to the
// raw text of a template part.
func normalizeTemplateRaw(raw string) string {
	if !strings.ContainsRune(raw, '\r') {
		return raw
	}
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	return strings.ReplaceAll(raw, "\r", "\n")
}

func (l *Lexer) scanString(tok *Token, quote byte) error {
	src := l.src
	n := len(src)
	start := l.pos
	pos := start + 1
	l.legacyEscape = false

	stops := &stringStops[0]
	if quote == '\'' {
		stops = &stringStops[1]
	}
	// Fast path: scan for the closing quote with no escapes.
	for pos < n {
		c := src[pos]
		if !stops[c] {
			pos++
			continue
		}
		if c == quote {
			l.pos = pos + 1
			tok.Kind = String
			tok.Value = src[start+1 : pos]
			tok.Raw = src[start : pos+1]
			return nil
		}
		if c == '\\' {
			return l.scanStringEscaped(tok, quote, start, pos)
		}
		if c == '\n' || c == '\r' {
			l.pos = pos
			return l.errf(start, "unterminated string literal")
		}
		pos = l.stringSeparator(pos)
	}
	l.pos = pos
	return l.errf(start, "unterminated string literal")
}

// stringSeparator steps over the byte at pos of a string literal, a stop
// that is none of its quote, a backslash or a line break: 0xE2, which
// begins U+2028 and U+2029. Those may stand in a string literal, and end
// a line there as anywhere. It returns the position past what it stepped
// over.
func (l *Lexer) stringSeparator(pos int) int {
	src := l.src
	if pos+2 < len(src) && src[pos+1] == 0x80 && (src[pos+2] == 0xA8 || src[pos+2] == 0xA9) {
		l.pos = pos + 3
		l.newline()
		return pos + 3
	}
	return pos + 1
}

func (l *Lexer) scanStringEscaped(tok *Token, quote byte, start, pos int) error {
	src := l.src
	n := len(src)
	sb := &l.cooked
	sb.reset()
	// Room for all that is left, if no quote is escaped, which is no more than
	// the rest takes cooked: a data table in a string is grown once, not a
	// quarter at a time.
	if rest := strings.IndexByte(src[pos:], quote); rest > 0 {
		sb.b = slices.Grow(sb.b, (pos-(start+1))+rest)
	}
	sb.writeString(src[start+1 : pos])
	l.pos = pos
	if err := l.scanEscape(sb); err != nil {
		return err
	}
	pos = l.pos
	chunkStart := pos
	for pos < n {
		c := src[pos]
		if c == quote {
			if pos > chunkStart {
				sb.writeString(src[chunkStart:pos])
			}
			l.pos = pos + 1
			tok.Kind = String
			tok.Value = sb.String()
			tok.Raw = src[start : pos+1]
			tok.LegacyEscape = l.legacyEscape
			return nil
		}
		if c == '\\' {
			if pos > chunkStart {
				sb.writeString(src[chunkStart:pos])
			}
			l.pos = pos
			if err := l.scanEscape(sb); err != nil {
				return err
			}
			pos = l.pos
			chunkStart = pos
			continue
		}
		if c == '\n' || c == '\r' {
			l.pos = pos
			return l.errf(start, "unterminated string literal")
		}
		if c == 0xE2 {
			// The separator's bytes stay in the chunk, and so in the value.
			pos = l.stringSeparator(pos)
			continue
		}
		pos++
	}
	l.pos = pos
	return l.errf(start, "unterminated string literal")
}

// scanEscape consumes a backslash escape sequence and appends its value.
func (l *Lexer) scanEscape(sb *cookedBuf) error {
	return l.scanEscapeIn(sb, false)
}

// scanEscapeIn reads one escape sequence, rejecting the legacy octal forms when
// it is part of a template.
//
// A template has no sloppy mode to fall back on -- it was introduced after the
// octal escapes were already a mistake -- so \1 there is not a character but a
// part with no cooked value at all, which a tag may still read the raw text of.
func (l *Lexer) scanEscapeIn(sb *cookedBuf, inTemplate bool) error {
	start := l.pos
	l.pos++ // consume '\'
	if l.atEnd() {
		return l.errf(start, "unterminated escape sequence")
	}
	c := l.src[l.pos]
	l.pos++
	switch c {
	case 'n':
		sb.writeByte('\n')
	case 't':
		sb.writeByte('\t')
	case 'r':
		sb.writeByte('\r')
	case 'b':
		sb.writeByte('\b')
	case 'f':
		sb.writeByte('\f')
	case 'v':
		sb.writeByte('\v')
	case '0', '1', '2', '3', '4', '5', '6', '7':
		// Legacy octal escapes. \0 not followed by a digit is NUL and is legal
		// even in strict mode.
		if c == '0' && !isDigit(l.peekByte(0)) {
			sb.writeByte(0)
			return nil
		}
		if inTemplate {
			return l.errf(start, "octal escape sequences are not allowed in templates")
		}
		l.legacyEscape = true
		v := int(c - '0')
		limit := 2
		if c >= '4' {
			// \4 through \7 take at most two digits total.
			limit = 1
		}
		for i := 0; i < limit; i++ {
			d := l.peekByte(0)
			if d < '0' || d > '7' {
				break
			}
			v = v*8 + int(d-'0')
			l.pos++
		}
		sb.writeRune(rune(v))
	case 'x':
		if l.pos+2 > len(l.src) {
			return l.errf(start, "invalid hexadecimal escape sequence")
		}
		v, ok := parseHex(l.src[l.pos : l.pos+2])
		if !ok {
			return l.errf(start, "invalid hexadecimal escape sequence")
		}
		l.pos += 2
		sb.writeRune(rune(v))
	case 'u':
		r, err := l.scanUnicodeEscape(start)
		if err != nil {
			return err
		}
		// A \u escape may denote a lone surrogate, which is a legal JavaScript
		// string. WriteRune would replace it with U+FFFD, so it is encoded
		// explicitly.
		writeCodePoint(sb, r)
	case '\r':
		// Line continuation: produces nothing.
		if l.peekByte(0) == '\n' {
			l.pos++
		}
		l.newline()
	case '\n':
		l.newline()
	case '8', '9':
		// \8 and \9 are the two digits no octal escape ever meant, so they are
		// an identity escape in a sloppy string and nothing at all in a
		// template.
		if inTemplate {
			return l.errf(start, "\\%c is not an escape sequence", c)
		}
		l.legacyEscape = true
		sb.writeByte(c)
	default:
		if c >= utf8.RuneSelf {
			l.pos--
			r, size := l.peekRune()
			l.pos += size
			if r == 0x2028 || r == 0x2029 {
				l.newline()
				return nil
			}
			sb.writeRune(r)
			return nil
		}
		sb.writeByte(c)
	}
	return nil
}

// scanUnicodeEscape reads the body of a \u escape, which is either exactly four
// hex digits or a braced code point. Surrogate pairs written as two \u escapes
// are combined so that the cooked value is well-formed UTF-8.
func (l *Lexer) scanUnicodeEscape(start int) (rune, error) {
	if l.peekByte(0) == '{' {
		l.pos++
		end := strings.IndexByte(l.src[l.pos:], '}')
		if end < 0 {
			return 0, l.errf(start, "invalid Unicode escape sequence")
		}
		v, ok := parseHex(l.src[l.pos : l.pos+end])
		if !ok || v > 0x10FFFF {
			return 0, l.errf(start, "invalid Unicode escape sequence")
		}
		l.pos += end + 1
		return rune(v), nil
	}
	if l.pos+4 > len(l.src) {
		return 0, l.errf(start, "invalid Unicode escape sequence")
	}
	v, ok := parseHex(l.src[l.pos : l.pos+4])
	if !ok {
		return 0, l.errf(start, "invalid Unicode escape sequence")
	}
	l.pos += 4
	r := rune(v)
	if utf16.IsSurrogate(r) && strings.HasPrefix(l.src[l.pos:], `\u`) && l.pos+6 <= len(l.src) {
		if lo, ok := parseHex(l.src[l.pos+2 : l.pos+6]); ok {
			if combined := utf16.DecodeRune(r, rune(lo)); combined != utf8.RuneError {
				l.pos += 6
				return combined, nil
			}
		}
	}
	return r, nil
}

// scanIdentName reads an identifier name, resolving any \u escapes it contains.
func (l *Lexer) scanIdentName() (string, error) {
	start := l.pos
	l.identEscaped = false
	// Most names are ASCII letters, digits, _ and $ to their end, which are
	// taken a byte at a time; anything else goes on to the loop below.
	if start < len(l.src) && isIdentStartByte(l.src[start]) {
		l.pos++
		for l.pos < len(l.src) && identPartByte[l.src[l.pos]] {
			l.pos++
		}
		if l.pos == len(l.src) || l.src[l.pos] < utf8.RuneSelf && l.src[l.pos] != '\\' {
			return l.src[start:l.pos], nil
		}
	}
	var sb *strings.Builder // allocated lazily, only when an escape appears
	first := l.pos == start
	for !l.atEnd() {
		c := l.src[l.pos]
		if c == '\\' {
			l.identEscaped = true
			if sb == nil {
				sb = &strings.Builder{}
				sb.WriteString(l.src[start:l.pos])
			}
			escStart := l.pos
			l.pos++
			if l.peekByte(0) != 'u' {
				return "", l.errf(escStart, "invalid escape in identifier")
			}
			l.pos++
			r, err := l.scanUnicodeEscape(escStart)
			if err != nil {
				return "", err
			}
			if !isIdentPart(r) || (first && !isIdentStart(r)) {
				return "", l.errf(escStart, "invalid character in identifier")
			}
			sb.WriteRune(r)
			first = false
			continue
		}
		r, size := l.peekRune()
		if first {
			if !isIdentStart(r) {
				break
			}
		} else if !isIdentPart(r) {
			break
		}
		if sb != nil {
			sb.WriteRune(r)
		}
		l.pos += size
		first = false
	}
	if sb != nil {
		return sb.String(), nil
	}
	return l.src[start:l.pos], nil
}

func (l *Lexer) scanNumber(tok *Token) error {
	src := l.src
	srcLen := len(src)
	start := l.pos
	pos := start
	tok.Kind = Number

	// Fast path for plain decimal integers (including single "0"), which
	// account for the vast majority of numeric literals.
	c0 := src[pos]
	if c0 >= '1' && c0 <= '9' {
		v := uint64(c0 - '0')
		pos++
		for pos < srcLen {
			c := src[pos]
			if c >= '0' && c <= '9' {
				v = v*10 + uint64(c-'0')
				pos++
				continue
			}
			break
		}
		if pos-start <= 15 && (pos == srcLen || (src[pos] < utf8.RuneSelf && !identStartByte[src[pos]] && src[pos] != '.' && src[pos] != '\\')) {
			l.pos = pos
			raw := src[start:pos]
			tok.Num = float64(v)
			tok.Raw = raw
			tok.Value = raw
			return nil
		}
		pos = start
	} else if c0 == '0' {
		if pos+1 == srcLen || (src[pos+1] < utf8.RuneSelf && !identPartByte[src[pos+1]] && src[pos+1] != '.' && src[pos+1] != '\\') {
			l.pos = pos + 1
			raw := src[start : pos+1]
			tok.Num = 0
			tok.Raw = raw
			tok.Value = raw
			return nil
		}
	}

	if src[l.pos] == '0' && l.peekByte(1) == '_' {
		// A leading zero is a literal all by itself, so there is nothing for a
		// separator to sit between: 0_0 is not 00.
		return l.errf(l.pos+1, "a numeric separator may not follow a leading zero")
	}
	if l.src[l.pos] == '0' && l.pos+1 < len(l.src) {
		switch lower(l.peekByte(1)) {
		case 'x':
			return l.scanRadix(tok, start, 16, isHexDigit)
		case 'o':
			return l.scanRadix(tok, start, 8, func(c byte) bool { return c >= '0' && c <= '7' })
		case 'b':
			return l.scanRadix(tok, start, 2, func(c byte) bool { return c == '0' || c == '1' })
		}
		// Legacy octal (0755) and "non-octal decimal" (0888) literals. Both are
		// sloppy-mode only; the parser rejects them under strict mode.
		if isDigit(l.peekByte(1)) {
			p := l.pos + 1
			octal := true
			for p < len(l.src) && isDigit(l.src[p]) {
				if l.src[p] > '7' {
					octal = false
				}
				p++
			}
			// A following '.' or exponent means it was a decimal all along.
			if p >= len(l.src) || (l.src[p] != '.' && lower(l.src[p]) != 'e') {
				l.pos = p
				if l.identAfterNumber() {
					return l.errf(l.pos, "identifier starts immediately after numeric literal")
				}
				tok.Raw = l.src[start:p]
				digits := tok.Raw[1:]
				base := 8.0
				if !octal {
					base = 10.0
				}
				var v float64
				for i := 0; i < len(digits); i++ {
					// Rounded before the sum, which arm64 would fuse.
					v = float64(v*base) + float64(digits[i]-'0')
				}
				tok.Num = v
				tok.Value = tok.Raw
				return nil
			}
		}
	}

	seenDot, seenExp := false, false
	for !l.atEnd() {
		c := l.src[l.pos]
		switch {
		case isDigit(c):
			l.pos++
		case c == '_':
			// Numeric separators must sit between two digits.
			if !isDigit(l.peekByte(-1)) || !isDigit(l.peekByte(1)) {
				return l.errf(l.pos, "invalid numeric separator")
			}
			l.pos++
		case c == '.' && !seenDot && !seenExp:
			seenDot = true
			l.pos++
		case lower(c) == 'e' && !seenExp:
			next := l.peekByte(1)
			if !isDigit(next) && !((next == '+' || next == '-') && isDigit(l.peekByte(2))) {
				return l.errf(l.pos, "missing exponent")
			}
			seenExp = true
			l.pos++
			if c := l.peekByte(0); c == '+' || c == '-' {
				l.pos++
			}
		default:
			goto done
		}
	}
done:
	raw := l.src[start:l.pos]
	if l.peekByte(0) == 'n' && !seenDot && !seenExp {
		if len(raw) > maxBigIntLiteral {
			return l.errf(start, "Maximum BigInt size exceeded")
		}
		l.pos++
		if l.identAfterNumber() {
			return l.errf(l.pos, "identifier starts immediately after numeric literal")
		}
		tok.Kind, tok.Value, tok.Raw = BigInt, strings.ReplaceAll(raw, "_", ""), raw+"n"
		return nil
	}
	// A digit or identifier immediately after the literal is always an error
	// (`3in` must not lex as `3` followed by `in`).
	if l.identAfterNumber() {
		return l.errf(l.pos, "identifier starts immediately after numeric literal")
	}
	tok.Raw = raw
	tok.Value = raw
	if !seenExp {
		if n, ok := shortDecimal(raw); ok {
			tok.Num = n
			return nil
		}
	}
	n, err := parseFloatLiteral(strings.ReplaceAll(raw, "_", ""))
	if err != nil {
		return l.errf(start, "invalid number")
	}
	tok.Num = n
	return nil
}

// pow10 are the powers of ten shortDecimal divides by, each exact in a
// float64.
var pow10 = [...]float64{1, 1e1, 1e2, 1e3, 1e4, 1e5, 1e6, 1e7, 1e8, 1e9, 1e10, 1e11, 1e12, 1e13, 1e14, 1e15}

// shortDecimal is the value of a literal of digits and at most one point
// with no more than 15 digits, without strconv: those digits are an integer
// a float64 holds exactly, and a power of ten up to 1e15 is exact too, so
// their quotient is one IEEE division, rounded correctly. It reports false
// for any other literal.
func shortDecimal(s string) (float64, bool) {
	if len(s) > 16 {
		return 0, false
	}
	var v uint64
	digits, point := 0, -1
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case isDigit(c):
			v = v*10 + uint64(c-'0')
			digits++
		case c == '.' && point < 0:
			point = digits
		default:
			return 0, false
		}
	}
	if digits > 15 {
		return 0, false
	}
	if point < 0 {
		return float64(v), true
	}
	return float64(v) / pow10[digits-point], true
}

// maxBigIntLiteral is the most characters a BigInt literal's digits may
// have, its separators and leading zeros counted but not its prefix: V8's
// scanner's limit, 2^30 bits at four bits a character, past which the
// literal is an early SyntaxError.
const maxBigIntLiteral = 1 << 28

// scanRadix reads a 0x/0o/0b literal, which may carry a BigInt suffix.
func (l *Lexer) scanRadix(tok *Token, start, radix int, valid func(byte) bool) error {
	l.pos += 2
	digitStart := l.pos
	var v float64
	// Track whether the value stays exact so we can fall back to a slower
	// big-integer path only when it does not.
	for !l.atEnd() {
		c := l.src[l.pos]
		if c == '_' {
			if l.pos == digitStart || !valid(l.peekByte(1)) {
				return l.errf(l.pos, "invalid numeric separator")
			}
			l.pos++
			continue
		}
		if !valid(c) {
			break
		}
		v = float64(v*float64(radix)) + float64(hexVal(c))
		l.pos++
	}
	if l.pos == digitStart {
		return l.errf(start, "missing digits after radix prefix")
	}
	raw := l.src[start:l.pos]
	if l.peekByte(0) == 'n' {
		if l.pos-digitStart > maxBigIntLiteral {
			return l.errf(start, "Maximum BigInt size exceeded")
		}
		l.pos++
		if l.identAfterNumber() {
			return l.errf(l.pos, "identifier starts immediately after numeric literal")
		}
		tok.Kind, tok.Value, tok.Raw = BigInt, strings.ReplaceAll(raw, "_", ""), raw+"n"
		return nil
	}
	if l.identAfterNumber() {
		return l.errf(l.pos, "identifier starts immediately after numeric literal")
	}
	tok.Num, tok.Raw, tok.Value = v, raw, raw
	return nil
}

// identAfterNumber reports whether what follows a numeric literal, at the
// scanner's position, is an IdentifierStart -- a letter, $, _, or a \u
// escape that spells one. The source character after a NumericLiteral may
// be neither an IdentifierStart nor a DecimalDigit, so `3in x` and
// `1\u0061` are errors rather than a numeral and a name.
func (l *Lexer) identAfterNumber() bool {
	if l.peekByte(0) == '\\' {
		// An escape that spells no IdentifierStart is left to the name's
		// own scan, whose error it is.
		if l.peekByte(1) != 'u' {
			return false
		}
		save := l.pos
		l.pos += 2
		r, err := l.scanUnicodeEscape(save)
		l.pos = save
		return err == nil && isIdentStart(r)
	}
	r, _ := l.peekRune()
	return isIdentStart(r)
}

// parseFloatLiteral converts a decimal literal to a float64. Overflow maps to
// infinity as the spec requires rather than erroring, and a trailing '.'
// ("1.") is accepted even though strconv rejects it.
func parseFloatLiteral(s string) (float64, error) {
	s = strings.TrimSuffix(s, ".")
	if s == "" {
		return 0, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		if ne, ok := err.(*strconv.NumError); ok && ne.Err == strconv.ErrRange {
			return f, nil
		}
		return 0, err
	}
	return f, nil
}

// writeCodePoint appends a code point, encoding a lone surrogate as WTF-8.
//
// strings.Builder.WriteRune substitutes U+FFFD for a surrogate, because a
// surrogate is not a Unicode scalar value. JavaScript strings may contain one,
// so the encoding is done by hand.
func writeCodePoint(sb *cookedBuf, r rune) {
	if wtf8.IsSurrogate(r) {
		sb.b = wtf8.AppendRune(sb.b, r)
		return
	}
	sb.writeRune(r)
}

func isDigit(c byte) bool    { return c >= '0' && c <= '9' }
func isHexDigit(c byte) bool { return isDigit(c) || (lower(c) >= 'a' && lower(c) <= 'f') }
func lower(c byte) byte      { return c | 0x20 }

func hexVal(c byte) int {
	if isDigit(c) {
		return int(c - '0')
	}
	return int(lower(c)-'a') + 10
}

func parseHex(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	v := 0
	for i := 0; i < len(s); i++ {
		if !isHexDigit(s[i]) {
			return 0, false
		}
		v = v*16 + hexVal(s[i])
		if v > 0x10FFFF*16 {
			return 0, false
		}
	}
	return v, true
}

// identStartByte marks the ASCII bytes that begin an identifier.
var identStartByte = func() (t [256]bool) {
	for c := 0; c < utf8.RuneSelf; c++ {
		t[c] = isIdentStartByte(byte(c))
	}
	return t
}()

// identPartByte marks the ASCII bytes that continue an identifier.
var identPartByte = func() (t [256]bool) {
	for c := 0; c < utf8.RuneSelf; c++ {
		t[c] = isIdentStartByte(byte(c)) || isDigit(byte(c))
	}
	return t
}()

func isIdentStartByte(c byte) bool {
	return c == '$' || c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// isIdentStart and isIdentPart are the grammar's IdentifierStartChar and
// IdentifierPartChar: past ASCII, ID_Start and ID_Continue, at package ucd's
// Unicode version rather than the toolchain's.
func isIdentStart(r rune) bool {
	if r < utf8.RuneSelf {
		return isIdentStartByte(byte(r))
	}
	return ucd.IsIDStart(r)
}

func isIdentPart(r rune) bool {
	if r < utf8.RuneSelf {
		return isIdentStartByte(byte(r)) || isDigit(byte(r))
	}
	if r == 0x200C || r == 0x200D { // ZWNJ, ZWJ
		return true
	}
	return ucd.IsIDContinue(r)
}
