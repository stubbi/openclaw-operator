// Package json5 decodes JSON5 data into Go values.
package json5

import (
	"math"
	"strconv"
)

// Count open arrays and objects together to bound both decoding and the
// later normalization and serialization of the resulting tree.
const maxNestingDepth = 256

type parser struct {
	s *scanner
}

// Parse decodes a JSON5 value and rejects trailing data.
func Parse(data []byte) (any, error) {
	p := &parser{s: newScanner(data)}
	value, err := p.parseAny(0)
	if err != nil {
		return nil, err
	}
	if err := p.s.skipSpace(); err != nil {
		return nil, err
	}
	if !p.s.eof() {
		return nil, p.s.errf("unexpected data after top-level value")
	}
	return value, nil
}

// parseAny parses one value with depth enclosing containers already open.
func (p *parser) parseAny(depth int) (any, error) {
	s := p.s
	if err := s.skipSpace(); err != nil {
		return nil, err
	}
	if s.eof() {
		return nil, s.errf("unexpected end of input")
	}
	r := s.peek()
	if depth >= maxNestingDepth && (r == '{' || r == '[') {
		return nil, s.errf("maximum nesting depth of %d exceeded", maxNestingDepth)
	}
	switch r {
	case '{':
		return p.parseObject(depth + 1)
	case '[':
		return p.parseArray(depth + 1)
	case '\'', '"':
		return s.scanString()
	case 't':
		return p.parseKeyword("true", true)
	case 'f':
		return p.parseKeyword("false", false)
	case 'n':
		return p.parseKeyword("null", nil)
	case 'I', 'N', '+', '-', '.', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		lit, err := s.scanNumber()
		if err != nil {
			return nil, err
		}
		return p.numberValue(lit)
	case '\\':
		if s.peekNext() == 'u' {
			return nil, s.errf("unexpected unicode escape outside string or identifier")
		}
	}
	return nil, s.errf("unexpected character %q", r)
}

func (p *parser) numberValue(lit string) (any, error) {
	switch lit {
	case "Infinity":
		return math.Inf(1), nil
	case "-Infinity":
		return math.Inf(-1), nil
	case "NaN":
		return math.NaN(), nil
	}
	f, err := strconv.ParseFloat(lit, 64)
	if err != nil {
		if ne, ok := err.(*strconv.NumError); ok && ne.Err == strconv.ErrRange {
			// JS semantics: overflow -> +/-Inf, underflow -> 0; f already holds it
			return f, nil
		}
		return nil, p.s.errf("invalid number %q", lit)
	}
	return f, nil
}

func (p *parser) parseKeyword(kw string, val any) (any, error) {
	for _, c := range kw {
		if p.s.peek() != c {
			return nil, p.s.errf("invalid literal, expected %q", kw)
		}
		p.s.next()
	}
	// reject identifier continuation (e.g. truex)
	if r := p.s.peek(); isIDContinue(r) {
		return nil, p.s.errf("invalid literal, expected %q", kw)
	}
	return val, nil
}

func (p *parser) parseObject(depth int) (any, error) {
	s := p.s
	s.next() // {
	obj := map[string]any{}
	if err := s.skipSpace(); err != nil {
		return nil, err
	}
	if s.peek() == '}' {
		s.next()
		return obj, nil
	}
	for {
		if err := s.skipSpace(); err != nil {
			return nil, err
		}
		var key string
		var err error
		switch r := s.peek(); r {
		case '\'', '"':
			key, err = s.scanString()
		default:
			key, err = s.scanIdentifier()
		}
		if err != nil {
			return nil, err
		}
		if skipErr := s.skipSpace(); skipErr != nil {
			return nil, skipErr
		}
		if s.peek() != ':' {
			return nil, s.errf("expected ':' after object key")
		}
		s.next()
		v, err := p.parseAny(depth)
		if err != nil {
			return nil, err
		}
		obj[key] = v
		if err := s.skipSpace(); err != nil {
			return nil, err
		}
		switch s.peek() {
		case ',':
			s.next()
			if err := s.skipSpace(); err != nil {
				return nil, err
			}
			if s.peek() == '}' { // trailing comma
				s.next()
				return obj, nil
			}
		case '}':
			s.next()
			return obj, nil
		default:
			return nil, s.errf("expected ',' or '}' in object")
		}
	}
}

func (p *parser) parseArray(depth int) (any, error) {
	s := p.s
	s.next() // [
	arr := []any{}
	if err := s.skipSpace(); err != nil {
		return nil, err
	}
	if s.peek() == ']' {
		s.next()
		return arr, nil
	}
	for {
		v, err := p.parseAny(depth)
		if err != nil {
			return nil, err
		}
		arr = append(arr, v)
		if err := s.skipSpace(); err != nil {
			return nil, err
		}
		switch s.peek() {
		case ',':
			s.next()
			if err := s.skipSpace(); err != nil {
				return nil, err
			}
			if s.peek() == ']' { // trailing comma
				s.next()
				return arr, nil
			}
		case ']':
			s.next()
			return arr, nil
		default:
			return nil, s.errf("expected ',' or ']' in array")
		}
	}
}
