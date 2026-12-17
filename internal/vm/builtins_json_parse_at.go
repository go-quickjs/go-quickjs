package vm

import (
	"strings"
)

// builtins_json_parse.go's values (parseValue, parseValueAt), in a file of
// their own after the layout lock's pad PV
// (builtins_json_parse_a_layoutpad.go), so that what changes in the parser
// before them moves none of them (docs/optimizing.md, "The layout lock").

func (p *jsonParser) parseValue() (Value, error) {
	start := p.pos
	v, err := p.parseValueAt()
	if err == nil && p.records && !v.IsObject() {
		p.last = &jsonRecord{value: v, source: p.src[start:p.pos]}
	}
	return v, err
}

// parseValueAt is parseValue without the record, which an array or an object
// makes for itself.
func (p *jsonParser) parseValueAt() (Value, error) {
	if p.pos >= len(p.src) {
		return Undefined, p.rt.throwSyntaxError("unexpected end of JSON input")
	}
	c := p.src[p.pos]
	switch c {
	case '"':
		return p.parseStringValue()
	case '{', '[':
		if p.room <= 0 {
			// nest's error, the error of runaway recursion.
			return Undefined, p.rt.throwRangeError("maximum call stack size exceeded")
		}
		p.room--
		var v Value
		var err error
		if c == '{' {
			v, err = p.parseObject()
		} else {
			v, err = p.parseArray()
		}
		p.room++
		return v, err
	case 't':
		if strings.HasPrefix(p.src[p.pos:], "true") {
			p.pos += 4
			return True, nil
		}
	case 'f':
		if strings.HasPrefix(p.src[p.pos:], "false") {
			p.pos += 5
			return False, nil
		}
	case 'n':
		if strings.HasPrefix(p.src[p.pos:], "null") {
			p.pos += 4
			return Null, nil
		}
	default:
		if c == '-' || (c >= '0' && c <= '9') {
			return p.parseNumber()
		}
	}
	return Undefined, p.rt.throwSyntaxError(
		"unexpected token %q in JSON at position %d", p.src[p.pos], p.pos)
}
