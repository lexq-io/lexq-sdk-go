package lexq

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// What is wrong with a body that readJSON does not read, in words that follow the status of the
// answer. None of them quotes the body.
var (
	errNotJSON    = errors.New("with a body that is not JSON")
	errTooDeep    = fmt.Errorf("with a body nested deeper than %d levels", maxResponseNestingDepth)
	errLongNumber = fmt.Errorf("with a number longer than %d characters", maxResponseNumberLength)
)

// readJSON reads a JSON document as map[string]any, []any, string, json.Number, bool, and nil
// values. It reads more strictly than encoding/json, and keeps more: the body must be UTF-8, a
// \uXXXX escape of an unpaired surrogate becomes the three bytes that writeBody writes back as
// the same escape, and no value past the limits of a response is built.
func readJSON(body []byte) (any, error) {
	if !utf8.Valid(body) {
		return nil, errNotJSON
	}
	r := bodyReader{body: body}
	value, err := r.value(1)
	if err != nil {
		return nil, err
	}
	if r.space(); r.at < len(body) {
		return nil, errNotJSON
	}
	return value, nil
}

type bodyReader struct {
	body []byte
	at   int
}

// value reads one value. level is the level of nesting it takes if it is an object or a list.
// It calls itself for each level, so it goes at most maxResponseNestingDepth+1 calls deep.
func (r *bodyReader) value(level int) (any, error) {
	r.space()
	if r.at == len(r.body) {
		return nil, errNotJSON
	}
	switch first := r.body[r.at]; first {
	case '{', '[':
		if level > maxResponseNestingDepth {
			return nil, errTooDeep
		}
		r.at++
		if first == '{' {
			return r.object(level)
		}
		return r.list(level)
	case '"':
		r.at++
		return r.text()
	case 't':
		return true, r.word("true")
	case 'f':
		return false, r.word("false")
	case 'n':
		return nil, r.word("null")
	default:
		return r.number()
	}
}

// object reads the rest of an object, after its opening brace.
func (r *bodyReader) object(level int) (map[string]any, error) {
	object := map[string]any{}
	if r.space(); r.next('}') {
		return object, nil
	}
	for {
		if r.space(); !r.next('"') {
			return nil, errNotJSON
		}
		key, err := r.text()
		if err != nil {
			return nil, err
		}
		if r.space(); !r.next(':') {
			return nil, errNotJSON
		}
		// The last value of a repeated key counts.
		if object[key], err = r.value(level + 1); err != nil {
			return nil, err
		}
		if r.space(); r.next('}') {
			return object, nil
		}
		if !r.next(',') {
			return nil, errNotJSON
		}
	}
}

// list reads the rest of a list, after its opening bracket.
func (r *bodyReader) list(level int) ([]any, error) {
	list := []any{}
	if r.space(); r.next(']') {
		return list, nil
	}
	for {
		value, err := r.value(level + 1)
		if err != nil {
			return nil, err
		}
		list = append(list, value)
		if r.space(); r.next(']') {
			return list, nil
		}
		if !r.next(',') {
			return nil, errNotJSON
		}
	}
}

func (r *bodyReader) number() (json.Number, error) {
	length := numberEnd(r.body[r.at:])
	if length == 0 {
		return "", errNotJSON
	}
	if length > maxResponseNumberLength {
		return "", errLongNumber
	}
	r.at += length
	return json.Number(r.body[r.at-length : r.at]), nil
}

// text reads the rest of a string, after its opening quote.
func (r *bodyReader) text() (string, error) {
	var out []byte
	start := r.at
	for r.at < len(r.body) {
		switch b := r.body[r.at]; {
		case b == '"':
			rest := r.body[start:r.at]
			r.at++
			if out == nil {
				return string(rest), nil
			}
			return string(append(out, rest...)), nil
		case b == '\\':
			out = append(out, r.body[start:r.at]...)
			r.at++
			var err error
			if out, err = r.escape(out); err != nil {
				return "", err
			}
			start = r.at
		case b < ' ':
			return "", errNotJSON
		default:
			r.at++
		}
	}
	return "", errNotJSON
}

// escape reads the rest of an escape, after its backslash, and appends what it stands for.
func (r *bodyReader) escape(out []byte) ([]byte, error) {
	if r.at == len(r.body) {
		return nil, errNotJSON
	}
	b := r.body[r.at]
	r.at++
	switch b {
	case '"', '\\', '/':
		return append(out, b), nil
	case 'b':
		return append(out, '\b'), nil
	case 'f':
		return append(out, '\f'), nil
	case 'n':
		return append(out, '\n'), nil
	case 'r':
		return append(out, '\r'), nil
	case 't':
		return append(out, '\t'), nil
	case 'u':
		unit, ok := r.unit(r.at)
		if !ok {
			return nil, errNotJSON
		}
		r.at += 4
		if !utf16.IsSurrogate(unit) {
			return utf8.AppendRune(out, unit), nil
		}
		if r.at+1 < len(r.body) && r.body[r.at] == '\\' && r.body[r.at+1] == 'u' {
			if low, ok := r.unit(r.at + 2); ok {
				if whole := utf16.DecodeRune(unit, low); whole != unicode.ReplacementChar {
					r.at += 6
					return utf8.AppendRune(out, whole), nil
				}
			}
		}
		return appendSurrogate(out, unit), nil
	default:
		return nil, errNotJSON
	}
}

// unit reads the four hexadecimal digits of a \uXXXX escape that start at the index.
func (r *bodyReader) unit(at int) (rune, bool) {
	if at+4 > len(r.body) {
		return 0, false
	}
	// Given base 16, ParseUint takes hexadecimal digits and nothing else.
	unit, err := strconv.ParseUint(string(r.body[at:at+4]), 16, 16)
	return rune(unit), err == nil
}

func (r *bodyReader) word(word string) error {
	if end := r.at + len(word); end > len(r.body) || string(r.body[r.at:end]) != word {
		return errNotJSON
	}
	r.at += len(word)
	return nil
}

// space skips the white space that JSON allows.
func (r *bodyReader) space() {
	for r.at < len(r.body) {
		switch r.body[r.at] {
		case ' ', '\t', '\n', '\r':
			r.at++
		default:
			return
		}
	}
}

// next skips one byte if it is the given one, and reports whether it was.
func (r *bodyReader) next(b byte) bool {
	if r.at < len(r.body) && r.body[r.at] == b {
		r.at++
		return true
	}
	return false
}
