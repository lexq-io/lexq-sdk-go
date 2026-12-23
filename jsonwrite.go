package lexq

import (
	"encoding"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"
)

// refusal says why the client does not send a request. It names a value of the facts or
// contexts by its key path and never quotes it.
type refusal struct{ message string }

func (r *refusal) Error() string { return r.message }

// failure returns the error that the fallback receives for the refusal.
func (r *refusal) failure(idempotencyKey string) *Error {
	return &Error{Reason: ReasonInvalidInput, IdempotencyKey: idempotencyKey, message: r.message, cause: r}
}

// writeBody returns the request body: the facts, and the contexts unless they are nil. The
// keys of each object go out in order, so the same values always give the same bytes.
func writeBody(facts, contexts map[string]any) ([]byte, *refusal) {
	w := bodyWriter{buf: make([]byte, 0, 512)}
	w.buf = append(w.buf, `{"facts":`...)
	w.root = "facts"
	// The body's outermost braces are the first level, so the facts are the second.
	if refused := w.value(facts, 2); refused != nil {
		return nil, refused
	}
	if contexts != nil {
		w.buf = append(w.buf, `,"contexts":`...)
		w.root = "contexts"
		if refused := w.value(contexts, 2); refused != nil {
			return nil, refused
		}
	}
	return append(w.buf, '}'), nil
}

// bodyWriter writes values as JSON. It runs no method of the caller's own types.
type bodyWriter struct {
	buf []byte
	// The key path of the value being written: "facts" or "contexts", then each step from there.
	root string
	path []step
	// The maps, slices, and pointers that hold the value being written.
	holders []holder
}

// step is a key of an object or, when inList is true, an index of a list.
type step struct {
	key    string
	index  int
	inList bool
}

// holder identifies a map, a slice, or a pointer.
type holder struct {
	of     reflect.Type
	at     unsafe.Pointer
	length int
}

var (
	jsonMarshaler = reflect.TypeFor[json.Marshaler]()
	textMarshaler = reflect.TypeFor[encoding.TextMarshaler]()
)

// value writes one value. level is the level of nesting it takes if it is an object or a list.
func (w *bodyWriter) value(value any, level int) *refusal {
	switch value := value.(type) {
	case nil:
		w.buf = append(w.buf, "null"...)
	case string:
		return w.text(value)
	case json.Number:
		if text := string(value); text == "" || numberEnd(text) != len(text) {
			return w.refuse("is a json.Number that does not hold a JSON number")
		}
		w.buf = append(w.buf, value...)
	case *big.Int:
		if value == nil {
			w.buf = append(w.buf, "null"...)
		} else {
			w.buf = value.Append(w.buf, 10)
		}
	case big.Int:
		w.buf = value.Append(w.buf, 10)
	default:
		return w.reflected(reflect.ValueOf(value), level)
	}
	return nil
}

// reflected writes a value by the kind of its type.
func (w *bodyWriter) reflected(value reflect.Value, level int) *refusal {
	t := value.Type()
	if t.Kind() == reflect.Pointer && value.IsNil() {
		w.buf = append(w.buf, "null"...)
		return nil
	}
	if writesItself(t) {
		return w.unsent(t)
	}
	switch t.Kind() {
	case reflect.Bool:
		w.buf = strconv.AppendBool(w.buf, value.Bool())
		return nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		w.buf = strconv.AppendInt(w.buf, value.Int(), 10)
		return nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		w.buf = strconv.AppendUint(w.buf, value.Uint(), 10)
		return nil
	case reflect.Float32:
		return w.float(value.Float(), float32(value.Float()))
	case reflect.Float64:
		return w.float(value.Float(), value.Float())
	case reflect.String:
		return w.text(value.String())
	case reflect.Pointer, reflect.Map, reflect.Slice:
		outer := len(w.holders)
		if refused := w.enter(value); refused != nil {
			return refused
		}
		var refused *refusal
		switch t.Kind() {
		case reflect.Pointer:
			refused = w.value(value.Elem().Interface(), level)
		case reflect.Map:
			refused = w.object(value, level)
		default:
			refused = w.list(value, level)
		}
		w.holders = w.holders[:outer]
		return refused
	case reflect.Array:
		return w.list(value, level)
	default:
		return w.unsent(t)
	}
}

// writesItself reports whether the author of a type gave it a JSON or text form of its own, as
// time.Time has. The client does not run that code, and writing the value by its kind would give
// something other than what the author meant.
func writesItself(t reflect.Type) bool {
	pointer := reflect.PointerTo(t)
	return t.Implements(jsonMarshaler) || t.Implements(textMarshaler) || pointer.Implements(jsonMarshaler) || pointer.Implements(textMarshaler)
}

// enter notes that the value being written is inside this map, slice, or pointer.
func (w *bodyWriter) enter(value reflect.Value) *refusal {
	entered := holder{of: value.Type(), at: value.UnsafePointer()}
	if value.Kind() == reflect.Slice {
		// A slice and its first elements start at the same place. Only the length tells them apart.
		entered.length = value.Len()
	}
	if slices.Contains(w.holders, entered) {
		return w.refuse("contains itself, which JSON cannot carry")
	}
	w.holders = append(w.holders, entered)
	return nil
}

func (w *bodyWriter) object(object reflect.Value, level int) *refusal {
	if level > maxRequestNestingDepth {
		return w.tooDeep()
	}
	type member struct {
		key   string
		value any
	}
	members := make([]member, 0, object.Len())
	for each := object.MapRange(); each.Next(); {
		key, ok := keyText(each.Key())
		if !ok {
			return w.refuse("has a key that is not a string, which JSON cannot carry")
		}
		members = append(members, member{key, each.Value().Interface()})
	}
	slices.SortFunc(members, func(a, b member) int { return strings.Compare(a.key, b.key) })
	w.buf = append(w.buf, '{')
	for index, member := range members {
		if index > 0 {
			w.buf = append(w.buf, ',')
		}
		w.path = append(w.path, step{key: member.key})
		if refused := w.text(member.key); refused != nil {
			return refused
		}
		w.buf = append(w.buf, ':')
		if refused := w.value(member.value, level+1); refused != nil {
			return refused
		}
		w.path = w.path[:len(w.path)-1]
	}
	w.buf = append(w.buf, '}')
	return nil
}

// keyText returns the text of a map's key, or false when the key is not a string. A key of a
// map[any]any must be a plain string, so that no two keys have the same text.
func keyText(key reflect.Value) (string, bool) {
	if key.Kind() == reflect.Interface {
		text, ok := key.Interface().(string)
		return text, ok
	}
	return key.String(), key.Kind() == reflect.String
}

func (w *bodyWriter) list(list reflect.Value, level int) *refusal {
	if list.Type().Elem().Kind() == reflect.Uint8 {
		// encoding/json writes a []byte as base64 and a [16]byte as a list of numbers.
		return w.unsent(list.Type())
	}
	if level > maxRequestNestingDepth {
		return w.tooDeep()
	}
	w.buf = append(w.buf, '[')
	for index := range list.Len() {
		if index > 0 {
			w.buf = append(w.buf, ',')
		}
		w.path = append(w.path, step{index: index, inList: true})
		if refused := w.value(list.Index(index).Interface(), level+1); refused != nil {
			return refused
		}
		w.path = w.path[:len(w.path)-1]
	}
	w.buf = append(w.buf, ']')
	return nil
}

// float writes a floating-point number as encoding/json writes it. written holds the same number
// as a plain float32 or float64, whose size decides how many digits it takes.
func (w *bodyWriter) float(number float64, written any) *refusal {
	switch {
	case math.IsNaN(number):
		return w.refuse("is NaN, which JSON cannot carry")
	case math.IsInf(number, 1):
		return w.refuse("is Infinity, which JSON cannot carry")
	case math.IsInf(number, -1):
		return w.refuse("is -Infinity, which JSON cannot carry")
	}
	// Marshal fails for no other floating-point number.
	text, _ := json.Marshal(written)
	w.buf = append(w.buf, text...)
	return nil
}

// text writes a string with the escapes that JavaScript's JSON.stringify writes.
func (w *bodyWriter) text(text string) *refusal {
	w.buf = append(w.buf, '"')
	written := 0
	for at := 0; at < len(text); {
		r, size := rune(text[at]), 1
		if r >= utf8.RuneSelf {
			r, size = decodeRune(text[at:])
		}
		next := at + size
		switch {
		case r == utf8.RuneError && size == 1:
			return w.refuse("holds bytes that are not UTF-8, which JSON cannot carry")
		case utf16.IsSurrogate(r):
			if low, _ := decodeRune(text[next:]); utf16.DecodeRune(r, low) != unicode.ReplacementChar {
				return w.refuse("holds a high surrogate followed by a low one, which LexQ reads as one character")
			}
			w.buf = fmt.Appendf(append(w.buf, text[written:at]...), `\u%04x`, r)
			written = next
		case r == '"' || r == '\\':
			w.buf = append(append(w.buf, text[written:at]...), '\\', byte(r))
			written = next
		case r < ' ':
			w.buf = append(w.buf, text[written:at]...)
			if short := strings.IndexRune("\b\f\n\r\t", r); short >= 0 {
				w.buf = append(w.buf, '\\', "bfnrt"[short])
			} else {
				w.buf = fmt.Appendf(w.buf, `\u%04x`, r)
			}
			written = next
		}
		at = next
	}
	w.buf = append(append(w.buf, text[written:]...), '"')
	return nil
}

func (w *bodyWriter) tooDeep() *refusal {
	return w.refuse(fmt.Sprintf("would nest the request body more than %d levels deep", maxRequestNestingDepth))
}

func (w *bodyWriter) unsent(t reflect.Type) *refusal {
	name := t.String()
	plain := len(name) <= 200 && !strings.ContainsFunc(name, func(r rune) bool { return r < ' ' || r > '~' })
	if !plain {
		return w.refuse("has a type the client does not send")
	}
	return w.refuse("has type " + name + ", which the client does not send")
}

// refuse returns the refusal of the value being written, named by its key path.
func (w *bodyWriter) refuse(problem string) *refusal {
	var path strings.Builder
	path.WriteString(w.root)
	for _, step := range w.path {
		if step.inList {
			fmt.Fprintf(&path, "[%d]", step.index)
		} else {
			path.WriteString("." + step.key)
		}
	}
	return &refusal{cut(escaped(path.String(), maxKeyPathLength), maxKeyPathLength) + " " + problem}
}
