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
// of its line. It is called only when reporting a position to a human, because
// counting runes for every token would make scanning quadratic in line length.
func (l *Lexer) Column(pos, lineStart int) int {
	if pos > len(l.src) {
		pos = len(l.src)
	}
	if lineStart > pos {
		lineStart = pos
	}
	return utf8.RuneCountInString(l.src[lineStart:pos]) + 1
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

// skipSpace consumes whitespace, line terminators and comments, recording
// whether any line terminator was crossed.
func (l *Lexer) skipSpace() error {
	// Nothing but whitespace and comments lies between the start of the input
	// and here, which is a line's start as far as --> is concerned.
	atStart := l.pos == l.inputStart
	for !l.atEnd() {
		c := l.src[l.pos]
		switch c {
		case '<':
			if !l.html || !strings.HasPrefix(l.src[l.pos:], "<!--") {
				return nil
			}
			l.skipLineComment()
		case '-':
			// --> is a comment only where nothing but whitespace and comments
			// precede it on its line.
			if !l.html || !(atStart || l.nlBefore) || !strings.HasPrefix(l.src[l.pos:], "-->") {
				return nil
			}
			l.skipLineComment()
		case ' ', '\t', '\v', '\f':
			l.pos++
		case '\n':
			l.pos++
			l.newline()
		case '\r':
			l.pos++
			// Treat CRLF as one line terminator.
			if l.peekByte(0) == '\n' {
				l.pos++
			}
			l.newline()
		case '/':
			switch l.peekByte(1) {
			case '/':
				start := l.pos
				l.skipLineComment()
				l.magicComment(start)
			case '*':
				start := l.pos
				l.pos += 2
				for {
					if l.atEnd() {
						return l.errf(start, "unterminated comment")
					}
					if l.src[l.pos] == '*' && l.peekByte(1) == '/' {
						l.pos += 2
						break
					}
					// A line terminator inside a comment still counts as one:
					// it is what makes `a/*
					// */b` two statements rather than one.
					if l.src[l.pos] == '\n' {
						l.pos++
						l.newline()
						continue
					}
					if l.src[l.pos] == '\r' {
						l.pos++
						if l.peekByte(0) == '\n' {
							l.pos++
						}
						l.newline()
						continue
					}
					if l.src[l.pos] >= utf8.RuneSelf {
						r, size := utf8.DecodeRuneInString(l.src[l.pos:])
						l.pos += size
						if r == 0x2028 || r == 0x2029 {
							l.newline()
						}
						continue
					}
					l.pos++
				}
			default:
				return nil
			}
		default:
			if c < utf8.RuneSelf {
				return nil
			}
			r, size := utf8.DecodeRuneInString(l.src[l.pos:])
			switch {
			case r == 0x2028 || r == 0x2029:
				l.pos += size
				l.newline()
			case r == 0xFEFF || ucd.IsSpaceSeparator(r):
				l.pos += size
			default:
				return nil
			}
		}
	}
	return nil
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

// skipLineComment consumes a single-line comment, up to but not including
// the line terminator that ends it.
func (l *Lexer) skipLineComment() {
	for !l.atEnd() && !isLineTerminatorByte(l.src[l.pos]) {
		// Line comments end at U+2028/U+2029 too, which are multibyte.
		if l.src[l.pos] >= utf8.RuneSelf {
			r, size := utf8.DecodeRuneInString(l.src[l.pos:])
			if r == 0x2028 || r == 0x2029 {
				return
			}
			l.pos += size
			continue
		}
		l.pos++
	}
}

func isLineTerminatorByte(c byte) bool { return c == '\n' || c == '\r' }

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
	l.nlBefore = false
	if err := l.skipSpace(); err != nil {
		return err
	}
	*tok = Token{
		Pos:           l.pos,
		Line:          l.line,
		LineStart:     l.lineStart,
		NewlineBefore: l.nlBefore,
	}
	if l.atEnd() {
		tok.Kind = EOF
		return nil
	}

	c := l.src[l.pos]
	switch {
	case c == '"' || c == '\'':
		return l.scanString(tok, c)
	case c == '`':
		return l.scanTemplate(tok, true)
	case c >= '0' && c <= '9':
		return l.scanNumber(tok)
	case c == '.' && isDigit(l.peekByte(1)):
		return l.scanNumber(tok)
	case c == '#':
		l.pos++
		name, err := l.scanIdentName()
		if err != nil {
			return err
		}
		tok.Kind, tok.Value = PrivateIdent, name
		return nil
	case isIdentStartByte(c) || c >= utf8.RuneSelf || c == '\\':
		name, err := l.scanIdentName()
		if err != nil {
			return err
		}
		tok.Value = name
		tok.Escaped = l.identEscaped
		// A name written with escapes is never a keyword (`\u0069f` is an
		// identifier, not `if`), which matters for correctness of `var if`.
		if !tok.Escaped && IsReservedWord(name) {
			tok.Kind = Keyword
		} else {
			tok.Kind = Ident
		}
		return nil
	}

	// c is ASCII here: anything else began an identifier.
	// A punctuator of one byte is c, which is why it is in this list.
	for _, p := range punctuatorsBy[c] {
		if len(p) == 1 || strings.HasPrefix(l.src[l.pos:], p) {
			// `?.3` is a ternary followed by .3, not optional chaining.
			if p == "?." && isDigit(l.peekByte(2)) {
				continue
			}
			l.pos += len(p)
			tok.Kind, tok.Value = Punct, p
			return nil
		}
	}

	r, size := l.peekRune()
	l.pos += size
	return l.errf(tok.Pos, "unexpected character %q", r)
}

// Ahead is the source from where the next token starts, for a parser
// deciding between two readings of the current token: looking at a byte or
// two of it costs far less than lexing the token, and rewinding to lex it
// again. It is empty where that start is not known so cheaply -- a comment,
// or what may be one, or whitespace past ASCII, comes first -- and at the
// end of the source. It leaves the lexer as it is.
func (l *Lexer) Ahead() string {
	for p := l.pos; p < len(l.src); p++ {
		switch c := l.src[p]; c {
		case ' ', '\t', '\v', '\f', '\n', '\r':
		default:
			rest := l.src[p:]
			if c >= utf8.RuneSelf || strings.HasPrefix(rest, "//") || strings.HasPrefix(rest, "/*") ||
				strings.HasPrefix(rest, "<!--") || strings.HasPrefix(rest, "-->") {
				return ""
			}
			return rest
		}
	}
	return ""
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
			if valid {
				tok.Value = value
			}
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
				if valid {
					tok.Value = value
				}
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
			if r == utf8.RuneError && size == 1 {
				// Ill-formed text, which the value has U+FFFD for.
				differs = l.startCooked(differs, begin)
			}
			if differs {
				cooked.writeRune(r)
			}
			l.pos += size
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
	start := l.pos
	l.pos++
	l.legacyEscape = false
	// A literal with no escape is the text between its quotes, which is
	// sliced rather than copied; the value is only built once an escape
	// makes it differ.
	sb := &l.cooked
	escaped := false
	for {
		if l.atEnd() {
			return l.errf(start, "unterminated string literal")
		}
		c := l.src[l.pos]
		if c == quote {
			l.pos++
			value := l.src[start+1 : l.pos-1]
			if escaped {
				value = sb.String()
			}
			tok.Kind, tok.Value, tok.Raw = String, value, l.src[start:l.pos]
			tok.LegacyEscape = l.legacyEscape
			return nil
		}
		switch c {
		case '\\':
			if !escaped {
				escaped = l.startCooked(escaped, start+1)
				// Room for all that is left, if no quote is escaped, which
				// is no more than the rest takes cooked: a data table in a
				// string is grown once, not a quarter at a time.
				if rest := strings.IndexByte(l.src[l.pos:], quote); rest > 0 {
					sb.b = slices.Grow(sb.b, rest)
				}
			}
			if err := l.scanEscape(sb); err != nil {
				return err
			}
		case '\n', '\r':
			return l.errf(start, "unterminated string literal")
		default:
			if !escaped {
				// The quote, a backslash and a line break are all ASCII, so
				// no byte of a longer character is mistaken for one.
				l.pos++
				continue
			}
			r, size := l.peekRune()
			// Lone surrogates may appear via \u escapes; preserve them by
			// writing the replacement-free raw bytes when decoding fails.
			if r == utf8.RuneError && size == 1 {
				sb.writeByte(c)
				l.pos++
				continue
			}
			sb.writeRune(r)
			l.pos += size
		}
	}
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
	start := l.pos
	tok.Kind = Number

	if l.src[l.pos] == '0' && l.peekByte(1) == '_' {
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
		tok.Kind, tok.Value, tok.Raw = BigInt, strings.ReplaceAll(raw, "_", ""), raw+"n"
		return nil
	}
	// A digit or identifier immediately after the literal is always an error
	// (`3in` must not lex as `3` followed by `in`).
	if r, _ := l.peekRune(); isIdentStart(r) {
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
		tok.Kind, tok.Value, tok.Raw = BigInt, strings.ReplaceAll(raw, "_", ""), raw+"n"
		return nil
	}
	if r, _ := l.peekRune(); isIdentStart(r) {
		return l.errf(l.pos, "identifier starts immediately after numeric literal")
	}
	tok.Num, tok.Raw, tok.Value = v, raw, raw
	return nil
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
