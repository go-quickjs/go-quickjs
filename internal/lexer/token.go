// Package lexer implements the ECMAScript tokenizer.
//
// The lexer is context-sensitive in two places, mirroring the grammar: whether
// a '/' starts a regular expression or is a division operator, and whether a
// '}' closes a block or resumes a template literal. Both are resolved by the
// parser telling the lexer which it expects, via ScanRegExp and ScanTemplateTail.
package lexer

import (
	"fmt"
)

// Kind classifies a token.
type Kind uint8

const (
	EOF Kind = iota
	Ident
	PrivateIdent // #name
	Keyword
	Number
	BigInt
	String
	// The four template kinds distinguish where a part sits in the literal,
	// which the parser needs in order to know whether a substitution follows.
	Template     // `no substitution`
	TemplateHead // `a${
	TemplateMid  // }b${
	TemplateTail // }c`
	Regexp
	Punct
)

// TokCode identifies a specific punctuator or reserved keyword so the parser
// can dispatch on a single byte without comparing strings.
type TokCode uint8

const (
	TokNone TokCode = iota

	// Punctuators
	TokLBrace    // {
	TokRBrace    // }
	TokLParen    // (
	TokRParen    // )
	TokLBracket  // [
	TokRBracket  // ]
	TokSemi      // ;
	TokComma     // ,
	TokDot       // .
	TokEllipsis  // ...
	TokColon     // :
	TokQuestion  // ?
	TokOptChain  // ?.
	TokTilde     // ~
	TokAt        // @
	TokArrow     // =>
	TokInc       // ++
	TokDec       // --
	TokNot       // !
	TokEq        // ==
	TokStrictEq  // ===
	TokNeq       // !=
	TokStrictNeq // !==
	TokLT        // <
	TokLE        // <=
	TokGT        // >
	TokGE        // >=
	TokShl       // <<
	TokShr       // >>
	TokUShr      // >>>
	TokPlus      // +
	TokMinus     // -
	TokStar      // *
	TokSlash     // /
	TokMod       // %
	TokExp       // **
	TokBitAnd    // &
	TokBitOr     // |
	TokBitXor    // ^
	TokLogAnd    // &&
	TokLogOr     // ||
	TokNullish   // ??
	TokAssign    // =
	TokPlusEq    // +=
	TokMinusEq   // -=
	TokStarEq    // *=
	TokSlashEq   // /=
	TokModEq     // %=
	TokExpEq     // **=
	TokShlEq     // <<=
	TokShrEq     // >>=
	TokUShrEq    // >>>=
	TokBitAndEq  // &=
	TokBitOrEq   // |=
	TokBitXorEq  // ^=
	TokLogAndEq  // &&=
	TokLogOrEq   // ||=
	TokNullishEq // ??=

	// Reserved keywords
	KwBreak
	KwCase
	KwCatch
	KwClass
	KwConst
	KwContinue
	KwDebugger
	KwDefault
	KwDelete
	KwDo
	KwElse
	KwEnum
	KwExport
	KwExtends
	KwFalse
	KwFinally
	KwFor
	KwFunction
	KwIf
	KwImport
	KwIn
	KwInstanceof
	KwNew
	KwNull
	KwReturn
	KwSuper
	KwSwitch
	KwThis
	KwThrow
	KwTrue
	KwTry
	KwTypeof
	KwVar
	KwVoid
	KwWhile
	KwWith
)

func (k Kind) String() string {
	switch k {
	case EOF:
		return "EOF"
	case Ident:
		return "identifier"
	case PrivateIdent:
		return "private identifier"
	case Keyword:
		return "keyword"
	case Number:
		return "number"
	case BigInt:
		return "bigint"
	case String:
		return "string"
	case Template, TemplateHead, TemplateMid, TemplateTail:
		return "template"
	case Regexp:
		return "regexp"
	case Punct:
		return "punctuator"
	}
	return "unknown"
}

// Token is a single lexical unit.
//
// Value carries the cooked (escape-processed) text for identifiers, strings and
// template parts, the raw source text for numbers and regexps, and the operator
// spelling for punctuators and keywords.
type Token struct {
	Value string
	// Num holds the parsed value for Kind == Number.
	Num float64
	// Raw is the uninterpreted source text. Templates need it for String.raw,
	// and regexps need it to rebuild the literal.
	Raw string
	// Flags holds the trailing flags of a regexp literal.
	Flags string
	// TemplateValid reports whether a template part's escape sequences were all
	// well formed. An invalid escape is fatal for an untagged template but not
	// for a tagged one, where the cooked value simply becomes undefined, so the
	// lexer records it rather than failing.
	TemplateValid bool
	// LegacyEscape reports whether a string literal used one of the escape
	// sequences that predate strict mode: an octal escape, or \8 and \9. The
	// lexer records it rather than failing, because whether it is an error
	// depends on a strictness the lexer does not know.
	LegacyEscape bool
	// Escaped reports whether an identifier was written with a unicode escape.
	// Such a name is never a keyword -- \u0069f is an identifier -- and it is
	// never a contextual keyword either, so `\u0067et x() {}` is a method named
	// "get" rather than an accessor.
	Escaped bool
	// NewlineBefore reports whether a LineTerminator preceded this token. This
	// is what drives automatic semicolon insertion and the restricted
	// productions (return/throw/break/continue, postfix ++/--).
	NewlineBefore bool
	// Kind and Code are beside the flags, where they pack into one word.
	Kind Kind
	Code TokCode
	Pos  int // byte offset of the token start
	Line int // 1-based
	// LineStart is the byte offset of the first byte of Line. Columns are
	// derived from it on demand rather than measured for every token, because
	// counting runes eagerly makes scanning a long line quadratic.
	LineStart int
}

// Is reports whether the token is of kind k with the given text.
func (t Token) Is(k Kind, v string) bool { return t.Kind == k && t.Value == v }

// IsPunct reports whether the token is the given punctuator.
func (t Token) IsPunct(v string) bool { return t.Kind == Punct && t.Value == v }

// IsKeyword reports whether the token is the given keyword.
func (t Token) IsKeyword(v string) bool { return t.Kind == Keyword && t.Value == v }

func (t Token) String() string {
	switch t.Kind {
	case EOF:
		return "end of input"
	case String:
		return fmt.Sprintf("string %q", t.Value)
	case Number:
		return "number " + t.Raw
	default:
		if t.Value == "" {
			return t.Kind.String()
		}
		return fmt.Sprintf("%s %q", t.Kind, t.Value)
	}
}

// IsReservedWord reports whether name is a reserved word and so cannot be used
// as a binding identifier.
//
// The reserved words are the ECMAScript ones. Contextual keywords (async,
// let, static, get, set, of, ...) are deliberately absent: they lex as
// identifiers and the parser decides what they mean from position.
//
// "yield" and "await" are contextual too. Each is an operator only inside a
// generator or async function respectively, and an ordinary identifier
// everywhere else, so `var yield = 1` is legal sloppy-mode code.
//
// They are a switch rather than a map: every identifier is looked up, and a
// switch on a string compares lengths before any bytes.
func IsReservedWord(name string) bool {
	return lookupReservedWord(name) != TokNone
}

// lookupReservedWord returns the TokCode for a reserved word, or TokNone.
// Length is checked first so short identifiers (1 char) and long ones (>10)
// return immediately without inspecting bytes.
func lookupReservedWord(name string) TokCode {
	switch len(name) {
	case 2:
		switch name {
		case "if":
			return KwIf
		case "in":
			return KwIn
		case "do":
			return KwDo
		}
	case 3:
		switch name {
		case "var":
			return KwVar
		case "for":
			return KwFor
		case "new":
			return KwNew
		case "try":
			return KwTry
		}
	case 4:
		switch name {
		case "this":
			return KwThis
		case "else":
			return KwElse
		case "true":
			return KwTrue
		case "null":
			return KwNull
		case "case":
			return KwCase
		case "void":
			return KwVoid
		case "with":
			return KwWith
		case "enum":
			return KwEnum
		}
	case 5:
		switch name {
		case "const":
			return KwConst
		case "false":
			return KwFalse
		case "break":
			return KwBreak
		case "catch":
			return KwCatch
		case "class":
			return KwClass
		case "super":
			return KwSuper
		case "throw":
			return KwThrow
		case "while":
			return KwWhile
		}
	case 6:
		switch name {
		case "return":
			return KwReturn
		case "typeof":
			return KwTypeof
		case "switch":
			return KwSwitch
		case "delete":
			return KwDelete
		case "export":
			return KwExport
		case "import":
			return KwImport
		}
	case 7:
		switch name {
		case "default":
			return KwDefault
		case "finally":
			return KwFinally
		case "extends":
			return KwExtends
		}
	case 8:
		switch name {
		case "function":
			return KwFunction
		case "continue":
			return KwContinue
		case "debugger":
			return KwDebugger
		}
	case 10:
		if name == "instanceof" {
			return KwInstanceof
		}
	}
	return TokNone
}
